//go:build browser

package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

// browse opens the home page in a real browser. It returns the page after
// some seconds, when script ran and the page refreshed itself. The function
// change runs before the answers after the first one, and can send its own.
func browse(t *testing.T, s *site, script string, change func(w http.ResponseWriter) bool) string {
	return browseAt(t, s, script, change, "/")
}

func browseAt(t *testing.T, s *site, script string, change func(http.ResponseWriter) bool, path string) string {
	t.Helper()
	browser := ""
	for _, name := range []string{"chromium", "google-chrome", "chromium-browser"} {
		if path, err := exec.LookPath(name); err == nil {
			browser = path
			break
		}
	}
	if browser == "" {
		t.Fatal("install Chromium or Google Chrome")
	}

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

func TestGitHubPage(t *testing.T) {
	s := newSite(t, ip)
	s.proxy = nil
	s.socket = dockerSocket(t)
	// The longest login of GitHub.
	if _, err := s.db.Exec("INSERT INTO settings (name, value) VALUES ('github', ?)", strings.Repeat("W", 39)); err != nil {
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
	wantText(t, page, "<title>false,true,false,true,true,true</title>", `action="/github"`)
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
