package github

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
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
