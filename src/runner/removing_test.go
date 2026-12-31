package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"arx/src/catalog"
)

// A service stays in the state Deleting when Docker refuses its removal. The
// pages must tell this from a removal that runs now.
func TestRemovingTellsThatARemovalRuns(t *testing.T) {
	r, web := start(t)
	ctx := t.Context()
	setState(t, r, web, "Deployed")
	docker(t, "exit 1")
	if err := r.Remove(ctx, web); !errors.Is(err, ErrDocker) {
		t.Fatalf("removal: %v, want ErrDocker", err)
	}
	if got := state(t, r, web); got != "Deleting" || r.Removing(web) {
		t.Fatalf("state = %s, a removal runs: %v, want Deleting with no work", got, r.Removing(web))
	}

	// Each file lets one Docker continue. Two removals of the same service
	// run: a second click, for example.
	dir := t.TempDir()
	gate, started := filepath.Join(dir, "gate"), filepath.Join(dir, "started")
	docker(t, `echo started >> `+started+`; until rm `+gate+` 2>/dev/null || ! kill -0 $PPID 2>/dev/null; do sleep 0.01; done`)
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- r.Remove(context.Background(), web) }()
	}
	for end := time.Now().Add(patience); ; time.Sleep(time.Millisecond) {
		if lines, _ := os.ReadFile(started); strings.Count(string(lines), "\n") == 2 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("Docker did not start two times")
		}
	}
	if !r.Removing(web) || r.Removing(web+1) {
		t.Errorf("a removal runs: %v, and one of another service: %v, want only the first", r.Removing(web), r.Removing(web+1))
	}
	// The first removal ends: the other one still works.
	first := pass(t, gate, done)
	if !r.Removing(web) {
		t.Error("no removal runs after the end of one of two")
	}
	second := pass(t, gate, done)
	if r.Removing(web) {
		t.Error("a removal runs after the end of all")
	}
	// One of them took the service away, the other one found nothing.
	if (first == nil) == (second == nil) || !errors.Is(errors.Join(first, second), catalog.ErrRefused) {
		t.Errorf("removals: %v and %v, want one that worked and one refusal", first, second)
	}
}

// pass lets one Docker continue and returns the result of its removal.
func pass(t *testing.T, gate string, done chan error) error {
	t.Helper()
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		return err
	case <-time.After(patience):
		t.Fatal("the removal did not end")
		return nil
	}
}
