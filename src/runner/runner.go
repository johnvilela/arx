// Package runner runs the jobs of the services, one at a time.
package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"arx/src/catalog"
	"arx/src/deploy"
	"arx/src/proxy"
)

// Job is one action on one service. The times are in Unix seconds, and 0
// when the job did not come so far.
type Job struct {
	ID, ServiceID                   int64
	Action, Trigger, Note, State    string
	QueuedAt, StartedAt, FinishedAt int64
}

const (
	keep  = 20      // The jobs that the history of a service has.
	limit = 4 << 20 // The bytes of output that a job keeps.
)

const columns = "id,service_id,action,trigger,note,state,queued_at,coalesce(started_at,0),coalesce(finished_at,0)"

func scan(row interface{ Scan(...any) error }) (job Job, err error) {
	err = row.Scan(&job.ID, &job.ServiceID, &job.Action, &job.Trigger, &job.Note, &job.State, &job.QueuedAt, &job.StartedAt, &job.FinishedAt)
	return job, err
}

// Runner keeps the queue of the jobs.
type Runner struct {
	// Port is the port where arx itself listens, or 0 when there is no check
	// of the ports. Set it before Run and never change it.
	Port  int
	Proxy *proxy.Dashboard

	db          *sql.DB
	socket, dir string
	wake        chan struct{} // Add tells the worker that a job waits.

	mu      sync.Mutex
	changed chan struct{} // Closed when a job has more output or another state.
	running int64         // The ID of the job that runs, and the function that stops it.
	cancel  context.CancelFunc
	fixed   bool  // A cancel cannot stop the job that runs: Docker would end it anyway.
	stopped bool  // The worker ended: the followers must not wait.
	unsaved int64 // The job whose end the worker could not save. Only the worker uses it.
	// The calls of Remove that work on each service now.
	removals map[int64]int
}

// New returns a runner that keeps the output of each job in the folder dir.
// The socket is the one of Docker Engine.
func New(db *sql.DB, socket, dir string) *Runner {
	return &Runner{db: db, socket: socket, dir: dir, wake: make(chan struct{}, 1), changed: make(chan struct{}), cancel: func() {}}
}

// CheckPort refuses ports, the setting of a service, when it asks for the
// port of arx. After a restart of the server, Docker starts the containers
// before arx: the container would take the port, and the proxy would send it
// the password of the admin.
func (r *Runner) CheckPort(ports string) error {
	host, _, _ := strings.Cut(ports, ":")
	if port, err := strconv.Atoi(strings.TrimSpace(host)); err == nil && port == r.Port && port != 0 {
		return fmt.Errorf("%w. The port %d is the port of arx itself. Choose another port for the service.", catalog.ErrInvalid, port)
	}
	return nil
}

// tell wakes the followers.
func (r *Runner) tell() {
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.changed)
	r.changed = make(chan struct{})
}

// stop tells the followers that no worker runs the jobs.
func (r *Runner) stop() {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
	r.tell()
}

// path returns the file with the output of a job. Each service has a folder:
// its removal takes all its files, with no list of them.
func (r *Runner) path(job Job) string {
	return filepath.Join(r.dir, strconv.FormatInt(job.ServiceID, 10), strconv.FormatInt(job.ID, 10)+".log")
}

// Run runs the jobs, one at a time, in the order of arrival, until ctx ends.
// A failure of the database does not end it: arx must stay, because its
// dashboard shows what is wrong. The log gets the reason, and the next
// request tries again.
func (r *Runner) Run(ctx context.Context) {
	// A build that arx did not end left the code of a repository.
	if err := os.RemoveAll(filepath.Join(r.dir, "source")); err != nil {
		log.Printf("the code of an old build stays: %v", err)
	}
	defer r.stop()
	for ctx.Err() == nil {
		job, jobCtx, err := r.take(ctx)
		// A follower of a job that was lost must see its end.
		r.tell()
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				log.Printf("the jobs wait: %v", err)
			}
			// Sleep until Add or Cancel has work.
			select {
			case <-r.wake:
			case <-ctx.Done():
			}
			continue
		}
		state := "Done"
		if err := r.work(jobCtx, job); err != nil {
			state = "Failed"
			switch {
			case ctx.Err() != nil:
				// Docker only says "signal: killed", as when the server has
				// no memory.
				r.note(job, stopped)
			case jobCtx.Err() != nil:
				state = "Canceled"
			}
		}
		r.mu.Lock()
		r.running, r.fixed = 0, false // A cancel now finds a job that ended.
		r.cancel()                    // The context of the job ends with it.
		r.mu.Unlock()
		if err := r.finish(context.WithoutCancel(ctx), job, state); err != nil {
			// The job that the database still has as running ends as failed
			// before the next one starts.
			log.Printf("the end of the job %d (%s): %v", job.ID, state, err)
			r.unsaved = job.ID
		}
		r.tell()
	}
}

// finish saves the end of a job and keeps only the last jobs of its service.
func (r *Runner) finish(ctx context.Context, job Job, state string) error {
	_, err := r.db.ExecContext(ctx, "UPDATE jobs SET state=?,finished_at=unixepoch() WHERE id=?", state, job.ID)
	jobs, listErr := Jobs(ctx, r.db, job.ServiceID)
	if len(jobs) > keep {
		// The newest job is the first: all jobs from this one on are older.
		// A job that waits or runs is not history, and a visitor follows the
		// job that just ended: they stay, also after many newer jobs.
		_, deleteErr := r.db.ExecContext(ctx, "DELETE FROM jobs WHERE service_id=? AND id<=? AND id<>? AND state NOT IN ('Queued','Running')", job.ServiceID, jobs[keep].ID, job.ID)
		err = errors.Join(err, deleteErr)
		for _, old := range jobs[keep:] {
			if old.ID != job.ID {
				os.Remove(r.path(old)) // A job that waits has no file.
			}
		}
	}
	return errors.Join(err, listErr)
}

// take starts the oldest job of the queue. Cancel waits with the same lock:
// it always knows if a job waits or runs.
func (r *Runner) take(ctx context.Context) (Job, context.Context, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The end of ctx does not stop the short work in the database.
	short := context.WithoutCancel(ctx)
	// No job runs now. One that the database has as running was lost: arx
	// stopped in its middle, or could not save its end. Docker ends a start,
	// a stop or a restart that it began: its service is not as before. First
	// the services, which need the jobs that the database has as running.
	_, err := r.db.ExecContext(short, `UPDATE services SET state='Failed' WHERE state='Deploying'
		OR state IN ('Deployed','Stopped') AND id IN (SELECT service_id FROM jobs WHERE state='Running' AND action<>'deploy')`)
	var lost []Job
	if err == nil {
		lost, err = list(r.db.QueryContext(short, "UPDATE jobs SET state='Failed',finished_at=unixepoch() WHERE state='Running' RETURNING "+columns))
	}
	if err != nil {
		return Job{}, nil, err
	}
	// No line of Docker tells why the output of these jobs ends there.
	for _, job := range lost {
		reason := stopped
		if job.ID == r.unsaved {
			reason = "arx could not save the end of this job."
		}
		r.note(job, reason)
	}
	job, err := scan(r.db.QueryRowContext(short, `UPDATE jobs SET state='Running',started_at=unixepoch()
		WHERE id=(SELECT min(id) FROM jobs WHERE state='Queued') RETURNING `+columns))
	if err != nil {
		return job, nil, err
	}
	// Only a deployment ends when its command ends. The daemon ends a start,
	// a stop or a restart also without the command.
	r.running, r.fixed = job.ID, job.Action != "deploy"
	ctx, r.cancel = context.WithCancel(ctx)
	return job, ctx, nil
}

// stopped is the last line of the output of a job that arx did not see to
// its end.
const stopped = "arx stopped in the middle of this job."

// note adds a line of arx at the end of the output of a job, the way work
// adds the reason of a failure: the limit of the output does not count.
func (r *Runner) note(job Job, line string) {
	path := r.path(job)
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		var file *os.File
		if file, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, err = file.WriteString("\n" + line + "\n")
			err = errors.Join(err, file.Close())
		}
	}
	if err != nil {
		log.Printf("the output of the job %d: %v", job.ID, err) // No page can show the line.
	}
}

// work runs the action of a job and keeps its output.
func (r *Runner) work(ctx context.Context, job Job) error {
	path := r.path(job)
	var file *os.File
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		file, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	}
	if err != nil {
		log.Printf("the output of the job %d: %v", job.ID, err) // No page can show the reason.
		return err
	}
	defer file.Close()
	// Before every action, so that a new one cannot forget it: the address of
	// arx can change after the save of the service. A stop frees the port,
	// so the route of the domain goes first. Every other action keeps the
	// route: the containers from before run until the new ones do.
	var ports string
	err = r.db.QueryRowContext(ctx, "SELECT ports FROM services WHERE id=?", job.ServiceID).Scan(&ports)
	if err == nil {
		if job.Action == "stop" {
			err = r.withdraw(ctx, job.ServiceID)
		} else {
			err = r.CheckPort(ports)
		}
	}
	if err == nil {
		err = actions[job.Action](ctx, r, job.ServiceID, &output{r: r, file: file, left: limit})
		// Only the end of a job that worked gives the route, and only to
		// the deployed settings. A failure leaves the route as it was, but
		// only while the app runs.
		if job.Action != "stop" {
			if err == nil {
				err = r.Proxy.Publish(ctx, job.ServiceID, true)
			} else {
				err = errors.Join(err, r.guard(ctx, job.ServiceID))
			}
		}
	}
	if err != nil {
		// The reason, also when Docker did not start. It has no secret.
		if _, writeErr := fmt.Fprintf(file, "\n%s\n", new(Plain).Text([]byte(err.Error()))); writeErr != nil {
			log.Printf("the output of the job %d: %v", job.ID, writeErr) // No page can show the reason.
		}
	}
	return err
}

// lost is the line of a job that failed and left the domain without an app.
const lost = "The app does not run, so arx took its domain away: another program of the server can take the port of the app, and the proxy would send it the visitors of the domain. When Docker says that the address or the port is already in use, another program has the port now: find it with 'sudo ss -ltnp'. The next deployment that ends well gives the domain back."

// guard takes the route of a service away after a job that failed, when
// Docker does not run the main container. A deployment makes the container
// again and a restart stops it first: the port is free for a moment, and
// another program of the server can take it. Docker then fails, and the
// proxy would send the visitors of the domain to that program. While the
// container from before runs, Docker has the port and the route stays: a
// failure must not take the site away.
func (r *Runner) guard(ctx context.Context, serviceID int64) error {
	// A cancel or the end of arx must not stop it.
	ctx = context.WithoutCancel(ctx)
	var docker int64
	var public bool
	if err := r.db.QueryRowContext(ctx, "SELECT run_id,published FROM services WHERE id=?", serviceID).Scan(&docker, &public); err != nil || !public || deploy.Running(ctx, r.socket, docker) {
		return err
	}
	if err := r.withdraw(ctx, serviceID); err != nil {
		return err
	}
	return errors.New(lost)
}

// withdraw takes the route of the domain of a service away, before Docker
// frees the port of the service.
func (r *Runner) withdraw(ctx context.Context, serviceID int64) error {
	if r.Proxy != nil {
		return r.Proxy.Publish(ctx, serviceID, false)
	}
	// arx runs without the proxy and changes no route. The next run with the
	// proxy gives a route to each service that the database has as public.
	_, err := r.db.ExecContext(context.WithoutCancel(ctx), "UPDATE services SET published=0 WHERE id=?", serviceID)
	return err
}

// output saves the output of Docker and tells the followers about it.
type output struct {
	r     *Runner
	file  *os.File
	left  int // The bytes of Docker that the file still takes.
	plain Plain
}

func (o *output) Write(p []byte) (int, error) {
	// Docker continues after the cut, but the file does not grow: output
	// without end must not wake the followers.
	if o.left < 0 {
		return len(p), nil
	}
	// The limit counts the bytes of Docker. Output that the cleaner takes
	// out as a whole must come to the cut too: it is work without end.
	size := len(p)
	cut := size > o.left
	if cut {
		p = p[:o.left]
	}
	o.left -= len(p)
	// The admin reads the file in a terminal, which must obey nothing in it.
	text := o.plain.Text(p)
	if cut {
		text = append(text, "\nThe output is longer than 4 MiB: arx cut it here.\n"...)
		o.left = -1
	}
	if len(text) == 0 {
		return size, nil // The file does not grow: the followers have nothing to read.
	}
	defer o.r.tell()
	_, err := o.file.Write(text)
	return size, err
}

func deployService(ctx context.Context, r *Runner, serviceID int64, out io.Writer) error {
	// Before Docker makes something: a deletion must then clean up, also
	// when arx stops in the middle. And before the read of the settings: an
	// edit after the read makes the state Changed, and the end keeps it.
	if err := catalog.SetState(ctx, r.db, serviceID, "Deploying"); err != nil {
		return err
	}
	s, digest, err := catalog.Deployment(ctx, r.db, serviceID)
	if err == nil {
		spec := s.Spec()
		var reason error
		spec.Token, reason = sourceToken(ctx, r.db, s.Source)
		spec.Dir = filepath.Join(r.dir, "source")
		spec.Slug = catalog.Slug(s.Name)
		spec.Network, err = catalog.PrepareNetwork(ctx, r.db, s)
		if err == nil {
			if err = deploy.Up(ctx, r.socket, spec, out); err != nil {
				err = errors.Join(err, reason)
			} else {
				err = catalog.ReleaseAliases(ctx, r.db, s)
			}
		}
	}
	state := "Deployed"
	if err != nil {
		state = "Failed"
		digest = nil
	}
	// An edit during the deployment made the state Changed: keep it.
	_, saveErr := r.db.ExecContext(context.WithoutCancel(ctx), "UPDATE services SET state=?,resolved=coalesce(?,resolved) WHERE id=? AND state='Deploying'", state, digest, serviceID)
	return errors.Join(err, saveErr)
}

// Follow writes the output of a job to w: first the output until now, then
// the new output when it comes, until the job ends or ctx ends.
func (r *Runner) Follow(ctx context.Context, jobID int64, w io.Writer) (Job, error) {
	var file *os.File
	defer func() { file.Close() }()
	// One buffer for all the wake-ups: a build has thousands of lines.
	buffer := make([]byte, 32<<10)
	// The end of ctx wakes the follower: the next read of the job then fails.
	defer context.AfterFunc(ctx, r.tell)()
	for {
		// Before the read: a change after this point closes the channel.
		r.mu.Lock()
		changed, stopped := r.changed, r.stopped
		// take holds this lock until the last line of a recovered job is
		// on disk. Never see its final state before that line is ready.
		job, err := Get(ctx, r.db, jobID)
		r.mu.Unlock()
		if err != nil {
			return job, err
		}
		if file == nil {
			file, _ = os.Open(r.path(job)) // The file is there when the job starts.
		}
		if file != nil {
			// The plain reader hides the copy of the file itself, which makes
			// its own buffer each time.
			if _, err := io.CopyBuffer(w, struct{ io.Reader }{file}, buffer); err != nil {
				return job, err
			}
		}
		if job.Ended() || stopped {
			return job, nil
		}
		<-changed
	}
}

// Ended tells that the job will not run, or not run more.
func (j Job) Ended() bool { return j.State != "Queued" && j.State != "Running" }

// When returns the time of the request. The server does not know the time
// zone of the reader.
func (j Job) When() string { return time.Unix(j.QueuedAt, 0).UTC().Format("2006-01-02 15:04 UTC") }

// Took returns how long the job ran, or nothing before its end.
func (j Job) Took() string {
	if j.StartedAt == 0 || j.FinishedAt == 0 {
		return ""
	}
	return (time.Duration(j.FinishedAt-j.StartedAt) * time.Second).String()
}

// The actions that a job can run. Each one changes the state of its service
// and writes the output of Docker to out.
var actions = map[string]func(ctx context.Context, r *Runner, serviceID int64, out io.Writer) error{
	"deploy":  deployService,
	"start":   control("start", "Deployed"),
	"stop":    control("stop", "Stopped"),
	"restart": control("restart", "Deployed"),
}

// Add puts a job in the queue and returns its ID. When the service already
// has a waiting job with the same action, that job takes the trigger and the
// note of this request: it will do the work of both.
func (r *Runner) Add(ctx context.Context, serviceID int64, action, trigger, note string) (int64, error) {
	if _, ok := actions[action]; !ok {
		return 0, fmt.Errorf("%w. Unknown action.", catalog.ErrRefused)
	}
	var id int64
	// One statement: a deletion at the same time cannot get a job. Docker has
	// nothing of a draft, so only a deployment can run for it. And who is not
	// the admin adds no job where only the admin deploys: a stop at the same
	// time is before this job or behind it, never between the check and the job.
	err := r.db.QueryRowContext(ctx, `INSERT INTO jobs(service_id,action,trigger,note,queued_at)
		SELECT id,?,?,?,unixepoch() FROM services WHERE id=? AND state<>'Deleting' AND (state<>'Draft' OR ?='deploy')
			AND (?='manual' OR NOT `+catalog.OnlyAdmin+`)
		ON CONFLICT(service_id,action) WHERE state='Queued' DO UPDATE SET trigger=excluded.trigger,note=excluded.note
		RETURNING id`, action, trigger, note, serviceID, action, trigger).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w. Service not found, in deletion or not deployed yet.", catalog.ErrRefused)
	}
	r.call()
	return id, err
}

// call tells the worker to look at the queue. One message is enough, also
// for many jobs.
func (r *Runner) call() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Jobs returns the jobs of a service, the newest first.
func Jobs(ctx context.Context, db *sql.DB, serviceID int64) ([]Job, error) {
	return list(db.QueryContext(ctx, "SELECT "+columns+" FROM jobs WHERE service_id=? ORDER BY id DESC", serviceID))
}

// list reads the jobs that a query returns.
func list(rows *sql.Rows, err error) ([]Job, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		job, err := scan(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// Get returns one job, or sql.ErrNoRows when there is no such job.
func Get(ctx context.Context, db *sql.DB, jobID int64) (Job, error) {
	return scan(db.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", jobID))
}

// Cancel stops a job that waits, or a deployment that runs. A job that ended
// stays as it is. The worker then looks at the queue: it ends a job that it
// lost.
func (r *Runner) Cancel(ctx context.Context, jobID int64) error {
	defer r.tell() // After the lock opens.
	defer r.call()
	r.mu.Lock()
	defer r.mu.Unlock()
	if jobID == r.running {
		if r.fixed {
			// A canceled job with a state from before would hide what Docker does.
			return fmt.Errorf("%w. A start, a stop or a restart that runs cannot be canceled: Docker would end it anyway. It ends in 1 minute at most.", catalog.ErrRefused)
		}
		r.cancel() // This stops Docker. The worker saves the state.
		return nil
	}
	_, err := r.db.ExecContext(ctx, "UPDATE jobs SET state='Canceled',finished_at=unixepoch() WHERE id=? AND state='Queued'", jobID)
	return err
}

// ErrDocker tells that Docker could not remove the containers of a service.
var ErrDocker = errors.New("Docker could not remove the containers. Check that Docker runs, then try again.")

// Remove deletes a service with its containers, its jobs and their output.
// Docker keeps the named volumes.
func (r *Runner) Remove(ctx context.Context, serviceID int64) error {
	defer r.removal(serviceID)()
	const busy = "EXISTS (SELECT 1 FROM jobs WHERE service_id=services.id AND state IN ('Queued','Running'))"
	// One statement each: a job that comes at the same time wins or loses as
	// a whole. From the state Deleting on, Add refuses new jobs.
	var docker int64
	var state string
	err := r.db.QueryRowContext(ctx, `UPDATE services SET state=CASE WHEN state='Draft' OR `+busy+` THEN state ELSE 'Deleting' END
		WHERE id=? RETURNING run_id,state`, serviceID).Scan(&docker, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w. Service not found.", catalog.ErrRefused)
	}
	if err != nil {
		return err
	}
	// Docker has nothing of a draft.
	if state == "Deleting" {
		if err := r.withdraw(ctx, serviceID); err != nil {
			return err
		}
		if err := deploy.Down(ctx, r.socket, docker); err != nil {
			log.Printf("remove the service %d: %v", serviceID, err) // The page tells less.
			return ErrDocker
		}
	}
	// The rows of its jobs go with the service.
	err = r.db.QueryRowContext(ctx, "DELETE FROM services WHERE id=? AND state IN ('Draft','Deleting') AND NOT "+busy+" RETURNING id", serviceID).Scan(&serviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w. The service has a job that waits or runs. Cancel its jobs first.", catalog.ErrRefused)
	}
	if err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(r.dir, strconv.FormatInt(serviceID, 10)))
}

func (r *Runner) RemoveProject(ctx context.Context, id int64) error {
	return catalog.DeleteProject(ctx, r.db, id, r.socket)
}
