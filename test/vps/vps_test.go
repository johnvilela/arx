//go:build vps

// Package vps tests vps.sh, the local test server. Run it with 'make vps-test'.
package vps

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// command runs vps.sh on a server of its own, so that yours stays as it is.
func command(args ...string) *exec.Cmd {
	cmd := exec.Command("sh", append([]string{"vps.sh"}, args...)...)
	cmd.Env = append(os.Environ(), "VPS=arx-vps-test", "VPS_PORT=18080")
	return cmd
}

func vps(args ...string) (string, error) {
	out, err := command(args...).Output()
	return strings.TrimSpace(string(out)), err
}

func want(t *testing.T, script, want string) {
	t.Helper()
	if got, err := vps("ssh", script); got != want {
		t.Errorf("%s = %q (%v), want %q", script, got, err, want)
	}
}

func ok(t *testing.T, args ...string) {
	t.Helper()
	if out, err := vps(args...); err != nil {
		t.Fatalf("%q: %v\n%s", args, err, out)
	}
}

// https opens the page from the PC, at the address of the server.
func https(t *testing.T) {
	t.Helper()
	address, _ := exec.Command("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", "arx-vps-test").Output()
	url := "https://" + strings.TrimSpace(string(address)) + "/healthz"
	// The server trusts the certificate, but the PC does not know Pebble.
	want(t, "for i in $(seq 40); do curl -fsS "+url+" 2>/dev/null && break; sleep 0.5; done", "ok")
	if out, err := exec.Command("curl", "-sSk", "-m", "5", url).CombinedOutput(); string(out) != "ok\n" {
		t.Errorf("%s on the PC = %q (%v), want ok", url, out, err)
	}
}

func TestVPS(t *testing.T) {
	ok(t, "reset")
	if _, err := vps("stop"); err == nil {
		t.Error("stop without a server: want a failure")
	}
	t.Cleanup(func() { vps("reset") })

	// A new server has systemd and SSH, but not Docker or arx.
	want(t, "id -un; cat /proc/1/comm; command -v docker arx", "root\nsystemd")

	// The same command as on a real VPS, with the code of this folder.
	const install = "curl -fsSL file:///arx/install.sh | sh"
	ok(t, "ssh", install)
	want(t, "systemctl is-active arx docker arx-proxy", "active\nactive\nactive")
	https(t)
	want(t, "docker run --rm hello-world | grep -c 'Hello from Docker'", "1")

	// 'make vps' also opens the page on the PC.
	tunnel := command("ssh", "sleep 10")
	if err := tunnel.Start(); err != nil {
		t.Fatal(err)
	}
	var page string
	for range 50 {
		out, _ := exec.Command("curl", "-s", "http://127.0.0.1:18080/healthz").Output()
		if page = string(out); page != "" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if page != "ok\n" {
		t.Errorf("the page on the PC = %q, want ok", page)
	}
	tunnel.Wait()

	// A reboot and a power off keep the disk, and arx starts without help.
	for _, stop := range []string{"reboot", "poweroff"} {
		ok(t, "ssh", "touch /run/before-"+stop)
		vps("ssh", stop)
		time.Sleep(5 * time.Second) // the server needs time to go down
		want(t, "ls /run/before-"+stop+" 2>/dev/null; systemctl is-active arx docker", "active\nactive")
		want(t, "docker images -q hello-world | wc -l", "1")
		https(t)
	}

	// A stop frees the PC and keeps the disk too. Docker can give another
	// address after it, so arx has an old one here.
	ok(t, "ssh", "sed -i 's/^Environment=ARX_PUBLIC_IP=.*/Environment=ARX_PUBLIC_IP=203.0.113.1/' /etc/systemd/system/arx.service")
	ok(t, "stop")
	if out, _ := exec.Command("docker", "inspect", "-f", "{{.State.Status}}", "arx-vps-test").Output(); string(out) != "exited\n" {
		t.Errorf("after a stop, the server is %q, want exited", out)
	}
	want(t, "systemctl is-active arx docker; docker images -q hello-world | wc -l", "active\nactive\n1")
	https(t)
	want(t, "grep -c 203.0.113.1 /etc/systemd/system/arx.service /var/lib/arx-routes/dashboard.yml", "/etc/systemd/system/arx.service:0\n/var/lib/arx-routes/dashboard.yml:0")

	// A reset gives a new server.
	ok(t, "reset")
	want(t, "ls -A /usr/local/bin /var/lib/docker; ls -d /var/lib/arx 2>/dev/null", "/usr/local/bin:\n\n/var/lib/docker:")
}
