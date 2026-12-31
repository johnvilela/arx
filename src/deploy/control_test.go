package deploy

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeDocker puts a shell script with the name docker first in PATH. The
// tests read the command line that the real Docker would get.
func fakeDocker(t *testing.T, script string) {
	t.Helper()
	dockerScript(t, `if [ "$3" = network ]; then exit 0; fi
if [ "$3" = container ]; then echo running 0 2025-01-01T00:00:00Z none; exit 0; fi
`+script)
}

func dockerScript(t *testing.T, script string) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestControl(t *testing.T) {
	fakeDocker(t, `echo "$@"`)
	for _, action := range []string{"start", "stop", "restart"} {
		var out strings.Builder
		if err := Control(t.Context(), "/run/docker.sock", 7, action, &out); err != nil {
			t.Fatal(err)
		}
		// A Compose file would hide the containers: see compose.
		if got := out.String(); !strings.Contains(got, " --project-name arx-s7 ") || strings.Contains(got, "--file") || !strings.HasSuffix(got, " "+action+"\n") {
			t.Errorf("%s: unexpected command: %q", action, got)
		}
	}
}

// Only the three words reach the command line of Docker.
func TestRejectAction(t *testing.T) {
	fakeDocker(t, `echo "$@"`)
	for _, action := range []string{"", "down", "kill", "rm", "up", "logs", "exec", "START", " stop", "stop ", "start\n", "--help", "-v", "stop --timeout 0", "restart;id", "start\x00"} {
		var out strings.Builder
		if err := Control(t.Context(), "/run/docker.sock", 7, action, &out); err == nil || out.Len() != 0 {
			t.Errorf("accepted action %q: %q", action, out.String())
		}
	}
}

func TestControlFailure(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "missing.sock")
	for _, action := range []string{"start", "stop", "restart"} {
		var out strings.Builder
		// Docker says why: the text goes to the output of the job.
		if err := Control(t.Context(), socket, 7, action, &out); err == nil || !strings.Contains(out.String(), "missing.sock") {
			t.Errorf("%s: unexpected result: %q", action, out.String())
		}
	}
	var out strings.Builder
	if err := Logs(t.Context(), socket, 7, &out); err == nil || !strings.Contains(out.String(), "missing.sock") {
		t.Errorf("logs: unexpected result: %q", out.String())
	}
	if Control(t.Context(), socket, 0, "stop", nil) == nil {
		t.Error("accepted zero service ID")
	}
	if Control(t.Context(), "docker.sock", 7, "stop", nil) == nil {
		t.Error("accepted a relative socket")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if Control(ctx, socket, 7, "stop", nil) == nil {
		t.Error("ignored cancellation")
	}
}

// "signal: killed" reads as if the server had no memory left. The output
// must name the limit of arx, and tell that Docker can go on: the daemon
// ends a stop also after arx stopped the command. A cancel is not the limit.
func TestSlowControl(t *testing.T) {
	fakeDocker(t, `sleep 60`)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Control(ctx, "/run/docker.sock", 7, "stop", nil); err == nil || strings.Contains(err.Error(), "1 minute") {
		t.Errorf("canceled stop: %v, want an error that does not name the limit", err)
	}
	controlLimit = 100 * time.Millisecond
	t.Cleanup(func() { controlLimit = time.Minute })
	for _, action := range []string{"start", "stop", "restart"} {
		want := "The " + action + " took more than 1 minute: arx waits no longer, but Docker can still end it."
		if err := Control(t.Context(), "/run/docker.sock", 7, action, nil); err == nil || err.Error() != want {
			t.Errorf("slow %s: %v, want %q", action, err, want)
		}
	}
}

// follow starts Logs. stop ends its context and returns its error.
func follow(t *testing.T, socket string, id int64) (out *bufio.Reader, stop func() error) {
	ctx, cancel := context.WithCancel(t.Context())
	r, w := io.Pipe()
	go func() { w.CloseWithError(Logs(ctx, socket, id, w)) }()
	return bufio.NewReader(r), func() error {
		cancel()
		_, err := io.Copy(io.Discard, r)
		return err
	}
}

func TestLogs(t *testing.T) {
	fakeDocker(t, `echo "$$ $@"; sleep 60`)
	out, stop := follow(t, "/run/docker.sock", 7)
	line, err := out.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	leader, command, _ := strings.Cut(line, " ")
	if !strings.Contains(command, " --ansi never --project-name arx-s7 ") || strings.Contains(command, "--file") || !strings.HasSuffix(command, " logs --follow --tail 200 --timestamps\n") {
		t.Errorf("unexpected command: %q", command)
	}
	// Docker leads its own process group: the end of the context also stops
	// the processes that it started.
	pid, _ := strconv.Atoi(leader)
	if group, err := syscall.Getpgid(pid); err != nil || group != pid {
		t.Error("the logs share the process group of the server")
	}
	if stop() == nil {
		t.Error("the logs outlived the context")
	}
}
