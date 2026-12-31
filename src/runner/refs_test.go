package runner

import (
	"strings"
	"testing"

	"arx/src/catalog"
)

func TestBadReferenceFailsBeforeDocker(t *testing.T) {
	r, id := start(t)
	ctx := t.Context()
	app, err := catalog.Get(ctx, r.db, id)
	if err != nil {
		t.Fatal(err)
	}
	app.Env = "LINK=" + secret + "$docker.not-here"
	if _, err := catalog.SaveService(ctx, r.db, app); err != nil {
		t.Fatal(err)
	}
	job, err := r.Add(ctx, id, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	run(t, r)
	output, j := follow(t, r, job)
	if j.State != "Failed" || strings.Contains(output, secret) || !strings.Contains(output, "Check LINK in Web") {
		t.Fatalf("job = %s %q", j.State, output)
	}
}
