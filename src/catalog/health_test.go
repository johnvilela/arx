package catalog

import "testing"

func TestServiceHealthSettings(t *testing.T) {
	db, _ := database(t)
	s := service(t, db)
	for _, path := range []string{"//other", "http://other", "/..", "/a\r\nb"} {
		s.HealthPath = path
		_, err := SaveService(t.Context(), db, s)
		invalid(t, err)
	}
	s.HealthPath = "/ready"
	id, err := SaveService(t.Context(), db, s)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := Get(t.Context(), db, id)
	if err != nil || saved.Spec().HealthPath != "/ready" {
		t.Fatal("missing path", err)
	}
}
