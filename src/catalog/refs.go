package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"arx/src/deploy"
)

const marker = "$docker."

var reference = regexp.MustCompile(`\$\$?docker\.[A-Za-z0-9_.-]*`)

func validReferences(env string) bool {
	for _, token := range reference.FindAllString(env, -1) {
		if strings.HasPrefix(token, "$$") {
			continue
		}
		name, key, qualified := strings.Cut(token[len(marker):], ".")
		if !qualified && strings.Contains(name, "_") && deploy.ValidKey(name) {
			continue
		}
		if name == "" || Slug(name) != name || qualified && !deploy.ValidKey(key) {
			return false
		}
	}
	return true
}

// Deployment reads one snapshot of the service and its dependencies. Only
// the sealed digest goes back into the database after a successful deploy.
func Deployment(ctx context.Context, db *sql.DB, id int64) (Service, []byte, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return Service{}, nil, err
	}
	defer tx.Rollback()
	s, err := Get(ctx, tx, id)
	if err != nil || !s.references {
		return s, nil, err
	}
	s.Env, err = resolve(ctx, tx, s)
	if err != nil {
		return Service{}, nil, err
	}
	digest := sha256.Sum256([]byte(s.Env))
	sealed, err := seal(ctx, tx, "resolved", id, digest[:])
	return s, sealed, err
}

// ReferencesChanged never passes a secret to a page. A broken reference
// also needs attention, even when the last deployment succeeded.
func ReferencesChanged(ctx context.Context, db *sql.DB, id int64) bool {
	var data []byte
	if db.QueryRowContext(ctx, "SELECT resolved FROM services WHERE id=?", id).Scan(&data) != nil || data == nil {
		return false
	}
	old, err := open(ctx, db, "resolved", id, data)
	s, _, deployErr := Deployment(ctx, db, id)
	digest := sha256.Sum256([]byte(s.Env))
	return err != nil || deployErr != nil || !bytes.Equal(old, digest[:])
}

// Slugs never contain underscores. Reserve short references with an
// underscore for a unique key so a rename cannot turn a host into a secret.
func refIndex(ctx context.Context, tx *sql.Tx, project int64) (map[string][]int64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id,name,env_names FROM services WHERE project_id=? AND state<>'Deleting'", project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string][]int64)
	for rows.Next() {
		var id int64
		var name, keys string
		if err := rows.Scan(&id, &name, &keys); err != nil {
			return nil, err
		}
		ids[Slug(name)] = append(ids[Slug(name)], id)
		for key := range strings.SplitSeq(keys, ", ") {
			if strings.Contains(key, "_") {
				ids[key] = append(ids[key], id)
			}
		}
	}
	return ids, rows.Err()
}

func resolve(ctx context.Context, tx *sql.Tx, s Service) (string, error) {
	ids, err := refIndex(ctx, tx, s.ProjectID)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	type variable struct {
		text       string
		references bool
	}
	values := make(map[int64]map[string]variable)
	var expand func(string, int64, int) error
	// Limit work even for loops that expand into empty strings.
	left := 8192
	// The owner is the service that has the value v.
	expand = func(v string, owner int64, depth int) error {
		// Only one pair of quotes around the whole value goes away, as in a
		// .env file: a list of quoted items keeps its quotes.
		if strings.Contains(v, marker) && len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' && !strings.Contains(v[1:len(v)-1], `"`) {
			v = v[1 : len(v)-1]
		}
		for {
			if out.Len() > 65536 || depth > 64 || left < 0 {
				return errors.New("Reference loop or expansion limit exceeded.")
			}
			at := reference.FindStringIndex(v)
			if at == nil {
				out.WriteString(v)
				return nil
			}
			left--
			out.WriteString(v[:at[0]])
			token := v[at[0]:at[1]]
			v = v[at[1]:]
			if strings.HasPrefix(token, "$$") {
				out.WriteString(token[1:])
				continue
			}
			name, key, _ := strings.Cut(token[len(marker):], ".")
			owners := ids[name]
			if strings.Contains(name, "_") {
				// The short form is a key of another service: the same key in
				// the owner is often the variable that takes the value.
				owners = slices.DeleteFunc(slices.Clone(owners), func(id int64) bool { return id == owner })
				key = name
			}
			if len(owners) != 1 {
				return errors.New("Missing or ambiguous service or key in this project.")
			}
			id := owners[0]
			if key == "" {
				out.WriteString(name + ".internal")
				continue
			}
			if values[id] == nil {
				source, err := Get(ctx, tx, id)
				if err != nil {
					return err
				}
				values[id] = map[string]variable{}
				for line := range strings.SplitSeq(source.Env, "\n") {
					k, value, _ := strings.Cut(line, "=")
					values[id][k] = variable{value, source.references}
				}
			}
			value, found := values[id][key]
			if !found {
				return errors.New("Missing variable in the referenced service.")
			}
			if !value.references {
				out.WriteString(value.text)
				continue
			}
			if err := expand(value.text, id, depth+1); err != nil {
				return err
			}
		}
	}
	for line := range strings.SplitSeq(s.Env, "\n") {
		key, v, _ := strings.Cut(line, "=")
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(key + "=")
		if err := expand(v, s.ID, 0); err != nil {
			return "", fmt.Errorf("Check %s in %s. %w", key, s.Name, err)
		}
	}
	if out.Len() > 65536 {
		return "", errors.New("The resolved environment exceeds 64 KiB.")
	}
	return out.String(), nil
}
