// Arx deploys and manages apps on one Linux server.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"syscall"
	"time"

	"arx/src/docker"
	"arx/src/proxy"
	"arx/src/runner"
	"arx/src/storage"
	"arx/src/web"
)

// The tests replace exit.
var exit = os.Exit

// inherited is the descriptor of the socket that systemd gives to arx: see
// sd_listen_fds(3). The tests replace it.
var inherited uintptr = 3

// pause waits. The tests replace it.
var pause = time.Sleep

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdin, os.Stdout); err != nil {
		log.Print(err)
		exit(1)
	}
}

// run serves arx until ctx is cancelled, or runs the command in args.
func run(ctx context.Context, args []string, getenv func(string) string, in *os.File, out io.Writer) (err error) {
	path := cmp.Or(getenv("ARX_DB"), "arx.db")
	socket := cmp.Or(getenv("ARX_DOCKER_SOCKET"), "/var/run/docker.sock")
	if len(args) > 0 && args[0] == "volume" {
		return volumeCommand(ctx, path, socket, args[1:])
	}
	if len(args) == 2 && (args[0] == "backup" || args[0] == "restore") {
		return configuration(ctx, args[0], path, args[1])
	}
	if len(args) == 2 && args[0] == "verify" {
		return verifyBackup(ctx, args[1])
	}
	ifMissing := slices.Equal(args, []string{"admin", "--if-missing"})
	factor := len(args) == 3 && args[0] == "admin" && args[1] == "second-factor" && (args[2] == "on" || args[2] == "off")
	isAdmin := ifMissing || factor || slices.Equal(args, []string{"admin"})
	if len(args) > 0 && !isAdmin {
		return errors.New("usage: arx [admin [--if-missing | second-factor on|off] | backup FILE | restore FILE | verify FILE | volume backup|restore SERVICE_ID NAME FILE]")
	}
	routes := getenv("ARX_ROUTES")
	if !isAdmin {
		// Only one server uses a database: a second one would fail the jobs
		// that the first runs, and take the jobs of its queue. It ends here,
		// before it changes a thing of the first. `arx admin` takes no lock:
		// it works while the server runs.
		lock, lockErr := storage.Lock(path)
		if errors.Is(lockErr, storage.ErrLocked) {
			return fmt.Errorf("another arx server already uses this database: %w", lockErr)
		}
		// The lock ends last: the next server writes its routes after this
		// one removed them. Without a lock, Close does nothing.
		defer lock.Close()
		// The proxy sends the password of the admin to the address in the
		// routes. They are there only while arx serves: when it does not,
		// another program can take the port. Without the folder there is no
		// proxy, for example in development.
		if routes != "" {
			defer func() { err = errors.Join(err, proxy.Remove(routes)) }()
		}
		if lockErr != nil {
			return fmt.Errorf("lock the database: %w", lockErr)
		}
	}

	db, err := storage.Open(path)
	if err != nil {
		return fmt.Errorf("open the database: %w", err)
	}
	defer db.Close()
	if factor {
		return secondFactor(ctx, db, in, out, args[2] == "on")
	}
	if isAdmin {
		return admin(ctx, db, in, out, ifMissing)
	}

	// Go keeps memory for each CPU that it uses, and arx has work for few: on
	// 12 CPUs, 4 save 0.3 MB after a login and 1 MB after many page loads.
	runtime.GOMAXPROCS(min(4, runtime.GOMAXPROCS(0)))

	engine, err := docker.Version(ctx, socket)
	if err != nil {
		return fmt.Errorf("connect to Docker Engine: %w", err)
	}

	ln, own, err := listen(getenv)
	if err != nil {
		return err
	}
	// The routes and the check of the ports need a TCP port. A wrong edit
	// of arx.socket can give another kind of socket.
	address, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("arx needs a TCP socket, and systemd gave %s: correct ListenStream in arx.socket", ln.Addr().Network())
	}
	var dashboard *proxy.Dashboard
	if routes != "" {
		dashboard, err = proxy.New(ctx, db, routes, getenv("ARX_PUBLIC_IP"), "http://"+ln.Addr().String())
		if err != nil {
			return fmt.Errorf("write the routes: %w", err)
		}
	}
	fmt.Fprintf(out, "arx is listening on http://%s with Docker Engine %s\n", ln.Addr(), engine)
	if err := notifyReady(getenv("NOTIFY_SOCKET")); err != nil {
		return fmt.Errorf("tell systemd that arx is ready: %w", err)
	}
	// The worker runs the jobs of the services. It ends with arx.
	ctx, cancel := context.WithCancel(ctx)
	jobs := runner.New(db, socket, path+".logs")
	// No service can have the port where arx really listens.
	jobs.Proxy = dashboard
	jobs.Port = address.Port
	worker := make(chan struct{})
	go func() {
		defer close(worker)
		jobs.Run(ctx)
	}()
	err = serve(ctx, web.NewServer(db, dashboard, socket, jobs), ln, func() {
		// The proxy follows the routes a moment after they went, and sends
		// the cookie of the admin to the port until then: 0.1 seconds, and
		// up to 3.3 on a server with too much work. Another program could
		// take the port after arx, so an arx that opened it keeps it and
		// answers for this time. systemd keeps the port of its socket, and
		// arx.socket waits in the same way when it closes it.
		if own && routes != "" && proxy.Remove(routes) == nil {
			pause(5 * time.Second)
		}
	})
	// The worker saves the end of its job before the database closes.
	cancel()
	<-worker
	return err
}

// listen returns the socket where arx serves. On a server, systemd keeps
// the port and gives the socket to each new arx: see arx.socket in
// install.sh. While arx does not run, no other program of the server can
// take the port and get the password of the admin from the proxy. Without
// a socket of systemd, arx opens one itself, at ARX_ADDR when it is set:
// own tells it.
func listen(getenv func(string) string) (ln net.Listener, own bool, err error) {
	addr := getenv("ARX_ADDR")
	// systemd sets the variables for one process, and that process gives
	// them to the programs that it starts, where the descriptor is another
	// file. They are for arx only when LISTEN_PID names it. arx.socket has
	// one socket.
	if getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || getenv("LISTEN_FDS") != "1" {
		// Only this machine can connect, unless the user sets another address.
		ln, err = net.Listen("tcp", cmp.Or(addr, "127.0.0.1:8080"))
		return ln, true, err
	}
	// arx serves on a copy. The descriptor closes here: it would stay open
	// in the programs that arx starts, such as Docker and Git.
	socket := os.NewFile(inherited, "the socket of systemd")
	defer socket.Close()
	// The installer gives no socket to an arx with ARX_ADDR. It does not see
	// the setting in every place, such as a file of EnvironmentFile: systemd
	// would keep a port without use, and nothing the port of arx.
	if addr != "" {
		return nil, false, errors.New("arx got a socket from systemd and the setting ARX_ADDR, and it listens on one address only: " +
			"set the address with 'systemctl edit arx.socket' and remove ARX_ADDR, " +
			"or keep ARX_ADDR as an Environment line of 'systemctl edit arx' and run the installer again")
	}
	ln, err = net.FileListener(socket)
	return ln, false, err
}

// notifyReady tells systemd that arx accepts connections. The socket is
// empty when systemd did not start arx.
func notifyReady(socket string) error {
	if socket == "" {
		return nil
	}
	conn, err := net.Dial("unixgram", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = io.WriteString(conn, "READY=1")
	return err
}

// server is what serve needs of an HTTP server. The Shutdown of the server
// of arx also writes the last lines of its journal.
type server interface {
	Serve(net.Listener) error
	Shutdown(context.Context) error
}

// serve returns after the open requests finish, or 10 seconds after ctx
// is cancelled. It calls leave before it closes the port.
func serve(ctx context.Context, srv server, ln net.Listener, leave func()) error {
	done := make(chan error, 1)
	context.AfterFunc(ctx, func() {
		leave()
		timeout, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done <- srv.Shutdown(timeout)
	})
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-done
}
