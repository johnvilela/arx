package web

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// logsShop is a shop with a socket that Docker accepts: without one, the page
// does not start Docker, and a test of a refusal proves nothing.
func logsShop(t *testing.T) *site {
	t.Helper()
	s := shop(t)
	s.socket = "/missing/docker.sock"
	return s
}

// The logs come from the app of somebody else: they must stay text.
func TestLogsPageShowsTheLogsAsText(t *testing.T) {
	s := logsShop(t)
	fakeDocker(t, `echo "$@"
		printf 'app-1  | 2026-12-31T04:17:28Z <script>alert(1)</script>\n'
		printf 'app-1  | </pre><img src=x onerror=alert(2)> a & b "c"\n'
		printf '\r\033[Kapp-1 exited with code 0\n'
		printf 'cut \033[3'; sleep 0.05; printf '1mlater\033'; sleep 0.05; printf '[0m.\n'
		printf '\033[1;31mred\033[0m\033]0;x\007\n'`)
	var project string
	if err := s.db.QueryRow("SELECT 'arx-s'||run_id FROM services").Scan(&project); err != nil {
		t.Fatal(err)
	}
	code, body := s.get("/services/1/logs")
	if code != 200 || strings.Contains(body, "sensitive") {
		t.Fatalf("status = %d, want 200 without the value of a variable:\n%s", code, body)
	}
	wantText(t, body, "<title>Logs of Web · arx</title>", "Shop", `href="/services/1"`,
		" --project-name "+project+" --env-file /dev/null logs --follow --tail 200 --timestamps\n",
		"&lt;script&gt;alert(1)&lt;/script&gt;\n",
		"&lt;/pre&gt;&lt;img src=x onerror=alert(2)&gt; a &amp; b &#34;c&#34;\n",
		"\napp-1 exited with code 0\ncut later.\nred\n</pre>", "The containers stopped.")
	if !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
		t.Errorf("the page has no end:\n%s", body)
	}
	for _, bad := range []string{"<script>alert", "<img src=x", "\x1b", "\a", "\r", "[K", "[1;31m", "[0m", "31m", "0;x"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page has %q:\n%q", bad, body)
		}
	}
}

// Docker ends without a line and without an error when the service has no
// containers.
func TestLogsPageTellsWhyThereAreNoLogs(t *testing.T) {
	s := logsShop(t)
	fakeDocker(t, "exit 0")
	code, body := s.get("/services/1/logs")
	wantText(t, body, "<pre></pre>", "There are no logs.", "Back to the service", "</html>")
	if code != 200 || strings.Contains(body, "The containers stopped") {
		t.Errorf("status = %d, want 200 and only one reason:\n%s", code, body)
	}
	fakeDocker(t, `echo "failed to connect to the docker API <b>"; exit 1`)
	code, body = s.get("/services/1/logs")
	wantText(t, body, "<pre>failed to connect to the docker API &lt;b&gt;\n</pre>", "Docker could not read the logs.", "</html>")
	if code != 200 || strings.Contains(body, "The containers stopped") || strings.Contains(body, "There are no logs") {
		t.Errorf("status = %d, want 200 and only one reason:\n%s", code, body)
	}
}

// Docker does not run for a visitor without a session, or for a service
// that is not there.
func TestLogsNeedASessionAndAService(t *testing.T) {
	s := logsShop(t)
	calls := filepath.Join(t.TempDir(), "calls")
	fakeDocker(t, `echo "$@" >> `+calls)
	// With a session and a service, Docker runs: the file shows it.
	if code, _ := s.get("/services/1/logs"); code != 200 {
		t.Fatalf("status = %d, want 200", code)
	}
	if err := os.Remove(calls); err != nil {
		t.Fatalf("Docker did not run: %v", err)
	}
	for _, cookie := range []string{"", "x", s.cookie.Value + "x"} {
		req := httptest.NewRequest("GET", "/services/1/logs", nil)
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		}
		rec := send(s.db, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" || strings.Contains(rec.Body.String(), "Web") {
			t.Errorf("cookie %q = %d, want a redirect to /login", cookie, rec.Code)
		}
	}
	for _, path := range []string{"/services/2/logs", "/services/0/logs", "/services/-1/logs", "/services/abc/logs", "/services/1x/logs", "/services/1;2/logs", "/services/1/logs/x"} {
		if code, body := s.get(path); code != http.StatusNotFound || strings.Contains(body, "Web") {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}
	// The page only reads: a form has no use for it.
	if code, _ := s.send(form("/services/1/logs")); code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d, want 405", code)
	}
	if _, err := s.db.Exec("DROP TABLE jobs; DROP TABLE services"); err != nil {
		t.Fatal(err)
	}
	if code, body := s.get("/services/1/logs"); code != http.StatusInternalServerError || strings.Contains(body, "services") {
		t.Errorf("without the services = %d %q, want 500 without details", code, body)
	}
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Docker ran: %v", err)
	}
}

// followedDocker is a fake Docker that says "started" and then runs the
// script, like Docker with containers that run. The function tells if its
// process is still there.
func followedDocker(t *testing.T, script string) (alive func() bool) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "pid")
	fakeDocker(t, "echo $$ > "+file+"; echo started; "+script)
	return func() bool {
		t.Helper()
		text, err := os.ReadFile(file)
		pid, _ := strconv.Atoi(strings.TrimSpace(string(text)))
		if err != nil || pid < 1 {
			t.Fatalf("Docker did not start: %q, %v", text, err)
		}
		return syscall.Kill(pid, 0) == nil
	}
}

func TestLogsPageStopsDockerWhenTheVisitorGoesAway(t *testing.T) {
	s := logsShop(t)
	alive := followedDocker(t, "sleep 60")
	server, res, top := s.visit(t, "/services/1/logs")
	wantText(t, top, "<title>Logs of Web · arx</title>", "<pre>started\n")
	if strings.Contains(top, `class="result"`) || !alive() {
		t.Fatalf("the logs ended before the visitor went away:\n%s", top)
	}
	res.Body.Close()
	closeSoon(t, server)
	if alive() {
		t.Error("Docker runs without a visitor")
	}
}

// A visitor that stays but takes no text cannot keep Docker running.
func TestLogsPageStopsDockerWhenTheVisitorTakesNoText(t *testing.T) {
	s := logsShop(t)
	alive := followedDocker(t, `exec yes "a line of an app that writes much and fast"`)
	closeSoon(t, s.sleepy(t, "/services/1/logs"))
	if alive() {
		t.Error("Docker runs for a visitor that takes no text")
	}
}

// follow opens the page of the logs on a real server, like open.
func (s *site) follow(t *testing.T, server *httptest.Server, status int, until string) (*http.Response, string) {
	t.Helper()
	return s.open(t, server, "/services/1/logs", status, until)
}

// open opens a page on a real server and returns the answer and the page
// until the text. It looks at the status first: a page that follows has no
// end, and a test that waits for one leaves its Docker behind when its time
// is over.
func (s *site) open(t *testing.T, server *httptest.Server, path string, status int, until string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(s.cookie)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != status {
		t.Fatalf("status = %d, want %d", res.StatusCode, status)
	}
	page := ""
	for buffer := make([]byte, 4096); !strings.Contains(page, until); {
		n, err := res.Body.Read(buffer)
		page += string(buffer[:n])
		if err != nil && !strings.Contains(page, until) {
			t.Fatalf("the page ended before %q: %v\n%s", until, err, page)
		}
	}
	return res, page
}

// Each follower costs the server two processes of Docker.
func TestLogsPageHasTwoFollowersAtMost(t *testing.T) {
	s := logsShop(t)
	open := waitingDocker(t)
	server := httptest.NewServer(NewServer(s.db, s.proxy, s.socket, s.jobs).Handler)
	t.Cleanup(server.Close)
	var followers []*http.Response
	for range 2 {
		res, _ := s.follow(t, server, 200, "started\n")
		followers = append(followers, res)
	}
	_, page := s.follow(t, server, http.StatusTooManyRequests, "</html>")
	wantText(t, page, "<title>Logs of Web · arx</title>", "Two pages already follow logs. Close one of them, then open this page again.", `href="/services/1"`)
	if strings.Contains(page, "<pre>") || strings.Contains(page, "started") {
		t.Errorf("the third follower has logs:\n%s", page)
	}
	// The followers end with Docker: the next visitors get the logs again.
	if err := os.WriteFile(open, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, res := range followers {
		rest, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		wantText(t, string(rest), "finished\n</pre>", "The containers stopped.", "</html>")
	}
	for range 3 {
		if _, page := s.follow(t, server, 200, "</html>"); !strings.Contains(page, "finished\n</pre>") {
			t.Errorf("after the end of the followers, the page has no logs:\n%s", page)
		}
	}
}

// A container that runs and says nothing gives arx no text to send, so the
// time that a visitor has to take the text never starts. Such pages must not
// keep the followers for ever: a page of logs has its own time.
func TestLogsPageEndsAfterItsTime(t *testing.T) {
	s := logsShop(t)
	logsTime = time.Second
	t.Cleanup(func() { logsTime = 30 * time.Minute })
	started := filepath.Join(t.TempDir(), "pids")
	fakeDocker(t, "echo $$ >> "+started+"; echo started; exec sleep 60")
	server := httptest.NewServer(NewServer(s.db, s.proxy, s.socket, s.jobs).Handler)
	t.Cleanup(server.Close)
	var followers []*http.Response
	for range 2 {
		res, _ := s.follow(t, server, 200, "started\n")
		followers = append(followers, res)
	}
	// The visitors stay and take all the text that comes.
	for _, res := range followers {
		rest := make(chan string, 1)
		go func() {
			page, _ := io.ReadAll(res.Body)
			rest <- string(page)
		}()
		select {
		case page := <-rest:
			wantText(t, page, "</pre>", `<p class="result">arx ends a page of logs after 30 minutes. Open it again to go on.</p>`, "</html>")
		case <-time.After(10 * time.Second):
			t.Fatal("the page of a container that says nothing has no end")
		}
	}
	pids, err := os.ReadFile(started)
	if err != nil || strings.Count(string(pids), "\n") != 2 {
		t.Fatalf("Docker started %q, %v, want two times", pids, err)
	}
	for _, text := range strings.Fields(string(pids)) {
		if pid, err := strconv.Atoi(text); err != nil || syscall.Kill(pid, 0) == nil {
			t.Errorf("the Docker %s runs after the end of its page: %v", text, err)
		}
	}
	// The next visitor gets the logs.
	s.follow(t, server, 200, "started\n")
}

// A service that runs and prints nothing still gets its page at once: an
// empty tab says nothing about what goes on.
func TestLogsPageOfAQuietServiceComesAtOnce(t *testing.T) {
	s := logsShop(t)
	// Without the first part, the page comes only at the end of its time.
	logsTime = 10 * time.Second
	t.Cleanup(func() { logsTime = 30 * time.Minute })
	fakeDocker(t, "exec sleep 60")
	server := httptest.NewServer(NewServer(s.db, s.proxy, s.socket, s.jobs).Handler)
	t.Cleanup(server.Close)
	_, top := s.follow(t, server, 200, "<pre>")
	wantText(t, top, "<title>Logs of Web · arx</title>", "The last 200 lines of each container")
	if strings.Contains(top, `class="result"`) {
		t.Errorf("the top of the page came only with its end:\n%s", top)
	}
}

// An open page of logs does not delay the stop of arx, and Docker stops too.
func TestLogsPageEndsWhenArxStops(t *testing.T) {
	s := logsShop(t)
	alive := followedDocker(t, "sleep 60")
	server := NewServer(s.db, s.proxy, s.socket, s.jobs)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	req, err := http.NewRequestWithContext(t.Context(), "GET", "http://"+listener.Addr().String()+"/services/1/logs", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(s.cookie)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	page := ""
	for buffer := make([]byte, 4096); !strings.Contains(page, "started\n"); {
		n, err := res.Body.Read(buffer)
		page += string(buffer[:n])
		if err != nil {
			t.Fatalf("the page ended before the logs: %v\n%s", err, page)
		}
	}
	// Without the stop of the page, the wait has no end. The time is long,
	// for a computer that has much other work.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		t.Fatalf("stop = %v, want no wait for the page", err)
	}
	// Docker did not fail: the page does not say so.
	if rest, _ := io.ReadAll(res.Body); strings.Contains(string(rest), "Docker could not") {
		t.Errorf("the page blames Docker:\n%s", rest)
	}
	if alive() {
		t.Error("Docker runs after the stop of arx")
	}
}
