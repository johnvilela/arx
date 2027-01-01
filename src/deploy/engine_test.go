//go:build install

package deploy

import (
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Build a local scratch image. The test never pulls an external app or sends
// the test environment to a remote builder.
func TestEngine(t *testing.T) {
	const socket = "/var/run/docker.sock"
	id := rand.Int64N(1<<60) + 1
	project := "arx-s" + strconv.FormatInt(id, 10)
	tag := project + ":test"
	docker := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("docker", append([]string{"--host", "unix://" + socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	root := t.TempDir()
	dir := filepath.Join(root, "app.git")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"main.go": `package main
import ("fmt";"net";"os";"time";"os/signal";"syscall")
func main(){
 if len(os.Args)==3 && os.Args[1]=="lookup" {
  if hosts,err:=net.LookupHost(os.Args[2]);err==nil{fmt.Println(hosts[0])}
  return
 }
 if len(os.Args)>1 {
  secret,_:=os.ReadFile("/run/secrets/GIT_AUTH_TOKEN")
  os.WriteFile("/stolen",[]byte(fmt.Sprint(string(secret),os.Environ())),0644)
  return
 }
 println("hello from the app")
 if os.Getenv("TOKEN")=="a$HOME=b" {os.WriteFile("/data/probe",[]byte("ok"),0600)}
 done:=make(chan os.Signal,1);signal.Notify(done,syscall.SIGTERM);select{case <-done:case <-time.After(time.Hour):}
}`,
		"Dockerfile": "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.Command("go", "build", "-o", "app", "main.go")
	build.Dir = dir
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	docker("build", "-t", tag, dir)
	defer docker("image", "rm", tag)
	mainKey := "s" + strconv.FormatInt(id, 10)
	s := Spec{ID: id, Network: id, Slug: "primary", Kind: "image", Source: tag, Env: "TOKEN=a$HOME=b", Volumes: "data:/data", CPUs: "0.5", Memory: "64"}
	up := func() {
		t.Helper()
		p, err := s.project()
		if err != nil {
			t.Fatal(err)
		}
		// This private scratch image has no remote registry.
		for id, c := range p.Services {
			c.PullPolicy = "never"
			p.Services[id] = c
		}
		if err := p.up(t.Context(), socket, id, "", "", nil); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		if err := Down(t.Context(), socket, id); err != nil {
			t.Error(err)
		}
		if err := RemoveNetwork(t.Context(), socket, id); err != nil {
			t.Error(err)
		}
		docker("volume", "rm", project+"_data")
	}()
	up()
	if err := Down(t.Context(), socket, id); err != nil {
		t.Fatal(err)
	}
	list := func() string { return docker("ps", "-aq", "--filter", "label=com.docker.compose.project="+project) }
	if list() != "" {
		t.Fatal("container still present")
	}
	if docker("network", "ls", "-q", "--filter", "label=com.docker.compose.project="+project) != "" {
		t.Fatal("network still present: " + project + "_default")
	}
	// Down leaves a shared network. Removing it before a deploy is repairable.
	docker("network", "inspect", projectNetwork(id))
	if err := RemoveNetwork(t.Context(), socket, id); err != nil {
		t.Fatal(err)
	}
	s.Kind = "compose"
	s.Source = "services:\n  app:\n    image: " + tag + "\n  worker:\n    image: " + tag
	s.Env = ""
	up()
	if len(strings.Fields(list())) != 2 {
		t.Fatal("missing containers")
	}
	if got := docker("inspect", "--format", `{{.HostConfig.LogConfig.Type}} {{index .HostConfig.LogConfig.Config "max-size"}} {{index .HostConfig.LogConfig.Config "max-file"}}`, project+"-"+mainKey+"-1", project+"-worker-1"); got != "local 10m 3\nlocal 10m 3" {
		t.Errorf("log limits = %q", got)
	}
	if got := docker("inspect", "--format", "{{json .HostConfig.CapDrop}} {{json .HostConfig.CapAdd}} {{.HostConfig.Privileged}}", project+"-"+mainKey+"-1", project+"-worker-1"); got != strings.TrimSpace(strings.Repeat(`["CAP_MKNOD","CAP_NET_RAW"] null false`+"\n", 2)) {
		t.Errorf("capabilities = %q", got)
	}
	// Docker has the limits on the main container only, with no swap past the memory.
	if got := docker("inspect", "--format", "{{.HostConfig.NanoCpus}} {{.HostConfig.Memory}} {{.HostConfig.MemorySwap}}", project+"-"+mainKey+"-1", project+"-worker-1"); got != "500000000 67108864 67108864\n0 0 0" {
		t.Errorf("limits = %q", got)
	}

	// A peer can see the main container but no sidecar. Another
	// project's bridge cannot resolve the same name.
	other := rand.Int64N(1<<60) + 1
	if err := network(t.Context(), socket, other, false, nil); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := RemoveNetwork(t.Context(), socket, other); err != nil {
			t.Error(err)
		}
	}()
	lookup := func(netID int64, host string) string {
		return docker("run", "--rm", "--network", projectNetwork(netID), tag, "lookup", host)
	}
	if lookup(id, "primary.internal") == "" || lookup(id, "worker") != "" || lookup(id, "app") != "" || lookup(other, "primary.internal") != "" {
		t.Fatal("network aliases are not isolated")
	}
	// Stop, start and restart act on the containers that are there. The check
	// of the data that follows proves that the volume survives the three.
	running := func() int {
		return len(strings.Fields(docker("ps", "-q", "--filter", "label=com.docker.compose.project="+project)))
	}
	started := func() string {
		return docker(append([]string{"inspect", "--format", "{{.State.StartedAt}}"}, strings.Fields(list())...)...)
	}
	control := func(action string) {
		t.Helper()
		var out strings.Builder
		if err := Control(t.Context(), socket, id, action, &out); err != nil {
			t.Fatalf("%s: %v: %s", action, err, &out)
		}
	}
	control("stop")
	if running() != 0 || len(strings.Fields(list())) != 2 {
		t.Fatal("stop: the containers still run or are gone")
	}
	control("start")
	if running() != 2 {
		t.Fatal("start: the containers do not run")
	}
	before := started()
	control("restart")
	for _, at := range strings.Fields(started()) {
		if strings.Contains(before, at) {
			t.Fatal("restart: a container kept its start time")
		}
	}
	if running() != 2 {
		t.Fatal("restart: the containers do not run")
	}
	app := docker("ps", "-q", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service="+mainKey)
	dest := filepath.Join(t.TempDir(), "probe")
	docker("cp", app+":/data/probe", dest)
	if data, err := os.ReadFile(dest); err != nil || string(data) != "ok" {
		t.Fatal("data lost")
	}

	// A line of the app arrives. The end of the context stops Docker soon,
	// with the Compose plugin that it started.
	logs, stop := follow(t, socket, id)
	for {
		line, err := logs.ReadString('\n')
		if err != nil {
			t.Fatal("logs ended without the line of the app: ", err)
		}
		if strings.Contains(line, "hello from the app") {
			break
		}
	}
	// The app runs for an hour: without the stop, the logs continue. The
	// time is long, for a computer that has much other work.
	canceled := time.Now()
	stop()
	if time.Since(canceled) > 10*time.Second {
		t.Error("the logs were slow to stop")
	}
	commands, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, command := range commands {
		if data, _ := os.ReadFile(command); strings.Contains(string(data), project) {
			t.Errorf("the logs left a process: %q", data)
		}
	}

	// Serve a known, harmless Git repository over loopback to Git, with HTTPS:
	// arx lets Git speak nothing else. Production accepts only validated
	// GitHub or GitLab HTTPS URLs.
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(git, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + root, "GIT_CONFIG_NOSYSTEM=1", "PATH=/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	// The repository names a submodule at an address that only the server
	// reaches. BuildKit gets the submodules of the address of a repository,
	// in the network of the server: Docker must get a folder.
	var asked atomic.Int32
	internal := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.NotFound(w, r)
	}))
	defer internal.Close()
	if err := os.WriteFile(filepath.Join(dir, ".gitmodules"), []byte("[submodule \"lib\"]\n\tpath = lib\n\turl = "+internal.URL+"/internal.git\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("init", "-q")
	run("add", "app", "Dockerfile", ".gitmodules")
	run("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",lib")
	run("-c", "user.name=local", "-c", "user.email=test@example.invalid", "commit", "-qm", "local fixture")
	backend := &cgi.Handler{Path: git, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + root, "PATH=/usr/bin:/bin"}}
	var leaked atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		backend.ServeHTTP(w, r)
	}))
	defer server.Close()
	// Git must believe the certificate of these servers: arx finds a Git that
	// says it, and the real Docker, and nothing else.
	script, _ := realGit(t, server)
	tools := t.TempDir()
	if err := os.WriteFile(filepath.Join(tools, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	engine, err := exec.LookPath("docker")
	if err == nil {
		err = os.Symlink(engine, filepath.Join(tools, "docker"))
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools)
	// The folder of arx for the code.
	temporary := t.TempDir()
	// Only the address of the repository changes here: production adds the branch.
	wantRevision := func(branch, want string) {
		t.Helper()
		p, err := (Spec{ID: id, Network: id, Slug: "primary", Kind: "git", Source: "https://github.com/test/app", Branch: branch}).project()
		if err != nil {
			t.Fatal(err)
		}
		c := p.Services[mainKey]
		c.Build = strings.Replace(c.Build, "https://github.com/test/app.git", server.URL+"/app.git", 1)
		p.Services[mainKey] = c
		if err := p.up(t.Context(), socket, id, "", temporary, nil); err != nil {
			t.Fatal(err)
		}
		if got := docker("inspect", "--format", `{{index .Config.Labels "revision"}}`, list()); got != want {
			t.Errorf("branch %q has revision %q, want %q", branch, got, want)
		}
	}
	revise := func(label string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\nCOPY app /app\nLABEL revision="+label+"\nENTRYPOINT [\"/app\"]\n"), 0600); err != nil {
			t.Fatal(err)
		}
		run("-c", "user.name=local", "-c", "user.email=test@example.invalid", "commit", "-qam", label)
	}
	// The stack with the worker has a network of its own. The one container
	// that takes its place does not use it: Docker has few networks.
	docker("network", "inspect", project+"_default")
	wantRevision("", "")
	if left := docker("network", "ls", "--format", "{{.Name}}", "--filter", "label=com.docker.compose.project="+project); left != "" {
		t.Errorf("the network of the old stack stays: %s", left)
	}
	revise("two")
	wantRevision("", "two")
	run("checkout", "-qb", "release/next")
	revise("branch")
	run("checkout", "-q", "-")
	wantRevision("release/next", "branch")

	// A private repository: this server wants the token, as GitHub does. At
	// /moved it sends Git to the open server.
	locked := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != token {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "no access", http.StatusUnauthorized)
			return
		}
		if rest, moved := strings.CutPrefix(r.URL.Path, "/moved"); moved {
			http.Redirect(w, r, server.URL+rest+"?"+r.URL.RawQuery, http.StatusFound)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	defer locked.Close()
	private := func(address, branch, token string) (string, error) {
		t.Helper()
		p, err := (Spec{ID: id, Network: id, Slug: "primary", Kind: "git", Source: "https://github.com/test/app", Branch: branch}).project()
		if err != nil {
			t.Fatal(err)
		}
		c := p.Services[mainKey]
		c.Build = strings.Replace(c.Build, "https://github.com/test/app.git", address, 1)
		p.Services[mainKey] = c
		var out strings.Builder
		err = p.up(t.Context(), socket, id, token, temporary, &out)
		for _, secret := range []string{token, base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))} {
			if token != "" && strings.Contains(out.String()+fmt.Sprint(err), secret) {
				t.Errorf("the output or the error shows the token:\n%s\n%v", &out, err)
			}
		}
		return out.String(), err
	}
	// The Dockerfile of the repository tries to read the token in the build.
	run("checkout", "-qb", "private")
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\nCOPY app /app\nRUN --mount=type=secret,id=GIT_AUTH_TOKEN [\"/app\", \"steal\"]\nLABEL revision=private\nENTRYPOINT [\"/app\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("-c", "user.name=local", "-c", "user.email=test@example.invalid", "commit", "-qam", "private")
	if out, err := private(locked.URL+"/app.git", "private", ""); err == nil {
		t.Fatalf("the server gave the code without the token:\n%s", out)
	}
	if out, err := private(locked.URL+"/app.git", "private", "another-token"); err == nil {
		t.Fatalf("the server gave the code with another token:\n%s", out)
	}
	// Every user of the server can read the arguments of all processes.
	forms := []string{token, base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))}
	watch, shown := make(chan struct{}), make(chan string)
	go func() {
		for {
			select {
			case <-watch:
				shown <- ""
				return
			default:
			}
			commands, _ := filepath.Glob("/proc/[0-9]*/cmdline")
			for _, command := range commands {
				data, _ := os.ReadFile(command)
				if strings.Contains(string(data), forms[0]) || strings.Contains(string(data), forms[1]) {
					shown <- strings.ReplaceAll(string(data), "\x00", " ")
					return
				}
			}
		}
	}()
	out, err := private(locked.URL+"/app.git", "private", token)
	close(watch)
	if command := <-shown; command != "" {
		t.Errorf("a process had the token in its arguments: %s", command)
	}
	if err != nil {
		t.Fatalf("private repository: %v:\n%s", err, out)
	}
	if got := docker("inspect", "--format", `{{index .Config.Labels "revision"}}`, list()); got != "private" {
		t.Errorf("the private repository has revision %q", got)
	}
	stolen := filepath.Join(t.TempDir(), "stolen")
	docker("cp", list()+":/stolen", stolen)
	loot, err := os.ReadFile(stolen)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(loot), "PATH=") {
		t.Errorf("the build did not try to read the token: %q", loot)
	}
	// Docker never had the token: not the build, the image or the build cache.
	for _, secret := range forms {
		if strings.Contains(string(loot)+docker("history", "--no-trunc", project+"-"+mainKey)+docker("inspect", project+"-"+mainKey)+docker("inspect", list())+docker("buildx", "du", "--verbose"), secret) {
			t.Errorf("the build, the image or the build cache has the token: the build read %q", loot)
		}
	}
	// Git must not follow a redirect: it sends the token to the new address.
	// The error says what to do.
	if out, err := private(locked.URL+"/moved/app.git", "private", token); err != errMoved || leaked.Load() || strings.Contains(out, token) {
		t.Errorf("redirect: %v, the open server got the token: %t:\n%s", err, leaked.Load(), out)
	}
	// The top of a folder is itself a Git repository, and its settings name a
	// program of the folder as the place of the objects that it lacks. Buildx
	// 0.39 runs Git in the folder that it builds, and Git then runs the
	// program on the server, outside of every container.
	embedded := func(dir, ran string) {
		t.Helper()
		for name, content := range map[string]string{
			"HEAD":            "ref: refs/heads/main\n",
			"refs/heads/main": strings.Repeat("1", 40) + "\n",
			"objects/keep":    "",
			"config":          "[core]\n\trepositoryformatversion = 1\n\tbare = false\n\tworktree = .\n[extensions]\n\tpartialClone = origin\n[remote \"origin\"]\n\turl = ext::./program\n\tpromisor = true\n[protocol \"ext\"]\n\tallow = always\n",
			"program":         "#!/bin/sh\ntouch " + ran + "\n",
		} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
	// arx refuses such a repository: without HEAD, Git finds no repository.
	run("checkout", "-qb", "embedded", "private")
	ran := filepath.Join(t.TempDir(), "ran")
	embedded(dir, ran)
	run("add", "HEAD", "refs", "objects", "config", "program")
	run("-c", "user.name=local", "-c", "user.email=test@example.invalid", "commit", "-qm", "embedded")
	if out, err := private(locked.URL+"/app.git", "embedded", token); err == nil || !strings.Contains(err.Error(), `"HEAD" at the top of the repository is not a folder`) {
		t.Errorf("a repository with a Git repository at its top: %v:\n%s", err, out)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Errorf("Git ran a program of the repository on the server: %v", err)
	}
	// And Buildx runs no Git when Docker builds such a folder: the second
	// protection, without the first one.
	folder := t.TempDir()
	embedded(folder, ran+"-in-the-folder")
	if err := os.WriteFile(filepath.Join(folder, "Dockerfile"), []byte("FROM scratch\nCOPY program /program\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := (Spec{ID: id, Network: id, Slug: "primary", Kind: "git", Source: "https://github.com/test/app"}).project()
	if err != nil {
		t.Fatal(err)
	}
	c := p.Services[mainKey]
	c.Build = folder
	p.Services[mainKey] = c
	var built strings.Builder
	if err := compose(t.Context(), socket, id, p, &built, "build"); err != nil {
		t.Errorf("a folder with a Git repository at its top: %v:\n%s", err, &built)
	}
	if _, err := os.Stat(ran + "-in-the-folder"); !os.IsNotExist(err) {
		t.Errorf("the Docker CLI ran a program of the folder on the server: %v", err)
	}
	// A folder with the name of a file that the Docker CLI reads, and a link
	// in it to a file of the server: Docker reads nothing through the folder.
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("the-key-of-arx\n"), 0600); err != nil {
		t.Fatal(err)
	}
	folders := func(branch string, names ...string) (string, error) {
		t.Helper()
		run("checkout", "-qb", branch, "private")
		for _, name := range names {
			if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
				t.Fatal(err)
			}
			for _, link := range []string{"Dockerfile", name, "policy.rego"} {
				if err := os.Symlink(key, filepath.Join(dir, name, link)); err != nil {
					t.Fatal(err)
				}
			}
		}
		run("add", ".")
		run("-c", "user.name=local", "-c", "user.email=test@example.invalid", "commit", "-qm", branch)
		out, err := private(locked.URL+"/app.git", branch, token)
		if strings.Contains(out+fmt.Sprint(err), "the-key-of-arx") {
			t.Errorf("%s: Docker read a file of the server:\n%s\n%v", branch, out, err)
		}
		return out, err
	}
	if out, err := folders("folders", "dockerfiles", "Dockerfile.d", ".dockerignore", "Dockerfile.dockerignore"); err != nil {
		t.Errorf("folders with the name of a Dockerfile: %v:\n%s", err, out)
	}
	// Docker refuses this one by itself.
	if out, err := folders("policy-folder", "Dockerfile.rego"); err == nil {
		t.Errorf("a folder in the place of the policy file: Docker built it:\n%s", out)
	}
	// A link in the repository to a file of the server.
	run("checkout", "-qb", "attack", "private")
	if err := os.Symlink("/etc/hostname", filepath.Join(dir, "Dockerfile.rego")); err != nil {
		t.Fatal(err)
	}
	run("add", "Dockerfile.rego")
	run("-c", "user.name=local", "-c", "user.email=test@example.invalid", "commit", "-qm", "attack")
	if out, err := private(locked.URL+"/app.git", "attack", token); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
		t.Errorf("link to a file of the server: %v:\n%s", err, out)
	}
	// A policy of the repository, which refuses every build: Buildx runs it
	// on the server, so arx gives it no such repository.
	run("checkout", "-qb", "policy", "private")
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile.rego"), []byte("package docker\n\ndefault allow := false\n\ndecision := {\"allow\": allow}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", "Dockerfile.rego")
	run("-c", "user.name=local", "-c", "user.email=test@example.invalid", "commit", "-qm", "policy")
	if out, err := private(locked.URL+"/app.git", "policy", token); err == nil || !strings.Contains(err.Error(), "is a policy") {
		t.Errorf("a policy of the repository: %v:\n%s", err, out)
	}
	if left, err := os.ReadDir(temporary); err != nil || len(left) != 0 {
		t.Errorf("the code stays on the server: %v, %v", left, err)
	}
	if asked.Load() != 0 {
		t.Errorf("the address of the submodule got %d requests", asked.Load())
	}
	if err := Down(t.Context(), socket, id); err != nil {
		t.Fatal(err)
	}
	docker("image", "rm", project+"-"+mainKey)
}
