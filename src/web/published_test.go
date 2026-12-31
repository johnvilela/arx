package web

import (
	"strings"
	"testing"
)

// The page of the service says if visitors reach the domain: the proxy has
// its route only after a deployment.
func TestServicePageSaysIfTheDomainIsPublic(t *testing.T) {
	s := shop(t)
	const (
		public = `<p>The domain is public: <a href="https://shop.example.com">https://shop.example.com</a></p>`
		off    = "<p>The domain <code>shop.example.com</code> is not public."
		deploy = off + " A deployment makes it public.</p>"
	)
	for _, test := range []struct{ update, want string }{
		{"SELECT 1", ""}, // A service without a domain.
		{"UPDATE services SET domain='shop.example.com'", deploy},
		{"UPDATE services SET published=1, state='Deployed'", public},
		// A save of another domain or port takes the route away.
		{"UPDATE services SET published=0, state='Changed'", deploy},
		// A service in deletion takes no deployment.
		{"UPDATE services SET state='Deleting'", off + "</p>"},
	} {
		if _, err := s.db.Exec(test.update); err != nil {
			t.Fatal(err)
		}
		code, body := s.get("/services/1")
		if code != 200 {
			t.Fatalf("%s: GET /services/1 = %d", test.update, code)
		}
		for _, line := range []string{public, deploy, off + "</p>"} {
			if has := strings.Contains(body, line); has != (line == test.want) {
				t.Errorf("after %q, the page has %q: %v\n%s", test.update, line, has, body)
			}
		}
	}
	// The form refuses such a name. If the database has one, it stays text.
	for _, published := range []int{0, 1} {
		if _, err := s.db.Exec(`UPDATE services SET state='Deployed', published=?, domain='x"><script>alert(1)</script>'`, published); err != nil {
			t.Fatal(err)
		}
		if _, body := s.get("/services/1"); !strings.Contains(body, "The domain") || strings.Contains(body, "<script>alert") || strings.Contains(body, `x">`) {
			t.Errorf("published %d: the page has the name as HTML:\n%s", published, body)
		}
	}
}
