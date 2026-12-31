// Package proxy tells Traefik how to reach arx. Traefik watches a folder,
// and arx writes one file there.
package proxy

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sync"
)

// Dashboard keeps the domain of the dashboard and the file of its routes.
type Dashboard struct {
	// IP is the public IPv4 address of the server, or an empty text.
	IP string

	db           *sql.DB
	file, target string
	changing     sync.Mutex
}

// New writes the routes to the folder dir. The target is the URL of arx.
func New(ctx context.Context, db *sql.DB, dir, ip, target string) (*Dashboard, error) {
	if address, err := netip.ParseAddr(ip); ip != "" && (err != nil || !address.Is4()) {
		return nil, fmt.Errorf("%q is not an IPv4 address", ip)
	}
	d := &Dashboard{IP: ip, db: db, file: filepath.Join(dir, "dashboard.yml"), target: target}
	domain, err := d.Domain(ctx)
	if err != nil {
		return nil, err
	}
	return d, d.write(domain)
}

// Domain returns an empty text when the dashboard has no domain.
func (d *Dashboard) Domain(ctx context.Context) (domain string, err error) {
	err = d.db.QueryRowContext(ctx, "SELECT coalesce((SELECT value FROM settings WHERE name = 'domain'), '')").Scan(&domain)
	return domain, err
}

// SetDomain changes the domain. An empty domain removes it. The same domain
// makes Traefik try again to get a missing certificate, but not an expired one.
func (d *Dashboard) SetDomain(ctx context.Context, domain string) error {
	if domain != "" {
		if err := CheckDomain(domain); err != nil {
			return err
		}
	}
	d.changing.Lock()
	defer d.changing.Unlock()
	// A closed browser must not stop the change in the middle.
	ctx = context.WithoutCancel(ctx)
	old, err := d.Domain(ctx)
	if err != nil {
		return err
	}
	if err := d.write(domain); err != nil {
		return err
	}
	if _, err := d.db.ExecContext(ctx, `INSERT INTO settings (name, value) VALUES ('domain', ?)
		ON CONFLICT (name) DO UPDATE SET value = excluded.value`, domain); err != nil {
		return errors.Join(err, d.write(old))
	}
	return nil
}

var domainName = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// CheckDomain is strict because the name becomes a part of a Traefik rule.
func CheckDomain(domain string) error {
	if len(domain) > 253 || !domainName.MatchString(domain) {
		return errors.New("write only the name of the domain, like arx.example.com")
	}
	return nil
}

// Remove deletes the routes of the dashboard in the folder dir. Without
// them, the proxy sends no visitor to the address of arx.
func Remove(dir string) error {
	if err := os.Remove(filepath.Join(dir, "dashboard.yml")); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// write replaces the file in one step, so Traefik never reads a part of it.
func (d *Dashboard) write(domain string) error {
	if d.IP == "" && domain == "" {
		return Remove(filepath.Dir(d.file))
	}

	type object = map[string]any
	// Traefik tries to get a missing certificate only when the file changes:
	// new names make each file different.
	id := rand.Text()
	routers := object{}
	file := object{"http": object{
		"routers":     routers,
		"middlewares": object{"hsts": object{"headers": object{"stsSeconds": 365 * 24 * 60 * 60}}},
		"services":    object{"arx": object{"loadBalancer": object{"servers": []object{{"url": d.target}}}}},
	}}
	if d.IP != "" {
		// Browsers send no name with an IP address, so its certificate is the
		// default one.
		routers["ip-"+id] = object{
			"rule": "Host(`" + d.IP + "`)", "entryPoints": []string{"websecure"}, "service": "arx", "tls": object{},
		}
		// Only with an address: Traefik refuses an empty "tls", and then it
		// follows no change of any file.
		file["tls"] = object{"stores": object{"default": object{"defaultGeneratedCert": object{
			"resolver": "ip", "domain": object{"main": d.IP},
		}}}}
	}
	if domain != "" {
		routers["domain-"+id] = object{
			"rule": "Host(`" + domain + "`)", "entryPoints": []string{"websecure"}, "service": "arx",
			"middlewares": []string{"hsts"}, "tls": object{"certResolver": "domain"},
		}
	}
	// JSON is valid YAML. These types always have a JSON form.
	content, _ := json.Marshal(file)

	// Traefik ignores the name .tmp. The umask can remove the permission of
	// the group, so set it again.
	temporary := d.file + ".tmp"
	err := os.WriteFile(temporary, content, 0o640)
	if err == nil {
		err = os.Chmod(temporary, 0o640)
	}
	if err == nil {
		err = os.Rename(temporary, d.file)
	}
	return err
}
