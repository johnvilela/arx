// Package docker talks to Docker Engine through its Unix socket.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

// Version returns the version of the Docker Engine at socket. Another
// server with the same API, such as Podman, is an error.
func Version(ctx context.Context, socket string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client := http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, "unix", socket)
			},
		},
	}
	// The host has no meaning on a Unix socket, but HTTP needs one.
	req := &http.Request{URL: &url.URL{Scheme: "http", Host: "docker", Path: "/version"}}
	res, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("docker answered %s", res.Status)
	}

	var version struct {
		Components []struct{ Name, Version string }
	}
	if err := json.NewDecoder(res.Body).Decode(&version); err != nil {
		return "", err
	}
	for _, component := range version.Components {
		if component.Name == "Engine" {
			return component.Version, nil
		}
	}
	return "", errors.New("the server is not Docker Engine")
}
