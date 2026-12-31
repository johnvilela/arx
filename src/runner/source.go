package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"arx/src/catalog"
	"arx/src/github"
)

// sourceToken returns a token of the GitHub App that reads the one repository
// of a Git service on GitHub, for the download of its code. Without a token,
// Docker gets the code as everyone can: reason then tells why arx has none,
// for the output of a build that fails.
func sourceToken(ctx context.Context, db *sql.DB, source string) (token string, reason error) {
	name, onGitHub := strings.CutPrefix(source, "https://github.com/")
	// Only a Git source is an address.
	if !onGitHub {
		return "", nil
	}
	// Not connected: the App has the number 0.
	var app int64
	var slug, key string
	err := db.QueryRowContext(ctx, `SELECT coalesce((SELECT value FROM settings WHERE name='github-app'), 0),
		coalesce((SELECT value FROM settings WHERE name='github-slug'), '')`).Scan(&app, &slug)
	if err == nil && app == 0 {
		return "", errors.New("arx is not connected to a GitHub App. For a private repository, connect one on the home page of arx.")
	}
	if err == nil {
		key, err = catalog.Secret(ctx, db, "github-key")
	}
	if err == nil {
		owner, repo, _ := strings.Cut(name, "/")
		token, err = github.RepoToken(ctx, app, key, owner, repo)
	}
	if err == github.ErrNoAccess {
		return "", fmt.Errorf("The GitHub App of arx cannot read %s. Open the App on GitHub and choose this repository: https://github.com/apps/%s/installations/new", name, slug)
	}
	if errors.Is(err, github.ErrRefused) {
		// The admin has no token to change: the App signs with its key.
		return "", errors.New("GitHub refused the key of the App. When the App is no longer on GitHub, disconnect it on the home page of arx.")
	}
	if err != nil {
		return "", fmt.Errorf("The GitHub App of arx got no token for %s: %w", name, err)
	}
	return token, nil
}
