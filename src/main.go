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
	"syscall"
	"time"

	"arx/src/docker"
	"arx/src/storage"
	"arx/src/web"
)

// The tests replace exit.
var exit = os.Exit

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv, os.Stdout); err != nil {
		log.Print(err)
		exit(1)
	}
}

// run serves arx until ctx is cancelled.
func run(ctx context.Context, getenv func(string) string, out io.Writer) error {
	db, err := storage.Open(cmp.Or(getenv("ARX_DB"), "arx.db"))
	if err != nil {
		return fmt.Errorf("open the database: %w", err)
	}
	defer db.Close()

	engine, err := docker.Version(ctx, cmp.Or(getenv("ARX_DOCKER_SOCKET"), "/var/run/docker.sock"))
	if err != nil {
		return fmt.Errorf("connect to Docker Engine: %w", err)
	}

	// Only this machine can connect, unless the user sets another address.
	ln, err := net.Listen("tcp", cmp.Or(getenv("ARX_ADDR"), "127.0.0.1:8080"))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "arx is listening on http://%s with Docker Engine %s\n", ln.Addr(), engine)
	if err := notifyReady(getenv("NOTIFY_SOCKET")); err != nil {
		return fmt.Errorf("tell systemd that arx is ready: %w", err)
	}
	return serve(ctx, web.NewServer(db), ln)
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

// serve returns after the open requests finish, or 10 seconds after ctx
// is cancelled.
func serve(ctx context.Context, srv *http.Server, ln net.Listener) error {
	done := make(chan error, 1)
	context.AfterFunc(ctx, func() {
		timeout, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done <- srv.Shutdown(timeout)
	})
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-done
}
