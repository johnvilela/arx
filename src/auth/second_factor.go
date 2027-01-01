package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"arx/src/catalog"
)

// The second factor of the admin is a code of an authenticator app: TOTP
// (RFC 6238) with the values that every app has, which are HMAC-SHA1, 6
// digits and a step of 30 seconds. Only the server command line turns it on
// and off: a stolen session cannot.
const (
	// The name of the secret in the table secrets, which the key file seals.
	factorName = "second-factor"

	// A guess is correct 3 times in a million: arx accepts the codes of three
	// steps. The limit of an address does not stop a person who knows the
	// password and has many addresses, so this limit is for all addresses
	// together. After 5 wrong codes no code opens a session until 24 hours
	// after the first of them. The next wrong code after that is the first
	// of the next 5. That is 5 guesses for each 24 hours over a long time, and
	// 9 at the most in any 24 hours: 4 at the end of the 24 hours of the
	// first one, and 5 after them.
	maxWrongCodes = 5
	wrongCodeTime = 24 * time.Hour
)

var (
	ErrCode   = errors.New("this is not the code of this moment")
	ErrClosed = errors.New("too many wrong codes")
)

// NewSecret returns the secret of a new second factor: 160 random bits, as
// RFC 4226 recommends.
func NewSecret() []byte {
	secret := make([]byte, 20)
	rand.Read(secret) // It never returns an error.
	return secret
}

// Code returns the code of the secret for a time step: the seconds since
// 1970, divided by 30.
func Code(secret []byte, step int64) string {
	mac := hmac.New(sha1.New, secret)
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(step)))
	sum := mac.Sum(nil)
	// The last 4 bits tell where the 31 bits of the code start.
	number := binary.BigEndian.Uint32(sum[sum[19]&15:]) & (1<<31 - 1)
	return fmt.Sprintf("%06d", number%1_000_000)
}

// codeStep returns the time step of a code: the step of now, the one before
// or the one after, because the clock of a phone can be some seconds wrong.
// A code of no other step is good: the result is 0 then. The time does not
// tell how much of a code is correct.
func codeStep(secret []byte, code string, now time.Time) (step int64) {
	current := now.Unix() / 30
	for s := current - 1; s <= current+1; s++ {
		if subtle.ConstantTimeCompare([]byte(Code(secret, s)), []byte(code)) == 1 {
			step = s
		}
	}
	return step
}

// SecondFactorOn makes every login need a code of this secret. It does so
// only with a code of this moment: a typing error in the app, or a wrong
// clock, must not keep the admin out. It ends every session: see the
// migration of the second factor.
func (a *Auth) SecondFactorOn(ctx context.Context, secret []byte, code string) error {
	if codeStep(secret, code, time.Now()) == 0 {
		return ErrCode
	}
	return catalog.SetSecret(ctx, a.db, factorName, string(secret))
}

// SecondFactorOff makes the password enough for a login again.
func (a *Auth) SecondFactorOff(ctx context.Context) error {
	return catalog.SetSecret(ctx, a.db, factorName, "")
}

func (a *Auth) HasSecondFactor(ctx context.Context) (has bool, err error) {
	err = a.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM secrets WHERE name = ?)", factorName).Scan(&has)
	return has, err
}
