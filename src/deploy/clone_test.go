package deploy

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const token = "ghs_never-show-this-token"

// private returns a Git service that needs the token, and the folder of arx
// for its code. The folder is not there before the first build.
func private(t *testing.T) Spec {
	return Spec{ID: 7, Network: 9, Slug: "app", Kind: "git", Source: "https://github.com/example/demo", Branch: "release/1.2", Token: token, Dir: filepath.Join(t.TempDir(), "source")}
}

// wantNoCode checks that no code of the repository stays on the server.
func wantNoCode(t *testing.T, s Spec) {
	t.Helper()
	if left, err := os.ReadDir(s.Dir); err != nil || len(left) != 0 {
		t.Errorf("the code stays on the server: %v, %v", left, err)
	}
}

// fakeTools puts shell scripts with the names git and docker first in PATH.
// Each one writes what it gets to a file with its name in the folder that
// fakeTools returns: the arguments, a line "--", then the environment. The
// folder that Git must fill is in $dest, and the one that Docker builds in
// $build.
func fakeTools(t *testing.T, git, docker string) (record string) {
	t.Helper()
	record = t.TempDir()
	fakeDocker(t, `{ echo "$@"; echo --; env; echo --; cat; } > `+record+`/docker
build=$(sed -n 's/.*"build":"\([^"]*\)".*/\1/p' `+record+`/docker)
`+docker)
	script := `{ echo "$@"; echo --; env; } > ` + record + `/git
for dest; do :; done
` + git
	if err := os.WriteFile(filepath.Join(os.Getenv("PATH"), "git"), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return record
}

// got returns what a fake tool wrote, or nothing when it did not run.
func got(t *testing.T, record, tool string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(record, tool))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// The real Git, which the start of the tests finds: a test then hides it
// behind a fake one. A script names it with its folder, so a script never
// finds itself.
var gitPath, _ = exec.LookPath("git")

// realGit returns a script for fakeTools that runs the real Git. arx lets
// Git speak only HTTPS: the script tells Git the certificate of server, and
// all the local servers of the tests have the same one.
func realGit(t *testing.T, server *httptest.Server) (script, certificate string) {
	t.Helper()
	certificate = filepath.Join(t.TempDir(), "certificate")
	if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	return "export GIT_SSL_CAINFO=" + certificate + "\nexec " + gitPath + ` "$@"`, certificate
}

// repository makes a real repository with a Dockerfile in the folder app.git
// of a new folder, and returns the new folder. The repository names a
// submodule at the address submodule.
func repository(t *testing.T, submodule string) (root string) {
	t.Helper()
	root = t.TempDir()
	dir := filepath.Join(root, "app.git")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"Dockerfile":  "FROM scratch\n",
		".gitmodules": "[submodule \"lib\"]\n\tpath = lib\n\turl = " + submodule + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "."},
		// The place of the submodule, at a commit that no one has.
		{"update-index", "--add", "--cacheinfo", "160000," + strings.Repeat("1", 40) + ",lib"},
		{"-c", "user.name=local", "-c", "user.email=test@example.invalid", "commit", "-qm", "attack"},
	} {
		cmd := exec.Command(gitPath, args...)
		cmd.Dir = dir
		cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "PATH=/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return root
}

// local deploys s from the address of a server of the test: arx itself
// accepts only an address of GitHub or GitLab.
func local(t *testing.T, s Spec, address string) (string, error) {
	t.Helper()
	p, err := s.project()
	if err != nil {
		t.Fatal(err)
	}
	app := p.Services[p.main]
	app.Build = address
	p.Services[p.main] = app
	var out strings.Builder
	err = p.up(t.Context(), "/run/docker.sock", s.ID, s.Token, s.Dir, &out)
	return out.String(), err
}

// A public repository and a private one go the same way: only the token is
// not the same.
func TestSource(t *testing.T) {
	t.Setenv("ARX_BUILD_POLICY", "trusted")
	for _, secret := range []string{"", token} {
		record := fakeTools(t, `stat -c "%a %U" "$dest" "$dest/.."; mkdir "$dest/.git"; echo FROM scratch > "$dest/Dockerfile"; ln -s Dockerfile "$dest/link"`, `ls -A "$build"`)
		var out strings.Builder
		s := private(t)
		s.Token = secret
		if err := Up(t.Context(), "/run/docker.sock", s, &out); err != nil {
			t.Fatal(err)
		}
		args, env, _ := strings.Cut(got(t, record, "git"), "\n--\n")
		dir := args[strings.LastIndex(args, " ")+1:]
		// The code goes to a new folder in the folder of arx, on the disk: the
		// temporary folder is memory on some distributions. Git follows no
		// redirect: the new address can be a service that only the server
		// reaches, and Git would send the token to it.
		if want := "-c http.followRedirects=false clone --depth 1 --no-tags --branch=release/1.2 -- https://github.com/example/demo.git " + dir; args != want || filepath.Dir(dir) != s.Dir {
			t.Errorf("git got the arguments %q, want %q with a folder in %s", args, want, s.Dir)
		}
		// Git has no settings of the server or of a user, asks no question, and
		// speaks only HTTPS.
		want := []string{
			"GIT_ALLOW_PROTOCOL=https",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
			"PATH=/usr/local/bin:/usr/bin:/bin",
		}
		// Only Git has the token, and only in its environment: every user of the
		// server can read the arguments of a process.
		header := "GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
		if secret != "" {
			want = append(want, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.https://github.com/example/demo.git.extraHeader", header)
			slices.Sort(want)
		}
		// The shell of the fake adds its own variables.
		lines := slices.DeleteFunc(strings.Split(strings.TrimSpace(env), "\n"), func(line string) bool {
			name, _, _ := strings.Cut(line, "=")
			return slices.Contains([]string{"PWD", "OLDPWD", "SHLVL", "_"}, name)
		})
		slices.Sort(lines)
		if !slices.Equal(lines, want) {
			t.Errorf("git got the environment:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
		}
		// Docker builds the folder, and gets no address: the files of the
		// repository without the folder of Git. Only arx can read the two
		// folders.
		me, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		if docker := got(t, record, "docker"); !strings.Contains(docker, `"build":"`+dir+`"`) || strings.Contains(docker, "github.com") || out.String() != "700 "+me.Username+"\n700 "+me.Username+"\nDockerfile\nlink\n" {
			t.Errorf("Docker did not build the code:\n%s\noutput: %q", docker, out.String())
		}
		// Buildx runs Git in the folder that it builds, and Git obeys the settings
		// that it finds there: a repository can have a Git repository at its top.
		if !strings.Contains(got(t, record, "docker"), "\nBUILDX_GIT_INFO=false\n") {
			t.Error("the Docker CLI can run Git in the code of the repository")
		}
		for _, form := range []string{token, header[len("GIT_CONFIG_VALUE_0=Authorization: Basic "):]} {
			if strings.Contains(args+got(t, record, "docker")+out.String(), form) {
				t.Error("the token left the environment of Git")
			}
		}
		wantNoCode(t, s)
	}
}

// Most services have no branch, and many have settings: Docker gets the
// project of arx, with the folder in the place of the address.
func TestSourceKeepsTheSettings(t *testing.T) {
	s := private(t)
	s.Branch, s.Env, s.Volumes, s.Ports, s.CPUs, s.Memory = "", "KEY=value", "data:/data\ncache:/cache", "8080:80", "0.5", "64"
	record := fakeTools(t, `echo FROM scratch > "$dest/Dockerfile"`, "")
	if err := Up(t.Context(), "/run/docker.sock", s, nil); err != nil {
		t.Fatal(err)
	}
	git, _, _ := strings.Cut(got(t, record, "git"), "\n--\n")
	dir := git[strings.LastIndex(git, " ")+1:]
	// Without a branch, Git gets the default one.
	if args := "-c http.followRedirects=false clone --depth 1 --no-tags -- https://github.com/example/demo.git " + dir; git != args {
		t.Errorf("git got the arguments %q, want %q", git, args)
	}
	p, err := s.project()
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	docker := got(t, record, "docker")
	docker = docker[strings.LastIndex(docker, "\n--\n")+len("\n--\n"):]
	if !strings.Contains(docker, `"volumes":{"cache":{},"data":{}}`) || docker != strings.Replace(string(want), `"build":"https://github.com/example/demo.git"`, `"build":"`+dir+`"`, 1) {
		t.Errorf("Docker got the project:\n%s\nwant the one of arx with the folder %s:\n%s", docker, dir, want)
	}
}

// A repository names its submodules, and an address for each one. Git on
// the server reaches the services that only the server reaches: arx gets no
// submodule, and Docker gets a folder, so BuildKit gets none too.
func TestSourceGetsNoSubmodule(t *testing.T) {
	var asked atomic.Int32
	internal := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.NotFound(w, r)
	}))
	defer internal.Close()
	root := repository(t, internal.URL+"/internal.git")
	// The server gives the repository as GitHub does.
	server := httptest.NewTLSServer(&cgi.Handler{Path: gitPath, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + root, "PATH=/usr/bin:/bin"}})
	defer server.Close()
	git, certificate := realGit(t, server)
	// The attack is real: Git asks the address when it gets the submodules,
	// as BuildKit does with the address of a repository.
	control := exec.Command(gitPath, "clone", "-q", "--recurse-submodules", server.URL+"/app.git", filepath.Join(t.TempDir(), "copy"))
	control.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_SSL_CAINFO=" + certificate, "PATH=/usr/bin:/bin"}
	if out, _ := control.CombinedOutput(); asked.Swap(0) == 0 {
		t.Fatalf("Git asked nothing of the address of the submodule:\n%s", out)
	}
	for _, secret := range []string{"", token} {
		record := fakeTools(t, git, `ls -A "$build"`)
		s := private(t)
		s.Branch, s.Token = "", secret
		out, err := local(t, s, server.URL+"/app.git")
		if err != nil || asked.Load() != 0 {
			t.Errorf("token %t: %v, the address of the submodule got %d requests:\n%s", secret != "", err, asked.Load(), out)
		}
		// Docker gets the folder with the place of the submodule, empty, and no
		// address: BuildKit has nothing to get.
		if docker := got(t, record, "docker"); !strings.Contains(docker, `"build":"`+s.Dir+`/`) || strings.Contains(docker, "https://") || !strings.HasSuffix(out, ".gitmodules\nDockerfile\nlib\n") {
			t.Errorf("token %t: Docker did not get the folder of the code:\n%s\noutput: %q", secret != "", docker, out)
		}
		wantNoCode(t, s)
		// The code goes away also when Docker fails after Git.
		fakeTools(t, git, "exit 1")
		if out, err := local(t, s, server.URL+"/app.git"); err == nil {
			t.Errorf("token %t: the build did not fail:\n%s", secret != "", out)
		}
		wantNoCode(t, s)
	}
}

// The server of a repository can answer with the address of another server,
// such as a service that only the server of arx reaches, or ask for a
// password. Git stops there, and its output tells why.
func TestSourceFollowsNoRedirectAndAsksNoPassword(t *testing.T) {
	var asked atomic.Int32
	internal := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.NotFound(w, r)
	}))
	defer internal.Close()
	git, _ := realGit(t, internal)
	for want, answer := range map[string]http.HandlerFunc{
		"The requested URL returned error: 302": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, internal.URL+r.URL.RequestURI(), http.StatusFound)
		},
		"terminal prompts disabled": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "no access", http.StatusUnauthorized)
		},
	} {
		server := httptest.NewTLSServer(answer)
		for _, secret := range []string{"", token} {
			record := fakeTools(t, git, "")
			s := private(t)
			s.Branch, s.Token = "", secret
			out, err := local(t, s, server.URL+"/app.git")
			if err == nil || asked.Load() != 0 || !strings.Contains(out, want) || got(t, record, "docker") != "" {
				t.Errorf("token %t: %v, the other server got %d requests, Docker ran: %t, want the output %q:\n%s", secret != "", err, asked.Load(), got(t, record, "docker") != "", want, out)
			}
			if strings.Contains(out+fmt.Sprint(err), token) {
				t.Errorf("the token is in the error or the output:\n%s", out)
			}
			wantNoCode(t, s)
		}
		server.Close()
	}
}

// A repository with a new name answers with a redirect. arx does not follow
// it, and the error of the deployment says what to do: also after a long
// output of Git, and only for a redirect.
func TestSourceWithANewAddress(t *testing.T) {
	const advice = "use the new address of the repository"
	var asked atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.NotFound(w, r)
	}))
	defer other.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/old.git/") {
			http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusMovedPermanently)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	git, _ := realGit(t, server)
	for _, secret := range []string{"", token} {
		record := fakeTools(t, git, "")
		s := private(t)
		s.Branch, s.Token = "", secret
		out, err := local(t, s, server.URL+"/old.git")
		if err == nil || !strings.Contains(err.Error(), advice) || asked.Load() != 0 || got(t, record, "docker") != "" {
			t.Errorf("token %t: %v, the new address got %d requests, Docker ran: %t, want the advice:\n%s", secret != "", err, asked.Load(), got(t, record, "docker") != "", out)
		}
		for _, secret := range []string{token, base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))} {
			if strings.Contains(out+fmt.Sprint(err), secret) {
				t.Errorf("the token is in the error or the output:\n%s", out)
			}
		}
		wantNoCode(t, s)
		// A repository that is not there has no new address.
		if out, err := local(t, s, server.URL+"/none.git"); err == nil || strings.Contains(err.Error(), advice) {
			t.Errorf("token %t: no repository: %v:\n%s", secret != "", err, out)
		}
	}
	// Git can say much before the reason: all of it reaches the page.
	const long = 100000
	fakeTools(t, `head -c `+strconv.Itoa(long)+` /dev/zero | tr '\0' x; echo "fatal: unable to access 'https://github.com/example/demo.git/': The requested URL returned error: 301" >&2; exit 128`, "")
	var out strings.Builder
	if err := Up(t.Context(), "/run/docker.sock", private(t), &out); err == nil || !strings.Contains(err.Error(), advice) || out.Len() < long {
		t.Errorf("a long output: %v, with %d bytes", err, out.Len())
	}
	// And the reason is there without a page.
	if err := Up(t.Context(), "/run/docker.sock", private(t), nil); err == nil || !strings.Contains(err.Error(), advice) {
		t.Errorf("no output: %v", err)
	}
}

// Git itself speaks only HTTPS, the one protocol of the addresses that arx
// accepts: also for an address that did not pass the check of arx.
func TestGitSpeaksOnlyHTTPS(t *testing.T) {
	var asked atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.NotFound(w, r)
	}))
	defer plain.Close()
	// Git can get this repository from the disk of the server.
	onDisk := filepath.Join(repository(t, "https://example.invalid/lib.git"), "app.git")
	for _, source := range []string{"file://" + onDisk, onDisk, plain.URL + "/app.git", "git://127.0.0.1:1/app.git"} {
		fakeTools(t, "exec "+gitPath+` "$@"`, "")
		dir := t.TempDir()
		var out strings.Builder
		err := clone(t.Context(), source, "", dir, &out)
		left, readErr := os.ReadDir(dir)
		if err == nil || !strings.Contains(out.String(), "not allowed") || len(left) != 0 || readErr != nil || asked.Load() != 0 {
			t.Errorf("%s: %v, Git got %d files and asked the server %d times, want a refusal of Git:\n%s", source, err, len(left), asked.Load(), &out)
		}
	}
}

// The Docker CLI reads some files of the folder on the server. A repository
// can make one of them a link to a file of the server, such as the key of arx:
// Buildx 0.39 prints a line of the target of Dockerfile.rego in its error.
func TestRefuseASourceThatReadsTheServer(t *testing.T) {
	target := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(target, []byte("the-key-of-arx"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, attack := range []string{
		`ln -s ` + target + ` "$dest/Dockerfile"`,
		`ln -s ` + target + ` "$dest/.dockerignore"`,
		`ln -s ` + target + ` "$dest/Dockerfile.rego"`,
		`ln -s ` + target + ` "$dest/Dockerfile.dockerignore"`,
		`ln -s ` + target + ` "$dest/dockerfile"`,
		`ln -s ` + target + ` "$dest/.DockerIgnore"`,
		`echo FROM scratch > "$dest/real"; ln -s real "$dest/Dockerfile"`,
		`mkfifo "$dest/Dockerfile"`,
	} {
		record := fakeTools(t, attack, "")
		var out strings.Builder
		s := private(t)
		err := Up(t.Context(), "/run/docker.sock", s, &out)
		if err == nil || !strings.Contains(err.Error(), "is not a regular file") || got(t, record, "docker") != "" {
			t.Errorf("%s: %v, Docker ran: %t, want a refusal", attack, err, got(t, record, "docker") != "")
		}
		wantNoCode(t, s)
	}
	// A link with another name stays in the folder: Docker does not follow it.
	record := fakeTools(t, `echo FROM scratch > "$dest/Dockerfile"; ln -s `+target+` "$dest/README"; mkdir "$dest/sub"; ln -s `+target+` "$dest/sub/Dockerfile"`, "")
	if err := Up(t.Context(), "/run/docker.sock", private(t), nil); err != nil || got(t, record, "docker") == "" {
		t.Errorf("a link with another name: %v", err)
	}
	// A folder is not a link: Docker 29 with Buildx 0.39 reads nothing
	// through a folder with one of these names, also not a link in it.
	for _, folder := range []string{"dockerfiles", "Dockerfile.d", "dockerfile-templates", "Dockerfile.rego", ".dockerignore", "Dockerfile.dockerignore", "Dockerfile"} {
		record := fakeTools(t, `mkdir "$dest/`+folder+`"; ln -s `+target+` "$dest/`+folder+`/Dockerfile"`, "")
		if err := Up(t.Context(), "/run/docker.sock", private(t), nil); err != nil || got(t, record, "docker") == "" {
			t.Errorf("a folder with the name %s: %v, Docker ran: %t", folder, err, got(t, record, "docker") != "")
		}
	}
}

// Buildx loads the file with the name of the Dockerfile and ".rego" from the
// folder that it builds, and runs it as a policy of the build: a program of
// the repository, on the server and as the user of arx. Buildx has a switch
// for it, but Compose does not pass it.
func TestRefuseASourceWithAPolicy(t *testing.T) {
	for _, name := range []string{"Dockerfile.rego", "dockerfile.rego"} {
		record := fakeTools(t, `echo FROM scratch > "$dest/Dockerfile"; echo "package docker" > "$dest/`+name+`"`, "")
		s := private(t)
		err := Up(t.Context(), "/run/docker.sock", s, nil)
		if err == nil || !strings.Contains(err.Error(), `"`+name+`" in the repository is a policy`) || got(t, record, "docker") != "" {
			t.Errorf("%s: %v, Docker ran: %t, want a refusal", name, err, got(t, record, "docker") != "")
		}
		wantNoCode(t, s)
	}
	// Buildx loads no policy with another name, and none from another folder.
	record := fakeTools(t, `echo FROM scratch > "$dest/Dockerfile"; echo "package docker" > "$dest/policy.rego"; mkdir "$dest/sub"; echo "package docker" > "$dest/sub/Dockerfile.rego"`, "")
	if err := Up(t.Context(), "/run/docker.sock", private(t), nil); err != nil || got(t, record, "docker") == "" {
		t.Errorf("a policy with another name: %v", err)
	}
}

// Buildx runs Git in the folder that it builds. Git takes a folder for a
// repository when it has HEAD, a file or a link, and then obeys the settings
// in the folder: they can name a program that Git runs on the server.
// Without HEAD at the top, Git finds no repository in the code.
func TestRefuseASourceThatIsAFolderOfGit(t *testing.T) {
	for _, attack := range []string{
		`echo "ref: refs/heads/main" > "$dest/HEAD"`,
		`echo 1111111111111111111111111111111111111111 > "$dest/HEAD"`,
		`ln -s refs/heads/main "$dest/HEAD"`,
	} {
		record := fakeTools(t, attack+`; mkdir "$dest/objects" "$dest/refs"; echo FROM scratch > "$dest/Dockerfile"`, "")
		s := private(t)
		err := Up(t.Context(), "/run/docker.sock", s, nil)
		if err == nil || !strings.Contains(err.Error(), `"HEAD" at the top of the repository is not a folder`) || got(t, record, "docker") != "" {
			t.Errorf("%s: %v, Docker ran: %t, want a refusal", attack, err, got(t, record, "docker") != "")
		}
		wantNoCode(t, s)
	}
	// Git looks for this one name, at the top: a folder with the name, the
	// name in small letters and the name in another folder make no repository.
	for _, fine := range []string{`mkdir "$dest/HEAD"`, `echo "ref: refs/heads/main" > "$dest/head"`, `mkdir "$dest/sub"; echo "ref: refs/heads/main" > "$dest/sub/HEAD"`} {
		record := fakeTools(t, fine+`; mkdir "$dest/objects" "$dest/refs"; echo FROM scratch > "$dest/Dockerfile"`, "")
		if err := Up(t.Context(), "/run/docker.sock", private(t), nil); err != nil || got(t, record, "docker") == "" {
			t.Errorf("%s: %v, Docker ran: %t", fine, err, got(t, record, "docker") != "")
		}
	}
}

func TestPrivateSourceFailure(t *testing.T) {
	for _, git := range []string{
		// GitHub refuses the token.
		`echo "fatal: no access"; echo FROM scratch > "$dest/Dockerfile"; exit 128`,
		// Docker must not build the folder of another program.
		`rmdir "$dest"`,
	} {
		record := fakeTools(t, git, "")
		var out strings.Builder
		s := private(t)
		err := Up(t.Context(), "/run/docker.sock", s, &out)
		if err == nil || got(t, record, "docker") != "" {
			t.Errorf("%s: %v, Docker ran: %t, want a failure before Docker", git, err, got(t, record, "docker") != "")
		}
		if strings.Contains(err.Error()+out.String(), token) {
			t.Errorf("%s: the token is in the error or the output", git)
		}
		wantNoCode(t, s)
	}
	// No folder for the code: arx never uses another one.
	record := fakeTools(t, "", "")
	file := filepath.Join(record, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"", filepath.Join(file, "source")} {
		s := private(t)
		s.Dir = dir
		if err := Up(t.Context(), "/run/docker.sock", s, nil); err == nil || got(t, record, "docker") != "" {
			t.Errorf("folder %q: %v, want a failure before Docker", dir, err)
		}
	}
}

// Only a Git source has code to get: for the other ones Git does not run,
// and Docker gets no token.
func TestOnlyAGitSourceUsesGit(t *testing.T) {
	t.Setenv("ARX_BUILD_POLICY", "images")
	for _, s := range []Spec{
		{ID: 7, Network: 9, Slug: "web", Kind: "image", Source: "nginx", Token: token},
		{ID: 7, Network: 9, Slug: "web", Kind: "compose", Source: "services:\n  app:\n    image: nginx", Token: token},
	} {
		record := fakeTools(t, "", "")
		if err := Up(t.Context(), "/run/docker.sock", s, nil); err != nil {
			t.Fatal(err)
		}
		if docker := got(t, record, "docker"); got(t, record, "git") != "" || docker == "" || strings.Contains(docker, token) {
			t.Errorf("%s: Git ran: %t, Docker got:\n%s", s.Kind, got(t, record, "git") != "", docker)
		}
	}
}

// The limit is for the two steps together, and the words are the same.
func TestSlowPrivateSource(t *testing.T) {
	record := fakeTools(t, "sleep 60", "")
	limit = 100 * time.Millisecond
	t.Cleanup(func() { limit = 10 * time.Minute })
	s := private(t)
	if err := Up(t.Context(), "/run/docker.sock", s, nil); err != errSlow || got(t, record, "docker") != "" {
		t.Errorf("slow download: %v, want the limit in plain words and no build", err)
	}
	wantNoCode(t, s)
}

// Git starts helpers, and they have the token too. One that lives longer
// than Git ends with it: nothing of the download stays after the limit.
func TestSlowPrivateSourceEndsTheHelpersOfGit(t *testing.T) {
	child := filepath.Join(t.TempDir(), "child")
	fakeTools(t, `sleep 20 & echo $! > `+child+`; wait`, "")
	limit = 200 * time.Millisecond
	t.Cleanup(func() { limit = 10 * time.Minute })
	// With a writer, the end of the command waits for all that write to it.
	var out strings.Builder
	start := time.Now()
	if err := Up(t.Context(), "/run/docker.sock", private(t), &out); err != errSlow || time.Since(start) > 10*time.Second {
		t.Errorf("slow helper: %v after %v, want the limit in plain words", err, time.Since(start).Round(time.Second))
	}
	data, err := os.ReadFile(child)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	// The server removes the process a moment after its end.
	for range 50 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Error("the helper of Git still runs")
}

func TestImagesOnlyRefusesGitBeforeClone(t *testing.T) {
	for _, policy := range []string{"images", "typo", ""} {
		t.Setenv("ARX_BUILD_POLICY", policy)
		s := private(t)
		s.Dir = "/dev/null/build"
		err := Up(t.Context(), "/missing.sock", s, nil)
		if err == nil || !strings.Contains(err.Error(), "ARX_BUILD_POLICY") {
			t.Fatalf("policy %q: %v", policy, err)
		}
	}
}
