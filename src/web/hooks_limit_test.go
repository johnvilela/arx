package web

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// serve starts arx on a real port, as one server for all requests. It
// returns the address.
func (s *site) serve(t *testing.T) string {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	server.Config = NewServer(s.db, s.proxy, s.socket, s.jobs)
	server.Start()
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

// caller is another computer that sends its request to arx in parts.
type caller struct {
	t    *testing.T
	conn net.Conn
	read *bufio.Reader
}

// connect opens a connection that the test closes. No step waits for arx
// for more than 10 seconds: less than the time that arx gives a request.
func connect(t *testing.T, address string) *caller {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	return &caller{t, conn, bufio.NewReader(conn)}
}

func (c *caller) send(text string) {
	c.t.Helper()
	if _, err := io.WriteString(c.conn, text); err != nil {
		c.t.Fatal(err)
	}
}

// answer reads the next answer of arx, without the date. The status 100
// says that arx reads the body now.
func (c *caller) answer() (int, http.Header, string) {
	c.t.Helper()
	response, err := http.ReadResponse(c.read, nil)
	if err != nil {
		c.t.Fatalf("no answer of arx: %v", err)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	response.Header.Del("Date")
	return response.StatusCode, response.Header, string(body)
}

// head is the start of a request that waits until arx asks for the body.
func head(path string, size int, headers ...string) string {
	text := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: arx.example.com\r\nContent-Length: %d\r\nExpect: 100-continue\r\n", path, size)
	for i := 0; i < len(headers); i += 2 {
		text += headers[i] + ": " + headers[i+1] + "\r\n"
	}
	return text + "\r\n"
}

// deliver sends a push like GitHub does, to the real port.
func deliver(t *testing.T, address, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("POST", "http://"+address+"/hooks/github", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-Hub-Signature-256", signed(appSecret, body))
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	text, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(text)
}

// Callers without the secret can send a body too: arx hears only a few of
// them at the same time, so their bodies cannot fill the memory.
func TestWebhooksHearFewCallersAtTheSameTime(t *testing.T) {
	s := connected(t)
	path := s.hookPath(t, 1)
	s.newHook(t, 1)
	address := s.serve(t)
	body := appPush("org/app", "refs/heads/main", "x")

	// Each caller says that a body comes, and sends nothing. arx asks the
	// first ones for the body and waits. It refuses the others at once.
	var heard []*caller
	var busy http.Header
	refused := 0
	for i, target := range []string{"/hooks/github", path, "/hooks/1", "/hooks/abc"} {
		for range 10 {
			c := connect(t, address)
			c.send(head(target, len(body)))
			code, header, text := c.answer()
			switch {
			case code == http.StatusContinue && i < 2:
				heard = append(heard, c)
			case code == http.StatusServiceUnavailable && text == "arx is busy. Send the request again.\n" && header.Get("Retry-After") == "5":
				// The same answer for a webhook and for an address without one.
				if busy == nil {
					busy = header
				}
				if !reflect.DeepEqual(header, busy) {
					t.Errorf("the refusal of %s has %v, want %v", target, header, busy)
				}
				refused++
			default:
				t.Fatalf("a caller of %s got %d %q %v, want 100 or 503", target, code, text, header)
			}
		}
	}
	if len(heard) != 8 || refused != 32 {
		t.Fatalf("arx hears %d callers and refused %d, want 8 and 32", len(heard), refused)
	}
	// GitHub has to send its push again later.
	if code, text := deliver(t, address, body); code != http.StatusServiceUnavailable {
		t.Errorf("a push while arx is busy = %d %q, want 503", code, text)
	}
	s.deployed(t, "a push while arx is busy", s.event("ping", "{}"))

	// The callers end: without the secret, the usual answer.
	for _, c := range heard {
		c.send(body)
		if code, _, text := c.answer(); code != http.StatusNotFound || text != "404 page not found\n" {
			t.Errorf("a caller without the secret = %d %q, want 404", code, text)
		}
	}
	// Then arx hears GitHub again, and as many callers as before.
	code, text := deliver(t, address, body)
	s.deployed(t, "a push after the callers", &httptest.ResponseRecorder{Code: code, Body: bytes.NewBufferString(text)}, "Web")
	for i := range 9 {
		c := connect(t, address)
		c.send(head("/hooks/github", len(body)))
		if code, _, _ := c.answer(); (code == http.StatusContinue) != (i < 8) {
			t.Errorf("caller %d after the others = %d, want that arx hears 8 again", i, code)
		}
	}
}

// A caller that does not send its body loses its place after a short time.
func TestWebhookDoesNotWaitForASlowBody(t *testing.T) {
	s := connected(t)
	defer func(old time.Duration) { hookWait = old }(hookWait)
	hookWait = 100 * time.Millisecond
	address := s.serve(t)
	body := appPush("org/app", "refs/heads/main", "x")
	half := len(body) / 2

	// These callers have the signature of GitHub and send the half of the body.
	var slow []*caller
	for range 8 {
		c := connect(t, address)
		c.send(head("/hooks/github", len(body), "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body)))
		if code, _, _ := c.answer(); code != http.StatusContinue {
			t.Fatalf("a caller = %d, want that arx asks for the body", code)
		}
		c.send(body[:half])
		slow = append(slow, c)
	}
	for _, c := range slow {
		if code, _, text := c.answer(); code != http.StatusNotFound || text != "404 page not found\n" {
			t.Errorf("a slow caller = %d %q, want 404", code, text)
		}
		// arx closed the connection: what comes later is not a new request.
		io.WriteString(c.conn, body[half:]+head("/hooks/github", len(body), "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body))+body)
		if response, err := http.ReadResponse(c.read, nil); err == nil {
			t.Errorf("arx answered %d on the connection of a slow caller", response.StatusCode)
		}
	}
	s.deployed(t, "the slow callers", s.event("ping", "{}"))
	code, text := deliver(t, address, body)
	s.deployed(t, "a push after the slow callers", &httptest.ResponseRecorder{Code: code, Body: bytes.NewBufferString(text)}, "Web")
}

// The short time is only for the body: a deployment that has to wait for
// the database longer than that still gets its job.
func TestWebhookTimeIsOnlyForTheBody(t *testing.T) {
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	defer func(old time.Duration) { hookWait = old }(hookWait)
	hookWait = 50 * time.Millisecond
	address := s.serve(t)
	body := appPush("org/app", "refs/heads/main", "x")
	for name, request := range map[string]string{
		"a push":                  head("/hooks/github", len(body), "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body)) + body,
		"a script without a body": head(path, 0, "Authorization", "Bearer "+secret),
	} {
		// Another change holds the database.
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec("UPDATE jobs SET state='Done'"); err != nil {
			t.Fatal(err)
		}
		c := connect(t, address)
		c.send(strings.Replace(request, "Expect: 100-continue\r\n", "", 1))
		time.Sleep(6 * hookWait)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if code, _, text := c.answer(); code != http.StatusAccepted {
			t.Errorf("%s that waits for the database = %d %q, want 202", name, code, text)
		}
	}
}

// A caller that tells a size of more than 1 MiB gets its answer before arx
// reads a byte, and a body without a size ends at 1 MiB.
func TestWebhookRefusesABigBodyBeforeItReadsIt(t *testing.T) {
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	unknown := s.call("/hooks/1", "")
	push := appPush("org/app", "refs/heads/main", "x")
	for _, target := range []string{"/hooks/github", path, "/hooks/1"} {
		req := httptest.NewRequest("POST", target, unread{t})
		req.ContentLength = 1<<20 + 1
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
		refused(t, "a size of 1 MiB and 1 byte for "+target, rec, unknown)
	}
	// The limit itself is a body that arx reads.
	full := push + strings.Repeat(" ", 1<<20-len(push))
	s.deployed(t, "a body of 1 MiB", s.event("push", full), "Web")
	refused(t, "a body of 1 MiB and 1 byte", s.event("push", full+" "), unknown)
	// Without a size, arx counts the bytes.
	for _, target := range []string{"/hooks/github", path} {
		big := full + " "
		req := httptest.NewRequest("POST", target, io.MultiReader(strings.NewReader(big)))
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-Hub-Signature-256", signed(map[string]string{"/hooks/github": appSecret, path: secret}[target], big))
		req.Header.Set("Authorization", "Bearer "+secret)
		if req.ContentLength != -1 {
			t.Fatalf("the request tells its size: %d", req.ContentLength)
		}
		rec := httptest.NewRecorder()
		NewServer(s.db, s.proxy, s.socket, s.jobs).Handler.ServeHTTP(rec, req)
		refused(t, "a body of 1 MiB and 1 byte without a size for "+target, rec, unknown)
	}
	s.deployed(t, "the big bodies", s.event("ping", "{}"))
}
