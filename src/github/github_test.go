package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const token = "github_pat_supersecret"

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

func TestUser(t *testing.T) {
	fake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.String() != "/user" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("request = %s %s with %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		if r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") == "" {
			t.Errorf("headers = %v, want the JSON and the version of the API", r.Header)
		}
		if body, _ := io.ReadAll(r.Body); len(body) != 0 {
			t.Errorf("a question has the body %q", body)
		}
		w.Write([]byte(`{"login":"octocat","id":1}`))
	})
	if login, err := User(t.Context(), token); login != "octocat" || err != nil {
		t.Errorf("user = %q, %v", login, err)
	}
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

func TestRedirectDoesNotGetTheToken(t *testing.T) {
	// The other server must get no request: a redirect can also repeat a body.
	var reached atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		w.Write([]byte(`{"login":"octocat","id":42}`))
	}))
	defer other.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		fake(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/user", status)
		})
		login, err := User(t.Context(), token)
		safe(t, err)
		id, err := CreateHook(t.Context(), token, "org", "repo", hookURL, "supersecret")
		safe(t, err)
		safe(t, DeleteHook(t.Context(), token, "org", "repo", 7))
		if login != "" || id != 0 || reached.Load() {
			t.Errorf("%d: followed the redirect: user %q, webhook %d, request to the other server: %v", status, login, id, reached.Load())
		}
	}
}

func TestSlowServerDoesNotStopArx(t *testing.T) {
	defer func(old time.Duration) { client.Timeout = old }(client.Timeout)
	if client.Timeout <= 0 || client.Timeout > 30*time.Second {
		t.Errorf("timeout = %v, want less than the one of a page", client.Timeout)
	}
	client.Timeout = 50 * time.Millisecond
	// The headers come, the rest does not.
	fake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"login":`))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
		w.Write([]byte(`"octocat"}`))
	})
	start := time.Now()
	login, err := User(t.Context(), token)
	safe(t, err)
	if login != "" || time.Since(start) > time.Second {
		t.Errorf("user = %q after %v", login, time.Since(start))
	}
}

func TestHugeAnswerIsNotRead(t *testing.T) {
	fake(t, func(w http.ResponseWriter, r *http.Request) {
		// Valid JSON with 16 MiB before the login.
		w.Write([]byte(`{"sensitive":"`))
		for range 256 {
			w.Write(bytes.Repeat([]byte("x"), 1<<16))
		}
		w.Write([]byte(`","login":"octocat"}`))
	})
	login, err := User(t.Context(), token)
	safe(t, err)
	if login != "" {
		t.Errorf("user = %q from a huge answer", login)
	}
}

func TestAnswerWithoutAUser(t *testing.T) {
	for _, answer := range []string{"", "sensitive", `{"login":`, `{"login":5}`, `{"login":""}`, `{}`, `[]`, `null`} {
		fake(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(answer)) })
		login, err := User(t.Context(), token)
		safe(t, err)
		if login != "" {
			t.Errorf("%q: user = %q", answer, login)
		}
	}
}

func TestRefusedToken(t *testing.T) {
	for status, refused := range map[int]bool{401: true, 403: true, 404: true, 202: false, 422: false, 429: false, 500: false} {
		fake(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			w.Write([]byte(`{"login":"octocat","id":7,"message":"sensitive"}`))
		})
		login, err := User(t.Context(), token)
		safe(t, err)
		if login != "" || errors.Is(err, ErrRefused) != refused {
			t.Errorf("%d: user = %q, %v, refused = %v", status, login, err, !refused)
		}
		id, err := CreateHook(t.Context(), token, "org", "repo", hookURL, "supersecret")
		safe(t, err)
		if id != 0 || errors.Is(err, ErrRefused) != refused {
			t.Errorf("%d: webhook = %d, %v, refused = %v", status, id, err, !refused)
		}
	}
}

const hookURL = "https://arx.example.com/hooks/7"

func TestCreateHook(t *testing.T) {
	fake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.String() != "/repos/my-org/my_repo.go/hooks" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("request = %s %s with %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		var hook struct {
			Name   string
			Active bool
			Events []string
			Config struct{ URL, Content_type, Secret string }
		}
		if err := json.NewDecoder(r.Body).Decode(&hook); err != nil || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("body: %v, type %q", err, r.Header.Get("Content-Type"))
		}
		if hook.Name != "web" || !hook.Active || !slices.Equal(hook.Events, []string{"push"}) {
			t.Errorf("hook = %+v, want an active one for push", hook)
		}
		if hook.Config.URL != hookURL || hook.Config.Content_type != "json" || hook.Config.Secret != "supersecret" {
			t.Errorf("config = %+v", hook.Config)
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"type":"Repository","id":12345678,"name":"web"}`))
	})
	if id, err := CreateHook(t.Context(), token, "my-org", "my_repo.go", hookURL, "supersecret"); id != 12345678 || err != nil {
		t.Errorf("hook = %d, %v", id, err)
	}
}

// A name from a request must not choose another path of the API.
func TestNamesCannotChangeThePath(t *testing.T) {
	fake(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("GitHub got %s %s", r.Method, r.RequestURI)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":1}`))
	})
	for _, name := range []string{"", ".", "..", "a/b", "a/../b", "../../user", "a?b", "a#b", "a%2Fb", "a b", "a\nb", "a\n", "a\\b", "a@b", "a:b", ".hidden", "-a"} {
		for _, names := range [][2]string{{name, "repo"}, {"org", name}} {
			if id, err := CreateHook(t.Context(), token, names[0], names[1], hookURL, "supersecret"); id != 0 || err == nil {
				t.Errorf("%q: made the webhook %d, %v", names, id, err)
			}
			if DeleteHook(t.Context(), token, names[0], names[1], 7) == nil {
				t.Errorf("%q: removed a webhook", names)
			}
		}
	}
	// A dot is only for a repository.
	if id, err := CreateHook(t.Context(), token, "my.org", "repo", hookURL, "supersecret"); id != 0 || err == nil {
		t.Errorf("made the webhook %d for an owner with a dot, %v", id, err)
	}
}

func TestAnswerWithoutAHook(t *testing.T) {
	for _, answer := range []string{"", "sensitive", `{"id":`, `{"id":"7"}`, `{"id":0}`, `{"id":-7}`, `{"id":7.5}`, `{"id":12345678901234567890}`, `{}`, `[]`, `null`} {
		fake(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(answer))
		})
		id, err := CreateHook(t.Context(), token, "org", "repo", hookURL, "supersecret")
		safe(t, err)
		if id != 0 {
			t.Errorf("%q: webhook = %d", answer, id)
		}
	}
}

func TestDeleteHook(t *testing.T) {
	// A webhook that is not there is already removed.
	for status, want := range map[int]error{204: nil, 404: nil, 401: ErrRefused, 403: ErrRefused} {
		fake(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "DELETE" || r.URL.String() != "/repos/my-org/my_repo.go/hooks/12345678" || r.Header.Get("Authorization") != "Bearer "+token {
				t.Errorf("request = %s %s with %q", r.Method, r.URL, r.Header.Get("Authorization"))
			}
			w.WriteHeader(status)
		})
		if err := DeleteHook(t.Context(), token, "my-org", "my_repo.go", 12345678); err != want {
			t.Errorf("%d: %v, want %v", status, err, want)
		}
	}
	fake(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "sensitive", http.StatusInternalServerError)
	})
	safe(t, DeleteHook(t.Context(), token, "org", "repo", 7))
}

// A new line in a header starts another header.
func TestTokenCannotAddAHeader(t *testing.T) {
	fake(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("GitHub got %s %s with %q", r.Method, r.RequestURI, r.Header)
		w.Write([]byte(`{"login":"octocat"}`))
	})
	for _, bad := range []string{"supersecret\r\nX-Evil: 1", "supersecret\nX-Evil: 1", "supersecret\x00"} {
		login, err := User(t.Context(), bad)
		safe(t, err)
		if login != "" {
			t.Errorf("%q: user = %q", bad, login)
		}
	}
}
