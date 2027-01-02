package web

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"arx/src/catalog"
	"arx/src/runner"
)

// registerHooks adds the buttons of the webhook on the page of a service.
func registerHooks(mux *http.ServeMux, db *sql.DB, record *journal) {
	// The answer shows the new secret, this one time. It is in no address.
	mux.HandleFunc("POST /services/{id}/hook", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		service, err := findService(r.Context(), db, id)
		if err != nil {
			missing(w, r, err)
			return
		}
		page := struct {
			servicePage
			Address, Secret string
		}{servicePage: service}
		if page.Secret, err = catalog.NewHook(r.Context(), db, id); err != nil {
			changeFailed(w, r, db, err)
			return
		}
		// The new secret takes the place of the old one: the journal has who
		// made it, and never the secret.
		record.print("%s made a new webhook secret for the service %q of the project %q", visitor(r), service.Service.Name, service.Project.Name)
		// The address that the admin uses now. The proxy tells when it has HTTPS.
		scheme := "http"
		if r.Header.Get("X-Forwarded-Proto") == "https" {
			scheme = "https"
		}
		page.Address = scheme + "://" + r.Host + "/hooks/" + strconv.FormatInt(service.Service.RunID, 10)
		pages.ExecuteTemplate(w, "hook.html", page)
	})
	mux.HandleFunc("POST /services/{id}/hook/remove", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		if err := catalog.RemoveHook(r.Context(), db, id); err != nil {
			changeFailed(w, r, db, err)
			return
		}
		record.print("%s removed the webhook of %s", visitor(r), named(r.Context(), db, id))
		http.Redirect(w, r, "/services/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
	})
}

// shortcut: a body has at most 1 MiB, raise the limit when GitHub or GitLab
// send a bigger push.
const hookSize = 1 << 20

// A caller has this time to send its body.
var hookWait = 5 * time.Second

// hooks answers the webhooks. Their callers have no session, and everybody
// can send a body: arx hears only as many callers at the same time as it has
// slots, so their bodies cannot fill the memory. The journal counts the
// requests that arx refused.
type hooks struct {
	db      *sql.DB
	jobs    *runner.Runner
	record  *journal
	slotsMu sync.Mutex
	slots   [8]string

	// One signed delivery after the other, see first.
	mu sync.Mutex
}

func newHooks(db *sql.DB, jobs *runner.Runner, record *journal) *hooks {
	return &hooks{db: db, jobs: jobs, record: record}
}

// Reserve at most half the slots for one IPv4 address or IPv6 network.
func (h *hooks) reserve(address string) int {
	h.slotsMu.Lock()
	defer h.slotsMu.Unlock()
	free, used := -1, 0
	for i, owner := range h.slots {
		if owner == "" {
			free = i
		} else if owner == address {
			used++
		}
	}
	if free < 0 || used >= len(h.slots)/2 {
		return -1
	}
	h.slots[free] = address
	return free
}

// limit refuses a body that is too big, and a caller that comes while all
// slots are in use, before a read. It knows nothing about the webhook then,
// so these answers are the same for every address.
func (h *hooks) limit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > hookSize {
			h.refuse()
			http.NotFound(w, r)
			return
		}
		slot := h.reserve(visitor(r))
		if slot < 0 {
			// GitHub shows a delivery that failed: the admin sends it again.
			h.refuse()
			w.Header().Set("Retry-After", "5")
			http.Error(w, "arx is busy. Send the request again.", http.StatusServiceUnavailable)
			return
		}
		defer func() {
			h.slotsMu.Lock()
			h.slots[slot] = ""
			h.slotsMu.Unlock()
		}()
		next(w, r)
	}
}

// service deploys a service for a request that has the secret of its
// webhook. It has no session: the address is public and the secret is not.
// It never logs a part of the request.
func (h *hooks) service(w http.ResponseWriter, r *http.Request) {
	// An unknown address, a service without a webhook and a wrong secret get
	// the same status and text.
	var service catalog.Service
	body, signature, ok := h.body(w, r, true, func() (secret string, err error) {
		runID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return "", nil
		}
		service, secret, err = catalog.Hook(r.Context(), h.db, runID)
		return secret, err
	})
	if !ok {
		return
	}
	// A caller that sends the secret itself, without the event of GitHub or
	// GitLab, is a script or a CI job: the request asks for the deployment.
	// A signature only tells that GitHub sent this body one time, and
	// somebody else can send it again: it must be a push to the branch.
	note := ""
	if event := cmp.Or(r.Header.Get("X-GitHub-Event"), r.Header.Get("X-Gitlab-Event")); event != "" || signature != "" {
		push, ok := readPush(w, body)
		if !ok {
			return
		}
		if event != "push" && event != "Push Hook" || !push.to(service.Branch) {
			io.WriteString(w, "arx deploys only on a push to the branch of the service.\n")
			return
		}
		note = push.note()
	}
	var job int64
	first, err := h.first(r.Context(), signature, func() (added bool, err error) {
		job, err = h.jobs.Add(r.Context(), service.ID, "deploy", "webhook", note)
		return err == nil, err
	})
	if !first {
		io.WriteString(w, again)
		return
	}
	// The statement that adds the job refused: the service is new, or the
	// admin stopped it, also after the start of this request. A service that
	// somebody deleted after the check of the secret gets the same answer.
	if errors.Is(err, catalog.ErrInvalid) {
		io.WriteString(w, onlyAdmin)
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	fmt.Fprintf(w, "Deployment in the queue: job %d.\n", job)
}

// app deploys the services that build the repository of a push event of
// the GitHub App, and that deploy on a push. It has no session: GitHub signs
// each request with the secret of the App. It never logs a part of the
// request.
func (h *hooks) app(w http.ResponseWriter, r *http.Request) {
	// Without the App there is no secret.
	body, signature, ok := h.body(w, r, false, func() (string, error) { return catalog.AppHook(r.Context(), h.db) })
	if !ok {
		return
	}
	push, ok := readPush(w, body)
	if !ok {
		return
	}
	count, waits, first := 0, false, true
	var err error
	if r.Header.Get("X-GitHub-Event") == "push" {
		first, err = h.first(r.Context(), signature, func() (added bool, err error) {
			count, waits, err = h.push(r.Context(), push)
			return err == nil && count > 0, err
		})
	}
	switch {
	case !first:
		io.WriteString(w, again)
	case err != nil:
		internalError(w, err)
	case count > 0:
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, "Deployments in the queue: %d.\n", count)
	case waits:
		io.WriteString(w, onlyAdmin)
	default:
		io.WriteString(w, "No service deploys on this event.\n")
	}
}

// push adds a deployment for each service that deploys on this push. It
// returns how many, and if a service waits for the admin.
func (h *hooks) push(ctx context.Context, push push) (count int, waits bool, err error) {
	services, err := catalog.Pushed(ctx, h.db, push.Repository.FullName)
	if err != nil {
		return 0, false, err
	}
	for _, service := range services {
		if !push.to(service.Branch) {
			continue
		}
		// The statement that adds the job refuses a new service and one that
		// the admin stopped, and the others get their job.
		if _, err := h.jobs.Add(ctx, service.ID, "deploy", "webhook", push.note()); err == nil {
			count++
		} else if errors.Is(err, catalog.ErrInvalid) {
			waits = true
		} else {
			return count, waits, err
		}
	}
	return count, waits, nil
}

// The answer for a service that only the admin deploys now: a webhook does
// not deploy a new service, and does not start what the admin stopped. The
// rule is catalog.OnlyAdmin.
const onlyAdmin = "arx does not deploy a new or a stopped service by itself. Deploy it on its page first.\n"

// The answer to a delivery that arx accepted before.
const again = "arx got this delivery before.\n"

// first lets a delivery add its jobs, and add tells if they are in the
// queue. It returns false, without a call of add, when arx accepted a
// delivery with the same signature before: somebody who saw a delivery of
// GitHub cannot make arx deploy with it again. A caller that sent the secret
// itself has no signature: nobody else can send its request.
// The caller must have checked the signature: only then can it add a row.
func (h *hooks) first(ctx context.Context, signature string, add func() (added bool, err error)) (first bool, err error) {
	if signature == "" {
		_, err = add()
		return true, err
	}
	// One delivery after the other: a copy waits until arx knows if this one
	// added a job.
	h.mu.Lock()
	defer h.mu.Unlock()
	// A caller that goes away must not leave a delivery without its job.
	ctx = context.WithoutCancel(ctx)
	hash := sha256.Sum256([]byte(signature))
	// The row comes before the job: when arx stops between them, the delivery
	// is used and cannot deploy later. A known one adds no row.
	result, err := h.db.ExecContext(ctx, "INSERT INTO deliveries(signature) VALUES (?) ON CONFLICT DO NOTHING", hash[:])
	if err != nil {
		return true, err
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return false, nil
	}
	added, err := add()
	if !added {
		// GitHub can send it again.
		if _, failed := h.db.ExecContext(ctx, "DELETE FROM deliveries WHERE signature=?", hash[:]); failed != nil {
			return true, failed
		}
	}
	return true, err
}

// refuse counts a request that arx refused. Everybody can send these without
// an end: the journal has their count, and never a part of them.
func (h *hooks) refuse() { h.record.count("refused webhooks") }

// body returns the body of a request that has the secret, and the
// signature of a caller that did not send the secret itself. Every other
// request gets the same status and text, also when there is no secret: then
// nobody reads its body.
// secret reads the secret in the database. The first call only tells that
// there is a webhook. The secret that proves the request is the one of the
// second call, after the body: when the admin makes a new secret, removes
// the webhook, deletes the service or disconnects the App, the reason can be
// that the old secret leaked, so it must open nothing from then on, also for
// a request that was open at that moment.
// shortcut: the old secret still opens between the second call and the
// statement that adds the job. This is the time of some statements of arx,
// and no caller can make it longer. Check the secret in that statement if
// this matters.
// shortcut: the network shows if arx reads a body, so a caller learns that an
// address has a webhook, and nothing about the secret. To hide it, arx must
// read every body: do that only if the address of a webhook becomes a secret.
func (h *hooks) body(w http.ResponseWriter, r *http.Request, tokens bool, secret func() (string, error)) (body []byte, signature string, ok bool) {
	proof, err := secret()
	if err == nil && proof != "" {
		// A slow caller does not keep its slot. After that time the server
		// closes the connection: what comes later is no new request.
		connection := http.NewResponseController(w)
		connection.SetReadDeadline(time.Now().Add(hookWait))
		var late error
		if body, late = io.ReadAll(http.MaxBytesReader(w, r.Body, hookSize)); late == nil {
			// The time was for the body, not for the work of arx.
			connection.SetReadDeadline(time.Time{})
			if proof, err = secret(); err == nil {
				signature, ok = authentic(r.Header, proof, body, tokens)
			}
		}
	}
	switch {
	case ok:
		return body, signature, true
	case err != nil:
		internalError(w, err)
	default:
		h.refuse()
		http.NotFound(w, r)
	}
	return nil, "", false
}

// authentic tells if the request has the secret. Where tokens count, the
// caller can send the secret itself: as a token (GitLab) or as a bearer token
// (a script). Else it has the signature of the body (GitHub), which
// authentic returns: it tells that GitHub sent this body one time, not who
// sends it now. The time of the answer does not tell how much of a wrong
// value is correct.
// Without a secret, nothing proves a request: a token that is not there is
// equal to no secret, and everybody can make the signature.
func authentic(header http.Header, secret string, body []byte, tokens bool) (signature string, ok bool) {
	if secret == "" {
		return "", false
	}
	equal := func(name, want string) bool { return hmac.Equal([]byte(header.Get(name)), []byte(want)) }
	if tokens && (equal("X-Gitlab-Token", secret) || equal("Authorization", "Bearer "+secret)) {
		return "", true
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	signature = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return signature, equal("X-Hub-Signature-256", signature)
}

// readPush reads the event in a body. When it returns false, the caller
// already has the answer.
func readPush(w http.ResponseWriter, body []byte) (event push, ok bool) {
	if ok = json.Unmarshal(body, &event) == nil; !ok {
		http.Error(w, "The body is not JSON. Choose the content type application/json.", http.StatusBadRequest)
	}
	return event, ok
}

// push is what arx reads in a push event. GitHub has the repository and the
// head commit. GitLab has the project, the checkout and the list of commits,
// with the newest at the end. A deleted branch has no commit.
type push struct {
	Ref        string
	Repository struct {
		FullName      string `json:"full_name"` // The owner and the name, with / between them.
		DefaultBranch string `json:"default_branch"`
	}
	Project struct {
		DefaultBranch string `json:"default_branch"`
	}
	HeadCommit  struct{ ID, Message string } `json:"head_commit"`
	CheckoutSHA string                       `json:"checkout_sha"`
	Commits     []struct{ Message string }
}

func (p push) commit() string { return cmp.Or(p.HeadCommit.ID, p.CheckoutSHA) }

// to tells if the push brings a commit to the branch that the service
// builds: its own one, or else the default branch of the repository.
func (p push) to(branch string) bool {
	pushed, ok := strings.CutPrefix(p.Ref, "refs/heads/")
	return ok && pushed != "" && pushed == cmp.Or(branch, p.Repository.DefaultBranch, p.Project.DefaultBranch) && p.commit() != ""
}

// note returns the short commit and the first line of its message, at most
// 80 characters. The pages show it as text.
func (p push) note() string {
	message := p.HeadCommit.Message
	if last := len(p.Commits) - 1; message == "" && last >= 0 {
		message = p.Commits[last].Message
	}
	note := short(p.commit(), 7) + " " + message
	line, _, _ := strings.Cut(string(new(runner.Plain).Text([]byte(note))), "\n")
	return short(strings.TrimSpace(line), 80)
}

// short returns the first characters of a text.
func short(text string, count int) string {
	characters := []rune(text)
	return string(characters[:min(count, len(characters))])
}
