//go:build browser

package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"arx/src/catalog"
)

// chromium returns the path of the browser.
func chromium(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"chromium", "google-chrome", "chromium-browser"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	t.Fatal("install Chromium or Google Chrome")
	return ""
}

// browse opens the home page in a real browser. It returns the page after
// some seconds, when script ran and the page refreshed itself. The function
// change runs before the answers after the first one, and can send its own.
func browse(t *testing.T, s *site, script string, change func(w http.ResponseWriter) bool) string {
	return browseAt(t, s, script, change, "/")
}

func browseAt(t *testing.T, s *site, script string, change func(http.ResponseWriter) bool, path string) string {
	t.Helper()
	browser := chromium(t)
	first := true
	arx := NewServer(s.db, s.proxy, s.socket, s.jobs).Handler
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/test.js" {
			w.Header().Set("Content-Type", "text/javascript")
			io.WriteString(w, script)
			return
		}
		if r.URL.Path == path {
			if !first && change(w) {
				return
			}
			r.AddCookie(s.cookie)
		} else if r.Method == http.MethodPost {
			r.AddCookie(s.cookie) // A form of the page has the session too.
		}
		if s.host != "" {
			r.Host = s.host
		}
		rec := httptest.NewRecorder()
		arx.ServeHTTP(rec, r)
		body := rec.Body.String()
		if r.URL.Path == path && first {
			first = false
			body = strings.Replace(body, "</body>", `<script src="/test.js"></script></body>`, 1)
		}
		for name, values := range rec.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(rec.Code)
		io.WriteString(w, body)
	}))
	defer server.Close()

	var problems strings.Builder
	cmd := exec.CommandContext(t.Context(), browser, "--headless=new", "--user-data-dir="+t.TempDir(),
		"--enable-logging=stderr", "--virtual-time-budget=8000", "--dump-dom", server.URL+path)
	cmd.Stderr = &problems
	page, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v\n%s", err, &problems)
	}
	for line := range strings.Lines(problems.String()) {
		if strings.Contains(line, "Content Security Policy") || strings.Contains(line, "Uncaught") {
			t.Errorf("the browser has a problem: %s", line)
		}
	}
	return string(page)
}

func waitingSite(t *testing.T) *site {
	t.Helper()
	s := newSite(t, ip)
	s.socket = dockerSocket(t)
	if err := s.proxy.SetDomain(t.Context(), "waiting.example.org"); err != nil {
		t.Fatal(err)
	}
	return s
}

const lostHidden = `role="alert" hidden=""`

func TestPageRefreshesItself(t *testing.T) {
	s := waitingSite(t)
	page := browse(t, s, `
		document.getElementById("domain").setAttribute("data-same", "");
		document.querySelector("#server .panel").setAttribute("data-old", "");`,
		func(http.ResponseWriter) bool {
			if err := s.proxy.SetDomain(t.Context(), domain); err != nil {
				t.Error(err)
			}
			return false
		})
	wantText(t, page, "HTTPS works", "https://"+domain, "data-same", lostHidden)
	if strings.Contains(page, "Not ready") || strings.Contains(page, "data-old") {
		t.Errorf("the page has old values:\n%s", page)
	}
}

func TestPageTellsWhenArxDoesNotAnswer(t *testing.T) {
	page := browse(t, waitingSite(t), "", func(w http.ResponseWriter) bool {
		w.WriteHeader(http.StatusInternalServerError)
		return true
	})
	wantText(t, page, "Not ready", "arx does not answer")
	if strings.Contains(page, lostHidden) {
		t.Error("the page hides that arx does not answer")
	}
}

func TestPageOpensTheLoginWhenTheSessionEnds(t *testing.T) {
	s := waitingSite(t)
	page := browse(t, s, "", func(http.ResponseWriter) bool {
		s.cookie = &http.Cookie{Name: sessionCookie, Value: "x"}
		return false
	})
	wantText(t, page, `action="/login"`)
}

func TestFormsShowThatTheyAreOnTheirWay(t *testing.T) {
	same := func(http.ResponseWriter) bool { return false }
	const send = `const form = document.querySelector("form");
		const send = () => form.dispatchEvent(new SubmitEvent("submit", { bubbles: true }));`
	page := browse(t, waitingSite(t), send+`addEventListener("load", () => setTimeout(send, 100));`, same)
	wantText(t, page, `action="/logout" data-busy=""`)
	page = browse(t, waitingSite(t), send+`send(); addEventListener("load", () => setTimeout(() => dispatchEvent(new Event("pageshow")), 100));`, same)
	if strings.Contains(page, "data-busy") {
		t.Error("the form is busy after the user goes back")
	}
}

func TestTheUserConfirmsTheRemoval(t *testing.T) {
	page := browse(t, waitingSite(t), `
		const dialog = document.getElementById("remove"), open = [dialog.checkVisibility()];
		document.querySelector("[popovertarget=remove]").click();
		open.push(dialog.checkVisibility());
		document.querySelector("[popovertargetaction=hide]").click();
		open.push(dialog.checkVisibility());
		document.title = open.join();`, func(http.ResponseWriter) bool { return false })
	wantText(t, page, "<title>false,true,false</title>")
}

func TestPageLayout(t *testing.T) {
	page := browse(t, waitingSite(t), `
		addEventListener("load", () => {
			// Chrome limits window sizes, so resize the page container.
			const body = document.body;
			const help = document.querySelector(".notice details");
			document.title = [320, 768, 1280].map(width => {
				body.style.width = width + "px";
				const grid = getComputedStyle(document.querySelector("#server"));
				return grid.gridTemplateColumns.split(" ").length + "/" + (body.scrollWidth <= width);
			}).join();
			if (!help || help.open) document.title = "Expected collapsed HTTPS help";
			else help.open = true;
		});`, func(http.ResponseWriter) bool { return false })
	wantText(t, page, "<title>2/true,2/true,4/true</title>", "<details open")
}

func TestProjectsPage(t *testing.T) {
	s := newSite(t, ip)
	if _, err := s.db.Exec("INSERT INTO projects(name) VALUES (?)", strings.Repeat("x", 64)); err != nil {
		t.Fatal(err)
	}
	page := browseAt(t, s, `
 addEventListener("load",()=>{
 const form=document.querySelector(".editor");
 form.closest("details").open=true;
 const select=form.querySelector("select"),branch=form.querySelector("[name=branch]");
 select.value="git";
 const git=branch.checkVisibility();
 select.value="compose";
 const visible=git&&!branch.checkVisibility()&&form.querySelector(".compose").checkVisibility()&&!form.querySelector(".git").checkVisibility();
 document.title=[visible,...[320,768,1280].map(width=>{
 document.body.style.width=width+"px";
 return document.body.scrollWidth<=width;
 })].join();
 });`, func(http.ResponseWriter) bool { return false }, "/projects")
	wantText(t, page, "<title>true,true,true,true</title>")
}

// Only the state of a work that runs blinks: the others wait for the admin.
func TestPageBlinksOnlyForWork(t *testing.T) {
	s := shop(t)
	for _, state := range []string{"Deploying", "Changed", "Deleting", "Deployed"} {
		id, err := catalog.SaveService(t.Context(), s.db, catalog.Service{ProjectID: 1, Name: state, Kind: "image", Source: "nginx"})
		if err == nil {
			err = catalog.SetState(t.Context(), s.db, id, state)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	page := browseAt(t, s, `
 addEventListener("load",()=>{
 document.title=[...document.querySelectorAll(".row .state")].map(state=>state.textContent+" "+getComputedStyle(state,"::before").animationName).join();
 });`, func(http.ResponseWriter) bool { return false }, "/projects")
	wantText(t, page, "<title>Changed none,Deleting none,Deployed none,Deploying blink,Draft none</title>")
}

func TestGitHubPage(t *testing.T) {
	s := newSite(t, ip)
	s.socket = dockerSocket(t)
	// The longest names of GitHub, and the longest text about the address.
	if _, err := s.db.Exec(`INSERT INTO settings (name, value) VALUES ('github-app', '42'), ('github-slug', ?), ('github-owner', ?),
		('github-hook-url', ?)`, strings.Repeat("W", 34), strings.Repeat("W", 39), "https://"+strings.Repeat("w", 60)+".example.com/hooks/github"); err != nil {
		t.Fatal(err)
	}
	page := browse(t, s, `
		addEventListener("load", () => {
			const dialog = document.getElementById("disconnect"), open = [dialog.checkVisibility()];
			document.querySelector("[popovertarget=disconnect]").click();
			open.push(dialog.checkVisibility());
			const fits = [320, 768, 1280].map(width => {
				document.body.style.width = width + "px";
				return document.body.scrollWidth <= width && dialog.getBoundingClientRect().right <= innerWidth;
			});
			dialog.querySelector("[popovertargetaction=hide]").click();
			document.title = [...open, dialog.checkVisibility(), ...fits].join();
		});`, func(http.ResponseWriter) bool { return false })
	wantText(t, page, "<title>false,true,false,true,true,true</title>", `action="/github/disconnect"`, `action="/github/hook"`, "but arx is at")
}

// widths gives true for each screen width where the page needs no horizontal
// scroll bar.
const widths = `[320,768,1280].map(width=>{document.body.style.width=width+"px";return document.body.scrollWidth<=width;})`

func TestServicePageInABrowser(t *testing.T) {
	s := shop(t)
	name := strings.Repeat("x", 64)
	// After an edit, the page has all the buttons.
	if _, err := s.db.Exec("UPDATE services SET name=?,state='Changed'", name); err != nil {
		t.Fatal(err)
	}
	if _, err := s.jobs.Add(t.Context(), 1, "deploy", "webhook", strings.Repeat("y", 80)); err != nil {
		t.Fatal(err)
	}
	page := browseAt(t, s, `
 addEventListener("load",()=>{
 const dialog=document.getElementById("remove"),open=[dialog.checkVisibility()];
 document.querySelector("[popovertarget=remove]").click();
 open.push(dialog.checkVisibility());
 document.querySelector("[popovertargetaction=hide]").click();
 open.push(dialog.checkVisibility());
 document.title=[...open,...`+widths+`].join();
 });`, func(http.ResponseWriter) bool { return false }, "/services/1")
	wantText(t, page, "<title>false,true,false,true,true,true</title>", name, "Queued", ">Start<", ">Restart<", ">Stop<", `action="/jobs/1/cancel"`)
}

func TestJobPageInABrowser(t *testing.T) {
	s := shop(t)
	long := "a long line of a build without spaces" + strings.Repeat("/0123456789", 20)
	fakeDocker(t, `i=0; while [ $i -lt 200 ]; do echo "$i `+long+`"; i=$((i+1)); done; echo "the last line"`)
	s.work(t)
	job := s.deploy(t)
	s.get(job)
	page := browseAt(t, s, `
 addEventListener("load",()=>{
 const box=document.querySelector(".output").getBoundingClientRect(),text=document.querySelector(".output pre").getBoundingClientRect();
 // The start of the output is over the box, and the end is in view.
 const end=text.top<box.top&&text.bottom<=box.bottom;
 // A page that started before the end of the job has the form that cancels.
 const cancel=document.querySelector(".job").appendChild(document.createElement("form"));
 const before=cancel.checkVisibility();
 cancel.className="live";
 document.title=[end,before,cancel.checkVisibility(),...`+widths+`].join();
 });`, func(http.ResponseWriter) bool { return false }, job)
	wantText(t, page, "<title>true,true,false,true,true,true</title>", "the last line", "Done")
}

func TestLogsPageInABrowser(t *testing.T) {
	s := logsShop(t)
	long := "a long line of an app without spaces" + strings.Repeat("/0123456789", 20)
	fakeDocker(t, `i=0; while [ $i -lt 200 ]; do echo "$i `+long+`"; i=$((i+1)); done; echo "the last line"`)
	page := browseAt(t, s, `
 addEventListener("load",()=>{
 const box=document.querySelector(".output").getBoundingClientRect(),text=document.querySelector(".output pre").getBoundingClientRect();
 // The start of the logs is over the box, and the end is in view.
 const end=text.top<box.top&&text.bottom<=box.bottom;
 // The text for a page that follows goes away at the end.
 document.title=[end,document.querySelector(".live").checkVisibility(),...`+widths+`].join();
 });`, func(http.ResponseWriter) bool { return false }, "/services/1/logs")
	wantText(t, page, "<title>true,false,true,true,true</title>", "the last line", "The containers stopped.")
}

func TestGitHubAppPageInABrowser(t *testing.T) {
	s := newSite(t, ip)
	s.host = ip
	page := browseAt(t, s, `addEventListener("load",()=>{document.title=`+widths+`.join();});`, func(http.ResponseWriter) bool { return false }, "/github")
	wantText(t, page, "<title>true,true,true</title>", `name="manifest"`, "Create the App on GitHub")
}

// GitHub sends the browser back to arx from another site. A real browser
// then keeps the session cookie for itself, and sends it again when the page
// of arx sends the browser on.
func TestGitHubAppPageConnectsFromAnotherSite(t *testing.T) {
	fakeAPI(t)
	s := newSite(t, ip)
	arx := NewServer(s.db, s.proxy, s.socket, s.jobs).Handler
	var mu sync.Mutex
	cookies := map[string]string{} // The cookies that arx got with each path.
	end := make(chan string, 1)    // The home page, at the end.
	done := end
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start": // The login: the browser gets the cookie as arx sends it.
			setSession(w, s.cookie.Value, 3600)
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, `<meta http-equiv="refresh" content="0; url=/github">`)
			return
		case "/test.js": // The admin chooses the button.
			w.Header().Set("Content-Type", "text/javascript")
			io.WriteString(w, `addEventListener("load", () => document.querySelector("[name=manifest] + button").click());`)
			return
		}
		r.Host = ip // The public address of arx, as the admin uses it.
		rec := httptest.NewRecorder()
		arx.ServeHTTP(rec, r)
		body := rec.Body.String()
		mu.Lock()
		cookies[r.URL.Path] = r.Header.Get("Cookie")
		if r.URL.Path == "/" && end != nil {
			end <- body
			end = nil
		}
		mu.Unlock()
		if r.URL.Path == "/github" {
			body = strings.Replace(body, "</body>", `<script src="/test.js"></script></body>`, 1)
		}
		for name, values := range rec.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(rec.Code)
		io.WriteString(w, body)
	}))
	defer server.Close()
	// For a browser, "localhost" is another site than "127.0.0.1".
	var manifest string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" { // The icon of the site.
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		manifest = r.PostFormValue("manifest")
		mu.Unlock()
		// The admin confirms the name of the App, and GitHub sends the browser back.
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<meta http-equiv="refresh" content="0; url=`+server.URL+`/github/callback?code=good-code&amp;state=`+url.QueryEscape(r.URL.Query().Get("state"))+`">`)
	}))
	defer hub.Close()
	old := gitHub
	gitHub = strings.Replace(hub.URL, "127.0.0.1", "localhost", 1)
	defer func() { gitHub = old }()

	// The browser goes from page to page as long as it needs: the test stops
	// it at the home page.
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	var problems strings.Builder
	cmd := exec.CommandContext(ctx, chromium(t), "--headless=new", "--user-data-dir="+t.TempDir(), "--enable-logging=stderr", server.URL+"/start")
	cmd.Stderr = &problems
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	page := ""
	select {
	case page = <-done:
	case <-ctx.Done():
	}
	stop()
	cmd.Wait()
	if strings.Contains(problems.String(), "Content Security Policy") {
		t.Errorf("the browser has a problem:\n%s", &problems)
	}
	mu.Lock()
	defer mu.Unlock()
	session := sessionCookie + "=" + s.cookie.Value
	if cookies["/github"] != session || cookies["/github/callback"] != "" || cookies["/github/connect"] != session || !strings.Contains(manifest, `"default_events":["push"]`) {
		t.Errorf("the cookies that the browser sent: %q, the manifest: %s", cookies, manifest)
	}
	s.wantApp(t, storedApp, appKey(), "the-hook-secret")
	wantText(t, page, "Docker Engine")
}

func TestContainerPagesKeepChangesOnRefresh(t *testing.T) {
	for _, path := range []string{"/services/1", "/projects"} {
		s := shop(t)
		page := browseAt(t, s, `document.querySelector("[name=env]").setAttribute("data-edit","saved");`, func(http.ResponseWriter) bool {
			if _, err := s.db.Exec("UPDATE services SET state='Deployed'"); err != nil {
				t.Error(err)
			}
			return false
		}, path)
		wantText(t, page, `data-edit="saved"`, "Deployed", "Unknown", lostHidden)
	}
}

// The home page is also the answer to a form that arx refused, at an address
// that has no page of its own.
func TestPageRefreshesItselfAfterARefusedForm(t *testing.T) {
	page := browse(t, newSite(t, ip), `
		document.getElementById("domain").value = "missing.example.com";
		document.getElementById("domain").form.submit();`,
		func(http.ResponseWriter) bool { return false })
	wantText(t, page, "missing.example.com has no address", lostHidden)
}

// Another tab deleted a service: the page that still shows it goes on.
func TestPageRefreshesItselfWhenAPartIsGone(t *testing.T) {
	s := shop(t)
	page := browseAt(t, s, "", func(http.ResponseWriter) bool {
		if _, err := s.db.Exec("DELETE FROM services"); err != nil {
			t.Error(err)
		}
		return false
	}, "/projects")
	wantText(t, page, lostHidden)
}

// A job from a webhook or from another tab changes the buttons, the queue and
// the history on the page of the service while it is open.
func TestServicePageFollowsItsJobs(t *testing.T) {
	s := shop(t)
	page := browseAt(t, s, "", func(http.ResponseWriter) bool {
		if _, err := s.db.Exec("UPDATE services SET state='Deployed'"); err != nil {
			t.Error(err)
		}
		if _, err := s.jobs.Add(t.Context(), 1, "restart", "manual", ""); err != nil {
			t.Error(err)
		}
		return false
	}, "/services/1")
	wantText(t, page, `value="stop"`, `action="/jobs/1/cancel"`, `<span>manual</span>`, lostHidden)
}

// Cross-Origin-Resource-Policy keeps the files of arx from the pages of
// another origin. A page of arx still gets each of its files.
func TestPageGetsItsFiles(t *testing.T) {
	page := browse(t, waitingSite(t), `
		addEventListener("load", async () => {
			await document.fonts.load("16px VT323");
			const files = performance.getEntriesByType("resource").map((file) => new URL(file.name).pathname + " " + file.responseStatus);
			document.title = [...new Set(files)].sort().join() + ", logo " + (document.querySelector("header img").naturalWidth > 0) + ", font " + document.fonts.check("16px VT323");
		});`, func(http.ResponseWriter) bool { return false })
	wantText(t, page, "<title>/app.js 200,/logo.svg 200,/style.css 200,/test.js 200,/vt323.woff2 200, logo true, font true</title>")
}

// The part with the buttons of a service gets new values while a person is
// on one of its buttons with the keyboard. The person stays on the same
// button, and Enter still does what the button says. When the new part has
// no such button, the focus goes to no other one.
func TestPageKeepsThePersonOnTheButton(t *testing.T) {
	const script = `
		const first = document.querySelector('button[value="restart"]');
		first.focus();
		setTimeout(() => {
			const on = document.activeElement;
			document.title = (on.value ?? on.localName) + " " + document.contains(first);
		}, 7000);`
	for want, change := range map[string]func(s *site) error{
		// A job from another tab: the part has its line now, and the same buttons.
		"<title>restart false</title>": func(s *site) error {
			_, err := s.jobs.Add(t.Context(), 1, "deploy", "manual", "")
			return err
		},
		// A stopped service has no restart.
		"<title>body false</title>": func(s *site) error {
			_, err := s.db.Exec("UPDATE services SET state='Stopped'")
			return err
		},
	} {
		s := shop(t)
		if _, err := s.db.Exec("UPDATE services SET state='Deployed'"); err != nil {
			t.Fatal(err)
		}
		page := browseAt(t, s, script, func(http.ResponseWriter) bool {
			if err := change(s); err != nil {
				t.Error(err)
			}
			return false
		}, "/services/1")
		wantText(t, page, want, lostHidden)
	}
}
