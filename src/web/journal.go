package web

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// journal writes the record of the logins and of the dangerous changes to
// the log of arx, which systemd keeps: journalctl -u arx. Never give it a
// password, a token or another secret.
type journal struct {
	mu     sync.Mutex
	since  time.Time      // The first count of the minute.
	counts map[string]int // See count.
}

// print writes one line for one event. Write a text that comes from a
// request with %q: the quotes show where it ends. No text makes a second
// line: a character that is not printable becomes a question mark.
func (j *journal) print(format string, args ...any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.flush(time.Now())
	log.Print(strings.Map(func(r rune) rune {
		if strconv.IsPrint(r) {
			return r
		}
		return '?'
	}, fmt.Sprintf(format, args...)))
}

// count is for what everybody can ask without an end and without an
// account, such as a webhook with a wrong secret: a line for each one would
// fill the journal. One minute of them is one line for each kind. arx does
// no work at rest, so no timer writes that line: the next line or count
// after the minute does, or the end of arx.
func (j *journal) count(kind string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	j.flush(now)
	if len(j.counts) == 0 {
		j.since, j.counts = now, map[string]int{}
	}
	j.counts[kind]++
}

// flush writes the counts of a minute that ended before now.
func (j *journal) flush(now time.Time) {
	if now.Sub(j.since) < time.Minute {
		return
	}
	for kind, count := range j.counts {
		log.Printf("%s: %d in the minute from %s", kind, count, j.since.UTC().Format(time.RFC3339))
	}
	j.counts = nil
}

// end writes the counts that wait, at the end of arx: see Server.Shutdown.
func (j *journal) end() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.flush(j.since.Add(time.Minute))
}
