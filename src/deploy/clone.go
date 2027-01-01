package deploy

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// errMoved is for a repository with a new name: its old address redirects.
var errMoved = errors.New("The address of the repository redirects, and arx follows no redirect: use the new address of the repository in the settings of the service.")

// tail gives the output of Git to out, which can be nil, and keeps the end
// of it: Git says there why it failed.
type tail struct {
	out io.Writer
	end []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.end = append(t.end, p...)
	t.end = t.end[max(0, len(t.end)-1024):]
	if t.out == nil {
		return len(p), nil
	}
	return t.out.Write(p)
}

// clone gets the code of a repository into the empty folder dir, without
// the folder of Git and without the submodules: a repository names any
// address for them, also one that only the server reaches. Only this one Git
// process has the token of a private repository, and only in its
// environment: every user of the server can read the arguments of a process,
// and the Dockerfile of the repository runs in the build.
func clone(ctx context.Context, source, token, dir string, out io.Writer) error {
	remote, branch, _ := strings.Cut(source, "#")
	// Git follows no redirect: the new address can be one that only the
	// server reaches, and Git sends the token to it too.
	args := []string{"-c", "http.followRedirects=false", "clone", "--depth", "1", "--no-tags"}
	if branch != "" {
		args = append(args, "--branch="+branch)
	}
	cmd := exec.CommandContext(ctx, "git", append(args, "--", remote, dir)...)
	ownGroup(cmd)
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		// No settings of the server or of a user, and no question.
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		// Only the protocol of the addresses that Valid accepts: Git itself
		// refuses a file of the server and every other protocol.
		"GIT_ALLOW_PROTOCOL=https",
	}
	if token != "" {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http."+remote+".extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)))
	}
	git := &tail{out: out}
	cmd.Stdout, cmd.Stderr = git, git
	if err := cmd.Run(); err != nil {
		// Git has no language in its environment: it says this in English.
		if bytes.Contains(git.end, []byte("The requested URL returned error: 30")) {
			return errMoved
		}
		return err
	}
	err := os.RemoveAll(filepath.Join(dir, ".git"))
	entries, readErr := os.ReadDir(dir)
	// The Docker CLI reads the Dockerfile and the files with its name and
	// more on the server, and .dockerignore. It can follow a link to a file
	// of the server, such as the key of arx, and print a part of it. It reads
	// nothing through a folder.
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if (strings.HasPrefix(name, "dockerfile") || name == ".dockerignore") && !e.Type().IsRegular() && !e.IsDir() {
			err = fmt.Errorf("%q in the repository is not a regular file: arx does not build it", e.Name())
		} else if name == "dockerfile.rego" && !e.IsDir() {
			// Buildx runs this file of the folder as a policy of the build, on
			// the server. It has a switch for that, but Compose does not pass it.
			err = fmt.Errorf("%q in the repository is a policy that Docker runs on the server: arx does not build it", e.Name())
		}
	}
	// Buildx runs Git in the folder that it builds. Git takes a folder for a
	// repository only when it has HEAD, a file or a link, and then obeys the
	// settings in the folder: they can name a program to run on the server.
	if head, err := os.Lstat(filepath.Join(dir, "HEAD")); err == nil && !head.IsDir() {
		return errors.New(`"HEAD" at the top of the repository is not a folder: Git takes such code for a repository, and arx does not build it`)
	}
	return errors.Join(err, readErr)
}
