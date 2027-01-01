package runner

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"arx/src/catalog"
	"arx/src/github"
)

const repoToken = "ghs_never-show-this-token"

// The two forms of the token that a program can show.
var tokenForms = []string{repoToken, base64.StdEncoding.EncodeToString([]byte("x-access-token:" + repoToken))}

var appKey = sync.OnceValue(func() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
})

// connect gives arx a GitHub App, and a fake of GitHub where the App is
// installed on the repository acme/shop only. asked has the paths of the
// requests that the fake got.
func connect(t *testing.T, r *Runner) (asked *[]string) {
	t.Helper()
	asked = new([]string)
	var lock sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		lock.Lock()
		*asked = append(*asked, req.Method+" "+req.URL.Path)
		lock.Unlock()
		switch req.Method + " " + req.URL.Path {
		case "GET /repos/acme/shop/installation":
			w.Write([]byte(`{"id":5}`))
		case "POST /app/installations/5/access_tokens":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"token": repoToken, "permissions": map[string]string{"contents": "read", "metadata": "read"}, "repositories": []map[string]string{{"name": "shop"}}})
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)
	old := github.API
	github.API = server.URL
	t.Cleanup(func() { github.API = old })
	if _, err := r.db.Exec("INSERT INTO settings (name, value) VALUES ('github-app', '42'), ('github-slug', 'arx-test')"); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SetSecret(t.Context(), r.db, "github-key", appKey()); err != nil {
		t.Fatal(err)
	}
	return asked
}

// tools puts a fake Git and a fake Docker first in PATH: no test talks to
// the real GitHub. Git writes its arguments and its environment to the file
// that tools returns, and makes a Dockerfile. Docker prints the Compose file.
func tools(t *testing.T, script string) (git string) {
	t.Helper()
	docker(t, "cat; echo\n"+script)
	git = filepath.Join(t.TempDir(), "git")
	fake := "#!/bin/sh\n{ echo \"$@\"; env; } > " + git + "\nfor dest; do :; done\necho FROM scratch > \"$dest/Dockerfile\"\necho Cloning\n"
	if err := os.WriteFile(filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "git"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	return git
}

// source makes the service a Git service with this source.
func source(t *testing.T, r *Runner, service int64, source string) {
	t.Helper()
	if _, err := catalog.SaveService(t.Context(), r.db, catalog.Service{ID: service, ProjectID: 1, Name: "Web", Kind: "git", Source: source}); err != nil {
		t.Fatal(err)
	}
}

// deployed runs one deployment and returns its output and what Git got.
func deployed(t *testing.T, r *Runner, service int64, git string) (output, got string, job Job) {
	t.Helper()
	id, err := r.Add(t.Context(), service, "deploy", "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	output, job = follow(t, r, id)
	data, err := os.ReadFile(git)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, form := range tokenForms {
		if strings.Contains(output, form) {
			t.Errorf("the output shows the token:\n%s", output)
		}
	}
	return output, string(data), job
}

func TestRunGetsPrivateCodeWithATokenOfTheApp(t *testing.T) {
	r, web := start(t)
	asked := connect(t, r)
	git := tools(t, "")
	// A source can end with .git.
	source(t, r, web, "https://github.com/acme/shop.git")
	run(t, r)
	output, got, job := deployed(t, r, web, git)
	if job.State != "Done" || state(t, r, web) != "Deployed" {
		t.Errorf("job = %+v, state = %s:\n%s", job, state(t, r, web), output)
	}
	if !strings.Contains(got, "GIT_CONFIG_VALUE_0=Authorization: Basic "+tokenForms[1]+"\n") || !strings.Contains(got, " clone ") {
		t.Errorf("Git did not get the token of the App:\n%s", got)
	}
	// The code goes to the disk, next to the output of the jobs, and does not
	// stay there.
	arguments, _, _ := strings.Cut(got, "\n")
	folder := filepath.Join(r.dir, "source")
	if dest := arguments[strings.LastIndex(arguments, " ")+1:]; filepath.Dir(dest) != folder {
		t.Errorf("the code went to %s, want a folder in %s", dest, folder)
	}
	if left, err := os.ReadDir(folder); err != nil || len(left) != 0 {
		t.Errorf("the code stays on the server: %v, %v", left, err)
	}
	// Docker builds the folder with the code, and has no token.
	if !strings.Contains(output, `"build":"/`) || strings.Contains(output, "github.com") {
		t.Errorf("Docker did not build the code that Git got:\n%s", output)
	}
	if len(*asked) != 2 {
		t.Errorf("arx asked GitHub %v, want the two requests of a token", *asked)
	}
}

// Only a Git source on GitHub gets the token of GitHub: another server must
// never see it, and arx asks GitHub for nothing that it does not need. Git
// gets the code of every Git source, and only of a Git source.
func TestRunGivesTheTokenOnlyToGitHub(t *testing.T) {
	for _, s := range []catalog.Service{
		{Kind: "git", Source: "https://gitlab.com/acme/shop"},
		{Kind: "image", Source: "acme/shop"},
		{Kind: "compose", Source: "services:\n  app:\n    image: acme/shop"},
	} {
		r, web := start(t)
		asked := connect(t, r)
		// The build fails: arx has nothing to say about the App.
		git := tools(t, "exit 1")
		s.ID, s.ProjectID, s.Name = web, 1, "Web"
		if _, err := catalog.SaveService(t.Context(), r.db, s); err != nil {
			t.Fatal(err)
		}
		stop := run(t, r)
		output, got, job := deployed(t, r, web, git)
		if job.State != "Failed" || (got != "") != (s.Kind == "git") || strings.Contains(got, "Authorization") || len(*asked) != 0 || strings.Contains(output, "GitHub App") {
			t.Errorf("%s: job = %+v, arx asked GitHub %v, Git got:\n%s\n%s", s.Kind, job, *asked, got, output)
		}
		if s.Kind == "git" && (!strings.Contains(got, " https://gitlab.com/acme/shop.git ") || !strings.Contains(output, `"build":"/`) || strings.Contains(output, "gitlab.com")) {
			t.Errorf("Docker did not build the code that Git got:\n%s\n%s", got, output)
		}
		stop()
	}
}

// The App is not installed on every repository: a public one builds without
// a token. When the build fails, the output tells the admin what to do.
func TestRunBuildsWithoutATokenWhenTheAppCannotReadTheRepository(t *testing.T) {
	// The name is as in the source of the service.
	const advice = "The GitHub App of arx cannot read acme/other.git. Open the App on GitHub and choose this repository: https://github.com/apps/arx-test/installations/new\n"
	for script, want := range map[string]string{"": "Done", "echo no access; exit 1": "Failed"} {
		r, web := start(t)
		asked := connect(t, r)
		git := tools(t, script)
		source(t, r, web, "https://github.com/acme/other.git")
		stop := run(t, r)
		output, got, job := deployed(t, r, web, git)
		if job.State != want || !strings.Contains(got, " https://github.com/acme/other.git ") || strings.Contains(got, "Authorization") || !strings.Contains(output, `"build":"/`) {
			t.Errorf("job = %+v, want a %s build of the code that Git got without a token:\n%s\n%s", job, want, got, output)
		}
		if strings.HasSuffix(output, advice) != (want == "Failed") {
			t.Errorf("%s job: the output must end with the advice only after a failure:\n%s", want, output)
		}
		if len(*asked) != 1 {
			t.Errorf("arx asked GitHub %v, want one request", *asked)
		}
		stop()
	}
}

// A build that fails without a token says why arx had none. The reason has
// no secret.
func TestRunTellsWhyItHasNoToken(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks func(t *testing.T, r *Runner)
		want   string
	}{
		"GitHub fails": {func(t *testing.T, r *Runner) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				http.Error(w, "the secret answer of GitHub", http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)
			github.API = server.URL
		}, "exit status 1\nThe GitHub App of arx got no token for acme/shop: GitHub answered with the status 500\n"},
		// The admin has no token: the App has a key, and GitHub refuses it
		// when the App is gone.
		"GitHub refuses the key": {func(t *testing.T, r *Runner) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				http.Error(w, "the secret answer of GitHub", http.StatusUnauthorized)
			}))
			t.Cleanup(server.Close)
			github.API = server.URL
		}, "exit status 1\nGitHub refused the key of the App. When the App is no longer on GitHub, disconnect it on the home page of arx.\n"},
		"no settings": {func(t *testing.T, r *Runner) {
			if _, err := r.db.Exec("DROP TABLE settings"); err != nil {
				t.Fatal(err)
			}
		}, "exit status 1\nThe GitHub App of arx got no token for acme/shop: SQL logic error: no such table: settings (1)\n"},
		"no key": {func(t *testing.T, r *Runner) {
			// The service itself has no secret to read.
			if _, err := r.db.Exec("UPDATE services SET env=NULL"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(filepath.Dir(r.dir), "arx.db.key")); err != nil {
				t.Fatal(err)
			}
		}, "arx.db.key: no such file or directory\n"},
		// Without an App, arx asks nothing: the text of Docker alone does not
		// lead the admin to the App.
		"no App": {func(t *testing.T, r *Runner) {
			if _, err := r.db.Exec("DELETE FROM settings; DELETE FROM secrets"); err != nil {
				t.Fatal(err)
			}
		}, "no access\n\nexit status 1\narx is not connected to a GitHub App. For a private repository, connect one on the home page of arx.\n"},
	} {
		r, web := start(t)
		asked := connect(t, r)
		tc.breaks(t, r)
		git := tools(t, "echo no access; exit 1")
		source(t, r, web, "https://github.com/acme/shop")
		stop := run(t, r)
		output, got, job := deployed(t, r, web, git)
		if job.State != "Failed" || !strings.Contains(got, " https://github.com/acme/shop.git ") || strings.Contains(got, "Authorization") || !strings.Contains(output, `"build":"/`) {
			t.Errorf("%s: job = %+v, want a failed build of the code that Git got without a token:\n%s\n%s", name, job, got, output)
		}
		if !strings.HasSuffix(output, tc.want) || name == "no key" && !strings.Contains(output, "exit status 1\nThe GitHub App of arx got no token for acme/shop: ") || strings.Contains(output, "secret answer") || strings.Contains(output, "PRIVATE KEY") || strings.Contains(output, "refused the token") {
			t.Errorf("%s: the output must end with %q:\n%s", name, tc.want, output)
		}
		if len(*asked) != 0 {
			t.Errorf("%s: arx asked the first GitHub %v", name, *asked)
		}
		stop()
	}
}

// A public repository needs no App: a build that works tells nothing about
// one.
func TestRunBuildsAPublicRepositoryWithoutAnApp(t *testing.T) {
	r, web := start(t)
	git := tools(t, "")
	source(t, r, web, "https://github.com/acme/shop")
	stop := run(t, r)
	output, got, job := deployed(t, r, web, git)
	if job.State != "Done" || !strings.Contains(got, " https://github.com/acme/shop.git ") || strings.Contains(got, "Authorization") || strings.Contains(output, "GitHub App") {
		t.Errorf("job = %+v, want a build without a token and without a word about an App:\n%s\n%s", job, got, output)
	}
	stop()
}

// A crash or a power cut in the middle of a build leaves the code of a
// repository on the disk: the next start removes it.
func TestRunRemovesTheCodeThatACrashLeft(t *testing.T) {
	r, _ := start(t)
	left := filepath.Join(r.dir, "source", "123", "main.go")
	if err := os.MkdirAll(filepath.Dir(left), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(left, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.Run(ctx)
	if _, err := os.Stat(filepath.Join(r.dir, "source")); !os.IsNotExist(err) {
		t.Errorf("the code is still on the disk: %v", err)
	}
	// arx stays when it cannot remove the code: the log tells it.
	r, _ = start(t)
	if err := os.WriteFile(r.dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	r.Run(ctx)
	if !strings.Contains(logged.String(), "the code of an old build stays") {
		t.Errorf("the log has no reason: %q", &logged)
	}
}
