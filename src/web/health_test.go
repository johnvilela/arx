package web

import (
	"strings"
	"testing"

	"arx/src/catalog"
)

func TestServiceHealthPath(t *testing.T) {
	s := shop(t)
	saveService(t, s, 422, "1", "health_path", "/ready")
	for _, path := range []string{"https://example.org", "//example.org", "/x\r\ny", "/../admin", "/%2e", "/a?token=x", "/a#b", strings.Repeat("/a", 130)} {
		saveService(t, s, 422, "1", "ports", "8081:80", "health_path", path)
	}
	for _, path := range []string{"/", "/api/v1/ready", ""} {
		saveService(t, s, 303, "1", "ports", "8081:80", "health_path", path)
		_, body := s.get("/services/1")
		wantText(t, body, `name="health_path" value="`+path+`"`)
		service, err := catalog.Get(t.Context(), s.db, 1)
		if err != nil || service.Spec().HealthPath != path {
			t.Fatal("wrong path", err)
		}
	}
}
