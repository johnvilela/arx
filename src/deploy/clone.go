package deploy

import (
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

// clone gets the code of a private repository into the empty folder dir,
// without the folder of Git. Only this one Git process has the token, and
// only in its environment: every user of the server can read the arguments
// of a process, and the Dockerfile of the repository runs in the build.
func clone(ctx context.Context, source, token, dir string, out io.Writer) error {
	remote, branch, _ := strings.Cut(source, "#")
	args := []string{"clone", "--depth", "1", "--no-tags"}
	if branch != "" {
		args = append(args, "--branch="+branch)
	}
	cmd := exec.CommandContext(ctx, "git", append(args, "--", remote, dir)...)
	ownGroup(cmd)
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		// No settings of the server or of a user, and no question.
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http." + remote + ".extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)),
		// Git sends the token also to the address of a redirect.
		"GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false",
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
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
		}
	}
	return errors.Join(err, readErr)
}
