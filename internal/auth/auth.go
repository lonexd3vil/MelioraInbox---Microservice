// Package auth verifies the signed calls that are the only way this service is
// reachable. There is no user token here: the inbox trusts the authority and
// the edge, and both sign.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// TimestampHeader carries unix seconds. A signature without a timestamp
	// would be replayable forever.
	TimestampHeader = "X-Meliora-Timestamp"
	// SignatureHeader carries hex(HMAC-SHA256).
	SignatureHeader = "X-Meliora-Signature"
)

var (
	// ErrMissing means the request carried no signature at all.
	ErrMissing = errors.New("a signed request is required")
	// ErrStale means the timestamp is outside the accepted window.
	ErrStale = errors.New("the request timestamp is outside the accepted window")
	// ErrSignature means the signature does not match the body.
	ErrSignature = errors.New("the request signature is not valid")
)

// Verifier checks signatures with a rotating set of secrets.
type Verifier struct {
	// Secrets[0] is the current secret; the rest are accepted during a
	// rotation. An empty list means every request is refused, which is the
	// safe direction to fail.
	Secrets [][]byte

	// Skew is how far the timestamp may be from now, in either direction.
	Skew time.Duration

	// AllowBearer accepts a raw secret in an Authorization header. It exists
	// for local curl, never for production.
	AllowBearer bool

	// Now is injectable so tests can pin the clock.
	Now func() time.Time
}

// New builds a verifier from plain string secrets.
func New(secrets []string, skew time.Duration) *Verifier {
	encoded := make([][]byte, 0, len(secrets))
	for _, secret := range secrets {
		if strings.TrimSpace(secret) != "" {
			encoded = append(encoded, []byte(secret))
		}
	}
	return &Verifier{Secrets: encoded, Skew: skew, Now: time.Now}
}

// Verify authenticates one request. The body is passed separately because it is
// hashed into the signature; the caller has already read it for parsing.
func (v *Verifier) Verify(r *http.Request, body []byte) error {
	if v.AllowBearer {
		if token, ok := bearer(r); ok {
			for _, secret := range v.Secrets {
				if subtle.ConstantTimeCompare([]byte(token), secret) == 1 {
					return nil
				}
			}
		}
	}

	rawTimestamp := strings.TrimSpace(r.Header.Get(TimestampHeader))
	signature := strings.TrimSpace(r.Header.Get(SignatureHeader))
	if rawTimestamp == "" || signature == "" {
		return ErrMissing
	}
	seconds, err := strconv.ParseInt(rawTimestamp, 10, 64)
	if err != nil {
		return ErrStale
	}
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	age := now().Sub(time.Unix(seconds, 0))
	if age > v.Skew || age < -v.Skew {
		return ErrStale
	}

	provided, err := hex.DecodeString(signature)
	if err != nil {
		return ErrSignature
	}
	canonical := Canonical(seconds, r.Method, r.URL.RequestURI(), body)
	for _, secret := range v.Secrets {
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(canonical))
		if hmac.Equal(provided, mac.Sum(nil)) {
			return nil
		}
	}
	return ErrSignature
}

// Sign produces the header value a caller sends. It is exported so the
// service's own tests, the edge worker's fixtures and the Go clients can all
// prove they agree on one algorithm.
func Sign(secret string, ts time.Time, method, requestURI string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(Canonical(ts.Unix(), method, requestURI, body)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Canonical is the signed string:
//
//	<unix seconds>\n<METHOD>\n<request-uri>\n<sha256 hex of body>
//
// The URI is included (path and query) so a signature for one user's inbox
// cannot be replayed against another's.
func Canonical(seconds int64, method, requestURI string, body []byte) string {
	sum := sha256.Sum256(body)
	return fmt.Sprintf("%d\n%s\n%s\n%s", seconds, strings.ToUpper(method), requestURI, hex.EncodeToString(sum[:]))
}

func bearer(r *http.Request) (string, bool) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	value, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return "", false
	}
	value = strings.TrimSpace(value)
	return value, value != ""
}
