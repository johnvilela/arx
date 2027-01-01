package deploy

import (
	"strings"
	"testing"
)

const stack = "services:\n  app:\n    image: nginx:alpine\n  cache:\n    image: redis:7"

func TestValid(t *testing.T) {
	for kind, inputs := range map[string][]string{
		"image":   {"nginx", "nginx:alpine", "myteam/api:2.1", "docker.io/library/alpine", "ghcr.io/org/demo:RC1", "nginx@sha256:" + strings.Repeat("f", 64)},
		"git":     {"https://github.com/user/project", "https://gitlab.com/a/my-project.git"},
		"compose": {stack, "services:\r\n  web:\r\n    image: 'nginx:alpine'\r\n"},
	} {
		for _, input := range inputs {
			if !Valid(kind, input) {
				t.Errorf("rejected %s %q", kind, input)
			}
		}
	}
}

// A stack cannot publish a port or use the network of the server in its own
// file: only the port setting of arx publishes a port.
func TestRejectUnsafeSource(t *testing.T) {
	for kind, inputs := range map[string][]string{
		"build":   {"./"},
		"image":   {"", "--privileged", "image;id", "nginx\n", "evil.local:8000/a", "127.0.0.1/a", "localhost/a", "registry.example.org/a", "a:pass@ghcr.io/a", "ghcr.io/../file", "$USER"},
		"git":     {"http://github.com/a/b", "https://github.com/a/../b", "https://evil@github.com/user/project", "https://github.com.evil/a/b", "https://gitlab.com/a/../", "https://github.com/a/b#x", "file:///tmp/git"},
		"compose": {"", "services:", "services:\n  app:", stack + "\n    privileged: true", stack + "\n  app:\n    image: nginx", stack + "\n    env_file: /etc/passwd", stack + "\ninclude: /tmp/file", strings.Replace(stack, "nginx:alpine", "$HOME", 1), `{"services":{"app":{"image":"user:pass@host","image":"nginx"}}}`, "services:\n  ../:\n    image: nginx", "services:\n  web:\n    image: file:///tmp", stack + "\n    ports:\n      - 8080:80", stack + "\n    ports: [\"8080:80\"]", stack + "\n    network_mode: host"},
	} {
		for _, input := range inputs {
			if Valid(kind, input) {
				t.Errorf("accepted %s %q", kind, input)
			}
		}
	}
}

// A Compose file can name the address of a build, and BuildKit then gets it
// in the network of the server, as the submodules of a repository. A stack
// of arx has only images, and no repository: it builds nothing.
func TestRejectAStackThatBuilds(t *testing.T) {
	for _, context := range []string{
		"https://github.com/a/b.git", "http://127.0.0.1:9911/internal.git", "git@github.com:a/b.git", "ssh://git@github.com/a/b.git",
		"git://github.com/a/b.git", "github.com/a/b", "https://example.com/context.tar.gz", "docker-image://nginx", ".", "./app", "/",
	} {
		for _, source := range []string{
			"services:\n  app:\n    build: " + context,
			"services:\n  app:\n    build:\n      context: " + context,
			stack + "\n    build: " + context,
			stack + "\n    build:\n      context: " + context,
			stack + "\n    build:\n      additional_contexts:\n        lib: " + context,
			stack + "\n    build:\n      additional_contexts:\n        - lib=" + context,
			stack + "\n    build: {context: " + context + "}",
			"services:\n  app:\n    image: " + context,
		} {
			if Valid("compose", source) {
				t.Errorf("accepted %q", source)
			}
			if err := Up(t.Context(), "/nonexistent", Spec{ID: 1, Network: 1, Slug: "app", Kind: "compose", Source: source}, nil); err == nil || err.Error() != "invalid deployment settings" {
				t.Errorf("deployed %q: %v", source, err)
			}
		}
	}
}

// Arx drops capabilities of every container: a stack cannot give them back,
// take the place of the drop or go around it.
func TestRejectAStackThatChangesPrivileges(t *testing.T) {
	for _, setting := range []string{
		"cap_add: [NET_RAW]", "cap_add: [ALL]", "cap_add:\n      - MKNOD", "cap_drop: []", "cap_drop: !reset []", "privileged: true",
		"security_opt: [\"no-new-privileges:false\"]", "security_opt:\n      - seccomp:unconfined", "devices: [\"/dev/sda:/dev/sda\"]",
		"extends: {file: /tmp/file, service: app}", "<<: {cap_add: [NET_RAW]}",
	} {
		for _, source := range []string{
			stack + "\n    " + setting,
			"services:\n  app:\n    " + setting + "\n    image: nginx",
			"services:\n  app:\n    " + setting,
			"services:\n  app:\n    image: nginx\n  " + setting,
		} {
			if Valid("compose", source) {
				t.Errorf("accepted %q", source)
			}
			if err := Up(t.Context(), "/nonexistent", Spec{ID: 1, Network: 1, Slug: "app", Kind: "compose", Source: source}, nil); err == nil || err.Error() != "invalid deployment settings" {
				t.Errorf("deployed %q: %v", source, err)
			}
		}
	}
}

func TestSettings(t *testing.T) {
	for _, setting := range [][3]string{
		{}, {"PORT=80\nTOKEN=abc=xyz$HOME\nEMPTY=", "data:/var/lib/db\nassets:/public", "1024:80"},
	} {
		if !ValidSettings(setting[0], setting[1], setting[2]) {
			t.Errorf("rejected %q", setting)
		}
	}
	for i, bad := range [][]string{
		{"A", "A=\nA=1", "A=1\n", "=x", "A=B\x00", "A=x\rtest", "${HOME}=1", "a=" + strings.Repeat("x", 65536)},
		{"/:/host", "../:/lib", "data:/var/../lib", "data:/", "name:relative", "data:/var:ro", "data:/etc\ndata:/home", "d:/x\ne:/x"},
		// The proxy has the ports 80 and 443. An address or a second mapping could reach the port of arx.
		{"22:22", "8080", "8080:0", "08080:80", "8080:99999", "65536:80", "0.0.0.0:8080:80", "8080:80/udp", "80:80", "443:443", "1023:80", "+8080:80", " 8080:80", "8080 :80", "8080:80 ", "127.0.0.1:8080:80", "[::]:8080:80", ":8080:80", "8080:80\n8081:81", "8080-8081:80"},
	} {
		for _, value := range bad {
			var setting [3]string
			setting[i] = value
			if ValidSettings(setting[0], setting[1], setting[2]) {
				t.Errorf("accepted field %d %q", i, value)
			}
		}
	}
}

func TestBranch(t *testing.T) {
	for _, branch := range []string{"", "main", "v2", "release/1.2", "feature/my_fix-2", strings.Repeat("x", 255)} {
		if !ValidBranch(branch) {
			t.Errorf("rejected %q", branch)
		}
	}
	// The branch is an argument of Git: arx cuts it from the address at "#".
	for _, branch := range []string{
		"..", "a..b", "a/../b", "main:folder", "main:../..", "a#b", "a?ref=b", "a&b", "a=b", "a b", " main", "main\n", "a\tb", "a\x00b", "a\x7fb",
		"-b", "--upload-pack=id", "/main", ".git", "$HOME", "${HOME}", "a\\b", "a~1", "a^", "a@{1}", "*", "a;id", "a|id", "`id`", "a%2e%2e", "ramo-é", strings.Repeat("x", 256),
	} {
		if ValidBranch(branch) {
			t.Errorf("accepted %q", branch)
		}
	}
}

func TestLimits(t *testing.T) {
	for _, limit := range [][2]string{{}, {"0.5", "256"}, {"2", "6"}, {"0.01", "1048576"}, {"999.99", ""}, {"1.50", "64"}, {"", "512"}} {
		if !ValidLimits(limit[0], limit[1]) {
			t.Errorf("rejected %q", limit)
		}
	}
	for i, bad := range [][]string{
		{"0", "0.0", "0.00", "0.001", "1000", "-1", "-0.5", "+1", "1e3", "1E-2", "0x1", "0x1p-2", "1,5", " 1", "1 ", "1\n", "1.", ".5", "01", "1.5.2", "1_0", "NaN", "Inf", "two", "١", "$CPUS"},
		{"0", "5", "-64", "+64", "064", "64.0", "64m", "64MB", "1e3", "0x40", "1048577", "9223372036854775808", " 64", "64\n", "6_4", "many", "٦٤", "$MB"},
	} {
		for _, value := range bad {
			var limit [2]string
			limit[i] = value
			if ValidLimits(limit[0], limit[1]) {
				t.Errorf("accepted field %d %q", i, value)
			}
		}
	}
}
