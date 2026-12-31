package runner

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"arx/src/catalog"
	"arx/src/storage"
)

const secret = "never-show-this-value"

// patience is the time that a test waits for the end of a job.
var patience = 20 * time.Second

// start returns a runner that does not run yet, and a service with a secret.
func start(t testing.TB) (*Runner, int64) {
	t.Helper()
	folder := t.TempDir()
	db, err := storage.Open(filepath.Join(folder, "arx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	project, err := catalog.SaveProject(t.Context(), db, catalog.Project{Name: "Shop"})
	if err != nil {
		t.Fatal(err)
	}
	return New(db, "/missing/docker.sock", filepath.Join(folder, "logs")), service(t, db, project, "Web")
}

func service(t testing.TB, db *sql.DB, project int64, name string) int64 {
	t.Helper()
	id, err := catalog.SaveService(t.Context(), db, catalog.Service{
		ProjectID: project, Name: name, Kind: "image", Source: "nginx", Env: "TOKEN=" + secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAddQueuesAJob(t *testing.T) {
	r, web := start(t)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "a note")
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := Jobs(t.Context(), r.db, web)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %+v, %v, want one job", jobs, err)
	}
	job := jobs[0]
	if job.QueuedAt == 0 {
		t.Error("the job has no time")
	}
	job.QueuedAt = 0
	if want := (Job{ID: id, ServiceID: web, Action: "deploy", Trigger: "manual", Note: "a note", State: "Queued"}); job != want {
		t.Errorf("job = %+v, want %+v", job, want)
	}
}

// A second click or a burst of webhooks makes no second job.
func TestAddKeepsOneWaitingJobPerAction(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	// A webhook deploys a service only after its first deployment.
	if err := catalog.SetState(ctx, r.db, web, "Deployed"); err != nil {
		t.Fatal(err)
	}
	first, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Add(ctx, web, "deploy", "webhook", "abc1234 the last commit")
	if err != nil || second != first {
		t.Fatalf("second = %d, %v, want the job %d", second, err, first)
	}
	// The job builds the last commit, so it shows the last request.
	job, err := Get(ctx, r.db, first)
	if err != nil || job.Trigger != "webhook" || job.Note != "abc1234 the last commit" {
		t.Errorf("job = %+v, %v, want the last request", job, err)
	}
	// A job that left the queue does not count.
	if _, err := r.db.Exec("UPDATE jobs SET state='Running'"); err != nil {
		t.Fatal(err)
	}
	if third, err := r.Add(ctx, web, "deploy", "manual", ""); err != nil || third == first {
		t.Errorf("third = %d, %v, want a new job", third, err)
	}
}

func TestAddRefusesWhatCannotRun(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	// A draft takes only a deployment: with a deployed service, the list of
	// the actions is all that refuses. The worker has no function for others.
	if err := catalog.SetState(ctx, r.db, web, "Deployed"); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"", "Deploy", "down", "deploy; rm -rf /"} {
		if _, err := r.Add(ctx, web, action, "manual", ""); !errors.Is(err, catalog.ErrInvalid) {
			t.Errorf("action %q: %v, want a refusal", action, err)
		}
	}
	if _, err := r.Add(ctx, web+1, "deploy", "manual", ""); !errors.Is(err, catalog.ErrInvalid) {
		t.Errorf("unknown service: %v, want a refusal", err)
	}
	if err := catalog.SetState(ctx, r.db, web, "Deleting"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Add(ctx, web, "deploy", "manual", ""); !errors.Is(err, catalog.ErrInvalid) {
		t.Errorf("service in deletion: %v, want a refusal", err)
	}
	if jobs, err := Jobs(ctx, r.db, web); err != nil || len(jobs) != 0 {
		t.Errorf("jobs = %+v, %v, want none", jobs, err)
	}
	// No refusal of the runner is about the settings of the service.
	_, action := r.Add(ctx, web, "down", "manual", "")
	_, deletion := r.Add(ctx, web, "deploy", "manual", "")
	for want, err := range map[string]error{
		"Request refused. Unknown action.":                                     action,
		"Request refused. Service not found, in deletion or not deployed yet.": deletion,
		"Request refused. Service not found.":                                  r.Remove(ctx, web+1),
	} {
		if err == nil || err.Error() != want {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
	r.db.Close()
	if _, err := r.Add(ctx, web, "deploy", "manual", ""); err == nil || errors.Is(err, catalog.ErrInvalid) {
		t.Errorf("closed database: %v, want its error", err)
	}
	if _, err := Jobs(ctx, r.db, web); err == nil {
		t.Error("closed database: got the jobs")
	}
}

// docker puts a fake Docker CLI first in PATH: a shell script.
func docker(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+`if [ "$3" = network ]; then exit 0; fi
if [ "$3" = container ]; then echo running 0 2025-01-01T00:00:00Z none; exit 0; fi
`+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// run starts the worker and returns the function that stops it. The end of
// the test stops it too.
func run(t *testing.T, r *Runner) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

// follow returns the output and the job when the job ends.
func follow(t *testing.T, r *Runner, id int64) (string, Job) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	var output strings.Builder
	job, err := r.Follow(ctx, id, &output)
	if err != nil {
		t.Fatalf("follow: %v\n%s", err, &output)
	}
	return output.String(), job
}

func state(t *testing.T, r *Runner, service int64) string {
	t.Helper()
	var state string
	if err := r.db.QueryRow("SELECT state FROM services WHERE id=?", service).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestRunDeploysAService(t *testing.T) {
	r, web := start(t)
	// The values of the variables go to Docker on the standard input only.
	docker(t, `echo "pulling the image"; echo "$@"; env; echo "a warning" >&2`)
	run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job := follow(t, r, id)
	if job.State != "Done" || job.StartedAt == 0 || job.FinishedAt < job.StartedAt {
		t.Errorf("job = %+v, want a done job with its times", job)
	}
	for _, want := range []string{"pulling the image\n", "compose", " up ", "a warning\n"} {
		if !strings.Contains(output, want) {
			t.Errorf("the output does not contain %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, secret) {
		t.Errorf("the output shows the value of a variable:\n%s", output)
	}
	if got := state(t, r, web); got != "Deployed" {
		t.Errorf("state = %s, want Deployed", got)
	}

	// Only arx can read the output.
	file := filepath.Join(r.dir, strconv.FormatInt(web, 10), strconv.FormatInt(id, 10)+".log")
	saved, err := os.ReadFile(file)
	if err != nil || string(saved) != output {
		t.Errorf("file = %q, %v, want the output", saved, err)
	}
	for path, want := range map[string]os.FileMode{file: 0o600, filepath.Dir(file): 0o700, r.dir: 0o700} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v, want the permissions %o", path, info, err, want)
		}
	}
}

// The worker sleeps until Add tells it: it never polls.
func TestAddWakesTheWorker(t *testing.T) {
	r, web := start(t)
	if _, err := r.Add(t.Context(), web, "deploy", "manual", ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.wake:
	default:
		t.Error("the worker would sleep with a job in the queue")
	}
}

func TestRunTakesOneJobAtATimeInTheOrderOfArrival(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	services := []int64{service(t, r.db, 1, "Last"), web, service(t, r.db, 1, "Api")}
	// A job that finds the folder "busy" runs at the same time as another.
	dir := t.TempDir()
	docker(t, `cd `+dir+` && mkdir busy || exit 1
		for word; do case $word in arx-s*) echo "$word" >> order;; esac; done
		sleep 0.05; rmdir busy`)
	run(t, r)
	var jobs []int64
	want := ""
	for _, id := range services {
		job, err := r.Add(ctx, id, "deploy", "manual", "")
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job)
		var docker int64
		if err := r.db.QueryRow("SELECT run_id FROM services WHERE id=?", id).Scan(&docker); err != nil {
			t.Fatal(err)
		}
		want += "arx-s" + strconv.FormatInt(docker, 10) + "\n"
	}
	for _, id := range jobs {
		if output, job := follow(t, r, id); job.State != "Done" {
			t.Errorf("job = %+v, want a done job:\n%s", job, output)
		}
	}
	if order, err := os.ReadFile(filepath.Join(dir, "order")); err != nil || string(order) != want {
		t.Errorf("order = %q, %v, want %q", order, err, want)
	}
}

func TestRunKeepsTheReasonOfAFailure(t *testing.T) {
	r, web := start(t)
	docker(t, `echo "no such image"; env; echo "$@"; exit 3`)
	run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job := follow(t, r, id)
	if job.State != "Failed" || job.FinishedAt == 0 {
		t.Errorf("job = %+v, want a failed job", job)
	}
	if !strings.HasPrefix(output, "no such image\n") || !strings.HasSuffix(output, "\nexit status 3\n") {
		t.Errorf("output = %q, want the output of Docker and the error", output)
	}
	if strings.Contains(output, secret) {
		t.Errorf("the output shows the value of a variable:\n%s", output)
	}
	if got := state(t, r, web); got != "Failed" {
		t.Errorf("state = %s, want Failed", got)
	}
}

// Without the key of the variables, Docker does not start.
func TestRunFailsBeforeDocker(t *testing.T) {
	r, web := start(t)
	docker(t, `echo "Docker ran"`)
	var file string
	if err := r.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&file); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file + ".key"); err != nil {
		t.Fatal(err)
	}
	run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job := follow(t, r, id)
	if job.State != "Failed" || !strings.Contains(output, "arx.db.key: no such file") || strings.Contains(output, "Docker ran") {
		t.Errorf("job = %+v, want a failed job with the reason:\n%s", job, output)
	}
	// Not Deploying for ever. A deletion asks Docker to clean up: that is
	// safe when Docker has nothing.
	if got := state(t, r, web); got != "Failed" {
		t.Errorf("state = %s, want Failed", got)
	}
}

// waiting is a fake Docker that says "started" and then waits for the file
// that open returns.
func waiting(t *testing.T) (open string) {
	t.Helper()
	open = filepath.Join(t.TempDir(), "open")
	docker(t, `echo started; while [ ! -e `+open+` ] && kill -0 $PPID 2>/dev/null; do sleep 0.01; done; echo finished`)
	return open
}

// A test program that dies by the time limit of the tests stops nothing. A
// fake Docker that waits must end without it, or it takes the processor of
// the computer until somebody stops it.
func TestWaitingDockerEndsWithoutItsTest(t *testing.T) {
	waiting(t)
	// The shell starts Docker, waits for its first line and goes away, like
	// a test program that dies while Docker waits.
	said := filepath.Join(t.TempDir(), "said")
	out, err := exec.Command("sh", "-c", `docker > "$0" 2>&1 & echo $!; until [ -s "$0" ]; do sleep 0.01; done`, said).Output()
	pid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid < 1 {
		t.Fatalf("start: %q, %v", out, err)
	}
	for end := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the fake Docker waits without its test")
		}
	}
}

// watch follows a job from another goroutine: the test reads the output
// while the job runs. The function reads the rest and returns the job.
func watch(t *testing.T, r *Runner, id int64) (*bufio.Reader, func() Job) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	t.Cleanup(cancel)
	out, in := io.Pipe()
	result := make(chan Job, 1)
	go func() {
		job, err := r.Follow(ctx, id, in)
		in.CloseWithError(err)
		result <- job
	}()
	output := bufio.NewReader(out)
	return output, func() Job {
		t.Helper()
		if _, err := io.Copy(io.Discard, output); err != nil {
			t.Errorf("follow: %v", err)
		}
		return <-result
	}
}

func wantLine(t *testing.T, output *bufio.Reader, want string) {
	t.Helper()
	if line, err := output.ReadString('\n'); line != want {
		t.Fatalf("line = %q, %v, want %q", line, err, want)
	}
}

func TestFollowGetsTheOutputWhileTheJobRuns(t *testing.T) {
	r, web := start(t)
	open := waiting(t)
	run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	first, firstJob := watch(t, r, id)
	wantLine(t, first, "started\n")
	if job, err := Get(t.Context(), r.db, id); err != nil || job.State != "Running" {
		t.Fatalf("job = %+v, %v, want a running job", job, err)
	}
	if got := state(t, r, web); got != "Deploying" {
		t.Errorf("state = %s, want Deploying", got)
	}
	// A follower that comes later gets the output from the start.
	second, secondJob := watch(t, r, id)
	wantLine(t, second, "started\n")
	if err := os.WriteFile(open, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, output := range []*bufio.Reader{first, second} {
		wantLine(t, output, "finished\n")
		if rest, err := io.ReadAll(output); err != nil || len(rest) != 0 {
			t.Errorf("rest = %q, %v, want the end", rest, err)
		}
	}
	if a, b := firstJob(), secondJob(); a.State != "Done" || a != b {
		t.Errorf("jobs = %+v and %+v, want the same done job", a, b)
	}
}

// After a restart of the server, Docker starts the containers before arx. A
// container on the port of arx then gets what the proxy sends to arx: the
// password of the admin.
func TestCheckPortRefusesThePortOfArx(t *testing.T) {
	r := &Runner{Port: 8080}
	for _, ports := range []string{"8080:80", "8080:8080", " 8080:80", "8080 :80", "08080:80", "+8080:80", "8080"} {
		if err := r.CheckPort(ports); !errors.Is(err, catalog.ErrInvalid) || !strings.Contains(err.Error(), "The port 8080 is the port of arx itself") {
			t.Errorf("CheckPort(%q) = %v, want a refusal with the reason", ports, err)
		}
	}
	for _, ports := range []string{"", "8081:80", "18080:80", "808:80", "80800:80", "9090:8080", "-8080:80"} {
		if err := r.CheckPort(ports); err != nil {
			t.Errorf("CheckPort(%q) = %v, want nil", ports, err)
		}
	}
	// Without a port, such as in a test, there is nothing to refuse.
	if err := (&Runner{}).CheckPort("0:80"); err != nil {
		t.Errorf("CheckPort without the port of arx = %v, want nil", err)
	}
}

// The address of arx can change after the save of a service: the check
// comes again before each job.
func TestRunRefusesAServiceOnThePortOfArx(t *testing.T) {
	for port, want := range map[int]string{9090: "Failed", 9091: "Done"} {
		t.Run(want, func(t *testing.T) {
			r, web := start(t)
			if _, err := catalog.SaveService(t.Context(), r.db, catalog.Service{ID: web, ProjectID: 1, Name: "Web", Kind: "image", Source: "nginx", Ports: "9090:80"}); err != nil {
				t.Fatal(err)
			}
			r.Port = port
			docker(t, `echo "Docker ran"`)
			run(t, r)
			id, err := r.Add(t.Context(), web, "deploy", "manual", "")
			if err != nil {
				t.Fatal(err)
			}
			output, job := follow(t, r, id)
			refused := strings.Contains(output, "The port 9090 is the port of arx itself")
			if job.State != want || refused != (want == "Failed") || strings.Contains(output, "Docker ran") != (want == "Done") {
				t.Errorf("job = %+v, want a job that %s, and Docker only for another port:\n%s", job, want, output)
			}
			// Docker has nothing of a refused service: it stays a draft.
			if got := state(t, r, web); (got == "Draft") != (want == "Failed") {
				t.Errorf("state = %s after a job that %s", got, want)
			}
		})
	}
}

// written tells each time that a follower gets output.
type written chan struct{}

func (w written) Write(p []byte) (int, error) {
	w <- struct{}{}
	return len(p), nil
}

// BenchmarkFollow measures what a follower does for one new line of output.
// A build has thousands of lines.
func BenchmarkFollow(b *testing.B) {
	r, web := start(b)
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()
	id, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		b.Fatal(err)
	}
	// The benchmark is the worker: it writes the output of the job.
	if _, err := r.db.Exec("UPDATE jobs SET state='Running'"); err != nil {
		b.Fatal(err)
	}
	path := r.path(Job{ID: id, ServiceID: web})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		b.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	defer file.Close()
	got := make(written)
	go r.Follow(ctx, id, got)
	line := []byte("#12 [build 4/7] RUN go build -o /bin/app ./cmd/app && echo the build is done\n")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := file.Write(line); err != nil {
			b.Fatal(err)
		}
		r.tell()
		<-got
	}
}

// A wake-up of a follower makes no new buffer: 30 000 lines made 100 MB of
// garbage for each follower.
func TestFollowKeepsOneBuffer(t *testing.T) {
	if got := testing.Benchmark(BenchmarkFollow).AllocedBytesPerOp(); got > 16<<10 {
		t.Errorf("a follower allocates %d bytes for a new line, want less than half of a 32 KiB buffer", got)
	}
}

// The end of a deployment does not hide an edit that came in the middle.
func TestRunKeepsAnEditDuringTheDeployment(t *testing.T) {
	r, web := start(t)
	open := waiting(t)
	run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job := watch(t, r, id)
	wantLine(t, output, "started\n")
	if _, err := catalog.SaveService(t.Context(), r.db, catalog.Service{ID: web, ProjectID: 1, Name: "Web", Kind: "image", Source: "redis"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(open, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if job := job(); job.State != "Done" {
		t.Errorf("job = %+v, want a done job", job)
	}
	if got := state(t, r, web); got != "Changed" {
		t.Errorf("state = %s, want Changed", got)
	}
}

func TestCancelStopsTheRunningJob(t *testing.T) {
	r, web := start(t)
	waiting(t)
	run(t, r)
	ctx := t.Context()
	id, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job := watch(t, r, id)
	wantLine(t, output, "started\n")
	if err := r.Cancel(ctx, id); err != nil {
		t.Fatal(err)
	}
	if job := job(); job.State != "Canceled" || job.FinishedAt == 0 {
		t.Errorf("job = %+v, want a canceled job", job)
	}
	if got := state(t, r, web); got != "Failed" {
		t.Errorf("state = %s, want Failed", got)
	}
	// The worker continues with the next job.
	docker(t, "echo again")
	next, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	if output, job := follow(t, r, next); job.State != "Done" || output != "again\n" {
		t.Errorf("job = %+v, want a done job:\n%s", job, output)
	}
	// The job that ended stays as it is.
	if err := r.Cancel(ctx, next); err != nil {
		t.Fatal(err)
	}
	if job, err := Get(ctx, r.db, next); err != nil || job.State != "Done" {
		t.Errorf("job = %+v, %v, want a done job", job, err)
	}
}

func TestCancelTakesAJobOutOfTheQueue(t *testing.T) {
	r, web := start(t)
	docker(t, "echo ran")
	ctx := t.Context()
	id, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job := watch(t, r, id)
	if err := r.Cancel(ctx, id); err != nil {
		t.Fatal(err)
	}
	// The follower sees it without a worker.
	if job := job(); job.State != "Canceled" || job.StartedAt != 0 || job.FinishedAt == 0 {
		t.Errorf("job = %+v, want a job that was canceled before the start", job)
	}
	if rest, _ := io.ReadAll(output); len(rest) != 0 {
		t.Errorf("output = %q, want none", rest)
	}
	// The worker does not run it, and a job that does not exist is no error.
	next, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil || next == id {
		t.Fatalf("next = %d, %v, want a new job", next, err)
	}
	run(t, r)
	follow(t, r, next)
	if err := r.Cancel(ctx, next+1); err != nil {
		t.Error(err)
	}
	if job, err := Get(ctx, r.db, id); err != nil || job.State != "Canceled" {
		t.Errorf("job = %+v, %v, want a canceled job", job, err)
	}
	if got := state(t, r, web); got != "Deployed" {
		t.Errorf("state = %s, want Deployed", got)
	}
	r.db.Close()
	if err := r.Cancel(ctx, id); err == nil {
		t.Error("closed database: no error")
	}
}

// No job has the ID 0, which is also the ID while no job runs.
func TestCancelIgnoresTheIDZero(t *testing.T) {
	r, _ := start(t)
	if err := r.Cancel(t.Context(), 0); err != nil {
		t.Error(err)
	}
}

func TestFollowStopsWithoutAJobOrAReader(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	if _, err := r.Follow(ctx, 1, io.Discard); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("unknown job: %v, want sql.ErrNoRows", err)
	}
	id, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	// The reader goes away while the job waits.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := r.Follow(gone, id, io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("reader gone: %v, want context.Canceled", err)
	}
	gone, cancel = context.WithCancel(ctx)
	result := make(chan error)
	go func() {
		_, err := r.Follow(gone, id, io.Discard)
		result <- err
	}()
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("reader gone later: %v, want context.Canceled", err)
	}
	// The reader cannot take the output.
	docker(t, "echo output")
	run(t, r)
	follow(t, r, id)
	closed, in := io.Pipe()
	closed.Close()
	if _, err := r.Follow(ctx, id, in); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("closed reader: %v, want io.ErrClosedPipe", err)
	}
}

// The followers do not wait for a worker that is not there.
func TestFollowEndsWhenTheWorkerStops(t *testing.T) {
	r, web := start(t)
	open := waiting(t)
	stop := run(t, r)
	ctx := t.Context()
	id, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	api, err := r.Add(ctx, service(t, r.db, 1, "Api"), "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, running := watch(t, r, id)
	_, queued := watch(t, r, api)
	wantLine(t, output, "started\n")
	stop()
	// arx stopped the job, not the user. The next job waits for the next start.
	if job := running(); job.State != "Failed" {
		t.Errorf("job = %+v, want a failed job", job)
	}
	if job := queued(); job.State != "Queued" {
		t.Errorf("job = %+v, want a waiting job", job)
	}
	if got := state(t, r, web); got != "Failed" {
		t.Errorf("state = %s, want Failed", got)
	}
	// The next start continues with the queue.
	if err := os.WriteFile(open, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r = New(r.db, r.socket, r.dir)
	run(t, r)
	if output, job := follow(t, r, api); job.State != "Done" {
		t.Errorf("job = %+v, want a done job:\n%s", job, output)
	}
}

// Docker only says "signal: killed", as when the server has no memory. The
// output must tell that arx stopped. A cancel is not a stop of arx.
func TestRunTellsInTheOutputThatArxStopped(t *testing.T) {
	r, web := start(t)
	waiting(t)
	stop := run(t, r)
	ctx := t.Context()
	begin := func() int64 {
		t.Helper()
		id, err := r.Add(ctx, web, "deploy", "manual", "")
		if err != nil {
			t.Fatal(err)
		}
		output, _ := watch(t, r, id)
		wantLine(t, output, "started\n")
		return id
	}
	saved := func(id int64) string {
		t.Helper()
		content, err := os.ReadFile(r.path(Job{ID: id, ServiceID: web}))
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	canceled := begin()
	if err := r.Cancel(ctx, canceled); err != nil {
		t.Fatal(err)
	}
	stopped := begin() // The worker took it: the canceled job ended.
	if got := saved(canceled); got != "started\n\nsignal: killed\n" {
		t.Errorf("the output of the canceled job = %q, want no word about a stop of arx", got)
	}
	stop()
	if got := saved(stopped); got != "started\n\nsignal: killed\n\narx stopped in the middle of this job.\n" {
		t.Errorf("the output of the job that arx stopped = %q, want the reason at its end", got)
	}
}

// A file takes the place of the folder of the output: the log tells why the
// output has no word about the stop of arx.
func TestRunLogsTheLineThatTheOutputCannotTake(t *testing.T) {
	r, web := start(t)
	lines := logs(t)
	if _, err := r.Add(t.Context(), web, "deploy", "manual", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec("UPDATE jobs SET state='Running',started_at=unixepoch()"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(r.dir, strconv.FormatInt(web, 10))
	if err := os.WriteFile(folder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, r)
	lines.want(t, "the output of the job 1: mkdir "+folder+": not a directory")
}

// arx stopped in the middle of a job, without the time to save it.
func TestRunFailsTheJobsOfTheLastRun(t *testing.T) {
	r, web := start(t)
	docker(t, "echo ran")
	ctx := t.Context()
	old, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec("UPDATE jobs SET state='Running',started_at=unixepoch(); UPDATE services SET state='Deploying'"); err != nil {
		t.Fatal(err)
	}
	// What Docker said before the stop.
	path := r.path(Job{ID: old, ServiceID: web})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("pulling the image\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	api := service(t, r.db, 1, "Api")
	next, err := r.Add(ctx, api, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, r)
	// No line of Docker tells why the output ends there.
	if output, job := follow(t, r, old); job.State != "Failed" || job.FinishedAt == 0 || output != "pulling the image\n\narx stopped in the middle of this job.\n" {
		t.Errorf("job = %+v, want a failed job with the reason at the end of its output:\n%s", job, output)
	}
	if output, job := follow(t, r, next); job.State != "Done" || output != "ran\n" {
		t.Errorf("job = %+v, want a done job:\n%s", job, output)
	}
	if got := state(t, r, web) + " " + state(t, r, api); got != "Failed Deployed" {
		t.Errorf("states = %s, want Failed Deployed", got)
	}
}

// The worker of an arx that stops takes no job.
func TestRunEndsAtOnceWhenArxStops(t *testing.T) {
	r, web := start(t)
	docker(t, "echo ran")
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.Run(ctx)
	if job, err := Get(t.Context(), r.db, id); err != nil || job.State != "Queued" {
		t.Errorf("job = %+v, %v, want the job that waits for the next start", job, err)
	}
}

func TestRunCutsALongOutput(t *testing.T) {
	r, web := start(t)
	docker(t, `head -c 3000000 /dev/zero | tr '\0' a; head -c 3000000 /dev/zero | tr '\0' b; echo; echo the end; exit 1`)
	run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, _ := follow(t, r, id)
	const cut = "\nThe output is longer than 4 MiB: arx cut it here.\n"
	// The reason of the failure comes after the limit.
	want := strings.Repeat("a", 3000000) + strings.Repeat("b", 4<<20-3000000) + cut + "\nexit status 1\n"
	if output != want {
		t.Errorf("output has %d bytes and ends with %q, want %d bytes that end with %q", len(output), output[len(output)-80:], len(want), want[len(want)-80:])
	}
}

// The limit is the largest output of Docker that the file keeps whole.
func TestRunKeepsAnOutputOfExactlyTheLimit(t *testing.T) {
	r, web := start(t)
	docker(t, `head -c 4194304 /dev/zero | tr '\0' a`)
	run(t, r)
	output, job := act(t, r, web, "deploy")
	if job.State != "Done" || output != strings.Repeat("a", 4<<20) {
		t.Errorf("job = %+v, the output has %d bytes and ends with %q, want the 4 MiB of Docker and no more", job, len(output), output[max(0, len(output)-80):])
	}
}

// The author of a repository controls the output of a build. After the cut
// the file does not grow: more output must not make work for the followers.
func TestOutputWakesTheFollowersOnlyWhenTheFileGrows(t *testing.T) {
	r, _ := start(t)
	const cut = "\nThe output is longer than 4 MiB: arx cut it here.\n"
	// limited returns an output that takes 10 bytes of Docker, the function
	// that counts the writes that wake the followers, and the one that
	// reads the file.
	limited := func() (out *output, wakes func(parts ...string) int, content func() string) {
		file, err := os.Create(filepath.Join(t.TempDir(), "1.log"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		out = &output{r: r, file: file, left: 10}
		wakes = func(parts ...string) (count int) {
			t.Helper()
			for _, part := range parts {
				r.mu.Lock()
				changed := r.changed
				r.mu.Unlock()
				if n, err := io.WriteString(out, part); n != len(part) || err != nil {
					t.Fatalf("write = %d, %v, want all %d bytes", n, err, len(part))
				}
				select {
				case <-changed:
					count++
				default:
				}
			}
			return count
		}
		content = func() string {
			t.Helper()
			text, err := os.ReadFile(file.Name())
			if err != nil {
				t.Fatal(err)
			}
			return string(text)
		}
		return out, wakes, content
	}

	// The second write passes the limit: the file gets its start and the cut.
	_, wakes, content := limited()
	if got := wakes("12345", "6789012345"); got != 2 {
		t.Errorf("%d wake-ups for 2 writes that the file takes, want 2", got)
	}
	if got := wakes(slices.Repeat([]string{"more"}, 1000)...); got != 0 {
		t.Errorf("%d wake-ups after the cut, want 0", got)
	}
	if got, want := content(), "1234567890"+cut; got != want {
		t.Errorf("file = %q, want %q", got, want)
	}

	// Output that a terminal obeys never comes to the file. The limit
	// counts the bytes of Docker, so such output also comes to the cut,
	// and the work ends there.
	out, wakes, content := limited()
	if got := wakes("\x1b", "\x1b[", "\xff\xff\x1b"); got != 0 || content() != "" {
		t.Errorf("%d wake-ups for writes that give the file nothing, want 0, and the file = %q", got, content())
	}
	if got := wakes("\x1b]0;a title without an end"); got != 1 || content() != cut {
		t.Errorf("%d wake-ups for the write that passes the limit, want 1, and the file = %q, want only the cut", got, content())
	}
	// The limit came in the middle of the title: no later sequence ends it.
	if got := wakes(slices.Repeat([]string{"\x1b[31m"}, 1000)...); got != 0 || out.plain.sequence != 3 || content() != cut {
		t.Errorf("%d wake-ups after the cut, want 0 and no work of the cleaner, and the file = %q", got, content())
	}

	// The limit is for the bytes of Docker, not for the text that stays.
	_, wakes, content = limited()
	if got := wakes("\x1b[31m12345"); got != 1 || content() != "12345" {
		t.Errorf("%d wake-ups for 10 bytes of Docker, want 1, and the file = %q, want the whole text", got, content())
	}
	if got := wakes("6"); got != 1 || content() != "12345"+cut {
		t.Errorf("%d wake-ups for one more byte, want 1, and the file = %q, want the cut", got, content())
	}

	// The limit can come in the middle of a character. The file keeps no
	// part of it: a reader gets UTF-8 up to the cut.
	_, wakes, content = limited()
	if wakes("12345678日本"); content() != "12345678"+cut || !utf8.ValidString(content()) {
		t.Errorf("file = %q, want the text before the character that the limit cuts, then the cut", content())
	}
}

func TestRunKeepsTheLastJobsOfEachService(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	docker(t, "echo ran")
	stop := run(t, r)
	deploy := func(service int64) Job {
		t.Helper()
		id, err := r.Add(ctx, service, "deploy", "manual", "")
		if err != nil {
			t.Fatal(err)
		}
		_, job := follow(t, r, id)
		return job
	}
	other := deploy(service(t, r.db, 1, "Api"))
	// One job more than the history has.
	var all []Job
	for range 21 {
		all = append(all, deploy(web))
	}
	// A follower can have the end of a job before the worker removed the old
	// one: the worker ends its work when it stops.
	stop()
	jobs, err := Jobs(ctx, r.db, web)
	if err != nil || len(jobs) != 20 || jobs[0] != all[20] || jobs[19] != all[1] {
		t.Fatalf("%d jobs, %v, want the last 20, the newest first", len(jobs), err)
	}
	for _, job := range all {
		_, err := os.Stat(r.path(job))
		if old := job.ID < all[1].ID; old != errors.Is(err, os.ErrNotExist) {
			t.Errorf("file of the job %d: %v", job.ID, err)
		}
	}
	// The other service keeps its own history.
	if output, job := follow(t, r, other.ID); job != other || output != "ran\n" {
		t.Errorf("job = %+v, want %+v:\n%s", job, other, output)
	}
}

// Many new jobs that were canceled do not push out a job that waits, or the
// job that just ended: a visitor follows it.
func TestRunKeepsTheJobsThatDidNotEndAndTheJobThatJustEnded(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	if err := catalog.SetState(ctx, r.db, web, "Deployed"); err != nil {
		t.Fatal(err)
	}
	// Each file lets one Docker continue. A Docker without its test ends too:
	// it does not wait forever when the time of the tests is over.
	gate := filepath.Join(t.TempDir(), "gate")
	docker(t, `echo started; until rm `+gate+` 2>/dev/null || ! kill -0 $PPID 2>/dev/null; do sleep 0.01; done; echo finished`)
	stop := run(t, r)
	add := func(action string) int64 {
		t.Helper()
		id, err := r.Add(ctx, web, action, "manual", "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	// end lets the job that runs continue, and returns it when it ended.
	end := func(result func() Job) Job {
		t.Helper()
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		job := result()
		if job.State != "Done" {
			t.Fatalf("job = %+v, want a done job", job)
		}
		return job
	}
	// history returns the IDs of the jobs of the service, the newest first.
	history := func() (ids []int64) {
		t.Helper()
		jobs, err := Jobs(ctx, r.db, web)
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range jobs {
			ids = append(ids, job.ID)
		}
		return ids
	}
	output, result := watch(t, r, add("deploy"))
	wantLine(t, output, "started\n")
	waits := add("stop")
	var canceled []int64
	for range 25 {
		id := add("restart")
		if err := r.Cancel(ctx, id); err != nil {
			t.Fatal(err)
		}
		canceled = append(canceled, id)
	}
	first := end(result)
	// The next job runs: the worker ended its work on the first one.
	output, result = watch(t, r, waits)
	wantLine(t, output, "started\n")
	slices.Reverse(canceled)
	if got, want := history(), append(slices.Clone(canceled[:20]), waits, first.ID); !slices.Equal(got, want) {
		t.Fatalf("history = %v, want the last 20 jobs, the job that waited and the job that just ended: %v", got, want)
	}
	if text, job := follow(t, r, first.ID); job != first || text != "started\nfinished\n" {
		t.Errorf("job = %+v, want %+v with its output:\n%s", job, first, text)
	}
	second := end(result)
	stop()
	// The job that ended before is old now.
	if got, want := history(), append(slices.Clone(canceled[:20]), second.ID); !slices.Equal(got, want) {
		t.Errorf("history = %v, want the last 20 jobs and the job that just ended: %v", got, want)
	}
	if _, err := os.Stat(r.path(first)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file of the old job: %v", err)
	}
	if text, job := follow(t, r, second.ID); job != second || text != "started\nfinished\n" {
		t.Errorf("job = %+v, want %+v with its output:\n%s", job, second, text)
	}
}

// recording is a fake Docker that writes its arguments to the file calls.
func recording(t *testing.T) (calls string) {
	t.Helper()
	calls = filepath.Join(t.TempDir(), "calls")
	docker(t, `echo "$@" >> `+calls)
	return calls
}

func TestRemoveDeletesAServiceWithItsHistory(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	calls := recording(t)
	run(t, r)
	id, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	_, job := follow(t, r, id)
	var project string
	if err := r.db.QueryRow("SELECT 'arx-s'||run_id FROM services WHERE id=?", web).Scan(&project); err != nil {
		t.Fatal(err)
	}
	// It needs no secret: it works when the key of the variables is lost.
	if err := os.Remove(filepath.Join(filepath.Dir(r.dir), "arx.db.key")); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(ctx, web); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(calls); err != nil || !strings.HasSuffix(string(got), "--project-name "+project+" --env-file /dev/null down --remove-orphans\n") {
		t.Errorf("calls = %s, %v, want the removal of %s", got, err, project)
	}
	var left int
	if err := r.db.QueryRow("SELECT (SELECT count(*) FROM services)+(SELECT count(*) FROM jobs)").Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows are left, %v", left, err)
	}
	if _, err := os.Stat(filepath.Dir(r.path(job))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the output is still there: %v", err)
	}
	if err := r.Remove(ctx, web); !errors.Is(err, catalog.ErrInvalid) || !strings.Contains(err.Error(), "Service not found") {
		t.Errorf("second removal: %v, want that the service is not found", err)
	}
}

func TestRemoveRefusesAServiceWithAJobInTheQueue(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	calls := recording(t)
	busy := func() {
		t.Helper()
		if err := r.Remove(ctx, web); !errors.Is(err, catalog.ErrInvalid) || err.Error() != "Request refused. The service has a job that waits or runs. Cancel its jobs first." {
			t.Errorf("removal: %v, want the request to cancel the jobs", err)
		}
	}
	// A draft with a job that waits.
	id, err := r.Add(ctx, web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	busy()
	if got := state(t, r, web); got != "Draft" {
		t.Errorf("state = %s, want Draft", got)
	}
	// A deployed service with a job that runs.
	if _, err := r.db.Exec("UPDATE jobs SET state='Running'; UPDATE services SET state='Deployed'"); err != nil {
		t.Fatal(err)
	}
	busy()
	if got := state(t, r, web); got != "Deployed" {
		t.Errorf("state = %s, want Deployed", got)
	}
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Docker ran for a refused removal: %v", err)
	}
	// Docker has nothing of a draft: its removal needs no Docker.
	if _, err := r.db.Exec("UPDATE jobs SET state='Canceled'; UPDATE services SET state='Draft'"); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(ctx, web); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Docker ran for a draft: %v", err)
	}
	if _, err := Get(ctx, r.db, id); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("the job is still there: %v", err)
	}
}

func TestRemoveKeepsAServiceThatDockerCannotClean(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	docker(t, `echo "Cannot connect to the Docker daemon"; exit 1`)
	lines := logs(t)
	if err := catalog.SetState(ctx, r.db, web, "Failed"); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(ctx, web); !errors.Is(err, ErrDocker) {
		t.Fatalf("removal: %v, want ErrDocker", err)
	}
	// The page tells only that Docker failed: the log has what Docker said.
	lines.want(t, "remove the service 1: exit status 1: Cannot connect to the Docker daemon")
	// No new job comes in the middle of the removal.
	if got := state(t, r, web); got != "Deleting" {
		t.Errorf("state = %s, want Deleting", got)
	}
	if _, err := r.Add(ctx, web, "deploy", "manual", ""); !errors.Is(err, catalog.ErrInvalid) {
		t.Errorf("new job: %v, want a refusal", err)
	}
	// The database refuses the last step: the service stays.
	recording(t)
	if _, err := r.db.Exec("CREATE TRIGGER stay BEFORE DELETE ON services BEGIN SELECT RAISE(ABORT,'blocked'); END"); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(ctx, web); err == nil || errors.Is(err, catalog.ErrInvalid) || errors.Is(err, ErrDocker) {
		t.Errorf("removal: %v, want the error of the database", err)
	}
	if _, err := r.db.Exec("DROP TRIGGER stay"); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(ctx, web); err != nil {
		t.Errorf("second removal: %v", err)
	}
	r.db.Close()
	if err := r.Remove(ctx, web); err == nil || errors.Is(err, catalog.ErrInvalid) {
		t.Errorf("closed database: %v, want its error", err)
	}
}

func TestRunFailsAJobWithoutAPlaceForItsOutput(t *testing.T) {
	r, web := start(t)
	docker(t, "echo ran")
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	// A file takes the place of the folder of the service.
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(r.dir, strconv.FormatInt(web, 10))
	if err := os.WriteFile(folder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stop := run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	if output, job := follow(t, r, id); job.State != "Failed" || output != "" {
		t.Errorf("job = %+v, want a failed job without output:\n%s", job, output)
	}
	if got := state(t, r, web); got != "Draft" {
		t.Errorf("state = %s, want Draft: Docker did not run", got)
	}
	stop()
	if got := logged.String(); !strings.Contains(got, folder) || strings.Contains(got, secret) {
		t.Errorf("log = %q, want the reason", got)
	}
}

// The page must never say Deployed while Docker runs the settings from before
// an edit. Here the edit comes at the worst moment: when the deployment starts.
func TestRunDeploysTheSettingsOfItsStart(t *testing.T) {
	r, web := start(t)
	docker(t, `grep -o '"image":"[^"]*"'`)
	if _, err := r.db.Exec("CREATE TRIGGER edit AFTER UPDATE OF state ON services WHEN NEW.state='Deploying' BEGIN UPDATE services SET source='redis' WHERE id=NEW.id; END"); err != nil {
		t.Fatal(err)
	}
	run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job := follow(t, r, id)
	if got := state(t, r, web); job.State != "Done" || got != "Deployed" || output != `"image":"redis"`+"\n" {
		t.Errorf("job = %+v, state = %s, Docker got %q, want the image of the edit", job, got, output)
	}
}

// On a full disk the page cannot show why a job failed: the log does.
func TestRunLogsTheReasonThatTheOutputCannotKeep(t *testing.T) {
	r, web := start(t)
	docker(t, "echo ran")
	lines := logs(t)
	// The file of the output is a device that takes no data, like a full disk.
	path := r.path(Job{ID: 1, ServiceID: web})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/full", path); err != nil {
		t.Fatal(err)
	}
	stop := run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	lines.want(t, "the output of the job 1: write "+path+": no space left on device")
	stop()
	if job, err := Get(t.Context(), r.db, id); err != nil || job.State != "Failed" {
		t.Errorf("job = %+v, %v, want a failed job", job, err)
	}
}

func TestRunFailsAJobThatCannotSaveTheStateOfTheService(t *testing.T) {
	r, web := start(t)
	calls := recording(t)
	if _, err := r.db.Exec("CREATE TRIGGER fixed BEFORE UPDATE OF state ON services BEGIN SELECT RAISE(ABORT,'blocked'); END"); err != nil {
		t.Fatal(err)
	}
	run(t, r)
	id, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	if output, job := follow(t, r, id); job.State != "Failed" || !strings.Contains(output, "blocked") {
		t.Errorf("job = %+v, want a failed job with the reason:\n%s", job, output)
	}
	// Without the state Deploying, a removal would not clean up.
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Docker ran: %v", err)
	}
}

// logged gets each line that arx logs, until the end of the test.
type logged chan string

func (l logged) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}

func logs(t *testing.T) logged {
	t.Helper()
	lines := make(logged, 100)
	log.SetOutput(lines)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return lines
}

// want waits for a line with the text. No line has a value of a variable.
func (l logged) want(t *testing.T, text string) {
	t.Helper()
	for {
		select {
		case line := <-l:
			if strings.Contains(line, secret) {
				t.Errorf("the log has a secret: %q", line)
			}
			if strings.Contains(line, text) {
				return
			}
		case <-time.After(patience):
			t.Fatalf("the log does not have %q", text)
		}
	}
}

// full makes the database refuse a change, like a disk without room. It
// returns the function that makes room.
func full(t *testing.T, r *Runner, change string) func() {
	t.Helper()
	if _, err := r.db.Exec("CREATE TRIGGER full BEFORE " + change + " BEGIN SELECT RAISE(ABORT,'the disk is full'); END"); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := r.db.Exec("DROP TRIGGER full"); err != nil {
			t.Fatal(err)
		}
	}
}

// A failure of the database must not stop arx: the dashboard shows the disk,
// and the admin needs it to make room. The worker tells the reason in the
// log and tries again at the next request.
func TestRunGoesOnWhenTheDatabaseFails(t *testing.T) {
	ctx := t.Context()
	add := func(t *testing.T, r *Runner, service int64) int64 {
		t.Helper()
		id, err := r.Add(ctx, service, "deploy", "manual", "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	// works tells that the worker still runs a new job.
	works := func(t *testing.T, r *Runner, service int64) {
		t.Helper()
		if output, job := follow(t, r, add(t, r, service)); job.State != "Done" {
			t.Errorf("job = %+v, want a done job after the failure:\n%s", job, output)
		}
	}
	t.Run("at the start", func(t *testing.T) {
		r, web := start(t)
		docker(t, "echo ran")
		lines := logs(t)
		// arx stopped in the middle of this job, and came back to a full disk.
		old := add(t, r, web)
		if _, err := r.db.Exec("UPDATE jobs SET state='Running'; UPDATE services SET state='Deploying'"); err != nil {
			t.Fatal(err)
		}
		room := full(t, r, "UPDATE ON jobs")
		run(t, r)
		_, lost := watch(t, r, old)
		lines.want(t, "the disk is full")
		if job, err := Get(ctx, r.db, old); err != nil || job.State != "Running" {
			t.Fatalf("job = %+v, %v, want the job that the worker could not end", job, err)
		}
		// The admin makes room, then cancels the job that does not end.
		room()
		if err := r.Cancel(ctx, old); err != nil {
			t.Fatal(err)
		}
		if job := lost(); job.State != "Failed" {
			t.Errorf("job = %+v, want a failed job", job)
		}
		if got := state(t, r, web); got != "Failed" {
			t.Errorf("state = %s, want Failed", got)
		}
		works(t, r, web)
	})
	t.Run("at the next job", func(t *testing.T) {
		r, web := start(t)
		docker(t, "echo ran")
		lines := logs(t)
		room := full(t, r, "UPDATE ON jobs WHEN NEW.state='Running'")
		run(t, r)
		id := add(t, r, web)
		lines.want(t, "the disk is full")
		if job, err := Get(ctx, r.db, id); err != nil || job.State != "Queued" {
			t.Fatalf("job = %+v, %v, want the job that still waits", job, err)
		}
		// The next request wakes the worker: the job that waited runs. The
		// worker can try a second time by itself, when the first request
		// came before its first look: the request then makes a new job.
		room()
		add(t, r, web)
		if output, job := follow(t, r, id); job.State != "Done" {
			t.Errorf("job = %+v, want a done job:\n%s", job, output)
		}
	})
	t.Run("at the end of a job", func(t *testing.T) {
		r, web := start(t)
		docker(t, "echo ran")
		lines := logs(t)
		room := full(t, r, "UPDATE ON jobs WHEN NEW.state='Done'")
		run(t, r)
		// An end that arx could not save is a failure: it never tells more
		// than it knows. The log has the real end. arx did not stop: the
		// output tells what happened.
		if output, job := follow(t, r, add(t, r, web)); job.State != "Failed" || output != "ran\n\narx could not save the end of this job.\n" {
			t.Errorf("job = %+v, want a failed job with its output and the reason:\n%s", job, output)
		}
		lines.want(t, "the end of the job 1 (Done): constraint failed: the disk is full")
		room()
		works(t, r, web)
	})
	t.Run("at the start, for the service of a stop", func(t *testing.T) {
		r, web := start(t)
		docker(t, "echo ran")
		lines := logs(t)
		// arx stopped in the middle of this stop, and came back to a full disk.
		setState(t, r, web, "Deployed")
		old, err := r.Add(ctx, web, "stop", "manual", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.db.Exec("UPDATE jobs SET state='Running'"); err != nil {
			t.Fatal(err)
		}
		room := full(t, r, "UPDATE ON services")
		run(t, r)
		lines.want(t, "the disk is full")
		// The job stays as it is: the next try finds the service with it.
		if job, err := Get(ctx, r.db, old); err != nil || job.State != "Running" || state(t, r, web) != "Deployed" {
			t.Fatalf("job = %+v, %v, want the job and the service that the worker could not end", job, err)
		}
		room()
		if err := r.Cancel(ctx, old); err != nil {
			t.Fatal(err)
		}
		if _, job := follow(t, r, old); job.State != "Failed" || state(t, r, web) != "Failed" {
			t.Errorf("job = %+v, state = %s, want a failed job and a failed service", job, state(t, r, web))
		}
	})
	t.Run("at the end of a deployment", func(t *testing.T) {
		r, web := start(t)
		docker(t, "echo ran")
		full(t, r, "UPDATE ON services WHEN NEW.state='Deployed'")
		run(t, r)
		if output, job := follow(t, r, add(t, r, web)); job.State != "Failed" || !strings.Contains(output, "the disk is full") {
			t.Errorf("job = %+v, want a failed job with the reason:\n%s", job, output)
		}
		// Before the next job, the worker ends what the last one left open.
		follow(t, r, add(t, r, service(t, r.db, 1, "Api")))
		if got := state(t, r, web); got != "Failed" {
			t.Errorf("state = %s, want Failed: no job deploys the service", got)
		}
	})
}

// A damaged table has a row that is not a job.
func TestJobsFailOnADamagedRow(t *testing.T) {
	r, web := start(t)
	if _, err := r.db.Exec(`DROP TABLE jobs; CREATE TABLE jobs(id,service_id,action,trigger,note,state,queued_at,started_at,finished_at);
		INSERT INTO jobs VALUES ('bad',1,'deploy','manual','','Done',0,0,0)`); err != nil {
		t.Fatal(err)
	}
	if jobs, err := Jobs(t.Context(), r.db, web); err == nil {
		t.Errorf("jobs = %+v, want an error", jobs)
	}
}

func TestJobShowsItsTimes(t *testing.T) {
	job := Job{QueuedAt: 1798690500, StartedAt: 1798690510, FinishedAt: 1798690575}
	if got := job.When(); got != "2026-12-31 04:15 UTC" {
		t.Errorf("when = %q", got)
	}
	if got := job.Took(); got != "1m5s" {
		t.Errorf("took = %q, want 1m5s", got)
	}
	// A job that did not start or did not end has no duration.
	for _, job := range []Job{{QueuedAt: 5, FinishedAt: 9}, {QueuedAt: 5, StartedAt: 7}} {
		if got := job.Took(); got != "" {
			t.Errorf("%+v took %q, want nothing", job, got)
		}
	}
}

func TestRunnerReservesNetwork(t *testing.T) {
	r, web := start(t)
	docker(t, `grep -o "web.internal"`)
	run(t, r)
	job, err := r.Add(t.Context(), web, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, done := follow(t, r, job)
	if done.State != "Done" || !strings.Contains(output, "web.internal") {
		t.Fatal(done)
	}
}

func TestRemoveEmptyProject(t *testing.T) {
	r, id := start(t)
	if err := r.Remove(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := r.RemoveProject(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
}
