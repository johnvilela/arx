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
	"strconv"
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

// User returns the login of the owner of the token.
func User(ctx context.Context, token string) (string, error) {
	var user struct{ Login string }
	err := call(ctx, token, "GET", "/user", nil, &user, http.StatusOK)
	if err == nil && user.Login == "" {
		err = errAnswer
	}
	return user.Login, err
}

// The same names as in a Git source: no other one can be in a path.
var repository = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*/[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// hooks returns the path of the webhooks of a repository.
func hooks(owner, repo string) (string, error) {
	if !repository.MatchString(owner + "/" + repo) {
		return "", errors.New("this is not a repository of GitHub")
	}
	return "/repos/" + owner + "/" + repo + "/hooks", nil
}

// CreateHook makes GitHub send each push to url, signed with secret. It
// returns the ID of the webhook.
func CreateHook(ctx context.Context, token, owner, repo, url, secret string) (int64, error) {
	path, err := hooks(owner, repo)
	if err != nil {
		return 0, err
	}
	type object = map[string]any
	// These types always have a JSON form.
	body, _ := json.Marshal(object{
		"name": "web", "active": true, "events": []string{"push"},
		"config": object{"url": url, "content_type": "json", "secret": secret},
	})
	var hook struct{ ID int64 }
	err = call(ctx, token, "POST", path, body, &hook, http.StatusCreated)
	if err == nil && hook.ID <= 0 {
		hook.ID, err = 0, errAnswer
	}
	return hook.ID, err
}

// DeleteHook removes a webhook. A webhook or a repository that GitHub does
// not find is not an error: arx has nothing to remove.
func DeleteHook(ctx context.Context, token, owner, repo string, id int64) error {
	path, err := hooks(owner, repo)
	if err != nil {
		return err
	}
	err = call(ctx, token, "DELETE", path+"/"+strconv.FormatInt(id, 10), nil, nil, http.StatusNoContent)
	if err == errMissing {
		return nil
	}
	return err
}
