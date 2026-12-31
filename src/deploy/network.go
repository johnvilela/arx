package deploy

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type external struct {
	Name     string `json:"name"`
	External bool   `json:"external"`
}

type endpoint struct {
	Aliases []string `json:"aliases"`
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func projectNetwork(id int64) string { return "arx-p" + strconv.FormatInt(id, 10) }

// Compose adds the service key as an alias on every network. Keep "app"
// local to the stack so it cannot also resolve to a different service.
func (p *project) connect(s Spec, app string) error {
	if s.ID <= 0 || s.Network <= 0 || !dnsLabel.MatchString(s.Slug) {
		return errors.New("invalid project network")
	}
	main, ok := p.Services[app]
	if !ok {
		return nil // A stack without a main container keeps its private network.
	}
	delete(p.Services, app)
	p.main = "s" + strconv.FormatInt(s.ID, 10)
	if _, exists := p.Services[p.main]; exists {
		return errors.New("reserved Compose service name")
	}
	main.Networks = map[string]endpoint{"project": {Aliases: []string{s.Slug + ".internal"}}}
	if len(p.Services) > 0 {
		main.Networks["default"] = endpoint{Aliases: []string{app}}
	}
	p.Services[p.main] = main
	p.network = s.Network
	p.Networks = map[string]external{"project": {Name: projectNetwork(s.Network), External: true}}
	return nil
}

func RemoveNetwork(ctx context.Context, socket string, id int64) error {
	return network(ctx, socket, id, true, nil)
}

// Only use a bridge that belongs to this project. A foreign network
// must neither receive our traffic nor be deleted with the project.
func network(ctx context.Context, socket string, id int64, remove bool, out io.Writer) error {
	if id <= 0 || !filepath.IsAbs(socket) {
		return errors.New("invalid Docker target")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	name := projectNetwork(id)
	label := "arx.project=" + strconv.FormatInt(id, 10)
	command := func(args ...string) *exec.Cmd {
		cmd := dockerCommand(ctx, socket, "/", append([]string{"network"}, args...)...)
		cmd.Stderr = out
		return cmd
	}
	data, err := command("ls", "--filter", "name=^"+name+"$", "--format", "{{.Name}} {{.Driver}} {{.Labels}}").Output()
	if err != nil {
		return err
	}
	switch strings.TrimSpace(string(data)) {
	case "":
		if !remove {
			return command("create", "--label", label, name).Run()
		}
	case name + " bridge " + label:
		if remove {
			return command("rm", name).Run()
		}
	default:
		return errors.New("Docker network does not belong to this project")
	}
	return nil
}
