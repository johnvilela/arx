package deploy

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProject(t *testing.T) {
	for _, tc := range []struct{ kind, source string }{
		{"image", "redis:7"},
		{"git", "https://github.com/example/demo"},
		{"compose", "services:\n  web:\n    image: nginx"},
		{"compose", stack},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			s := Spec{ID: 12, Network: 9, Slug: "app", Kind: tc.kind, Source: tc.source, Env: "KEY=abc$HOME=ok", Volumes: "data:/data", Ports: "8080:80", CPUs: "0.5", Memory: "64"}
			project, err := s.project()
			if err != nil {
				t.Fatal(err)
			}
			for name, service := range project.Services {
				data, err := json.Marshal(service)
				if err != nil {
					t.Fatal(err)
				}
				var settings map[string]json.RawMessage
				if err := json.Unmarshal(data, &settings); err != nil {
					t.Fatal(err)
				}
				if got := string(settings["logging"]); got != `{"driver":"local","options":{"max-file":"3","max-size":"10m"}}` {
					t.Errorf("%s logging = %s", name, got)
				}
				if got := string(settings["cap_drop"]); got != `["NET_RAW","MKNOD"]` {
					t.Errorf("%s drops the capabilities %s", name, got)
				}
			}
			app := project.Services["s12"]
			if app.Environment["KEY"] != "abc$$HOME=ok" || app.Volumes[0] != "data:/data" || app.Ports[0] != "127.0.0.1:8080:80" {
				t.Error("bad app settings")
			}
			if _, ok := project.Volumes["data"]; !ok {
				t.Error("missing volume")
			}
			// The same value for memory and swap together: no swap past the limit.
			if app.CPUs != "0.5" || app.Memory != "64m" || app.Swap != "64m" {
				t.Errorf("limits = %q, %q, %q", app.CPUs, app.Memory, app.Swap)
			}
			if cache := project.Services["cache"]; len(cache.Environment) != 0 || len(cache.Ports) != 0 || len(cache.Volumes) != 0 || cache.CPUs+cache.Memory+cache.Swap != "" {
				t.Error("settings leaked to sidecar")
			}
			if tc.kind == "git" && app.Build != tc.source+".git" {
				t.Error("invalid remote context")
			}
			// Only a Git source has a branch.
			s.Branch = "release/1.2"
			project, err = s.project()
			if err != nil {
				t.Fatal(err)
			}
			if got, want := project.Services["s12"].Build, map[bool]string{true: tc.source + ".git#release/1.2"}[tc.kind == "git"]; got != want {
				t.Errorf("build = %q, want %q", got, want)
			}
			if tc.kind != "git" && app.PullPolicy != "always" {
				t.Error("stale image on redeploy")
			}
			if tc.kind == "image" && app.Image != tc.source {
				t.Error("invalid image")
			}
			if tc.source == stack && project.Services["cache"].Image != "redis:7" {
				t.Error("invalid sidecar")
			}
		})
	}
}

func TestInvalidDeployment(t *testing.T) {
	for _, s := range []Spec{
		{ID: 1, Kind: "image", Source: "--help"},
		{ID: 1, Kind: "image", Source: "nginx", Volumes: "/:/host"},
		{ID: 1, Kind: "git", Source: "https://github.com/example/demo", Branch: "main:../.."},
		{ID: 1, Kind: "image", Source: "nginx", Branch: "a#b"},
		{ID: 1, Kind: "compose", Source: strings.Replace(stack, "app:", "web:", 1), Env: "KEY=abc"},
		{ID: 1, Kind: "compose", Source: strings.Replace(stack, "app:", "web:", 1), CPUs: "1"},
		{ID: 1, Kind: "compose", Source: strings.Replace(stack, "app:", "web:", 1), Memory: "64"},
		{ID: 1, Kind: "image", Source: "nginx", CPUs: "1e3"},
		{ID: 1, Kind: "image", Source: "nginx", Memory: "5"},
	} {
		if _, err := s.project(); err == nil {
			t.Fatal("invalid deployment accepted")
		}
		if err := Up(t.Context(), "/nonexistent", s, nil); err == nil {
			t.Fatal("deployed invalid source")
		}
	}
}

func TestDockerFailure(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "missing.sock")
	s := Spec{ID: 7, Network: 9, Slug: "app", Kind: "image", Source: "nginx", Env: "SECRET=never-show-this"}
	var out strings.Builder
	if err := Up(t.Context(), socket, s, &out); err == nil || strings.Contains(err.Error(), "never-show-this") {
		t.Error("unexpected deployment result")
	}
	// The output of Docker goes to the build log.
	if !strings.Contains(out.String(), "missing.sock") || strings.Contains(out.String(), "never-show-this") {
		t.Errorf("unexpected output: %q", out.String())
	}
	if err := Down(t.Context(), socket, 0); err == nil {
		t.Error("accepted zero service ID")
	}
	// Down has no output: its error has what Docker said.
	if err := Down(t.Context(), socket, 9); err == nil || !strings.Contains(err.Error(), "missing.sock") {
		t.Errorf("down = %v, want the reason of Docker", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Down(ctx, socket, 9); err == nil {
		t.Error("ignored cancellation")
	}
	t.Setenv("TMPDIR", socket)
	if err := Down(t.Context(), socket, 9); err == nil {
		t.Error("missing working directory")
	}
}

// Compose says why the containers did not start. The fake fails by itself:
// a limit of time can end before Compose on a slow server.
func TestComposeFailure(t *testing.T) {
	fakeDocker(t, `echo "pull access denied"; exit 1`)
	s := Spec{ID: 7, Network: 9, Slug: "app", Kind: "image", Source: "nginx"}
	var out strings.Builder
	if err := Up(t.Context(), "/run/docker.sock", s, &out); err == nil || out.String() != "pull access denied\n" {
		t.Errorf("failed start: %v with the output %q, want the reason of Compose", err, out.String())
	}
}

func TestCancelCLIGroup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sleep", "10")
	ownGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	group, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil || group != cmd.Process.Pid {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal("CLI would share the server's process group")
	}
	cancel()
	if cmd.Wait() == nil {
		t.Fatal("command outlived request")
	}
}

// "signal: killed" reads as if the server had no memory left. The output
// must name the limit of arx. A cancel by the user is not the limit.
func TestSlowDeployment(t *testing.T) {
	fakeDocker(t, `sleep 60`)
	s := Spec{ID: 7, Network: 9, Slug: "app", Kind: "image", Source: "nginx"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Up(ctx, "/run/docker.sock", s, nil); err == nil || strings.Contains(err.Error(), "arx stopped it") {
		t.Errorf("canceled deployment: %v, want an error that does not name the limit", err)
	}
	limit = 100 * time.Millisecond
	t.Cleanup(func() { limit = 10 * time.Minute })
	if err := Up(t.Context(), "/run/docker.sock", s, nil); err == nil || err.Error() != "The deployment took more than 10 minutes: arx stopped it." {
		t.Errorf("slow deployment: %v, want the limit in plain words", err)
	}
}
