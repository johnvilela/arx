//go:build install

// Package install tests install.sh on real Linux distributions with
// systemd, in containers. Run it with 'make install-test'.
package install

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The script reads the release from this folder, and not from GitHub.
const pipe = "cat /repo/install.sh | ARX_RELEASE_URL=file:///release sh"

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

type server struct{ id string }

func start(t *testing.T, args ...string) server {
	t.Helper()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	args = append([]string{"run", "-d", "--rm", "-v", repo + "/install.sh:/repo/install.sh:ro", "-v", repo + "/dist:/dist:ro"}, args...)
	s := server{docker(t, args...)}
	t.Cleanup(func() { exec.Command("docker", "kill", s.id).Run() })
	return s
}

// sh runs a script as root and returns its output and if it was a success.
func (s server) sh(script string) (string, bool) {
	out, err := exec.Command("docker", "exec", s.id, "sh", "-c", script).CombinedOutput()
	return strings.TrimSpace(string(out)), err == nil
}

func (s server) ok(t *testing.T, script string) string {
	t.Helper()
	out, ok := s.sh(script)
	if !ok {
		log, _ := s.sh("journalctl -u arx --no-pager -n 20")
		t.Fatalf("%s: failed\n%s\n%s", script, out, log)
	}
	return out
}

func (s server) want(t *testing.T, script, want string) {
	t.Helper()
	if got, _ := s.sh(script); got != want {
		t.Errorf("%s = %q, want %q", script, got, want)
	}
}

func (s server) fails(t *testing.T, script, message string) {
	t.Helper()
	out, ok := s.sh(script)
	if ok {
		t.Errorf("%s: want a failure", script)
	}
	if !strings.Contains(out, message) {
		t.Errorf("%s: output does not contain %q:\n%s", script, message, out)
	}
}

// inTerminal runs a script in a terminal. It types each answer after its
// question is on the screen, and returns the screen.
func (s server) inTerminal(t *testing.T, script string, dialog ...[2]string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", "-e", "TERM=xterm", "-e", "LANG=C.UTF-8", s.id, "script", "-qec", script, "/dev/null")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var screen []byte
	seen := 0
	for buffer := make([]byte, 4096); ; {
		n, err := out.Read(buffer)
		screen = append(screen, buffer[:n]...)
		if len(dialog) > 0 {
			if i := strings.Index(string(screen[seen:]), dialog[0][0]); i >= 0 {
				seen += i + len(dialog[0][0])
				time.Sleep(200 * time.Millisecond) // arx hides the password after the question
				io.WriteString(in, dialog[0][1]+"\n")
				dialog = dialog[1:]
			}
		}
		if err != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil || len(dialog) > 0 {
		t.Fatalf("%v, questions that did not come: %q\n%s", err, dialog, screen)
	}
	return string(screen)
}

// waitForBoot returns when systemd has started every service.
func (s server) waitForBoot(t *testing.T) {
	t.Helper()
	for range 300 {
		if state, _ := s.sh("systemctl is-system-running"); state == "running" || state == "degraded" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the server did not start")
}

func TestInstall(t *testing.T) {
	for _, base := range []string{"debian:12", "ubuntu:24.04", "rockylinux:9"} {
		t.Run(base, func(t *testing.T) {
			t.Parallel()
			image := "arx-install-test:" + strings.ReplaceAll(base, ":", "-")
			docker(t, "build", "-q", "-t", image, "--build-arg", "BASE="+base, ".")
			s := start(t, "--cap-add=SYS_ADMIN", "--cgroupns=private",
				"--security-opt=seccomp=unconfined", "--security-opt=apparmor=unconfined", "--security-opt=systempaths=unconfined",
				"--tmpfs=/run", "--tmpfs=/tmp",
				"--stop-signal=SIGRTMIN+3", // systemd shuts down on this signal
				// Docker Engine in the container needs a network and folders that are not on overlayfs.
				"--cap-add=NET_ADMIN", "--cap-add=SYS_RESOURCE", "--tmpfs=/var/lib/docker", "--tmpfs=/var/lib/containerd", image)
			s.waitForBoot(t)
			s.ok(t, "cp -r /dist /release")

			// Each of these stops before it changes the server.
			s.fails(t, "useradd guest && su guest -c '"+pipe+"'", "root")
			s.fails(t, "mkdir /fake && printf '#!/bin/sh\\necho riscv64' > /fake/uname && chmod +x /fake/uname && export PATH=/fake:$PATH && "+pipe, "riscv64")
			s.sh("head -c -20 /repo/install.sh | ARX_RELEASE_URL=file:///release sh") // a download that stopped
			s.fails(t, "cat /repo/install.sh | ARX_RELEASE_URL=file:///missing sh", "download")
			s.fails(t, "cat /repo/install.sh | ARX_RELEASE_URL=http://127.0.0.1:1 sh", "download")
			s.fails(t, "cp /etc/os-release /os && sed 's/^ID=.*/ID=plan9/' /os > /etc/os-release; "+pipe, "plan9")
			s.ok(t, "cp /os /etc/os-release")
			s.fails(t, "mkdir -p /snap/bin && touch /snap/bin/docker && "+pipe, "snap")
			s.ok(t, "rm -r /snap")
			s.want(t, "ls /usr/local/bin/arx /etc/systemd/system/arx.service 2>/dev/null; id -u arx 2>/dev/null; command -v dockerd", "")

			// Without a terminal nobody can answer, so the installer explains how to create the admin.
			const newAdmin = "sudo runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db /usr/local/bin/arx admin"
			if out := s.ok(t, pipe); !strings.Contains(out, "ssh -L 8080:127.0.0.1:8080") || !strings.Contains(out, newAdmin) {
				t.Errorf("the output does not explain how to open the page and create the admin:\n%s", out)
			}
			const login = "curl -s -o /dev/null -w '%{http_code}' -d 'email=admin@example.com&password=Corr3ct-horse' http://127.0.0.1:8080/login"
			s.want(t, login, "401")

			s.ok(t, "systemctl stop arx") // like a new server
			screen := s.inTerminal(t, pipe, [2]string{"Email: ", "admin@example.com"},
				[2]string{"Password: ", "weak"}, [2]string{"Password: ", "Corr3ct-horse"}, [2]string{"Repeat the password: ", "Corr3ct-horse"})
			if strings.Contains(screen, "Corr3ct-horse") {
				t.Errorf("the screen shows the password:\n%s", screen)
			}
			if !strings.Contains(screen, "arx is ready") || strings.Contains(screen, newAdmin) {
				t.Errorf("the screen does not end like a good install:\n%s", screen)
			}
			s.want(t, login, "303")
			s.want(t, "ls -l /var/lib/arx | grep -v ^total | grep -vc 'arx arx'", "0")
			session := s.ok(t, "curl -si -d 'email=admin@example.com&password=Corr3ct-horse' http://127.0.0.1:8080/login | grep -io 'arx_session=[A-Z0-9]*'")
			home := func(port string) string {
				return "curl -s -H 'Cookie: " + session + "' http://127.0.0.1:" + port + "/ | grep -o 'Log out'"
			}
			s.want(t, home("8080"), "Log out")
			s.want(t, "systemctl is-active arx", "active")
			s.want(t, "systemctl is-enabled arx", "enabled")
			s.want(t, "curl -fsS http://127.0.0.1:8080/healthz", "ok")
			s.want(t, "stat -c %U /proc/$(pidof arx)", "arx")
			s.want(t, "systemctl is-enabled docker", "enabled")
			s.ok(t, "journalctl -u arx | grep 'with Docker Engine'")
			// Only the service can use Docker, and not the user arx.
			s.want(t, "id -nG arx", "arx")
			s.want(t, "stat -c '%U %a' /usr/local/bin/arx", "root 755")
			s.want(t, "stat -c '%U %a' /var/lib/arx", "arx 700")
			s.want(t, "stat -c '%U %a' /var/lib/arx/arx.db", "arx 600")
			s.want(t, "grep -E '^(CapEff|NoNewPrivs|Seccomp):' /proc/$(pidof arx)/status | tr -s '\\t\\n' ' '", "CapEff: 0000000000000000 NoNewPrivs: 1 Seccomp: 2")
			// arx comes before the apps when the server has no free CPU, disk or memory.
			s.want(t, "cat /proc/$(pidof arx)/oom_score_adj; cd /sys/fs/cgroup/system.slice/arx.service && cat cpu.weight memory.swap.max", "-900\n1000\n0")
			// arx stays light. Raise a limit only for a good reason.
			s.ok(t, "awk '/VmRSS/ { print; exit $2 > 20 * 1024 }' /proc/$(pidof arx)/status")
			s.ok(t, "test $(stat -c %s /usr/local/bin/arx) -lt 15000000")
			s.fails(t, "curl -sS -m 2 http://$(hostname -i | cut -d' ' -f1):8080/", "onnect")
			s.want(t, "ls -A /tmp | grep -v -e systemd -e unix", "")

			// A bad download keeps the version that runs.
			pid := s.ok(t, "pidof arx")
			s.fails(t, "cp -r /release /bad && for f in /bad/arx-*; do echo x >> $f; done; cat /repo/install.sh | ARX_RELEASE_URL=file:///bad sh", "checksum")
			s.want(t, "pidof arx", pid)

			// The second run is an update: it keeps the data, the settings and Docker.
			dockerPID := s.ok(t, "pidof dockerd")
			s.ok(t, "touch /var/lib/arx/keep && mkdir -p /etc/systemd/system/arx.service.d && printf '[Service]\\nEnvironment=ARX_ADDR=127.0.0.1:9090\\n' > /etc/systemd/system/arx.service.d/override.conf")
			s.ok(t, pipe)
			s.want(t, "curl -fsS http://127.0.0.1:9090/healthz; ls /var/lib/arx/keep", "ok\n/var/lib/arx/keep")
			s.want(t, "pidof dockerd", dockerPID)
			if s.ok(t, "pidof arx") == pid {
				t.Error("the update did not start the new version")
			}

			// The installer starts a Docker that is installed and stopped.
			s.ok(t, "systemctl disable --now docker.service docker.socket")
			// In a terminal, the steps have a spinner and the cursor comes back.
			// The admin exists, so there is no question.
			out := s.inTerminal(t, pipe)
			if strings.Contains(out, "Email") {
				t.Errorf("an update asks for the admin:\n%s", out)
			}
			for _, want := range []string{"⠋", "✓", "╭", "\x1b[?25h"} {
				if !strings.Contains(out, want) {
					t.Errorf("the output in a terminal does not contain %q:\n%q", want, out)
				}
			}

			s.want(t, "systemctl is-active docker; systemctl is-enabled docker", "active\nenabled")

			// After a reboot, arx starts without help and keeps its data and settings.
			s.ok(t, "touch /run/before-reboot")
			docker(t, "restart", "-t", "30", s.id)
			s.waitForBoot(t)
			s.want(t, "ls /run/before-reboot 2>/dev/null", "")
			s.want(t, "systemctl is-active arx docker", "active\nactive")
			s.want(t, "curl -fsS http://127.0.0.1:9090/healthz; ls /var/lib/arx/keep", "ok\n/var/lib/arx/keep")
			s.want(t, home("9090"), "Log out")

			// The port of the new settings is in use.
			s.ok(t, "systemctl stop arx && rm -r /etc/systemd/system/arx.service.d && printf '[Service]\\nEnvironment=ARX_DB=/var/lib/other.db ARX_ADDR=127.0.0.1:8080\\nExecStart=/usr/local/bin/arx\\n' > /etc/systemd/system/other.service && systemctl daemon-reload && systemctl start other && sleep 1 && curl -fsS http://127.0.0.1:8080/healthz")
			s.fails(t, pipe, "address already in use")
		})
	}
}

func TestInstallNeedsSystemd(t *testing.T) {
	t.Parallel()
	s := start(t, "alpine:latest", "sleep", "60")
	s.fails(t, "cat /repo/install.sh | sh", "systemd")
}

// A failed install is enough to see the style of the output.
func TestOutputHasStyleOnlyInATerminal(t *testing.T) {
	t.Parallel()
	s := start(t, "alpine:latest", "sleep", "60")
	const escape = "\x1b"
	for _, tc := range []struct {
		name        string
		args        []string
		color, utf8 bool
	}{
		{"terminal", []string{"-t", "-e", "TERM=xterm", "-e", "LANG=en_US.UTF-8"}, true, true},
		{"terminal without UTF-8", []string{"-t", "-e", "TERM=xterm", "-e", "LANG=C"}, true, false},
		{"NO_COLOR", []string{"-t", "-e", "TERM=xterm", "-e", "LANG=en_US.UTF-8", "-e", "NO_COLOR=1"}, false, true},
		{"pipe", []string{"-e", "TERM=xterm", "-e", "LANG=en_US.UTF-8"}, false, true},
	} {
		args := append(append([]string{"exec"}, tc.args...), s.id, "sh", "-c", "cat /repo/install.sh | sh")
		out, _ := exec.Command("docker", args...).CombinedOutput()
		if got := strings.Contains(string(out), escape); got != tc.color {
			t.Errorf("%s: color = %v, want %v: %q", tc.name, got, tc.color, out)
		}
		if got := strings.Contains(string(out), "✗"); got != tc.utf8 {
			t.Errorf("%s: UTF-8 = %v, want %v: %q", tc.name, got, tc.utf8, out)
		}
	}
}

func TestMain(m *testing.M) {
	if _, err := os.Stat("../../dist/checksums.txt"); err != nil {
		println("run 'make install-test': it builds the release first")
		os.Exit(1)
	}
	os.Exit(m.Run())
}
