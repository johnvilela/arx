package deploy

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectNetwork(t *testing.T) {
	s := Spec{ID: 12, Network: 9, Slug: "test-db", Kind: "image", Source: "redis"}
	check := func(sidecar bool) {
		t.Helper()
		p, err := s.project()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(p)
		if !strings.Contains(string(data), `"networks":{"project":{"name":"arx-p9","external":true}}`) || !strings.Contains(string(data), `"project":{"aliases":["test-db.internal"]}`) || !strings.Contains(string(data), `"s12":`) || strings.Contains(string(data), `"default":{"aliases":["app"]}`) != sidecar || p.Services["cache"].Networks != nil {
			t.Fatal(string(data))
		}
	}
	check(false)
	s.Kind, s.Source = "compose", stack
	check(true)
	s.Source = strings.Replace(stack, "cache:", "s12:", 1)
	if _, err := s.project(); err == nil {
		t.Fatal("sidecar replaces main service")
	}
	s.Source = strings.Replace(stack, "app:", "web:", 1)
	if p, err := s.project(); err != nil || p.Networks != nil {
		t.Fatal("sidecars joined project network", err)
	}
	s.Source = stack
	s.Network = 0
	if _, err := s.project(); err == nil {
		t.Fatal("zero network")
	}
	s.Network = 9
	s.Slug = "sidecar.name"
	if _, err := s.project(); err == nil {
		t.Fatal("invalid alias")
	}
}

func TestNetworkOwnership(t *testing.T) {
	ctx := t.Context()
	const socket = "/missing/docker.sock"
	for _, test := range []struct {
		found       string
		remove, bad bool
		want        string
	}{
		{"", false, false, "network create --label arx.project=9 arx-p9"},
		{"", true, false, ""},
		{"arx-p9 bridge arx.project=9", false, false, ""},
		{"arx-p9 bridge arx.project=9", true, false, "network rm arx-p9"},
		{"arx-p9 bridge arx.project=7", true, true, ""},
		{"arx-p9 host arx.project=9", false, true, ""},
	} {
		dir := t.TempDir()
		dockerScript(t, `if [ "$4" = ls ]; then echo "`+test.found+`"; else echo "$@" > `+dir+`/args; fi`)
		err := network(ctx, socket, 9, test.remove, nil)
		if (err != nil) != test.bad || !strings.HasSuffix(strings.TrimSpace(got(t, dir, "args")), test.want) || test.want == "" && got(t, dir, "args") != "" {
			t.Fatal(test, err, got(t, dir, "args"))
		}
	}
	if RemoveNetwork(ctx, socket, 0) == nil || network(ctx, "bad", 1, true, nil) == nil {
		t.Fatal("bad target")
	}
}

// A service from before the project networks, or one that had more
// containers, leaves the network of its own stack without a container. Docker
// has about 30 networks: a deployment of one container removes that network.
func TestDeploymentRemovesTheOldNetworkOfTheStack(t *testing.T) {
	dir := t.TempDir()
	// Docker refuses to remove a network that it does not have.
	dockerScript(t, `echo "$@" >> `+dir+`/args
if [ "$3 $4" = "network rm" ]; then exit 1; fi
if [ "$3" = container ]; then shift 6; for name; do echo running 0 2025-01-01T00:00:00Z none; done; fi`)
	const remove = "network rm arx-s12_default\n"
	s := Spec{ID: 12, Network: 9, Slug: "web", Kind: "image", Source: "nginx"}
	if err := Up(t.Context(), "/run/docker.sock", s, io.Discard); err != nil {
		t.Fatalf("a deployment without the old network: %v, want no failure", err)
	}
	args := got(t, dir, "args")
	if up := strings.Index(args, " up "); up < 0 || !strings.Contains(args[up:], remove) {
		t.Errorf("Docker got %q, want the removal after the container moved", args)
	}
	// The other containers of a stack talk to the main one on that network.
	if err := os.Remove(filepath.Join(dir, "args")); err != nil {
		t.Fatal(err)
	}
	s.Kind, s.Source = "compose", stack
	if err := Up(t.Context(), "/run/docker.sock", s, io.Discard); err != nil {
		t.Fatal(err)
	}
	if args := got(t, dir, "args"); !strings.Contains(args, " up ") || strings.Contains(args, remove) {
		t.Errorf("Docker got %q for a stack with two containers, want its network kept", args)
	}
}
