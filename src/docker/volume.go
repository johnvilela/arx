package docker

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// VolumePath locates a stopped service's ordinary local Compose volume.
// On restore create it if missing. Docker returns the existing volume
// unchanged if it exists, so check the mount and labels in both cases.
func VolumePath(ctx context.Context, socket, project, name string, restore bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	volume := project + "_" + name
	const p = "com.docker.compose.project"
	const v = "com.docker.compose.volume"
	var containers []struct {
		Labels map[string]string
		State  string
		Mounts []struct{ Name string }
	}
	if err := get(ctx, socket, "/containers/json", "all=1", &containers); err != nil {
		return "", err
	}
	for _, c := range containers {
		if c.State == "exited" || c.State == "created" {
			continue
		}
		busy := c.Labels[p] == project
		for _, m := range c.Mounts {
			busy = busy || m.Name == volume
		}
		if busy {
			return "", errors.New("stop the service and all users of the volume first")
		}
	}
	var info struct {
		Name, Driver, Mountpoint string
		Labels, Options          map[string]string
	}
	path := "/volumes/" + volume
	var body []byte
	if restore {
		path = "/volumes/create"
		body, _ = json.Marshal(struct {
			Name   string
			Labels map[string]string
		}{volume, map[string]string{p: project, v: name}})
	}
	if err := request(ctx, socket, path, "", body, &info); err != nil {
		return "", err
	}
	dir := info.Mountpoint
	if info.Name != volume || info.Driver != "local" || len(info.Options) != 0 || info.Labels[p] != project || info.Labels[v] != name ||
		!filepath.IsAbs(dir) || dir != filepath.Clean(dir) || filepath.Base(dir) != "_data" || filepath.Base(filepath.Dir(dir)) != volume {
		return "", errors.New("expected a local arx volume")
	}
	return dir, nil
}

// UnusedVolumes asks Docker for sizes only on demand. A stopped container
// and a saved service that has no container yet both keep their volumes.
func UnusedVolumes(ctx context.Context, socket string, saved map[string]bool) (map[string]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var usage struct {
		Volumes []struct {
			Name      string
			Labels    map[string]string
			UsageData *struct {
				RefCount, Size *int64
			}
		}
	}
	if err := get(ctx, socket, "/system/df", "type=volume", &usage); err != nil {
		return nil, err
	}
	unused := make(map[string]int64)
	for _, v := range usage.Volumes {
		project, name := v.Labels["com.docker.compose.project"], v.Labels["com.docker.compose.volume"]
		id, _ := strconv.ParseInt(strings.TrimPrefix(project, "arx-s"), 10, 64)
		u := v.UsageData
		if id > 0 && project == "arx-s"+strconv.FormatInt(id, 10) && name != "" && v.Name == project+"_"+name &&
			!saved[v.Name] && u != nil && u.RefCount != nil && *u.RefCount == 0 && u.Size != nil {
			unused[v.Name] = *u.Size
		}
	}
	return unused, nil
}
