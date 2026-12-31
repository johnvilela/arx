package github

import (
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
	"math/big"
	"strings"
	"sync"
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
