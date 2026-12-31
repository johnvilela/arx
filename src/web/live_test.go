package web

import (
	"bufio"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"arx/src/runner"
)

// closeSoon closes the server, which waits for the end of all its answers.
func closeSoon(t *testing.T, server *httptest.Server) {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		server.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the page continues")
	}
}

// smallBuffers makes the system keep little text for a visitor that does not
// read: a short page is then enough to fill it.
type smallBuffers struct{ net.Listener }

func (l smallBuffers) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		err = conn.(*net.TCPConn).SetWriteBuffer(4096)
	}
	return conn, err
}

// sleepy opens a page on a real server like a browser tab that then sleeps:
// it reads the page until the word "started", takes no more text and stays
// connected. The visitor has little time to take each part of the page.
func (s *site) sleepy(t *testing.T, path string) *httptest.Server {
	t.Helper()
	patience = 200 * time.Millisecond
	t.Cleanup(func() { patience = 30 * time.Second })
	server := httptest.NewUnstartedServer(NewServer(s.db, s.proxy, s.socket, s.jobs).Handler)
	server.Listener = smallBuffers{server.Listener}
	server.Start()
	t.Cleanup(server.Close)
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err == nil {
		err = conn.(*net.TCPConn).SetReadBuffer(4096)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: arx\r\nCookie: %s=%s\r\n\r\n", path, sessionCookie, s.cookie.Value)
	for page := bufio.NewReader(conn); ; {
		line, err := page.ReadString('\n')
		if err != nil {
			t.Fatalf("the page ended before the output: %v", err)
		}
		if strings.Contains(line, "started") {
			return server
		}
	}
}

// A visitor with a session that takes no text cannot keep a page open
// without an end.
func TestJobPageEndsWhenTheVisitorTakesNoText(t *testing.T) {
	s := shop(t)
	// The output is much larger than what the system keeps for a visitor
	// that does not read.
	fakeDocker(t, `echo started; head -c 500000 /dev/zero | tr '\0' '<'`)
	s.work(t)
	server := s.sleepy(t, s.deploy(t))
	closeSoon(t, server)
	// The job does not need its page.
	if job, err := runner.Get(t.Context(), s.db, 1); err != nil || job.State != "Done" {
		t.Errorf("job = %+v, %v, want a done job", job, err)
	}
}
