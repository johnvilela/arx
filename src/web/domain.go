package web

import (
	"cmp"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"arx/src/auth"
	"arx/src/docker"
	"arx/src/host"
	"arx/src/proxy"
)

// The proxy runs on this server. The tests replace its address.
var proxyAddress = "127.0.0.1:443"

// The tests replace the folder.
var procDir = "/proc"

// The release build takes the expected version from install.sh.
var expectedProxy string

var buildVersion = func() string {
	info, _ := debug.ReadBuildInfo()
	return cmp.Or(info.Main.Version, "development")
}()

// homeData is what the home page shows.
type homeData struct {
	Build, Traefik, Expected string
	Name                     string       // The name of the server.
	Host                     *host.Status // Nil when arx cannot read it.
	Engine                   string       // The version of Docker Engine, or empty when it does not answer.
	OldEngine                bool         // Docker Engine opens the ports of the apps to the network of the server.
	Proxy                    bool
	IP, Domain               string
	Here                     bool // The visitor uses the domain now.
	Ready                    bool // HTTPS works for the domain.
	Hint                     string
	App                      *gitHubApp // Nil when arx is not connected to a GitHub App.
	Logins                   []auth.Login
	// Where GitHub must send the pushes, or empty when arx has no HTTPS address.
	HookAddress string
	// The form that was refused.
	Input, Problem, HookProblem string
}

// handleDomain changes, removes (empty) or tries again (the same) the domain.
func handleDomain(db *sql.DB, dashboard *proxy.Dashboard, socket string, record *journal, w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	name := strings.ToLower(strings.TrimSpace(r.PostForm.Get("domain")))
	old, err := dashboard.Domain(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	// The old domain stops now, and with it the page that shows the result.
	if here(r, old) && name != old {
		http.Error(w, "open arx at another address to change the domain", http.StatusConflict)
		return
	}
	if name != "" {
		problem := ""
		if err := proxy.CheckDomain(name); err != nil {
			problem = "This is not a domain: " + err.Error() + "."
		} else {
			_, problem = lookUp(r.Context(), name, dashboard.IP)
		}
		if problem != "" {
			showHome(db, dashboard, socket, w, r, http.StatusUnprocessableEntity, homeData{Input: name, Problem: problem})
			return
		}
	}
	// A browser keeps the session cookie for the name that arx leaves, and
	// sends it to the server that answers there next: the sessions end with
	// the name. This one stays: its browser uses another address, see above.
	err = dashboard.MoveDomain(r.Context(), name, func(tx *sql.Tx) error {
		return auth.EndOthers(r.Context(), tx, token(r))
	})
	if errors.Is(err, proxy.ErrDomainTaken) {
		showHome(db, dashboard, socket, w, r, http.StatusUnprocessableEntity, homeData{Input: name, Problem: err.Error()})
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	if name != old {
		record.print("%s changed the domain of arx from %q to %q", visitor(r), old, name)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// here tells if the browser of the request uses the domain as the address of
// arx. A browser can write the name with a port or with a last dot: the name
// is the same, and so is the server that gets its cookies.
func here(r *http.Request, domain string) bool {
	host, _, _ := strings.Cut(r.Host, ":")
	return strings.EqualFold(strings.TrimSuffix(host, "."), domain)
}

// showHome shows the home page. The page has the input and the problem of a
// refused form.
func showHome(db *sql.DB, dashboard *proxy.Dashboard, socket string, w http.ResponseWriter, r *http.Request, status int, page homeData) {
	page.Name, _ = os.Hostname()
	page.Build = buildVersion
	if status, err := host.Read(procDir, "/"); err != nil {
		log.Print(err)
	} else {
		page.Host = &status
	}
	page.Engine = engineVersion(r.Context(), socket)
	page.OldEngine = docker.Old(page.Engine)
	if dashboard != nil {
		domain, err := dashboard.Domain(r.Context())
		if err != nil {
			internalError(w, err)
			return
		}
		page.Traefik, page.Expected = os.Getenv("ARX_TRAEFIK_VERSION"), expectedProxy
		page.Proxy, page.IP, page.Domain, page.Here = true, dashboard.IP, domain, here(r, domain)
		if domain != "" {
			page.Ready = httpsWorks(r.Context(), domain)
		}
		if domain != "" && !page.Ready {
			var missing string
			page.Hint, missing = lookUp(r.Context(), domain, dashboard.IP)
			page.Hint += missing
		}
	}
	var err error
	if page.App, err = readApp(r.Context(), db); err == nil {
		page.Logins, err = auth.Logins(r.Context(), db)
	}
	if err != nil {
		internalError(w, err)
		return
	}
	// The first address of arx: see publicHosts.
	if host := cmp.Or(page.IP, page.Domain); host != "" {
		page.HookAddress = hookAddress(host)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	homePage.Execute(w, page)
}

// engineVersion returns an empty text when Docker Engine does not answer.
func engineVersion(ctx context.Context, socket string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	version, err := docker.Version(ctx, socket)
	if err != nil {
		log.Print(err)
	}
	return version
}

// lookUp returns a problem when the domain has no address. It returns a hint
// when the domain has an address that is not ip: this is correct for a proxy.
func lookUp(ctx context.Context, domain, ip string) (hint, problem string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// The last dot stops the search in the local domain of the server.
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", domain+".")
	if notFound, ok := errors.AsType[*net.DNSError](err); ok && notFound.IsNotFound {
		value := "the value " + ip
		if ip == "" {
			value = "the public IPv4 address of this server"
		}
		return "", fmt.Sprintf("%s has no address. Create a DNS record of type A with %s, wait some minutes and try again.", domain, value)
	}
	if err != nil {
		log.Print(err)
		return "", fmt.Sprintf("The DNS servers of %s did not answer. Try again in a minute.", domain)
	}
	var others []string
	for _, address := range addresses {
		if text := address.Unmap().String(); text != ip {
			others = append(others, text)
		}
	}
	if ip == "" || others == nil {
		return "", ""
	}
	slices.Sort(others) // The DNS servers change the order.
	return fmt.Sprintf("%s points to %s, and this server is %s. This is correct only for a proxy, such as Cloudflare, or for the IPv6 address of this server.",
		domain, strings.Join(others, ", "), ip), ""
}

// httpsWorks tells if the proxy has a certificate for the domain that
// browsers trust.
func httpsWorks(ctx context.Context, domain string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := (&tls.Dialer{Config: &tls.Config{ServerName: domain}}).DialContext(ctx, "tcp", proxyAddress)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
