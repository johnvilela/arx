package github

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fake puts a local server in the place of GitHub.
func fake(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	old := API
	API = server.URL
	t.Cleanup(func() {
		API = old
		server.Close()
	})
}

// safe fails when an error tells the token or the answer of the server.
func safe(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Error("want an error")
	} else if text := err.Error(); strings.Contains(text, "supersecret") || strings.Contains(text, "sensitive") || strings.Contains(text, "123456789") {
		t.Errorf("the error tells a secret: %v", err)
	}
}
