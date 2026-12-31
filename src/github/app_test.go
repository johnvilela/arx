package github

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const appID = 4242

// appKey is the key of the App in the tests. A new key takes time: make one.
var appKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

func pemOf(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

// keyPEM returns the key of the App in the form that GitHub gives.
func keyPEM() string {
	return pemOf("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(appKey()))
}

// signed fails when text is not a JWT of the App: RS256 with its key, issued
// 60 seconds before now and good for a short time.
func signed(t *testing.T, text string, now time.Time) {
	t.Helper()
	parts := strings.Split(text, ".")
	if len(parts) != 3 {
		t.Errorf("the JWT has %d parts, want 3", len(parts))
		return
	}
	var raw [3][]byte
	for i, part := range parts {
		var err error
		if raw[i], err = base64.RawURLEncoding.DecodeString(part); err != nil {
			t.Errorf("part %d of the JWT: %v", i, err)
			return
		}
	}
	var header struct{ Alg, Typ string }
	if err := json.Unmarshal(raw[0], &header); err != nil || header.Alg != "RS256" || header.Typ != "JWT" {
		t.Errorf("header = %s, %v", raw[0], err)
	}
	var claims struct {
		Iat, Exp int64
		Iss      string
	}
	if err := json.Unmarshal(raw[1], &claims); err != nil || claims.Iss != "4242" {
		t.Errorf("claims = %s, %v, want the ID of the App as the issuer", raw[1], err)
	}
	// The clocks of arx and GitHub can differ, and GitHub refuses more than 10 minutes.
	if claims.Iat != now.Unix()-60 || claims.Exp < now.Unix()+60 || claims.Exp > now.Unix()+600 {
		t.Errorf("issued at %d, good until %d, now is %d", claims.Iat, claims.Exp, now.Unix())
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&appKey().PublicKey, crypto.SHA256, digest[:], raw[2]); err != nil {
		t.Errorf("the signature is not of the key of the App: %v", err)
	}
}

func TestJWT(t *testing.T) {
	now := time.Unix(1700000000, 0)
	// A tool can change the key of GitHub to PKCS#8.
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(appKey())
	for name, key := range map[string]string{"PKCS#1": keyPEM(), "PKCS#8": pemOf("PRIVATE KEY", pkcs8)} {
		text, err := jwt(appID, key, now)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		signed(t, text, now)
	}
}

// weakKey makes a key of 512 bits: Go refuses to sign with it.
func weakKey() string {
	for {
		p, _ := rand.Prime(rand.Reader, 256)
		q, _ := rand.Prime(rand.Reader, 256)
		one := big.NewInt(1)
		phi := new(big.Int).Mul(new(big.Int).Sub(p, one), new(big.Int).Sub(q, one))
		// These primes have no key for 65537, one time in 65537: take others.
		if d := new(big.Int).ModInverse(big.NewInt(65537), phi); d != nil {
			key := &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: new(big.Int).Mul(p, q), E: 65537}, D: d, Primes: []*big.Int{p, q}}
			key.Precompute()
			return pemOf("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))
		}
	}
}

// badKeys are texts that are not the private key of an App.
func badKeys() map[string]string {
	curve, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	curveDER, _ := x509.MarshalECPrivateKey(curve)
	curvePKCS8, _ := x509.MarshalPKCS8PrivateKey(curve)
	return map[string]string{
		"empty":                "",
		"not PEM":              "supersecret",
		"PEM without a key":    pemOf("RSA PRIVATE KEY", []byte("supersecret")),
		"half of the key":      keyPEM()[:len(keyPEM())/2],
		"key without its end":  pemOf("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(appKey())[:600]),
		"public key":           pemOf("RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(&appKey().PublicKey)),
		"key of a curve":       pemOf("EC PRIVATE KEY", curveDER),
		"PKCS#8 of a curve":    pemOf("PRIVATE KEY", curvePKCS8),
		"key that is too weak": weakKey(),
	}
}

func TestJWTNeedsTheKeyOfAnApp(t *testing.T) {
	for name, key := range badKeys() {
		// The same fixed error for all: the text of a key is never in it.
		if text, err := jwt(appID, key, time.Now()); text != "" || err != errKey {
			t.Errorf("%s: JWT = %q, %v", name, text, err)
		}
	}
}

// A code of GitHub is a secret until arx uses it.
const code = "supersecret_Code-42"

// conversion returns the answer of GitHub for a new App, with changes.
func conversion(changes map[string]any) []byte {
	app := map[string]any{
		"id": appID, "slug": "arx-example", "name": "arx example", "owner": map[string]any{"login": "my-org", "id": 7},
		"client_secret": "sensitive", "webhook_secret": "supersecret-hook", "pem": keyPEM(),
	}
	maps.Copy(app, changes)
	body, _ := json.Marshal(app)
	return body
}

func TestConvert(t *testing.T) {
	want := App{ID: appID, Slug: "arx-example", Owner: "my-org", Key: keyPEM(), HookSecret: "supersecret-hook"}
	// An App without a webhook has no secret for it.
	for _, secret := range []any{want.HookSecret, nil} {
		fake(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.String() != "/app-manifests/"+code+"/conversions" {
				t.Errorf("request = %s %s", r.Method, r.URL)
			}
			// arx has no secret of GitHub yet: not even an empty one goes out.
			if value, has := r.Header["Authorization"]; has {
				t.Errorf("the request has the header Authorization: %q", value)
			}
			if body, _ := io.ReadAll(r.Body); len(body) != 0 {
				t.Errorf("the request has the body %q", body)
			}
			w.WriteHeader(http.StatusCreated)
			w.Write(conversion(map[string]any{"webhook_secret": secret}))
		})
		want.HookSecret, _ = secret.(string)
		if app, err := Convert(t.Context(), code); app != want || err != nil {
			t.Errorf("app = %d %q of %q, right key: %v, right secret: %v, %v", app.ID, app.Slug, app.Owner, app.Key == want.Key, app.HookSecret == want.HookSecret, err)
		}
	}
}

// A code from a request must not choose another path of the API.
func TestCodeCannotChangeThePath(t *testing.T) {
	fake(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("GitHub got %s %s", r.Method, r.RequestURI)
		w.WriteHeader(http.StatusCreated)
		w.Write(conversion(nil))
	})
	for _, bad := range []string{"", ".", "..", "a/b", "a/../b", "../../user", "a?b", "a#b", "a%2Fb", "a b", "a\nb", "a\n", "a\\b", "a@b", "a:b", "a.b", strings.Repeat("a", 101)} {
		if app, err := Convert(t.Context(), bad); app != (App{}) || err == nil {
			t.Errorf("%q: made an App, %v", bad, err)
		}
	}
}

// hidden fails when there is no error, or when the error tells the code, the
// key, a JWT, a token or the answer of the server.
func hidden(t *testing.T, err error) {
	t.Helper()
	safe(t, err)
	// Each JWT starts with the same header.
	for _, secret := range []string{"eyJ", "PRIVATE KEY", strings.Split(keyPEM(), "\n")[1]} {
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("the error tells a secret: %v", err)
		}
	}
}

func TestAnswerWithoutAnApp(t *testing.T) {
	long := strings.Repeat("a", 101)
	names := []any{nil, "", 5, "a/b", "../a", "a b", "a\n", "a?b", "a.b", "-a", long}
	fields := map[string][]any{
		"id":    {nil, 0, -7, "7", 7.5, json.RawMessage("12345678901234567890")},
		"slug":  append(names, "a_b"),
		"owner": {nil, "my-org", []string{"my-org"}},
		"pem":   {nil, 5},
	}
	for _, name := range names {
		fields["owner"] = append(fields["owner"], map[string]any{"login": name})
	}
	for _, key := range badKeys() {
		fields["pem"] = append(fields["pem"], key)
	}
	answers := [][]byte{nil, []byte("sensitive"), []byte(`{"id":`), []byte(`{}`), []byte(`[]`), []byte(`null`)}
	for field, values := range fields {
		for _, value := range values {
			answers = append(answers, conversion(map[string]any{field: value}))
		}
	}
	for _, answer := range answers {
		fake(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			w.Write(answer)
		})
		// arx keeps nothing of an answer that it cannot use.
		app, err := Convert(t.Context(), code)
		hidden(t, err)
		if app != (App{}) {
			t.Errorf("%.300q: made the App %d %q of %q", answer, app.ID, app.Slug, app.Owner)
		}
	}
}

// refuses puts a bad server in the place of GitHub: no call gets a result
// from it, and no error tells a secret.
func refuses(t *testing.T, bad http.HandlerFunc) {
	t.Helper()
	fake(t, bad)
	app, err := Convert(t.Context(), code)
	hidden(t, err)
	if app != (App{}) {
		t.Errorf("made the App %d %q of %q", app.ID, app.Slug, app.Owner)
	}
}

func TestAppDoesNotFollowARedirect(t *testing.T) {
	// The other server must get no request: not the code and not a JWT.
	var reached atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		w.WriteHeader(http.StatusCreated)
		w.Write(conversion(nil))
	}))
	defer other.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		refuses(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.Path, status)
		})
		if reached.Load() {
			t.Errorf("%d: followed the redirect", status)
		}
	}
}

func TestAppNeedsTheRightStatus(t *testing.T) {
	for _, status := range []int{202, 204, 400, 401, 403, 404, 422, 429, 500} {
		refuses(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			w.Write(conversion(map[string]any{"message": "sensitive"}))
		})
	}
}

func TestAppDoesNotWaitForASlowServer(t *testing.T) {
	defer func(old time.Duration) { client.Timeout = old }(client.Timeout)
	client.Timeout = 50 * time.Millisecond
	start := time.Now()
	// The headers and a part of the answer come, the rest does not.
	refuses(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write(conversion(nil)[:20])
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	if time.Since(start) > time.Second {
		t.Errorf("waited %v", time.Since(start))
	}
}

func TestAppDoesNotReadAHugeAnswer(t *testing.T) {
	refuses(t, func(w http.ResponseWriter, r *http.Request) {
		// Valid JSON with 16 MiB before the App.
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"sensitive":"`))
		for range 256 {
			w.Write(bytes.Repeat([]byte("x"), 1<<16))
		}
		w.Write([]byte(`",`))
		w.Write(conversion(nil)[1:])
	})
}

// The address of a request can have the code: an error must not tell it.
func TestErrorDoesNotTellTheAddress(t *testing.T) {
	gone := httptest.NewServer(nil)
	gone.Close()
	defer func(old string) { API = old }(API)
	API = gone.URL
	app, err := Convert(t.Context(), code)
	hidden(t, err)
	if app != (App{}) {
		t.Errorf("made the App %d without GitHub", app.ID)
	}
}
