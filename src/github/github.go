// Package github talks to the REST API of GitHub: only what arx needs.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

// API is the address of GitHub. The tests replace it.
var API = "https://api.github.com"

// ErrRefused tells that GitHub does not accept the token, or that the token
// has no access to the repository.
var ErrRefused = errors.New("GitHub refused the token")

var (
	// GitHub does not find a repository that the token cannot see.
	errMissing = fmt.Errorf("%w: not found", ErrRefused)
	errAnswer  = errors.New("GitHub sent an answer that arx cannot read")
)

// A redirect can send the token to another server: never follow one. The
// timeout is for the full answer.
var client = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// call sends the token only in a header and only to GitHub: no header when
// there is no token. It reads the answer into result when the status is
// want. An error never has the token, the address or the body of the answer.
func call(ctx context.Context, token, method, path string, body []byte, result any, want int) error {
	// The address is fixed and the path is checked: the request is always valid.
	req, _ := http.NewRequestWithContext(ctx, method, API+path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := client.Do(req)
	if err != nil {
		// The error of the client has the address, and an address can have a
		// code that is a secret: keep only the cause.
		return fmt.Errorf("GitHub did not answer: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case want:
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrRefused
	case http.StatusNotFound:
		return errMissing
	default:
		return fmt.Errorf("GitHub answered with the status %d", resp.StatusCode)
	}
	// The answers that arx reads are small.
	if result != nil && json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result) != nil {
		return errAnswer
	}
	return nil
}

// The same names as in a Git source: no other one can be in a path.
var repository = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*/[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
