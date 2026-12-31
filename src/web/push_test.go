package web

import (
	"strings"
	"testing"

	"arx/src/catalog"
)

// The settings of a Git service choose if a push deploys it.
func TestServiceFormHasDeployOnPush(t *testing.T) {
	s := newSite(t, ip)
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES ('Site')"); err != nil {
		t.Fatal(err)
	}
	const on, off = `<input type="checkbox" name="on_push" checked>`, `<input type="checkbox" name="on_push">`
	want := func(stored bool, box string) {
		t.Helper()
		service, err := catalog.Get(t.Context(), s.db, 1)
		_, page := s.get("/services/1")
		if err != nil || service.OnPush != stored || !strings.Contains(page, box) {
			t.Errorf("deploy on push = %v, %v, want %v and %q on the page:\n%s", service.OnPush, err, stored, box, page)
		}
	}
	// The form of a new service has it on, and shows it with the branch.
	_, list := s.get("/projects")
	wantText(t, list, `<label class="git">`+on+` Deploy on push</label>`)
	const kind, source = "git", "https://github.com/org/repo"
	saveService(t, s, 303, "0", "kind", kind, "source", source, "on_push", "on")
	want(true, on)
	// A box without a mark sends nothing.
	saveService(t, s, 303, "1", "kind", kind, "source", source)
	want(false, off)
	saveService(t, s, 303, "1", "kind", kind, "source", source, "on_push", "on")
	want(true, on)
}
