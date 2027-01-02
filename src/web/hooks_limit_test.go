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
	server.Config = NewServer(s.db, s.proxy, s.socket, s.jobs).Server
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

// Callers without the secret can send a body too. arx hears only a few of
// them at the same time and gives each one a short time, so their bodies
// cannot fill the memory. All parts use one server: it closes a connection
// that it refused half a second later, and the test waits for that one time.
func TestWebhookCallers(t *testing.T) {
	s := connected(t)
	path, secret := s.hookPath(t, 1), s.newHook(t, 1)
	t.Cleanup(func(old time.Duration) func() { return func() { hookWait = old } }(hookWait))
	address := s.serve(t)
	push := func(message string) string { return appPush("org/app", "refs/heads/main", message) }
	// deployed checks that a push of GitHub gets its job.
	deployed := func(t *testing.T, name, message string) {
		t.Helper()
		code, text := deliver(t, address, push(message))
		s.deployed(t, name, &httptest.ResponseRecorder{Code: code, Body: bytes.NewBufferString(text)}, "Web")
	}
	// hear opens 4 callers that say that a body comes: arx asks each one
	// for the body, and waits.
	hear := func(t *testing.T, size int, headers ...string) (heard []*caller) {
		t.Helper()
		for i := range 4 {
			c := connect(t, address)
			c.send(head([]string{"/hooks/github", path}[i%2], size, headers...))
			if code, header, text := c.answer(); code != http.StatusContinue {
				t.Fatalf("caller %d got %d %q %v, want that arx asks for the body", i, code, text, header)
			}
			heard = append(heard, c)
		}
		return heard
	}
	// end sends the body of each caller: without the secret, the usual answer.
	end := func(t *testing.T, heard []*caller, body string) {
		t.Helper()
		for _, c := range heard {
			c.send(body)
			if code, _, text := c.answer(); code != http.StatusNotFound || text != "404 page not found\n" {
				t.Errorf("a caller without the secret = %d %q, want 404", code, text)
			}
		}
	}

	t.Run("arx hears four from one address", func(t *testing.T) {
		body := push("one")
		heard := hear(t, len(body))
		// arx refuses every other caller at once, before a read: the same
		// answer for a webhook and for an address without one.
		var busy http.Header
		for _, target := range []string{"/hooks/github", path, "/hooks/1", "/hooks/abc", "/hooks/github", path} {
			c := connect(t, address)
			c.send(head(target, len(body), "X-Real-IP", "192.0.2.8", "Authorization", "Bearer "+secret, "X-Hub-Signature-256", signed(appSecret, body)))
			code, header, text := c.answer()
			if busy == nil {
				busy = header
			}
			if code != http.StatusServiceUnavailable || text != "arx is busy. Send the request again.\n" || header.Get("Retry-After") != "5" || !reflect.DeepEqual(header, busy) {
				t.Errorf("caller 5 and later of %s = %d %q %v, want 503 with %v", target, code, text, header, busy)
			}
		}
		// GitHub has to send its push again later.
		if code, text := deliver(t, address, body); code != http.StatusServiceUnavailable {
			t.Errorf("a push while arx is busy = %d %q, want 503", code, text)
		}
		s.deployed(t, "the callers and the push while arx is busy", s.event("ping", "{}"))
		// After the callers, arx hears GitHub again, and 4 callers again.
		end(t, heard, body)
		deployed(t, "a push after the callers", "one")
		end(t, hear(t, len(body)), body)
	})

	// A caller that does not send its body loses its place after a short time.
	t.Run("a slow caller loses its place", func(t *testing.T) {
		hookWait = 100 * time.Millisecond
		body := push("two")
		request := head("/hooks/github", len(body), "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body))
		// These callers have the signature of GitHub and send the half of the body.
		slow := hear(t, len(body), "X-GitHub-Event", "push", "X-Hub-Signature-256", signed(appSecret, body))
		for _, c := range slow {
			c.send(body[:len(body)/2])
		}
		for _, c := range slow {
			if code, _, text := c.answer(); code != http.StatusNotFound || text != "404 page not found\n" {
				t.Errorf("a slow caller = %d %q, want 404", code, text)
			}
			// arx closed the connection: what comes later is not a new request.
			io.WriteString(c.conn, body[len(body)/2:]+request+body)
			if response, err := http.ReadResponse(c.read, nil); err == nil {
				t.Errorf("arx answered %d on the connection of a slow caller", response.StatusCode)
			}
		}
		s.deployed(t, "the slow callers", s.event("ping", "{}"))
		hookWait = time.Hour
		deployed(t, "a push after the slow callers", "two")
	})

	// A deployment that has to wait for the database longer than the time
	// of a body still gets its job.
	t.Run("the short time is only for the body", func(t *testing.T) {
		hookWait = 10 * time.Millisecond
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
		c.send(strings.Replace(head(path, 0, "Authorization", "Bearer "+secret), "Expect: 100-continue\r\n", "", 1))
		time.Sleep(10 * hookWait)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if code, _, text := c.answer(); code != http.StatusAccepted {
			t.Errorf("a script that waits for the database = %d %q, want 202", code, text)
		}
	})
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

func TestWebhookSharesSlots(t *testing.T) {
	h := newHooks(nil, nil, new(journal))
	var call func(int)
	call = func(i int) {
		req := httptest.NewRequest("POST", "/hooks/github", nil)
		req.RemoteAddr = fmt.Sprintf("[2001:db8::%d]:443", i)
		if i > 4 {
			req.RemoteAddr = "192.0.2.1:443"
		}
		if i == 9 {
			req.RemoteAddr = "192.0.2.2:443"
		}
		rec := httptest.NewRecorder()
		h.limit(func(http.ResponseWriter, *http.Request) {
			if i == 4 || i == 9 {
				t.Fatalf("accepted caller %d", i)
			}
			call(i + 1)
		})(rec, req)
		if i == 4 || i == 9 {
			if rec.Code != 503 {
				t.Fatalf("caller %d got %d", i, rec.Code)
			}
			if i == 4 {
				call(5)
			}
		} else if rec.Code != 200 {
			t.Fatalf("caller %d got %d", i, rec.Code)
		}
	}
	call(0)
	call(0)
}
