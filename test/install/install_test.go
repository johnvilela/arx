//go:build install

// Package install tests install.sh on real Linux distributions with
// systemd, in containers. Run it with 'make install-test'.
package install

import (
	"context"
	"fmt"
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

// ip takes the place of the public address of the server. It stays the same
// after a reboot.
const ip = "127.0.0.2"

// The dashboard, by the address of the server and by its domain.
const byIP, byDomain = "curl -sS -m 5 https://" + ip, "curl -sS -m 5 --resolve arx.example.com:443:127.0.0.1 https://arx.example.com"

// The proxy renews the certificate of a domain 30 days before its end, at its
// start and then one time each day. Let's Encrypt gives 90 days to an order
// without a profile. Pebble gives 90 days or 160 hours by chance, and the
// proxy renews the short one at each start. So long starts the proxy again
// after each short certificate that it got, and waits for the next one, until
// the certificate has more than 30 days: that one stays.
const long = `for i in $(seq 600); do if out=$(` + byDomain + `/healthz -fv 2>&1); then at() { date -d "$(echo "$out" | sed -n "s/.*$1 date: //p")" +%s; }; ` +
	`[ "$(at expire)" -gt "$(($(date +%s) + 2592000))" ] && exit; ` +
	`[ "$(at start)" -ge "$(date -d "$(systemctl show -p ActiveEnterTimestamp --value arx-proxy)" +%s)" ] && systemctl restart arx-proxy; fi; sleep 0.25; done; exit 1`

// The proxy answers 404 until the arx that started gives it the routes of the
// dashboard. On a slow server it follows the routes of the arx from before
// for a moment more, then none, then the new ones. So online asks until the
// two addresses answer in the same turn, for 30 seconds or more, and prints
// the last answers: it asks no more after them.
const online = "for i in $(seq 120); do a=$(" + byIP + "/healthz 2>&1); b=$(" + byDomain + "/healthz 2>&1); [ \"$a$b\" = okok ] && break; sleep 0.25; done; echo \"$a\"; echo \"$b\""

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

// holder is a script that names the user of the socket that listens on a
// port of 127.0.0.1. It says nothing when the port is free. /proc has the
// port in hexadecimal.
func holder(port int) string {
	return fmt.Sprintf(`awk '$2 == "0100007F:%04X" && $4 == "0A" { print $8 }' /proc/net/tcp | xargs -r id -nu`, port)
}

// thief starts the attack of another user of the server: a program that
// takes the port each time that it is free and writes a line for each
// connection that it gets, while a visitor opens the dashboard again and
// again. stolen counts the lines, and caught ends the attack. Each of the
// two tries 100 times in a second at most, and systemd ends them after 2
// minutes when nothing else did.
func thief(port int) string {
	const unit = "systemd-run -q -G -p RuntimeMaxSec=120 --unit="
	return fmt.Sprintf(`rm -f /tmp/stolen; `+unit+`thief --uid=guest sh -c "while sleep 0.01; do systemd-socket-activate --accept -l 127.0.0.1:%d sh -c 'echo x >> /tmp/stolen' 2>/dev/null; done" && `+unit+`visitor sh -c 'while sleep 0.01; do curl -sk -m 2 -o /dev/null https://%s/login; done' && sleep 0.5`, port, ip)
}

const stolen, caught = "cat /tmp/stolen 2>/dev/null | wc -l", "systemctl stop thief visitor"

type server struct{ id string }

// start runs a server for one test.
func start(t *testing.T, args ...string) server {
	t.Helper()
	s := run(t, args...)
	t.Cleanup(func() { exec.Command("docker", "kill", s.id).Run() })
	return s
}

// run starts a server that stays after the test.
func run(t *testing.T, args ...string) server {
	t.Helper()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	args = append([]string{"run", "-d", "--rm", "-v", repo + "/install.sh:/repo/install.sh:ro", "-v", repo + "/dist:/dist:ro",
		// Pebble gives the certificates: it can only reach an address of the container.
		"-v", repo + "/.cache:/traefik:ro", "-e", "ARX_PROXY_URL=file:///traefik", "-e", "ARX_PUBLIC_IP=" + ip}, args...)
	return server{docker(t, args...)}
}

// vps gives the options of a server like a new VPS with this distribution.
func vps(t *testing.T, base string) []string {
	t.Helper()
	image := "arx-install-test:" + strings.ReplaceAll(base, ":", "-")
	docker(t, "build", "-q", "-t", image, "--build-arg", "BASE="+base, ".")
	// Reuse signed package downloads, never the installed system.
	cache := "/var/cache/apt/archives"
	if strings.HasPrefix(base, "rockylinux") {
		cache = "/var/cache/dnf"
	}
	return []string{"-v", strings.ReplaceAll(image, ":", "-") + ":" + cache, "--cap-add=SYS_ADMIN", "--cgroupns=private",
		"--security-opt=seccomp=unconfined", "--security-opt=apparmor=unconfined", "--security-opt=systempaths=unconfined",
		"--tmpfs=/run", "--tmpfs=/tmp",
		// Docker restores these on reboot.
		"--add-host=arx.example.com:127.0.0.1", "--add-host=app.example.com:127.0.0.1",
		"--stop-signal=SIGRTMIN+3", // systemd shuts down on this signal
		// Docker Engine in the container needs a network and folders that are not on overlayfs.
		"--cap-add=NET_ADMIN", "--cap-add=SYS_RESOURCE", "--tmpfs=/var/lib/docker", "--tmpfs=/var/lib/containerd", image}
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
		log, _ := s.sh("journalctl -u arx -u arx-proxy --no-pager -n 20")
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

// buildApp builds the app that the servers deploy: see app.go.
func buildApp(t *testing.T) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), "app")
	build := exec.Command("go", "build", "-o", app, "app.go")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the app: %v\n%s", err, out)
	}
	return app
}

// The metadata service of a cloud and another address of the same machine,
// by IPv4 and by IPv6.
const cloud4, cloud6 = " http://169.254.169.254/ http://203.0.113.80/", " http://[fd00:ec2::254]/ http://[2001:db8:1::80]/"

// rules counts the rules of the installer in the chain of Docker.
const rules = "iptables -S DOCKER-USER | grep -c 169.254.0.0/16; ip6tables -S DOCKER-USER | grep -c fd00:ec2::254"

// startCloud gives the server a cloud: another machine, here a network
// namespace, that has the metadata address. So the server forwards the
// requests of the containers to it, as on a real cloud. A reboot removes it.
func (s server) startCloud(t *testing.T, app string) {
	t.Helper()
	docker(t, "cp", app, s.id+":/app")
	s.ok(t, `set -e
	command -v ip || if command -v apt-get; then apt-get install -y iproute2; else dnf install -y iproute; fi
	systemctl stop cloud cloud-dns 2>/dev/null || true
	# The kernel removes the link of a deleted namespace a moment later, and
	# a new link with the same name fails until then: remove it here.
	ip link del cloud0 2>/dev/null || true
	! ip netns | grep cloud || ip netns del cloud
	echo 0 | tee /proc/sys/net/ipv6/conf/all/disable_ipv6 /proc/sys/net/ipv6/conf/default/disable_ipv6
	ip netns add cloud
	ip link add cloud0 type veth peer name eth0 netns cloud
	ip addr add 203.0.113.1/24 dev cloud0
	ip addr add 2001:db8:1::1/64 dev cloud0 nodad
	ip link set cloud0 up
	ip route add 169.254.169.254 dev cloud0
	ip route add fd00:ec2::254 dev cloud0
	ip -n cloud link set lo up
	ip -n cloud addr add 203.0.113.80/24 dev eth0
	ip -n cloud addr add 2001:db8:1::80/64 dev eth0 nodad
	ip -n cloud addr add 169.254.169.254/32 dev eth0
	ip -n cloud addr add fd00:ec2::254/128 dev eth0 nodad
	ip -n cloud link set eth0 up
	systemd-run -G --unit=cloud -p NetworkNamespacePath=/run/netns/cloud /app :80
	systemd-run -G --unit=cloud-dns -p NetworkNamespacePath=/run/netns/cloud /app dns
	tar -C / -c app | docker import -c 'ENTRYPOINT ["/app"]' - probe
	docker network inspect probe || docker network create --ipv6 --subnet fd00:a::/64 probe`)
	// The server itself reaches each address.
	s.want(t, "for i in $(seq 50); do out=$(/app"+cloud4+cloud6+"); [ $(echo \"$out\" | grep -c 200) = 4 ] && break; sleep 0.1; done; echo \"$out\"", "answer 200\nanswer 200\nanswer 200\nanswer 200")
}

// metadata checks what a container and a step of a build get from the
// metadata service: "200" or "refused". They always reach the other address
// of the cloud, and a name server with a link-local address, as Google Cloud
// and Amazon have: without it the apps would find no name.
func (s server) metadata(t *testing.T, want string) {
	t.Helper()
	pair := "answer " + want + "\nanswer 200"
	s.want(t, "docker run --rm --network probe probe"+cloud4+cloud6, pair+"\n"+pair)
	s.want(t, "docker run --rm probe"+cloud4, pair)
	s.want(t, `printf 'FROM probe\nRUN ["/app", "http://169.254.169.254/", "http://203.0.113.80/"]\n' | docker build --no-cache --progress=plain - 2>&1 | grep -o 'answer.*'`, pair)
	for _, network := range []string{"probe", "bridge"} {
		s.want(t, "docker run --rm --dns 169.254.169.254 --network "+network+" probe http://cloud.example.com/", "answer 200")
	}
}

func TestInstall(t *testing.T) {
	app := buildApp(t)
	for _, base := range []string{"debian:12", "ubuntu:24.04", "rockylinux:9"} {
		t.Run(base, func(t *testing.T) {
			t.Parallel()
			s := start(t, vps(t, base)...)
			s.waitForBoot(t)
			s.ok(t, "cp -r /dist /release")
			s.ok(t, "if command -v apt-get; then rm -f /etc/apt/apt.conf.d/docker-clean; else echo keepcache=True >> /etc/dnf/dnf.conf; fi")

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
			s.fails(t, "mkdir /bad-proxy && for f in /traefik/*.tar.gz; do echo x > /bad-proxy/${f##*/}; done; ARX_PROXY_URL=file:///bad-proxy; "+pipe, "checksum")
			s.fails(t, "export ARX_PUBLIC_IP='1.2.3.4 ARX_ADDR=0.0.0.0:80'; "+pipe, "ARX_PUBLIC_IP")
			for port, listen := range map[string]string{"80": "80", "443": "127.0.0.1:443"} {
				s.ok(t, "systemd-run --unit=web"+port+" systemd-socket-activate -l "+listen+" true && sleep 0.5")
				s.fails(t, pipe, "port "+port)
				s.ok(t, "systemctl stop web"+port)
			}
			s.want(t, "ls -d /usr/local/bin/* /etc/systemd/system/arx*.service /var/lib/arx* 2>/dev/null; id -u arx arx-proxy 2>/dev/null; command -v dockerd", "")

			// Without a terminal nobody can answer, so the installer explains how to create the admin.
			const newAdmin = "sudo runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db /usr/local/bin/arx admin"
			// The certificate does not come, like behind the firewall of a cloud: the
			// installer explains it and shows the tunnel. The short sleep makes it
			// give up soon, but not before the proxy says why: a new proxy first
			// makes the key of its account, in 0.1 to 4 seconds on a busy machine.
			s.ok(t, "systemctl stop pebble; printf '#!/bin/sh\\nexec /bin/sleep 1\\n' > /fake/sleep; printf '#!/bin/sh\\necho $0 $* >> /firewall; echo Status: active' > /fake/ufw; cp /fake/ufw /fake/firewall-cmd; chmod +x /fake/*; rm /fake/uname")
			s.fails(t, "export ARX_AUTO_UPDATES=yes; "+pipe, "ARX_AUTO_UPDATES")
			updates := "1"
			if base == "rockylinux:9" {
				s.fails(t, "export ARX_AUTO_UPDATES=1; "+pipe, "Debian or Ubuntu")
				updates = "0"
			}
			out := s.ok(t, "export PATH=/fake:$PATH ARX_AUTO_UPDATES="+updates+"; "+pipe)
			if updates == "1" {
				s.ok(t, "command -v unattended-upgrade && systemctl is-active --quiet apt-daily.timer && systemctl is-active --quiet apt-daily-upgrade.timer")
				s.want(t, "apt-config shell list APT::Periodic::Update-Package-Lists install APT::Periodic::Unattended-Upgrade", "list='1'\ninstall='1'")
			}
			s.ok(t, "docker compose version && docker buildx version && git --version")
			for _, want := range []string{"ssh -L 8080:127.0.0.1:8080", newAdmin, "ports 80 and 443", "again", "ARX_PUBLIC_IP=", "Unable to obtain ACME certificate"} {
				if !strings.Contains(out, want) {
					t.Errorf("the output does not contain %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "Open https://") || strings.Contains(out, "\x1b") {
				t.Errorf("the output shows an address that does not work, or has colors:\n%s", out)
			}
			s.ok(t, "grep 'ufw allow 80/tcp' /firewall && grep 'ufw allow 443/tcp' /firewall && grep 'firewall-cmd --permanent .*http.*https' /firewall && grep 'firewall-cmd --add.*http.*https' /firewall")

			// No app reaches the metadata service of the cloud: the installer
			// added the rules to the Docker that it installed.
			s.startCloud(t, app)
			s.metadata(t, "refused")
			s.want(t, rules, "2\n1")
			// A Docker that was there before the installer. The installer cannot
			// add the rules: it stops before it changes this Docker.
			s.ok(t, "rm /usr/local/sbin/arx-firewall /etc/systemd/system/docker.service.d/arx.conf && iptables -F DOCKER-USER && ip6tables -F DOCKER-USER && systemctl daemon-reload")
			s.metadata(t, "200")
			const noRule = "arx cannot keep the apps away from the metadata service of a cloud"
			untouched := "pidof dockerd; " + rules + "; ls /usr/local/sbin/arx-firewall /etc/systemd/system/docker.service.d/arx.conf 2>/dev/null"
			docker1 := s.ok(t, "pidof dockerd")
			for _, tool := range []string{"iptables", "ip6tables"} {
				s.ok(t, "mv $(command -v "+tool+") /hidden")
				s.fails(t, pipe, noRule)
				s.ok(t, "mv /hidden /usr/sbin/"+tool)
			}
			s.want(t, untouched, docker1+"\n0\n0")
			// Docker does not use the chain when it has no iptables.
			s.ok(t, `mkdir -p /etc/docker && echo '{"iptables": false}' > /etc/docker/daemon.json && iptables -D FORWARD -j DOCKER-USER && systemctl restart docker`)
			docker1 = s.ok(t, "pidof dockerd")
			s.fails(t, pipe, noRule)
			s.want(t, untouched, docker1+"\n0\n0")
			s.ok(t, "rm /etc/docker/daemon.json && systemctl restart docker")

			// Start Pebble with a wrong DNS record that fails immediately.
			s.ok(t, "rm -r /fake && cp /etc/hosts /hosts.good && sed '/arx.example.com/s/^127[.]0[.]0[.]1/255.255.255.255/' /hosts.good > /etc/hosts && systemctl start pebble")
			const login = "curl -s -o /dev/null -w '%{http_code}' -d 'email=admin@example.com&password=gardenriverlantern' http://127.0.0.1:8080/login"
			s.want(t, login, "401")

			// A stop is a stop, like a new server: a connection does not start
			// arx again. systemd keeps the port 5 seconds more and accepts
			// nothing there, while the proxy follows the routes that went. Then
			// it frees the port. Without -q, systemctl sometimes warns that the
			// socket can start arx: it looks a moment before the socket stops.
			s.want(t, "systemctl -q stop arx; systemctl is-active arx arx.socket; "+holder(8080)+"; curl -s -m 2 -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/healthz", "inactive\ndeactivating\nroot\n000")
			s.want(t, "systemctl stop arx.socket; systemctl is-active arx arx.socket; "+holder(8080), "inactive\ninactive")
			screen := s.inTerminal(t, pipe, [2]string{"Email: ", "admin@example.com"},
				[2]string{"Password: ", "weak"}, [2]string{"Password: ", "gardenriverlantern"}, [2]string{"Repeat the password: ", "gardenriverlantern"})
			if strings.Contains(screen, "gardenriverlantern") {
				t.Errorf("the screen shows the password:\n%s", screen)
			}
			if !strings.Contains(screen, "arx is ready") || !strings.Contains(screen, "https://"+ip) || strings.Contains(screen, newAdmin) {
				t.Errorf("the screen does not end like a good install:\n%s", screen)
			}
			s.want(t, login, "303")
			s.want(t, "ls -l /var/lib/arx | grep -v ^total | grep -vc 'arx arx'", "0")
			session := s.ok(t, "curl -si -d 'email=admin@example.com&password=gardenriverlantern' http://127.0.0.1:8080/login | grep -io '__Host-arx_session=[A-Z0-9]*'")
			home := func(port string) string {
				return "curl -s -H 'Cookie: " + session + "' http://127.0.0.1:" + port + "/ | grep -o 'Log out'"
			}
			s.want(t, home("8080"), "Log out")
			s.want(t, "systemctl is-active arx", "active")
			s.want(t, "systemctl is-enabled arx", "enabled")
			// The port is of systemd, which gives the socket to arx.
			s.want(t, "systemctl is-active arx.socket; "+holder(8080), "active\nroot")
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

			// The proxy gives HTTPS, with a certificate that the server trusts.
			const redirect = "curl -s -m 5 -o /dev/null -w '%{http_code} %{redirect_url}' http://" + ip + "/login"
			s.want(t, byIP+"/healthz", "ok")
			s.want(t, redirect, "301 https://"+ip+"/login")
			s.want(t, "curl -s -m 5 -o /dev/null -w '%{http_code}' -H 'Host: other.example.com' https://"+ip+"/", "404")
			// The proxy has no privilege, except to listen on ports 80 and 443.
			s.want(t, "systemctl is-active arx-proxy; systemctl is-enabled arx-proxy; id -nG arx-proxy; stat -c %U /proc/$(pidof arx-proxy)", "active\nenabled\narx-proxy\narx-proxy")
			s.want(t, "grep -E '^(CapEff|CapBnd|NoNewPrivs|Seccomp):' /proc/$(pidof arx-proxy)/status | tr -s '\\t\\n' ' '", "CapEff: 0000000000000400 CapBnd: 0000000000000400 NoNewPrivs: 1 Seccomp: 2")
			s.want(t, "cat /proc/$(pidof arx-proxy)/oom_score_adj; cat /sys/fs/cgroup/system.slice/arx-proxy.service/cpu.weight", "-500\n500")
			s.want(t, "stat -c '%U:%G %a' /usr/local/bin/arx-proxy /var/lib/arx-proxy /var/lib/arx-proxy/acme.json /var/lib/arx-routes /var/lib/arx-routes/dashboard.yml",
				"root:root 755\narx-proxy:arx-proxy 700\narx-proxy:arx-proxy 600\narx:arx-proxy 2750\narx:arx-proxy 640")
			const asProxy = "runuser -u arx-proxy -- "
			s.ok(t, asProxy+"cat /var/lib/arx-routes/dashboard.yml")
			s.fails(t, asProxy+"ls /var/lib/arx", "ermission denied")
			s.fails(t, asProxy+"touch /var/lib/arx-routes/x", "ermission denied")
			s.fails(t, asProxy+"curl -sS --unix-socket /var/run/docker.sock http://docker/version", "onnect")
			s.ok(t, "grep -x Environment=ARX_ACME_URL=https://acme-v02.api.letsencrypt.org/directory /etc/systemd/system/arx-proxy.service")
			t.Logf("memory of arx-proxy:\n%s", s.ok(t, "grep -E '^(Rss|Private_Dirty|Anonymous):' /proc/$(pidof arx-proxy)/smaps_rollup"))

			// The admin adds a domain while its DNS record is wrong, corrects it and tries again.
			addDomain := "curl -sS -m 20 -o /dev/null -w '%{http_code}' -H 'Cookie: " + session + "' -d domain=arx.example.com https://" + ip + "/domain"
			s.want(t, addDomain, "303")
			s.ok(t, "for i in $(seq 60); do journalctl -u arx-proxy | grep 'nable to obtain ACME certificate.*arx.example.com' && exit; sleep 0.5; done; exit 1")
			s.fails(t, byDomain+"/healthz", "certificate")
			s.ok(t, "cat /hosts.good > /etc/hosts && sleep 6") // Pebble reads the file again after 5 seconds
			s.want(t, addDomain, "303")
			s.want(t, "for i in $(seq 60); do "+byDomain+"/healthz 2>/dev/null && break; sleep 0.5; done", "ok")
			s.want(t, byIP+"/healthz", "ok")
			s.want(t, "curl -sS -m 10 -H 'Cookie: "+session+"' https://"+ip+"/ | grep -o 'HTTPS works'", "HTTPS works")

			// arx ends without its clean exit, like after a kill or on a server
			// without memory. The proxy has the routes of the dashboard no more,
			// and systemd keeps the port for the next arx: another user of the
			// server cannot take it, and gets no password of the admin.
			const since = "systemctl show -p ActiveEnterTimestampMonotonic --value arx.socket"
			const status = "curl -sk -m 2 -o /dev/null -w '%{http_code}' "
			const login404 = status + "https://" + ip + "/login; echo; " + status + "--resolve arx.example.com:443:127.0.0.1 https://arx.example.com/login"
			// The proxy follows the routes that went a moment later, and some
			// seconds later on a slow server. gone waits until it did.
			const gone = "for i in $(seq 100); do [ \"$(" + status + "https://" + ip + "/login)\" = 404 ] && break; sleep 0.2; done"
			// After a kill, arx stays down during the checks, and not for 5 seconds.
			const slow = "mkdir -p /etc/systemd/system/arx.service.d && printf '[Service]\\nRestartSec=60\\n' > /etc/systemd/system/arx.service.d/slow.conf && systemctl daemon-reload"
			const fast = "rm /etc/systemd/system/arx.service.d/slow.conf && systemctl daemon-reload && systemctl start arx"
			kept := s.ok(t, since)
			s.ok(t, slow+" && kill -KILL $(pidof arx)")
			s.want(t, gone+"; "+login404, "404\n404")
			s.want(t, "ls /var/lib/arx-routes; "+holder(8080)+"; "+since, "root\n"+kept)
			for _, address := range []string{"127.0.0.1:8080", "0.0.0.0:8080", "8080"} {
				s.fails(t, "timeout 5 runuser -u guest -- systemd-socket-activate -l "+address+" true", "Address already in use")
			}
			// The next arx gets the socket. So does each arx after a restart: the
			// port is never free.
			s.ok(t, fast+" && systemctl restart arx")
			s.want(t, since+"; "+online, kept+"\nok\nok")

			// A stop of arx frees the port, and another user waits for it while a
			// visitor uses the dashboard. He gets the port and no request: the
			// routes went with arx, and systemd kept the port while the proxy
			// followed them.
			s.ok(t, thief(8080)+" && systemctl stop arx arx.socket && sleep 1")
			s.want(t, holder(8080)+"; "+stolen, "guest\n0")
			s.ok(t, caught+" && systemctl start arx")
			s.want(t, online, "ok\nok")

			// The server ended without a stop of arx, like without power, and the
			// routes of the dashboard stayed. The proxy removes them before it
			// reads them, but not the routes of an arx that runs.
			s.ok(t, "systemctl restart arx-proxy && test -e /var/lib/arx-routes/dashboard.yml")
			s.ok(t, "systemctl stop arx arx.socket && runuser -u arx -- cp /etc/hostname /var/lib/arx-routes/dashboard.yml && systemctl restart arx-proxy && test ! -e /var/lib/arx-routes/dashboard.yml")
			// A server from before arx.socket: arx has the port itself and frees
			// it at once at its end, and the proxy follows the routes 2 seconds
			// late. Another user waits for the port while the update gives it to
			// systemd. He gets it or not, but no request: the installer removed
			// the routes before. When he has the port, the installer tells it.
			s.ok(t, "sed -i '/^Requires=arx.socket$/d; /^ExecStopPost=/d' /etc/systemd/system/arx.service && rm /etc/systemd/system/arx.socket"+
				" && sed -i '/^ExecStartPre=/d; /providersthrottleduration/d' /etc/systemd/system/arx-proxy.service"+
				" && printf '[Service]\\nKillSignal=SIGKILL\\n' > /etc/systemd/system/arx.service.d/old.conf"+
				" && systemctl daemon-reload && systemctl restart arx-proxy && systemctl start arx")
			s.want(t, holder(8080)+"; "+online, "arx\nok\nok")
			s.ok(t, thief(8080))
			out, updated := s.sh(pipe)
			s.want(t, stolen, "0")
			if !updated {
				if want := "Another program has the port of arx, 127.0.0.1:8080. Find it with 'sudo ss -ltnp', stop it and run the installer again."; !strings.Contains(out, want) {
					t.Errorf("the update without the port does not say %q:\n%s", want, out)
				}
				s.want(t, holder(8080)+"; "+login404, "guest\n404\n404")
			}
			s.ok(t, caught+" && rm /etc/systemd/system/arx.service.d/old.conf && "+pipe)
			s.want(t, "systemctl is-active arx.socket; "+holder(8080)+"; "+online, "active\nroot\nok\nok")

			// A bad download keeps the version that runs.
			pid := s.ok(t, "pidof arx")
			s.fails(t, "cp -r /release /bad && for f in /bad/arx-*; do echo x >> $f; done; cat /repo/install.sh | ARX_RELEASE_URL=file:///bad sh", "checksum")
			s.want(t, "pidof arx", pid)

			// The second run is an update: it keeps the data, the settings and Docker.
			// The proxy does not restart, so the apps stay online.
			dockerPID, proxyPID := s.ok(t, "pidof dockerd"), s.ok(t, "pidof arx-proxy")
			s.ok(t, "touch /var/lib/arx/keep && mkdir -p /etc/systemd/system/arx.service.d && printf '[Service]\\nEnvironment=ARX_ADDR=127.0.0.1:9090\\n' > /etc/systemd/system/arx.service.d/override.conf")
			if out := s.ok(t, "export ARX_PROXY_URL=file:///missing; "+pipe); !strings.Contains(out, "https://"+ip) {
				t.Errorf("the update does not show the address:\n%s", out)
			}
			s.want(t, "pidof arx-proxy", proxyPID)
			s.want(t, byIP+"/healthz; "+byDomain+"/healthz", "ok\nok") // the proxy follows the new port of arx
			s.want(t, "curl -fsS http://127.0.0.1:9090/healthz; ls /var/lib/arx/keep", "ok\n/var/lib/arx/keep")
			s.want(t, "pidof dockerd", dockerPID)
			if s.ok(t, "pidof arx") == pid {
				t.Error("the update did not start the new version")
			}
			// With ARX_ADDR arx listens itself, as before arx.socket, and systemd
			// keeps no port. After a kill another user can take the port of arx,
			// but the proxy sends nothing there: the routes are gone.
			s.want(t, "systemctl is-active arx.socket; "+holder(8080)+"; "+holder(9090), "inactive\narx")
			s.ok(t, slow+" && kill -KILL $(pidof arx); "+gone)
			s.ok(t, "systemd-run --unit=thief --uid=guest systemd-socket-activate -l 127.0.0.1:9090 touch /tmp/stolen && sleep 0.5")
			s.want(t, holder(9090)+"; "+login404+"; echo; ls /tmp/stolen 2>/dev/null", "guest\n404\n404")
			s.ok(t, "systemctl stop thief && "+fast)
			s.want(t, holder(9090)+"; curl -fsS http://127.0.0.1:9090/healthz", "arx\nok")

			// Many runs of the installer leave each rule one time. The rules stay
			// after a restart of Docker, and Docker starts also without the
			// script or when it fails. systemd refuses many starts in a short
			// time: reset-failed sets its counter to zero.
			s.want(t, rules, "2\n1")
			s.metadata(t, "refused")
			s.ok(t, "systemctl restart docker")
			s.want(t, rules, "2\n1")
			s.metadata(t, "refused")
			s.ok(t, "systemctl reset-failed docker && iptables -F DOCKER-USER && mv /usr/local/sbin/arx-firewall /hidden && systemctl restart docker")
			s.want(t, rules, "0\n1")
			s.ok(t, "printf '#!/bin/sh\\nexit 1\\n' > /usr/local/sbin/arx-firewall && chmod 755 /usr/local/sbin/arx-firewall && systemctl restart docker && systemctl status docker | grep 'arx-firewall.*status=1'")
			s.ok(t, "mv /hidden /usr/local/sbin/arx-firewall && systemctl reset-failed docker && systemctl restart docker")
			s.want(t, rules, "2\n1")

			// The installer starts a Docker that is installed and stopped.
			s.ok(t, "systemctl disable --now docker.service docker.socket")
			// In a terminal, the steps have a spinner and the cursor comes back.
			// The admin exists, so there is no question.
			out = s.inTerminal(t, pipe)
			if strings.Contains(out, "Email") {
				t.Errorf("an update asks for the admin:\n%s", out)
			}
			for _, want := range []string{"⠋", "✓", "╭", "\x1b[?25h"} {
				if !strings.Contains(out, want) {
					t.Errorf("the output in a terminal does not contain %q:\n%q", want, out)
				}
			}

			s.want(t, "systemctl is-active docker; systemctl is-enabled docker", "active\nenabled")

			// A new unit or a new binary of the proxy starts it again.
			// It also does so when the first run stopped before that, because arx failed.
			s.ok(t, "echo '# old' >> /etc/systemd/system/arx-proxy.service && printf '[Service]\\nEnvironment=ARX_ADDR=bad\\n' > /etc/systemd/system/arx.service.d/z.conf")
			s.fails(t, pipe, "address bad")
			s.want(t, "pidof arx-proxy", proxyPID)
			// The port moves from ARX_ADDR to arx.socket, so systemd keeps it.
			s.ok(t, "rm /etc/systemd/system/arx.service.d/*.conf && mkdir /etc/systemd/system/arx.socket.d && printf '[Socket]\\nListenStream=\\nListenStream=127.0.0.1:9090\\n' > /etc/systemd/system/arx.socket.d/override.conf")
			s.ok(t, pipe)
			s.want(t, "systemctl is-active arx.socket; "+holder(8080)+"; "+holder(9090), "active\nroot")
			// The installer does not see ARX_ADDR in a file of EnvironmentFile,
			// and gives the socket to arx. arx does not serve on a port that
			// systemd does not keep: it tells what to change.
			s.ok(t, "echo ARX_ADDR=127.0.0.1:9191 > /etc/arx.env && printf '[Service]\\nEnvironmentFile=/etc/arx.env\\n' > /etc/systemd/system/arx.service.d/file.conf")
			s.fails(t, pipe, "keep ARX_ADDR as an Environment line of 'systemctl edit arx' and run the installer again")
			s.want(t, holder(9191)+"; "+holder(9090), "root")
			s.ok(t, "rm /etc/systemd/system/arx.service.d/file.conf /etc/arx.env")
			unitPID := s.ok(t, "pidof arx-proxy")
			s.ok(t, "printf '#!/bin/sh\\necho Version: 1.0.0\\n' > /old && chmod 755 /old && mv /old /usr/local/bin/arx-proxy")
			s.ok(t, pipe)
			if binaryPID := s.ok(t, "pidof arx-proxy"); unitPID == proxyPID || binaryPID == unitPID {
				t.Errorf("the proxy did not start again: %s, %s, %s", proxyPID, unitPID, binaryPID)
			}

			// After a reboot, arx starts without help and keeps its data and settings.
			serials := func() string {
				return s.ok(t, "for name in "+ip+" arx.example.com; do curl -sv --connect-to ::127.0.0.1: https://$name/healthz 2>&1 | grep 'start date'; done")
			}
			s.ok(t, long)
			before := serials()
			s.ok(t, "touch /run/before-reboot")
			docker(t, "restart", "-t", "30", s.id)
			s.waitForBoot(t)
			s.want(t, "ls /run/before-reboot 2>/dev/null", "")
			s.want(t, "systemctl is-active arx docker arx-proxy arx.socket; "+holder(9090), "active\nactive\nactive\nactive\nroot")
			s.want(t, online+"; "+redirect, "ok\nok\n301 https://"+ip+"/login")
			if after := serials(); after != before {
				t.Errorf("the certificates changed after a reboot:\n%s\n%s", before, after)
			}
			s.want(t, "curl -fsS http://127.0.0.1:9090/healthz; ls /var/lib/arx/keep", "ok\n/var/lib/arx/keep")
			s.want(t, home("9090"), "Log out")
			s.want(t, rules, "2\n1")
			s.startCloud(t, app)
			s.metadata(t, "refused")

			// The certificate expired while the renewal was not possible, like behind a
			// closed firewall. The installer repairs it.
			s.ok(t, "sed -i 's/576000 }/15 }/' /pebble/pebble.json && systemctl restart pebble && systemctl stop arx-proxy && rm /var/lib/arx-proxy/acme.json && systemctl start arx-proxy && for i in $(seq 60); do "+byIP+"/healthz 2>/dev/null && exit; sleep 0.5; done; exit 1")
			s.ok(t, "systemctl stop arx-proxy pebble; sleep 16; systemctl start arx-proxy; sleep 3")
			// Check expiry while Pebble is still offline. Traefik can renew immediately.
			s.fails(t, byIP+"/healthz", "")
			s.ok(t, "sed -i 's/15 }/576000 }/' /pebble/pebble.json; systemctl start pebble")
			s.ok(t, pipe)
			s.want(t, byIP+"/healthz", "ok")

			// The port of the new settings is in use.
			s.ok(t, "systemctl stop arx arx.socket && rm -r /etc/systemd/system/arx.service.d /etc/systemd/system/arx.socket.d && printf '[Service]\\nEnvironment=ARX_DB=/var/lib/other.db ARX_ADDR=127.0.0.1:8080\\nExecStart=/usr/local/bin/arx\\n' > /etc/systemd/system/other.service && systemctl daemon-reload && systemctl start other && for i in $(seq 60); do curl -fsS -m 5 http://127.0.0.1:8080/healthz 2>/dev/null && exit; sleep 0.5; done; exit 1")
			s.fails(t, pipe, "Another program has the port of arx, 127.0.0.1:8080. Find it with 'sudo ss -ltnp', stop it and run the installer again.")
			// The other program would get the password of the admin: without
			// the routes, the proxy sends it no request.
			s.want(t, "ls /var/lib/arx-routes; curl -sk -m 5 -o /dev/null -w '%{http_code}' https://"+ip+"/healthz", "404")
		})
	}
}

// TestApp gives a public domain to an app, on a server that stays between
// the runs: only the first run installs Docker Engine, so the next ones are
// quick. Each run starts with an arx that has no data. Run it with
// 'make app-test'. 'docker kill arx-app-test' removes the server.
func TestApp(t *testing.T) {
	t.Parallel()
	app := buildApp(t)
	s := server{"arx-app-test"}
	if _, alive := s.sh("true"); !alive {
		exec.Command("docker", "rm", "-f", s.id).Run()
		run(t, append([]string{"--name=" + s.id}, vps(t, "ubuntu:24.04")...)...)
		s.waitForBoot(t)
	}
	// What an earlier run left goes away. Docker Engine and its packages stay.
	s.sh("systemctl stop arx arx-proxy registry; systemctl reset-failed registry; docker ps -aq | xargs -r docker rm -f; docker network prune -f")
	s.ok(t, "rm -rf /release /var/lib/arx/* /var/lib/arx-routes/* /var/lib/arx-proxy/acme.json /etc/docker/daemon.json /etc/apt/apt.conf.d/docker-clean")
	// The server sees the files of its first run in /repo and /dist: a build
	// makes new ones. So each run gives it the installer and the release.
	docker(t, "cp", "../../install.sh", s.id+":/install.sh")
	docker(t, "cp", "../../dist", s.id+":/release")
	s.ok(t, "cat /install.sh | ARX_RELEASE_URL=file:///release sh")
	s.inTerminal(t, "runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db /usr/local/bin/arx admin",
		[2]string{"Email: ", "admin@example.com"}, [2]string{"Password: ", "gardenriverlantern"}, [2]string{"Repeat the password: ", "gardenriverlantern"})
	session := s.ok(t, "curl -si -d 'email=admin@example.com&password=gardenriverlantern' http://127.0.0.1:8080/login | grep -io '__Host-arx_session=[A-Z0-9]*'")
	s.want(t, "curl -sS -m 20 -o /dev/null -w '%{http_code}' -H 'Cookie: "+session+"' -d domain=arx.example.com https://"+ip+"/domain", "303")
	s.want(t, "for i in $(seq 60); do "+byDomain+"/healthz 2>/dev/null && break; sleep 0.5; done", "ok")

	// The admin gives a domain to an app. Compose always pulls the image, and
	// the tests pull no app from the internet: Docker asks the app itself first.
	docker(t, "cp", app, s.id+":/app")
	s.ok(t, `systemd-run --unit=registry /app 127.0.0.1:5000 && echo '{"registry-mirrors":["http://127.0.0.1:5000"]}' > /etc/docker/daemon.json && systemctl restart docker`)
	// form sends a form of the admin, and gives the status and the next address.
	form := func(path, fields string) string {
		return "curl -sS -m 60 -o /dev/null -w '%{http_code} %{redirect_url}' -H 'Cookie: " + session + "' -d '" + fields + "' https://" + ip + path
	}
	const web = "action=service&project=1&kind=image&source=arx-test-app&name=Web&volumes=data:/data&ports=8081:80&id="
	s.want(t, form("/projects", "action=project&id=0&name=Shop"), "303 https://"+ip+"/projects")
	s.want(t, form("/projects", web+"0&domain=app.example.com"), "303 https://"+ip+"/services/1")
	// job runs an action of the service. The page of the job ends with the job.
	job := func(action string) {
		t.Helper()
		s.ok(t, "curl -sS -m 120 -L -H 'Cookie: "+session+"' -d action="+action+" https://"+ip+"/services/1/jobs | tee /dev/stderr | grep -q 'Result: .*>Done<'")
	}
	// The domain of the app, at the address where arx has its login. The proxy
	// reads the routes a moment after arx writes them.
	const visit = "curl -sS -m 5 --resolve app.example.com:443:127.0.0.1 https://app.example.com/login"
	answers := func(want string) {
		t.Helper()
		s.want(t, "for i in $(seq 60); do "+visit+" 2>/dev/null | grep -x '"+want+"' && break; sleep 0.5; done", want)
	}
	job("deploy")
	answers("hello from the app")
	s.ok(t, visit+" -v 2>&1 | grep 'issuer:.*Pebble'")
	// The app is on the network of its project, and does not reach the metadata
	// service of the cloud.
	s.startCloud(t, app)
	s.want(t, "docker exec $(docker ps -q --filter label=com.docker.compose.project) /app"+cloud4, "answer refused\nanswer 200")
	s.want(t, byIP+"/healthz; "+byDomain+"/healthz", "ok\nok")
	// The app cannot take the domain of arx, and arx cannot take the domain of
	// the app: each file of the routes keeps its own domain.
	const routes = "grep -ro '[a-z]*[.]example[.]com' /var/lib/arx-routes | sort"
	s.want(t, form("/services/1", web+"1&domain=arx.example.com"), "422")
	s.want(t, form("/domain", "domain=app.example.com"), "422")
	s.want(t, visit+"; "+byDomain+"/healthz; "+routes, "hello from the app\nok\n/var/lib/arx-routes/dashboard.yml:arx.example.com\n/var/lib/arx-routes/services.yml:app.example.com")
	// Without the app, the proxy knows no page of its domain: no visitor comes to arx.
	job("stop")
	answers("404 page not found")
	job("start")
	answers("hello from the app")
	// Recover a real Compose volume after loss of its container and data.
	const volume = "ARX_DB=/var/lib/arx/arx.db ARX_BACKUP_PASSWORD_FILE=/release/password arx volume "
	const backup = volume + "backup 1 data /release/data.age"
	s.ok(t, "systemctl stop arx && umask 077 && head -c 32 /dev/urandom | base64 > /release/password")
	// arx removes its routes when it stops, and the proxy can obey up to 2
	// seconds later. When that comes after arx starts again, the proxy knows
	// arx for a moment and then not: the deployment below gets its 404.
	s.want(t, "for i in $(seq 60); do "+byDomain+"/healthz 2>/dev/null | grep -x '404 page not found' && break; sleep 0.5; done", "404 page not found")
	s.fails(t, backup, "stop the service")
	s.ok(t, `set -e
	app=$(docker ps -q --filter label=com.docker.compose.project)
	docker stop "$app"
	name=$(docker inspect --format '{{(index .Mounts 0).Name}}' "$app")
	echo "$name" > /release/test-volume
	dir=$(docker volume inspect --format '{{.Mountpoint}}' "$name")
	echo 'data to recover' > "$dir/rows"
	chown 1001:101 "$dir/rows"
	chmod 640 "$dir/rows"
	`+backup+`
	ARX_BACKUP_PASSWORD_FILE=/release/password arx verify /release/data.age
	docker rm "$app"
	docker volume rm "$name"
	`+volume+`restore 1 data /release/data.age
	test "$(stat -c '%u:%g:%a' "$dir/rows")" = "1001:101:640"
	grep -qx 'data to recover' "$dir/rows"
	systemctl start arx`)
	s.want(t, "for i in $(seq 60); do "+byDomain+"/healthz 2>/dev/null | grep -x ok && break; sleep 0.5; done", "ok")
	job("deploy")
	answers("hello from the app")
	s.ok(t, `dir=$(docker inspect --format '{{(index .Mounts 0).Source}}' $(docker ps -q --filter label=com.docker.compose.project)) && grep -qx 'data to recover' "$dir/rows"`)
	s.want(t, form("/services/1/delete", "action=delete-service&id=1"), "303 https://"+ip+"/projects")
	answers("404 page not found")
	s.want(t, byIP+"/healthz; "+byDomain+"/healthz; "+routes, "ok\nok\n/var/lib/arx-routes/dashboard.yml:arx.example.com")
	s.ok(t, `docker volume rm "$(cat /release/test-volume)" && systemctl stop registry && rm /etc/docker/daemon.json`)
}

// The script without its last line only defines its functions.
func TestPublicIP(t *testing.T) {
	t.Parallel()
	s := start(t, "alpine:latest", "sleep", "60")
	s.ok(t, "sed '$d' /repo/install.sh > /functions.sh")
	for _, tc := range []struct{ name, set, addresses, service, want string }{
		{"the user knows it", "ARX_PUBLIC_IP=10.0.0.9", "203.0.113.1", "", "10.0.0.9"},
		{"the address of the SSH session", "SSH_CONNECTION='198.51.100.1 5000 203.0.113.2 22'", "203.0.113.1", "", "203.0.113.2"},
		{"the first public address", "", "10.0.0.1 2001:db8::1 203.0.113.1 203.0.113.3", "", "203.0.113.1"},
		{"behind NAT", "SSH_CONNECTION='198.51.100.1 5000 10.0.0.1 22'", "10.0.0.1", "203.0.113.4", "203.0.113.4"},
		{"only private ranges", "", "0.1.1.1 100.64.0.1 100.127.9.9 127.0.0.1 169.254.1.1 172.16.0.1 172.31.0.1 192.168.1.1 224.0.0.1", "", ""},
		{"near the private ranges", "", "100.128.0.1", "", "100.128.0.1"},
		{"only IPv6", "SSH_CONNECTION='2001:db8::2 5000 2001:db8::1 22'", "2001:db8::1", "", ""},
		{"a service with a private answer", "", "10.0.0.1", "10.0.0.2", ""},
		{"a service with a wrong answer", "", "10.0.0.1", "<html>203.0.113.4</html>", ""},
		{"a service with two lines", "", "10.0.0.1", "203.0.113.4\nUser=root", ""},
		{"not an address", "", "203.0.113.256 203.0.113 203.0.113.1.1 203.0.113.01", "", ""},
	} {
		s.want(t, "unset ARX_PUBLIC_IP\n"+tc.set+"\n. /functions.sh; hostname() { echo '"+tc.addresses+"'; }; "+
			"curl() { [ -n '"+tc.service+"' ] && echo '"+tc.service+"'; }; find_public_ip", tc.want)
	}
	s.ok(t, "mkdir -p /etc/systemd/system && echo Environment=ARX_PUBLIC_IP=203.0.113.5 > /etc/systemd/system/arx.service")
	s.want(t, "unset ARX_PUBLIC_IP; . /functions.sh; hostname() { echo 10.0.0.1; }; curl() { return 1; }; find_public_ip", "203.0.113.5")
	// An update keeps the address that the user corrected, and the user can change it again.
	s.want(t, ". /functions.sh; unset ARX_PUBLIC_IP; hostname() { echo 203.0.113.1; }; find_public_ip; ARX_PUBLIC_IP=203.0.113.6; find_public_ip", "203.0.113.5\n203.0.113.6")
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
