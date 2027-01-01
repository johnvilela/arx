package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"arx/src/catalog"
	"arx/src/runner"
	"arx/src/storage"
)

// The other tests do not wait 5 seconds for a proxy that they do not have:
// TestRunKeepsThePortWhileTheProxyFollowsTheRoutes follows the wait.
func init() { pause = func(time.Duration) {} }

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// fakeDocker answers like Docker Engine and returns its socket.
func fakeDocker(t *testing.T) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Components":[{"Name":"Engine","Version":"29.10.1"}]}`)
	}))
	return socket
}

// start calls run with a new database and a fake Docker. It returns the
// first line of the output, and a function that stops run.
func start(t *testing.T, values map[string]string) (string, func() error) {
	t.Helper()
	settings := map[string]string{
		"ARX_DB":            filepath.Join(t.TempDir(), "arx.db"),
		"ARX_DOCKER_SOCKET": fakeDocker(t),
	}
	maps.Copy(settings, values)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	out, in := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, nil, env(settings), nil, in)
		in.Close()
		done <- err
	}()
	line, _ := bufio.NewReader(out).ReadString('\n')
	return line, func() error {
		cancel()
		return <-done
	}
}

func TestRunServesUntilCancelled(t *testing.T) {
	line, stop := start(t, map[string]string{"ARX_ADDR": "127.0.0.1:0"})
	url, ok := strings.CutSuffix(strings.TrimPrefix(line, "arx is listening on "), " with Docker Engine 29.10.1\n")
	if !ok {
		t.Errorf("output = %q, want the version of Docker Engine", line)
	}
	res, err := http.Get(url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", res.StatusCode)
	}
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
}

// Go keeps memory for each CPU that it uses, and arx has work for few.
func TestRunUsesFourCPUsAtMost(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(8)) // Like a server with 8 CPUs.
	_, stop := start(t, map[string]string{"ARX_ADDR": "127.0.0.1:0"})
	defer stop()
	if cpus := runtime.GOMAXPROCS(0); cpus != 4 {
		t.Errorf("arx uses %d CPUs, want 4", cpus)
	}
}

func TestRunListensOnLocalhostByDefault(t *testing.T) {
	// The port is in use or free: the address is in the output or in the error.
	line, stop := start(t, nil)
	if err := stop(); err != nil {
		line += err.Error()
	}
	if !strings.Contains(line, "127.0.0.1:8080") {
		t.Errorf("output = %q, want the address 127.0.0.1:8080", line)
	}
}

// given makes the descriptor of file the one that systemd gives, as the
// copy that a new process gets: it stays open in the programs that arx
// starts. It returns what the descriptor is, and the variables of systemd.
func given(t *testing.T, file interface {
	File() (*os.File, error)
	Close() error
}) (string, map[string]string) {
	t.Helper()
	defer file.Close()
	own, err := file.File()
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	fd, err := syscall.Dup(int(own.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	before := inherited
	inherited = uintptr(fd)
	t.Cleanup(func() { inherited = before })
	return open(fd), map[string]string{"LISTEN_PID": strconv.Itoa(os.Getpid()), "LISTEN_FDS": "1"}
}

// open tells what a descriptor is, or nothing when it is closed. Each
// socket has another number.
func open(fd int) string {
	name, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	return name
}

// systemd keeps the port of arx and gives the socket to each new arx: no
// other program of the server can take the port between two runs.
func TestRunServesOnTheSocketOfSystemd(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socket, settings := given(t, ln.(*net.TCPListener))
	line, stop := start(t, settings)
	if want := "arx is listening on http://" + ln.Addr().String() + " "; !strings.HasPrefix(line, want) {
		t.Fatalf("output = %q, want %q", line, want)
	}
	res, err := http.Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", res.StatusCode)
	}
	// Docker and Git must not get the socket: arx serves on a copy that
	// closes in each program that it starts.
	if now := open(int(inherited)); now == socket {
		t.Errorf("the descriptor of systemd is still %s: the programs that arx starts get it", now)
	}
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
}

// The variables of systemd stay in the environment of the programs that a
// service starts. They are for arx only when they name its process and one
// socket: with other values, the descriptor is a file of somebody else.
func TestRunIgnoresADescriptorThatIsNotForIt(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"another process": {"LISTEN_PID": strconv.Itoa(os.Getppid())},
		"no process":      {"LISTEN_PID": ""},
		"no socket":       {"LISTEN_FDS": "0"},
		"two sockets":     {"LISTEN_FDS": "2"},
		"not a number":    {"LISTEN_FDS": "1 "},
	} {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			socket, settings := given(t, ln.(*net.TCPListener))
			defer syscall.Close(int(inherited))
			maps.Copy(settings, values)
			// The port is in use or free: the address is in the output or in the error.
			line, stop := start(t, settings)
			if err := stop(); err != nil {
				line += err.Error()
			}
			if !strings.Contains(line, "127.0.0.1:8080") || strings.Contains(line, ln.Addr().String()) {
				t.Errorf("output = %q, want the address 127.0.0.1:8080", line)
			}
			if now := open(int(inherited)); now != socket {
				t.Errorf("the descriptor is %q, want %q as before", now, socket)
			}
		})
	}
}

// ARX_ADDR and the socket of systemd are two ports: systemd would keep one
// that arx does not use, and nothing would keep the one that arx uses. The
// installer gives no socket to an arx with ARX_ADDR, but it does not see a
// setting from another place, such as a file of EnvironmentFile. So arx
// serves on no port and tells what to change. The socket of systemd closes
// also then.
func TestRunRefusesItsOwnAddressWithTheSocketOfSystemd(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socket, settings := given(t, ln.(*net.TCPListener))
	settings["ARX_ADDR"] = "127.0.0.1:0"
	line, stop := start(t, settings)
	err = stop()
	for _, want := range []string{"ARX_ADDR", "systemctl edit arx.socket", "run the installer again"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
	if line != "" {
		t.Errorf("output = %q, want no server", line)
	}
	if now := open(int(inherited)); now == socket {
		t.Errorf("the descriptor of systemd is still %s: the programs that arx starts get it", now)
	}
}

// A descriptor that is no TCP socket, such as after a wrong edit of
// arx.socket: arx tells it and does not serve.
func TestRunRefusesADescriptorThatIsNoTCPSocket(t *testing.T) {
	t.Run("a file", func(t *testing.T) {
		file, err := os.Create(filepath.Join(t.TempDir(), "file"))
		if err != nil {
			t.Fatal(err)
		}
		_, settings := given(t, plain{file})
		_, stop := start(t, settings)
		if err := stop(); err == nil || !strings.Contains(err.Error(), "the socket of systemd") {
			t.Errorf("error = %v, want the socket of systemd", err)
		}
	})
	t.Run("a Unix socket", func(t *testing.T) {
		ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "socket"))
		if err != nil {
			t.Fatal(err)
		}
		_, settings := given(t, ln.(*net.UnixListener))
		_, stop := start(t, settings)
		if err := stop(); err == nil || !strings.Contains(err.Error(), "TCP") {
			t.Errorf("error = %v, want the reason", err)
		}
	})
}

// plain gives the file itself: only a socket makes a copy.
type plain struct{ file *os.File }

func (p plain) File() (*os.File, error) { return p.file, nil }
func (plain) Close() error              { return nil }

func TestRunFailsOnBadSettings(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing", "file")
	for name, values := range map[string]map[string]string{
		"lock the database":        {"ARX_DB": missing},
		"connect to Docker Engine": {"ARX_DOCKER_SOCKET": missing},
		"listen":                   {"ARX_ADDR": "not an address"},
		"tell systemd":             {"NOTIFY_SOCKET": missing},
		"write the routes":         {"ARX_ROUTES": missing, "ARX_PUBLIC_IP": "203.0.113.7"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := map[string]string{"ARX_ADDR": "127.0.0.1:0"}
			maps.Copy(settings, values)
			_, stop := start(t, settings)
			if err := stop(); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("error = %v, want %q", err, name)
			}
		})
	}
}

func TestRunTellsSystemdWhenItIsReady(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenPacket("unixgram", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	_, stop := start(t, map[string]string{"ARX_ADDR": "127.0.0.1:0", "NOTIFY_SOCKET": socket})
	message := make([]byte, 64)
	n, _, err := conn.ReadFrom(message)
	if got := string(message[:n]); got != "READY=1" {
		t.Errorf("message = %q, %v, want READY=1", got, err)
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
}

func TestRunWritesTheRoutesBeforeItIsReady(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenPacket("unixgram", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	dir := t.TempDir()
	line, stop := start(t, map[string]string{
		"ARX_ADDR": "127.0.0.1:0", "NOTIFY_SOCKET": socket, "ARX_ROUTES": dir, "ARX_PUBLIC_IP": "203.0.113.7",
	})
	if _, _, err := conn.ReadFrom(make([]byte, 64)); err != nil {
		t.Error(err)
	}
	content, err := os.ReadFile(filepath.Join(dir, "dashboard.yml"))
	url := strings.Fields(strings.TrimPrefix(line, "arx is listening on "))[0]
	for _, want := range []string{url, "203.0.113.7"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("routes = %s, %v, want %s", content, err, want)
		}
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
	// After the end another program can take the port of arx.
	if _, err := os.Stat(filepath.Join(dir, "dashboard.yml")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the routes after the end: %v, want no file", err)
	}
}

// The proxy follows the routes a moment after they went. Until then it sends
// the cookie of the admin to the port of arx, where another program could
// listen after arx. So at its end an arx that opened its port itself removes
// the routes first, then keeps the port and answers for the time that the
// proxy needs.
func TestRunKeepsThePortWhileTheProxyFollowsTheRoutes(t *testing.T) {
	before := pause
	t.Cleanup(func() { pause = before })
	waits, done := make(chan time.Duration), make(chan struct{})
	pause = func(d time.Duration) {
		waits <- d
		<-done
	}
	dir := t.TempDir()
	line, stop := start(t, map[string]string{"ARX_ADDR": "127.0.0.1:0", "ARX_ROUTES": dir, "ARX_PUBLIC_IP": "203.0.113.7"})
	url := strings.Fields(strings.TrimPrefix(line, "arx is listening on "))[0]
	end := make(chan error, 1)
	go func() { end <- stop() }()
	select {
	case d := <-waits:
		// Traefik needs 0.1 seconds, and up to 3.3 on a server with too much work.
		if d < 5*time.Second {
			t.Errorf("arx waits %s for the proxy, want 5 seconds or more", d)
		}
	case err := <-end:
		t.Fatalf("arx ended without a wait for the proxy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dashboard.yml")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the routes while arx waits for the proxy: %v, want no file", err)
	}
	res, err := http.Get(url + "/healthz")
	if err != nil {
		t.Fatalf("arx does not answer while the proxy can send a request: %v", err)
	}
	res.Body.Close()
	if ln, err := net.Listen("tcp", strings.TrimPrefix(url, "http://")); err == nil {
		ln.Close()
		t.Error("another program can take the port while the proxy can send a request")
	}
	close(done)
	if err := <-end; err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}

	// Without a proxy, arx waits for nothing. With the socket of systemd it
	// does not wait either: systemd keeps the port, also after arx, and
	// arx.socket waits for the proxy when it closes the port.
	pause = func(time.Duration) { t.Error("arx waits, and it keeps no port for a proxy") }
	_, stop = start(t, map[string]string{"ARX_ADDR": "127.0.0.1:0"})
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, settings := given(t, ln.(*net.TCPListener))
	settings["ARX_ROUTES"], settings["ARX_PUBLIC_IP"] = dir, "203.0.113.7"
	_, stop = start(t, settings)
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dashboard.yml")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the routes after the end: %v, want no file", err)
	}
}

// The proxy sends the password of the admin to the address in the routes.
// When arx does not listen there, another program can: the proxy must send
// it nothing.
func TestRunRemovesTheRoutesWhenItDoesNotServe(t *testing.T) {
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	missing := filepath.Join(t.TempDir(), "missing", "file")
	text := filepath.Join(t.TempDir(), "arx.db")
	if err := os.WriteFile(text, []byte("this file is plain text and not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, values := range map[string]map[string]string{
		"address already in use":   {"ARX_ADDR": other.Addr().String()},
		"connect to Docker Engine": {"ARX_DOCKER_SOCKET": missing},
		"lock the database":        {"ARX_DB": missing},
		"open the database":        {"ARX_DB": text},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "dashboard.yml")
			if err := os.WriteFile(file, []byte("the routes of the last run"), 0o640); err != nil {
				t.Fatal(err)
			}
			settings := map[string]string{"ARX_ADDR": "127.0.0.1:0", "ARX_ROUTES": dir, "ARX_PUBLIC_IP": "203.0.113.7"}
			maps.Copy(settings, values)
			_, stop := start(t, settings)
			if err := stop(); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("error = %v, want %q", err, name)
			}
			if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the routes: %v, want no file", err)
			}
		})
	}
}

func TestServeReturnsListenerError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if err := serve(t.Context(), &http.Server{}, ln, func() {}); err == nil {
		t.Error("want an error")
	}
}

func TestMainExitsWithOneOnError(t *testing.T) {
	t.Setenv("ARX_DB", filepath.Join(t.TempDir(), "missing", "arx.db"))
	os.Args = []string{"arx"}
	code := 0
	exit = func(c int) { code = c }
	main()
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
}

// queue makes a database with one service and one deployment that waits,
// and a fake Docker CLI that runs the script. It returns the database, its
// path and the job.
func queue(t *testing.T, script string) (*sql.DB, string, int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "arx.db")
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	project, err := catalog.SaveProject(t.Context(), db, catalog.Project{Name: "Shop"})
	if err != nil {
		t.Fatal(err)
	}
	service, err := catalog.SaveService(t.Context(), db, catalog.Service{ProjectID: project, Name: "Web", Kind: "image", Source: "nginx"})
	if err != nil {
		t.Fatal(err)
	}
	job, err := runner.New(db, "", "").Add(t.Context(), service, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"+`if [ "$3" = network ]; then exit 0; fi
if [ "$3" = container ]; then echo running 0 2025-01-01T00:00:00Z none; exit 0; fi
`+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return db, path, job
}

// wait returns the job when it has one of the states.
func wait(t *testing.T, db *sql.DB, id int64, states ...string) runner.Job {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		job, err := runner.Get(t.Context(), db, id)
		if err != nil || time.Now().After(end) {
			t.Fatalf("job = %+v, %v, want one of the states %v", job, err, states)
		}
		if slices.Contains(states, job.State) {
			return job
		}
	}
}

// A job can wait from before the start of arx. Its output goes in a folder
// next to the database.
func TestRunRunsTheJobs(t *testing.T) {
	db, path, job := queue(t, "echo ran")
	_, stop := start(t, map[string]string{"ARX_DB": path, "ARX_ADDR": "127.0.0.1:0"})
	if got := wait(t, db, job, "Done", "Failed"); got.State != "Done" {
		t.Errorf("job = %+v, want a job that is done", got)
	}
	output, err := os.ReadFile(filepath.Join(path+".logs", "1", "1.log"))
	if err != nil || !strings.Contains(string(output), "ran") {
		t.Errorf("output = %q, %v, want the output of Docker", output, err)
	}
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
}

// A service with the port where arx listens now: after a restart of the
// server its container would have the port first, and get the password of
// the admin from the proxy. The worker knows the port and refuses the job.
func TestRunRefusesAServiceOnItsOwnPort(t *testing.T) {
	db, path, job := queue(t, "echo ran")
	// A port that is free now. Its listener closes before arx takes the port.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(free.Addr().String())
	free.Close()
	if _, err := catalog.SaveService(t.Context(), db, catalog.Service{ID: 1, ProjectID: 1, Name: "Web", Kind: "image", Source: "nginx", Ports: port + ":80"}); err != nil {
		t.Fatal(err)
	}
	_, stop := start(t, map[string]string{"ARX_DB": path, "ARX_ADDR": "127.0.0.1:" + port})
	if got := wait(t, db, job, "Done", "Failed"); got.State != "Failed" {
		t.Errorf("job = %+v, want a job that failed", got)
	}
	output, err := os.ReadFile(filepath.Join(path+".logs", "1", "1.log"))
	if err != nil || !strings.Contains(string(output), "The port "+port+" is the port of arx itself") || strings.Contains(string(output), "ran") {
		t.Errorf("output = %q, %v, want the reason and no Docker", output, err)
	}
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
}

// At the end, arx stops the job and saves its end before it closes the
// database.
func TestRunStopsTheJobAtTheEnd(t *testing.T) {
	// A fake Docker that waits, and ends when the test program is gone:
	// nothing stops it when the test program dies by its time limit.
	db, path, job := queue(t, "while kill -0 $PPID 2>/dev/null; do sleep 0.01; done")
	_, stop := start(t, map[string]string{"ARX_DB": path, "ARX_ADDR": "127.0.0.1:0"})
	wait(t, db, job, "Running")
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
	if got, err := runner.Get(t.Context(), db, job); err != nil || got.State != "Failed" {
		t.Errorf("job = %+v, %v, want a job that failed", got, err)
	}
}

// logged gets the lines that arx logs.
type logged chan string

func (l logged) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}

// The dashboard shows what is wrong, for example a full disk. So arx stays
// when the worker cannot use the database: a stop would only make systemd
// start it again and again.
func TestRunStaysWhenTheWorkerFails(t *testing.T) {
	db, path, _ := queue(t, "echo ran")
	if _, err := db.Exec("DROP TABLE jobs"); err != nil {
		t.Fatal(err)
	}
	lines := make(logged, 100)
	log.SetOutput(lines)
	defer log.SetOutput(os.Stderr)
	line, stop := start(t, map[string]string{"ARX_DB": path, "ARX_ADDR": "127.0.0.1:0"})
	select {
	case got := <-lines:
		if !strings.Contains(got, "the jobs wait") {
			t.Errorf("log = %q, want the reason", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the worker tells no problem")
	}
	url, _, _ := strings.Cut(strings.TrimPrefix(line, "arx is listening on "), " ")
	res, err := http.Get(url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", res.StatusCode)
	}
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
}

// The journal counts the webhooks that arx refused, and writes the count with
// a later line. At the end there is no later line: the count is in the log
// when run returns, also on a server with one CPU, where nothing else runs
// before the process ends.
func TestRunWritesTheCountsOfTheJournalAtTheEnd(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	lines := make(logged, 100)
	log.SetOutput(lines)
	defer log.SetOutput(os.Stderr)
	line, stop := start(t, map[string]string{"ARX_ADDR": "127.0.0.1:0"})
	url, _, _ := strings.Cut(strings.TrimPrefix(line, "arx is listening on "), " ")
	for range 3 {
		res, err := http.Post(url+"/hooks/1", "text/plain", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("a webhook that is not there = %d, want 404", res.StatusCode)
		}
	}
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
	select {
	case got := <-lines:
		if !strings.Contains(got, "refused webhooks: 3 in the minute from ") {
			t.Errorf("log = %q, want the count of the refused webhooks", got)
		}
	default:
		t.Error("the log has no count of the refused webhooks when run returns")
	}
}

// A second server on the database of the first would fail the job that the
// first runs and take the jobs of its queue. With the address of the first
// it cannot listen, and it would remove the routes of the first at its end.
// It must end before it changes a thing.
func TestRunRefusesASecondServerOnTheDatabase(t *testing.T) {
	db, path, job := queue(t, "while kill -0 $PPID 2>/dev/null; do sleep 0.01; done")
	file := filepath.Join(t.TempDir(), "dashboard.yml")
	server := func(addr string) (string, func() error) {
		return start(t, map[string]string{
			"ARX_DB": path, "ARX_ADDR": addr, "ARX_ROUTES": filepath.Dir(file), "ARX_PUBLIC_IP": "203.0.113.7",
		})
	}
	line, stop := server("127.0.0.1:0")
	wait(t, db, job, "Running")
	routes, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	url, _, _ := strings.Cut(strings.TrimPrefix(line, "arx is listening on "), " ")
	for name, addr := range map[string]string{
		"the same address": strings.TrimPrefix(url, "http://"),
		"another address":  "127.0.0.1:0",
	} {
		t.Run(name, func(t *testing.T) {
			_, stop := server(addr)
			if err := stop(); err == nil || !strings.Contains(err.Error(), "another arx server already uses this database") {
				t.Errorf("the second server = %v, want the reason", err)
			}
			if got, err := os.ReadFile(file); string(got) != string(routes) {
				t.Errorf("the routes of the first = %q, %v, want %q", got, err, routes)
			}
			if got, err := runner.Get(t.Context(), db, job); err != nil || got.State != "Running" {
				t.Errorf("the job of the first = %+v, %v, want a job that runs", got, err)
			}
		})
	}
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
}

// The server of systemd is another process. The test program is that server
// when ARX_TEST_SERVER is set.
func TestRunKeepsTheLockUntilTheEndOfTheProcess(t *testing.T) {
	if os.Getenv("ARX_TEST_SERVER") != "" {
		os.Args = os.Args[:1]
		main()
		return
	}
	path := filepath.Join(t.TempDir(), "arx.db")
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The time limit ends a server that the test program left behind. It
	// gets no variable of the PC: no ARX_ROUTES of a real proxy.
	first := exec.Command(program, "-test.run=^"+t.Name()+"$", "-test.timeout=5m")
	first.Env = []string{"ARX_TEST_SERVER=1", "ARX_DB=" + path, "ARX_ADDR=127.0.0.1:0", "ARX_DOCKER_SOCKET=" + fakeDocker(t)}
	first.Stderr = os.Stderr
	out, err := first.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	kill := func() {
		first.Process.Kill()
		first.Wait()
	}
	t.Cleanup(kill)
	if line, err := bufio.NewReader(out).ReadString('\n'); !strings.Contains(line, "arx is listening") {
		t.Fatalf("the first server = %q, %v, want a server that listens", line, err)
	}

	settings := map[string]string{"ARX_DB": path, "ARX_ADDR": "127.0.0.1:0"}
	_, stop := start(t, settings)
	if err := stop(); err == nil || !strings.Contains(err.Error(), "another arx server already uses this database") {
		t.Errorf("a second server = %v, want the reason", err)
	}
	// install.sh starts the server before `arx admin`: the command takes no
	// lock.
	if err := run(t.Context(), []string{"admin"}, env(settings), pipeOf(t, answers), io.Discard); err != nil {
		t.Errorf("admin while the server runs = %v, want nil", err)
	}
	// A kill gives the server no time to clean up. The kernel frees the
	// lock: the file stays and stops nobody.
	kill()
	if info, err := os.Stat(path + ".lock"); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the file of the lock after the kill: %v, %v, want a file with the permissions 600", info, err)
	}
	line, stop := start(t, settings)
	if !strings.Contains(line, "arx is listening") {
		t.Errorf("a server after the kill of the first = %q, want a server that listens", line)
	}
	if err := stop(); err != nil {
		t.Errorf("run after cancel = %v, want nil", err)
	}
}
