package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Spec identifies one Arx service. Its immutable database ID determines
// project and volume names, so renaming the service preserves its data.
type Spec struct {
	HealthPath                                              string
	Network                                                 int64
	Slug                                                    string
	ID                                                      int64
	Kind, Source, Branch, Env, Volumes, Ports, CPUs, Memory string
	// Token gets the code of a private Git source, and no other step has it.
	// The code of a Git source goes to a new folder in Dir until the end of
	// the build.
	Token, Dir string
}

type project struct {
	probe    string
	main     string
	network  int64
	Networks map[string]external  `json:"networks,omitempty"`
	Services map[string]container `json:"services"`
	Volumes  map[string]struct{}  `json:"volumes,omitempty"`
}

type container struct {
	Networks    map[string]endpoint `json:"networks,omitempty"`
	PullPolicy  string              `json:"pull_policy,omitempty"`
	Image       string              `json:"image,omitempty"`
	Build       string              `json:"build,omitempty"`
	Environment map[string]string   `json:"environment,omitempty"`
	Volumes     []string            `json:"volumes,omitempty"`
	Ports       []string            `json:"ports,omitempty"`
	Security    []string            `json:"security_opt"`
	CapDrop     []string            `json:"cap_drop"`
	Restart     string              `json:"restart"`
	Logging     logging             `json:"logging"`
	Pids        int                 `json:"pids_limit"`
	CPUs        string              `json:"cpus,omitempty"`
	Memory      string              `json:"mem_limit,omitempty"`
	Swap        string              `json:"memswap_limit,omitempty"`
}

type logging struct {
	Driver  string            `json:"driver"`
	Options map[string]string `json:"options"`
}

// Never interpolate environment values or share them with sidecars.
func (s Spec) project() (project, error) {
	if !Valid(s.Kind, s.Source) || !ValidBranch(s.Branch) || !ValidSettings(s.Env, s.Volumes, s.Ports) || !ValidLimits(s.CPUs, s.Memory) || !ValidHealth(s.HealthPath, s.Ports) {
		return project{}, errors.New("invalid deployment settings")
	}
	app := "app"
	p := project{Services: make(map[string]container), Volumes: make(map[string]struct{})}
	switch s.Kind {
	case "image":
		p.Services[app] = container{Image: s.Source}
	case "git":
		build := strings.TrimSuffix(s.Source, ".git") + ".git"
		if s.Branch != "" {
			build += "#" + s.Branch
		}
		p.Services[app] = container{Build: build}
	case "compose":
		entries := services(s.Source)
		for id, e := range entries {
			if len(entries) == 1 {
				app = id
			}
			p.Services[id] = container{Image: e}
		}
		if _, ok := entries[app]; !ok && s.Env+s.Volumes+s.Ports+s.CPUs+s.Memory != "" {
			return project{}, errors.New("name the main Compose service app to attach settings")
		}
	}
	for id, c := range p.Services {
		c.Security = []string{"no-new-privileges:true"}
		// No raw packets, which can imitate another container, and no device files.
		c.CapDrop = []string{"NET_RAW", "MKNOD"}
		c.Restart = "unless-stopped"
		c.Logging = logging{Driver: "local", Options: map[string]string{"max-size": "10m", "max-file": "3"}}
		c.Pids = 512
		if c.Image != "" {
			c.PullPolicy = "always"
		}
		if id == app {
			if s.Env != "" {
				c.Environment = make(map[string]string)
				for line := range strings.SplitSeq(s.Env, "\n") {
					k, v, _ := strings.Cut(line, "=")
					c.Environment[k] = strings.ReplaceAll(v, "$", "$$")
				}
			}
			if s.Volumes != "" {
				c.Volumes = strings.Split(s.Volumes, "\n")
				for _, v := range c.Volumes {
					n, _, _ := strings.Cut(v, ":")
					p.Volumes[n] = struct{}{}
				}
			}
			if s.Ports != "" {
				c.Ports = []string{"127.0.0.1:" + s.Ports}
			}
			c.CPUs = s.CPUs
			if s.Memory != "" {
				// The same value for memory and swap together: no swap past the limit.
				c.Memory = s.Memory + "m"
				c.Swap = c.Memory
			}
		}
		p.Services[id] = c
	}
	if s.HealthPath != "" {
		host, _, _ := strings.Cut(s.Ports, ":")
		p.probe = "http://127.0.0.1:" + host + s.HealthPath
	}
	err := p.connect(s, app)
	return p, err
}

// Up builds Git sources and waits for the project's containers to start.
// The output of Docker goes to out, which can be nil.
func Up(ctx context.Context, socket string, s Spec, out io.Writer) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	return p.up(ctx, socket, s.ID, s.Token, s.Dir, out)
}

// limit is the time that a deployment has. The tests make it short. The
// text and the README name it too: change them together.
var (
	limit   = 10 * time.Minute
	errSlow = errors.New("The deployment took more than 10 minutes: arx stopped it.")
)

// arx gets the code of a Git source first, and Docker builds a folder. With
// an address, BuildKit gets the code in the network of the server, with the
// submodules: a repository then reaches the services that only the server
// reaches. And the build has no token that the repository could read.
func (p project) up(ctx context.Context, socket string, id int64, token, dir string, out io.Writer) error {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, errSlow)
	defer cancel()
	err := p.run(ctx, socket, id, token, dir, out)
	// Docker only says "signal: killed", as when the server has no memory.
	if err != nil && context.Cause(ctx) == errSlow {
		return errSlow
	}
	return err
}

func (p project) run(ctx context.Context, socket string, id int64, token, dir string, out io.Writer) error {
	if app := p.Services[p.main]; app.Build != "" {
		// An unset policy keeps existing installations working. A typo in
		// an explicit policy must never allow a build on the server.
		if policy, set := os.LookupEnv("ARX_BUILD_POLICY"); set && policy != "trusted" {
			return errors.New("ARX_BUILD_POLICY blocks local Git builds. Deploy a trusted image instead.")
		}
		// The folder of arx on the disk, for arx only: the temporary folder
		// is memory on some distributions.
		err := os.MkdirAll(dir, 0o700)
		if err == nil {
			dir, err = os.MkdirTemp(dir, "")
		}
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if err := clone(ctx, app.Build, token, dir, out); err != nil {
			return err
		}
		app.Build = dir
		// All the other settings stay. A copy: the caller has the same map.
		p.Services = maps.Clone(p.Services)
		p.Services[p.main] = app
	}
	if p.network != 0 {
		if err := network(ctx, socket, p.network, false, out); err != nil {
			return err
		}
	}
	if err := compose(ctx, socket, id, p, out, "up", "--build", "--wait", "--wait-timeout", "90", "--remove-orphans"); err != nil {
		return err
	}
	if p.network != 0 && len(p.Services) == 1 {
		// The one container is on the network of the project now. The network
		// of its own stack, from an older arx or from a time with more
		// containers, has no use: Docker has about 30 networks. Docker
		// refuses when the network is not there or still has a container.
		dockerCommand(ctx, socket, "/", "network", "rm", "arx-s"+strconv.FormatInt(id, 10)+"_default").Run()
	}
	return p.check(ctx, socket, id)
}

// Down removes containers and their private network, preserving named volumes.
// It gives no secret to Docker, so its error has what Docker said.
func Down(ctx context.Context, socket string, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var said bytes.Buffer
	err := compose(ctx, socket, id, project{}, &said, "down", "--remove-orphans")
	if err != nil && said.Len() > 0 {
		err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(said.Bytes()))
	}
	return err
}

func compose(ctx context.Context, socket string, id int64, p project, out io.Writer, args ...string) error {
	if id <= 0 || !filepath.IsAbs(socket) {
		return errors.New("invalid Docker target")
	}
	dir, err := os.MkdirTemp("", "arx-compose-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	opts := []string{"compose", "--progress", "plain", "--ansi", "never", "--project-name", "arx-s" + strconv.FormatInt(id, 10), "--env-file", "/dev/null"}
	// Without a file, Compose finds the containers and the network by the name
	// of the project. An empty file hides them: Compose then does nothing.
	if p.Services != nil {
		opts = append(opts, "--file", "-")
	}
	cmd := dockerCommand(ctx, socket, dir, append(opts, args...)...)
	// Only strings, integers, slices and maps of these are encoded. Keep
	// secrets off disk and out of the command line, logs and error messages.
	data, _ := json.Marshal(p)
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

// Compose and Buildx may run as child processes of the CLI. Cancel the
// whole process group before the next update can change the same project.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
}

func dockerCommand(ctx context.Context, socket, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"--host", "unix://" + socket}, args...)...)
	ownGroup(cmd)
	cmd.Dir = dir
	// Buildx runs Git in the folder that it builds, to name the commit. The
	// top of a repository can itself be a Git repository, and Git obeys the
	// settings there: they can name a program to run on the server.
	cmd.Env = []string{"HOME=" + dir, "PATH=/usr/local/bin:/usr/bin:/bin", "BUILDX_GIT_INFO=false"}
	return cmd
}
