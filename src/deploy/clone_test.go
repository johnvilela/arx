package deploy

import (
	"encoding/base64"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const token = "ghs_never-show-this-token"

// private returns a Git service that needs the token, and the folder of arx
// for its code. The folder is not there before the first build.
func private(t *testing.T) Spec {
	return Spec{ID: 7, Kind: "git", Source: "https://github.com/example/demo", Branch: "release/1.2", Token: token, Dir: filepath.Join(t.TempDir(), "source")}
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

func TestPrivateSource(t *testing.T) {
	record := fakeTools(t, `stat -c "%a %U" "$dest" "$dest/.."; mkdir "$dest/.git"; echo FROM scratch > "$dest/Dockerfile"; ln -s Dockerfile "$dest/link"`, `ls -A "$build"`)
	var out strings.Builder
	s := private(t)
	if err := Up(t.Context(), "/run/docker.sock", s, &out); err != nil {
		t.Fatal(err)
	}
	args, env, _ := strings.Cut(got(t, record, "git"), "\n--\n")
	dir := args[strings.LastIndex(args, " ")+1:]
	// The code goes to a new folder in the folder of arx, on the disk: the
	// temporary folder is memory on some distributions.
	if want := "clone --depth 1 --no-tags --branch=release/1.2 -- https://github.com/example/demo.git " + dir; args != want || filepath.Dir(dir) != s.Dir {
		t.Errorf("git got the arguments %q, want %q with a folder in %s", args, want, s.Dir)
	}
	// Only Git has the token, and only in its environment: every user of the
	// server can read the arguments of a process.
	header := "GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	// Git has no settings of the server or of a user, asks no question, and
	// follows no redirect: it would send the token to the new address.
	want := []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_KEY_0=http.https://github.com/example/demo.git.extraHeader",
		"GIT_CONFIG_KEY_1=http.followRedirects",
		"GIT_CONFIG_NOSYSTEM=1",
		header,
		"GIT_CONFIG_VALUE_1=false",
		"GIT_TERMINAL_PROMPT=0",
		"PATH=/usr/local/bin:/usr/bin:/bin",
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
	// Docker builds the folder: the files of the repository without the
	// folder of Git, as with a public repository.
	// Only arx can read the two folders.
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got(t, record, "docker"), `"build":"`+dir+`"`) || out.String() != "700 "+me.Username+"\n700 "+me.Username+"\nDockerfile\nlink\n" {
		t.Errorf("Docker did not build the code:\n%s\noutput: %q", got(t, record, "docker"), out.String())
	}
	for _, secret := range []string{token, header[len("GIT_CONFIG_VALUE_0=Authorization: Basic "):]} {
		if strings.Contains(args+got(t, record, "docker")+out.String(), secret) {
			t.Error("the token left the environment of Git")
		}
	}
	wantNoCode(t, s)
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

// Only a Git source has code to get, and a public one needs no token: Docker
// gets it, and nothing of the repository comes to the disk of the server.
func TestOnlyAPrivateGitSourceUsesGit(t *testing.T) {
	for _, s := range []Spec{
		{ID: 7, Kind: "git", Source: "https://github.com/example/demo"},
		{ID: 7, Kind: "image", Source: "nginx", Token: token},
		{ID: 7, Kind: "compose", Source: "services:\n  app:\n    image: nginx", Token: token},
	} {
		record := fakeTools(t, "", "")
		if err := Up(t.Context(), "/run/docker.sock", s, nil); err != nil {
			t.Fatal(err)
		}
		if docker := got(t, record, "docker"); got(t, record, "git") != "" || strings.Contains(docker, token) || s.Kind == "git" && !strings.Contains(docker, `"build":"https://github.com/example/demo.git"`) {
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
