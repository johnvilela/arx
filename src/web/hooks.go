package web

import (
	"cmp"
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
			changeFailed(w, err)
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
			changeFailed(w, err)
			return
		}
		http.Redirect(w, r, "/services/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
	})
}

// handleHook deploys a service for a request that has the secret of its
// webhook. It has no session: the address is public and the secret is not.
// It never logs a part of the request.
func handleHook(db *sql.DB, jobs *runner.Runner, w http.ResponseWriter, r *http.Request) {
	// An unknown address, a service without a webhook and a wrong secret get
	// the same answer.
	var service int64
	var branch, secret string
	if runID, err := strconv.ParseInt(r.PathValue("id"), 10, 64); err == nil {
		if service, branch, secret, err = catalog.Hook(r.Context(), db, runID); err != nil {
			internalError(w, err)
			return
		}
	}
	if secret == "" {
		http.NotFound(w, r)
		return
	}
	// shortcut: a body has at most 1 MiB, raise the limit when GitHub or
	// GitLab send a bigger push.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || !authentic(r.Header, secret, body) {
		http.NotFound(w, r)
		return
	}
	// Without the event of GitHub or GitLab, the caller is a script or a CI
	// job: the request itself asks for the deployment.
	note := ""
	if event := cmp.Or(r.Header.Get("X-GitHub-Event"), r.Header.Get("X-Gitlab-Event")); event != "" {
		var push push
		if json.Unmarshal(body, &push) != nil {
			http.Error(w, "The body is not JSON. Choose the content type application/json.", http.StatusBadRequest)
			return
		}
		if event != "push" && event != "Push Hook" || !push.to(branch) {
			io.WriteString(w, "arx deploys only on a push to the branch of the service.\n")
			return
		}
		note = push.note()
	}
	job, err := jobs.Add(r.Context(), service, "deploy", "webhook", note)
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

// authentic tells if the request has the secret: as the signature of the
// body (GitHub), as a token (GitLab) or as a bearer token (a script). The
// time of the answer does not tell how much of a wrong value is correct.
func authentic(header http.Header, secret string, body []byte) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	equal := func(name, want string) bool { return hmac.Equal([]byte(header.Get(name)), []byte(want)) }
	return equal("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil))) ||
		equal("X-Gitlab-Token", secret) || equal("Authorization", "Bearer "+secret)
}

// push is what arx reads in a push event. GitHub has the repository and the
// head commit. GitLab has the project, the checkout and the list of commits,
// with the newest at the end. A deleted branch has no commit.
type push struct {
	Ref        string
	Repository struct {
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
