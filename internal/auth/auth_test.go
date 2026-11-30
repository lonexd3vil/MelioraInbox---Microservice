package auth

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func itoa(value int64) string { return strconv.FormatInt(value, 10) }

func TestSignatureRoundTrip(t *testing.T) {
	body := []byte(`{"user_id":"u1"}`)
	now := time.Now()
	request := httptest.NewRequest("POST", "https://inbox.example.com/internal/read?limit=20", strings.NewReader(string(body)))
	request.Header.Set(TimestampHeader, itoa(now.Unix()))
	request.Header.Set(SignatureHeader, Sign("s3cret", now, "POST", "/internal/read?limit=20", body))

	verifier := New([]string{"s3cret"}, 5*time.Minute)
	verifier.Now = func() time.Time { return now }
	if err := verifier.Verify(request, body); err != nil {
		t.Fatalf("a correctly signed request was refused: %v", err)
	}
}

func TestSignatureCoversMethodPathAndBody(t *testing.T) {
	body := []byte(`{"user_id":"u1"}`)
	now := time.Now()
	cases := []struct {
		name   string
		method string
		uri    string
		body   []byte
	}{
		{"different body", "POST", "/internal/read?limit=20", []byte(`{"user_id":"u2"}`)},
		{"different path", "POST", "/internal/ack?limit=20", body},
		{"different query", "POST", "/internal/read?limit=50", body},
		{"different method", "PUT", "/internal/read?limit=20", body},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, "https://inbox.example.com"+tc.uri, strings.NewReader(string(tc.body)))
			request.Header.Set(TimestampHeader, itoa(now.Unix()))
			request.Header.Set(SignatureHeader,
				Sign("s3cret", now, "POST", "/internal/read?limit=20", body))
			verifier := New([]string{"s3cret"}, 5*time.Minute)
			verifier.Now = func() time.Time { return now }
			if err := verifier.Verify(request, tc.body); err == nil {
				t.Fatalf("a %s was accepted", tc.name)
			}
		})
	}
}

func TestStaleTimestampIsRefused(t *testing.T) {
	body := []byte(`{}`)
	signedAt := time.Now().Add(-10 * time.Minute)
	request := httptest.NewRequest("POST", "https://inbox.example.com/internal/read", strings.NewReader(string(body)))
	request.Header.Set(TimestampHeader, itoa(signedAt.Unix()))
	request.Header.Set(SignatureHeader, Sign("s3cret", signedAt, "POST", "/internal/read", body))

	verifier := New([]string{"s3cret"}, 5*time.Minute)
	if err := verifier.Verify(request, body); err != ErrStale {
		t.Fatalf("want ErrStale, got %v", err)
	}
}

func TestRotationAcceptsBothSecrets(t *testing.T) {
	body := []byte(`{}`)
	now := time.Now()
	request := httptest.NewRequest("POST", "https://inbox.example.com/internal/read", strings.NewReader(string(body)))
	request.Header.Set(TimestampHeader, itoa(now.Unix()))
	request.Header.Set(SignatureHeader, Sign("previous", now, "POST", "/internal/read", body))

	verifier := New([]string{"current", "previous"}, time.Minute)
	verifier.Now = func() time.Time { return now }
	if err := verifier.Verify(request, body); err != nil {
		t.Fatalf("the previous secret was refused during a rotation: %v", err)
	}
}

func TestMissingSignatureIsRefused(t *testing.T) {
	request := httptest.NewRequest("POST", "https://inbox.example.com/internal/read", strings.NewReader("{}"))
	verifier := New([]string{"s3cret"}, time.Minute)
	if err := verifier.Verify(request, []byte("{}")); err != ErrMissing {
		t.Fatalf("want ErrMissing, got %v", err)
	}
}

func TestBearerIsOptIn(t *testing.T) {
	request := httptest.NewRequest("POST", "https://inbox.example.com/internal/read", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer s3cret")

	off := New([]string{"s3cret"}, time.Minute)
	if err := off.Verify(request, []byte("{}")); err == nil {
		t.Fatal("a bearer token was accepted while disabled")
	}
	on := New([]string{"s3cret"}, time.Minute)
	on.AllowBearer = true
	if err := on.Verify(request, []byte("{}")); err != nil {
		t.Fatalf("bearer was refused while enabled: %v", err)
	}
}
