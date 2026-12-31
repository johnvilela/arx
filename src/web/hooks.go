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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"arx/src/catalog"
	"arx/src/runner"
)

// registerHooks adds the buttons of the webhook on the page of a service.
func registerHooks(mux *http.ServeMux, db *sql.DB) {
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
// slots, so their bodies cannot fill the memory.
type hooks struct {
	db    *sql.DB
	jobs  *runner.Runner
	slots chan struct{}

	// The signatures of the last deliveries that added a job.
	// shortcut: 256 of them, in memory: arx forgets them when it starts
	// again. Keep them in the database when that matters.
	mu   sync.Mutex
	seen [256]string
	next int
}

func newHooks(db *sql.DB, jobs *runner.Runner) *hooks {
	// shortcut: 8 callers at the same time, and slow ones can take all slots
	// for a short time. Count the callers of one address when that happens.
	return &hooks{db: db, jobs: jobs, slots: make(chan struct{}, 8)}
}

// limit refuses a body that is too big, and a caller that comes while all
// slots are in use, before a read. It knows nothing about the webhook then,
// so these answers are the same for every address.
func (h *hooks) limit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > hookSize {
			http.NotFound(w, r)
			return
		}
		select {
		case h.slots <- struct{}{}:
			defer func() { <-h.slots }()
			next(w, r)
		default:
			// GitHub shows a delivery that failed: the admin sends it again.
			w.Header().Set("Retry-After", "5")
			http.Error(w, "arx is busy. Send the request again.", http.StatusServiceUnavailable)
		}
	}
}

// service deploys a service for a request that has the secret of its
// webhook. It has no session: the address is public and the secret is not.
// It never logs a part of the request.
func (h *hooks) service(w http.ResponseWriter, r *http.Request) {
	// An unknown address, a service without a webhook and a wrong secret get
	// the same status and text.
	var service catalog.Service
	var secret string
	if runID, err := strconv.ParseInt(r.PathValue("id"), 10, 64); err == nil {
		if service, secret, err = catalog.Hook(r.Context(), h.db, runID); err != nil {
			internalError(w, err)
			return
		}
	}
	body, signature, ok := hookBody(w, r, secret, true)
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
	if idle(service.State) {
		io.WriteString(w, onlyAdmin)
		return
	}
	var job int64
	var err error
	if !h.first(signature, func() bool {
		job, err = h.jobs.Add(r.Context(), service.ID, "deploy", "webhook", note)
		return err == nil
	}) {
		io.WriteString(w, again)
		return
	}
	if errors.Is(err, catalog.ErrInvalid) { // The service is in deletion, or gone.
		http.NotFound(w, r)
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
	secret, err := catalog.AppHook(r.Context(), h.db)
	if err != nil {
		internalError(w, err)
		return
	}
	body, signature, ok := hookBody(w, r, secret, false)
	if !ok {
		return
	}
	push, ok := readPush(w, body)
	if !ok {
		return
	}
	count, waits, first := 0, false, true
	if r.Header.Get("X-GitHub-Event") == "push" {
		first = h.first(signature, func() bool {
			count, waits, err = h.push(r.Context(), push)
			return err == nil && count > 0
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
		if idle(service.State) {
			waits = true
			continue
		}
		// A service in deletion gets no job, and the others get theirs.
		if _, err := h.jobs.Add(ctx, service.ID, "deploy", "webhook", push.note()); err == nil {
			count++
		} else if !errors.Is(err, catalog.ErrInvalid) {
			return count, waits, err
		}
	}
	return count, waits, nil
}

// The answer for a service that only the admin deploys now.
const onlyAdmin = "arx does not deploy a new or a stopped service by itself. Deploy it on its page first.\n"

// idle tells that a webhook must not deploy a service in this state. A new
// service deploys on a push from its first save on, before the admin set its
// variables or its limits: the first deployment is by the admin. And a
// webhook does not start what the admin stopped.
func idle(state string) bool { return state == "Draft" || state == "Stopped" }

// The answer to a delivery that arx accepted before.
const again = "arx got this delivery before.\n"

// first lets a delivery add its jobs, and add tells if they are in the
// queue. It returns false, without a call of add, when arx accepted a
// delivery with the same signature before: somebody who saw a delivery of
// GitHub cannot make arx deploy with it again. A caller that sent the secret
// itself has no signature: nobody else can send its request.
func (h *hooks) first(signature string, add func() bool) bool {
	if signature == "" {
		add()
		return true
	}
	// One delivery after the other: the same one cannot come two times at once.
	h.mu.Lock()
	defer h.mu.Unlock()
	if slices.Contains(h.seen[:], signature) {
		return false
	}
	if add() {
		h.seen[h.next] = signature
		h.next = (h.next + 1) % len(h.seen)
	}
	return true
}

// hookBody returns the body of a request that has the secret, and the
// signature of a caller that did not send the secret itself. Every other
// request gets the same status and text, also when there is no secret: then
// nobody reads its body.
// shortcut: the network shows if arx reads a body, so a caller learns that an
// address has a webhook, and nothing about the secret. To hide it, arx must
// read every body: do that only if the address of a webhook becomes a secret.
func hookBody(w http.ResponseWriter, r *http.Request, secret string, tokens bool) (body []byte, signature string, ok bool) {
	if secret != "" {
		// A slow caller does not keep its slot. After that time the server
		// closes the connection: what comes later is no new request.
		connection := http.NewResponseController(w)
		connection.SetReadDeadline(time.Now().Add(hookWait))
		var err error
		if body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, hookSize)); err == nil {
			// The time was for the body, not for the work of arx.
			connection.SetReadDeadline(time.Time{})
			if signature, ok = authentic(r.Header, secret, body, tokens); ok {
				return body, signature, true
			}
		}
	}
	http.NotFound(w, r)
	return nil, "", false
}

// authentic tells if the request has the secret. Where tokens count, the
// caller can send the secret itself: as a token (GitLab) or as a bearer token
// (a script). Else it has the signature of the body (GitHub), which
// authentic returns: it tells that GitHub sent this body one time, not who
// sends it now. The time of the answer does not tell how much of a wrong
// value is correct.
func authentic(header http.Header, secret string, body []byte, tokens bool) (signature string, ok bool) {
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
	line, _, _ := strings.Cut(message, "\n")
	return short(strings.TrimSpace(short(p.commit(), 7)+" "+line), 80)
}

// short returns the first characters of a text.
func short(text string, count int) string {
	characters := []rune(text)
	return string(characters[:min(count, len(characters))])
}
