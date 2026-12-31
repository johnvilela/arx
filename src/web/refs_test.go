package web

import (
	"strings"
	"testing"

	"arx/src/catalog"
)

func TestServiceReferenceWarning(t *testing.T) {
	s := shop(t)
	ctx := t.Context()
	id, err := catalog.SaveService(ctx, s.db, catalog.Service{ProjectID: 1, Name: "My App", Kind: "image", Source: "nginx", Env: "X=$docker.web.TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	_, digest, err := catalog.Deployment(ctx, s.db, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE services SET resolved=? WHERE id=?", digest, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE services SET name='New' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	code, body := s.get("/services/2")
	if code != 200 || strings.Contains(body, "sensitive") {
		t.Fatal("unsafe reference page", code)
	}
	wantText(t, body, `id="references" data-live`, "$docker.my-app", "my-app.internal", "$docker.custom_db_url", "A referenced value changed")
}
