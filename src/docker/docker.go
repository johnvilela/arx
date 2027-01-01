// Package docker talks to Docker Engine through its Unix socket.
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	var version struct {
		Components []struct{ Name, Version string }
	}
	if err := get(ctx, socket, "/version", "", &version); err != nil {
		return "", err
	}
	for _, component := range version.Components {
		if component.Name == "Engine" {
			return component.Version, nil
		}
	}
	return "", errors.New("the server is not Docker Engine")
}

func get(ctx context.Context, socket, path, query string, dst any) error {
	return request(ctx, socket, path, query, nil, dst)
}

func request(ctx context.Context, socket, path, query string, body []byte, dst any) error {
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		},
	}
	// RoundTrip never follows redirects. The host is a placeholder on Unix.
	req := &http.Request{Method: http.MethodGet, Header: make(http.Header), URL: &url.URL{Scheme: "http", Host: "docker", Path: path, RawQuery: query}}
	status := http.StatusOK
	if body != nil {
		req.Method = http.MethodPost
		req.Header.Set("Content-Type", "application/json")
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
		status = http.StatusCreated
	}
	res, err := transport.RoundTrip(req.WithContext(ctx))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		return fmt.Errorf("docker answered %s", res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(dst)
}
