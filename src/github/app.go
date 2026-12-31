package github

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A fixed text: an error of a parser can have a part of the key.
var errKey = errors.New("this is not the private key of a GitHub App")

// jwt proves to GitHub that arx is the App: a short text that only the
// private key of the App can sign (RS256).
func jwt(appID int64, key string, now time.Time) (string, error) {
	block, _ := pem.Decode([]byte(key))
	if block == nil {
		return "", errKey
	}
	// GitHub gives PKCS#1. A tool can change the key to PKCS#8.
	private, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		other, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
		private, _ = other.(*rsa.PrivateKey)
	}
	if private == nil {
		return "", errKey
	}
	encode := base64.RawURLEncoding.EncodeToString
	// The clocks can differ: GitHub wants a start in the past and refuses an
	// end after 10 minutes. arx uses the JWT at once.
	claims := fmt.Sprintf(`{"iat":%d,"exp":%d,"iss":"%d"}`, now.Unix()-60, now.Unix()+300, appID)
	text := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode([]byte(claims))
	digest := sha256.Sum256([]byte(text))
	// Go refuses a key that is too weak.
	signature, err := rsa.SignPKCS1v15(nil, private, crypto.SHA256, digest[:])
	if err != nil {
		return "", errKey
	}
	return text + "." + encode(signature), nil
}

// App is what GitHub gives one time, when it makes the App from a manifest.
type App struct {
	ID    int64
	Slug  string // the name of the App in an address of GitHub
	Owner string // the login of the account that has the App
	Key   string // the private key, in PEM
	// HookSecret is empty when the App has no webhook: no signature is
	// valid then.
	HookSecret string
}

var (
	// The code goes into a path.
	manifestCode = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)
	// arx puts these names in a page and in an address.
	slug  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,99}$`)
	login = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,99}$`)
)

// Convert changes the code that GitHub gives after it makes the App into the
// App and its secrets. The code is good for one use.
func Convert(ctx context.Context, code string) (App, error) {
	if !manifestCode.MatchString(code) {
		return App{}, errors.New("this is not a code of GitHub")
	}
	var answer struct {
		ID         int64
		Slug       string
		Owner      struct{ Login string }
		Key        string `json:"pem"`
		HookSecret string `json:"webhook_secret"`
	}
	// arx has no secret of GitHub yet: the code is the proof.
	if err := call(ctx, "", "POST", "/app-manifests/"+code+"/conversions", nil, &answer, http.StatusCreated); err != nil {
		return App{}, err
	}
	// A key that cannot sign is of no use.
	_, err := jwt(answer.ID, answer.Key, time.Now())
	if err != nil || answer.ID <= 0 || !slug.MatchString(answer.Slug) || !login.MatchString(answer.Owner.Login) {
		return App{}, errAnswer
	}
	return App{ID: answer.ID, Slug: answer.Slug, Owner: answer.Owner.Login, Key: answer.Key, HookSecret: answer.HookSecret}, nil
}

// ErrNoAccess tells that the App is not installed on the repository.
var ErrNoAccess = errors.New("the GitHub App is not installed on this repository")

// A token goes into a header and a command: these characters are safe in
// the two. GitHub uses them all.
var tokenText = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]*$`)

// RepoToken returns a token that can only read the code of one repository.
// GitHub ends it after 1 hour.
func RepoToken(ctx context.Context, appID int64, key, owner, repo string) (string, error) {
	// A source can end with .git: the name of a repository cannot.
	repo = strings.TrimSuffix(repo, ".git")
	if !repository.MatchString(owner + "/" + repo) {
		return "", errors.New("this is not a repository of GitHub")
	}
	proof, err := jwt(appID, key, time.Now())
	if err != nil {
		return "", err
	}
	var installation struct{ ID int64 }
	err = call(ctx, proof, "GET", "/repos/"+owner+"/"+repo+"/installation", nil, &installation, http.StatusOK)
	if err == errMissing {
		return "", ErrNoAccess
	}
	if err == nil && installation.ID <= 0 {
		err = errAnswer
	}
	if err != nil {
		return "", err
	}
	// These types always have a JSON form.
	body, _ := json.Marshal(map[string]any{"repositories": []string{repo}, "permissions": map[string]string{"contents": "read"}})
	var access struct {
		Token        string
		Permissions  map[string]string
		Repositories []struct{ Name string }
	}
	err = call(ctx, proof, "POST", "/app/installations/"+strconv.FormatInt(installation.ID, 10)+"/access_tokens", body, &access, http.StatusCreated)
	if err != nil {
		return "", err
	}
	// GitHub tells what the token can do: arx refuses a token that can do
	// more than it asked. GitHub adds the right to read the metadata.
	narrow := tokenText.MatchString(access.Token)
	for name, level := range access.Permissions {
		narrow = narrow && level == "read" && (name == "contents" || name == "metadata")
	}
	for _, other := range access.Repositories {
		narrow = narrow && strings.EqualFold(other.Name, repo)
	}
	if !narrow {
		return "", errAnswer
	}
	return access.Token, nil
}

// SetHookURL changes the address where GitHub sends the events of the App.
func SetHookURL(ctx context.Context, appID int64, key, url string) error {
	// An event has the name of a private repository.
	if !strings.HasPrefix(url, "https://") {
		return errors.New("the address of the webhook needs HTTPS")
	}
	proof, err := jwt(appID, key, time.Now())
	if err != nil {
		return err
	}
	// These types always have a JSON form.
	body, _ := json.Marshal(map[string]string{"url": url, "content_type": "json"})
	return call(ctx, proof, "PATCH", "/app/hook/config", body, nil, http.StatusOK)
}
