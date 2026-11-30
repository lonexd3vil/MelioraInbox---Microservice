// Package config reads and validates the service's environment contract.
//
// Every knob has a default that is safe for a laptop, so `go run .` works with
// no environment at all. Production settings are explicit values, never
// guesses: a missing secret or a malformed URL stops the process at boot rather
// than failing a request later.
package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Backends the service can store events in.
const (
	BackendUpstash = "upstash"
	BackendMemory  = "memory"
)

// Config is the whole environment contract.
type Config struct {
	// Env is a label ("development", "production"). It changes nothing except
	// log verbosity defaults and the wording of /healthz.
	Env string

	Host string
	Port string

	// Backend selects the store. "memory" exists for development and tests;
	// it loses every event on restart and must not be deployed.
	Backend string

	// Upstash REST credentials. The service speaks the REST API rather than
	// RESP so it needs no Redis driver and works from Cloud Run's egress.
	RedisURL   string
	RedisToken string

	// KeyPrefix namespaces every key so one Redis database can hold several
	// deployments. Default is empty, which produces the documented key names.
	KeyPrefix string

	// Secrets[0] signs and verifies every internal request. Secrets[1..] are
	// accepted and never used to sign, which is what makes a rotation
	// possible without a flag day.
	Secrets []string

	// AllowBearer accepts `Authorization: Bearer <secret>` as an alternative
	// to the HMAC signature. Meant for curl during development; it is a
	// configuration mistake in production, and the README says so.
	AllowBearer bool

	// SignatureSkew bounds how old a signed request may be.
	SignatureSkew time.Duration

	// InboxTTL is how long an event stays readable, matching the 7-day
	// push_events retention on the authority.
	InboxTTL time.Duration

	// InboxMaxEvents caps one user's list so a runaway writer cannot grow a
	// key without limit.
	InboxMaxEvents int64

	// EndpointTTL is how long the endpoint→user map is kept. A registration
	// heartbeat refreshes it.
	EndpointTTL time.Duration

	// MaxBodyBytes bounds a request body. An inbox event is a notification,
	// not a document.
	MaxBodyBytes int64

	ReadLimitDefault int
	ReadLimitMax     int

	LogLevel string
}

// Load reads the environment and validates it.
func Load() (Config, error) {
	cfg := Config{
		Env:              env("ENV", "development"),
		Host:             env("HOST", "0.0.0.0"),
		Port:             env("PORT", "8080"),
		Backend:          strings.ToLower(env("INBOX_BACKEND", BackendUpstash)),
		RedisURL:         strings.TrimRight(env("UPSTASH_REDIS_REST_URL", ""), "/"),
		RedisToken:       env("UPSTASH_REDIS_REST_TOKEN", ""),
		KeyPrefix:        env("INBOX_KEY_PREFIX", ""),
		AllowBearer:      envBool("INBOX_ALLOW_BEARER", false),
		SignatureSkew:    envDuration("INBOX_SIGNATURE_SKEW", 5*time.Minute),
		InboxTTL:         envDuration("INBOX_TTL", 7*24*time.Hour),
		InboxMaxEvents:   envInt64("INBOX_MAX_EVENTS", 500),
		EndpointTTL:      envDuration("INBOX_ENDPOINT_TTL", 7*24*time.Hour),
		MaxBodyBytes:     envInt64("INBOX_MAX_BODY_BYTES", 1<<20),
		ReadLimitDefault: int(envInt64("INBOX_READ_LIMIT", 20)),
		ReadLimitMax:     int(envInt64("INBOX_READ_LIMIT_MAX", 100)),
		LogLevel:         strings.ToLower(env("LOG_LEVEL", "info")),
	}

	for _, name := range []string{"INBOX_SHARED_SECRET", "INBOX_SHARED_SECRET_PREVIOUS"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			cfg.Secrets = append(cfg.Secrets, value)
		}
	}

	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) validate() error {
	switch c.Backend {
	case BackendMemory:
		// A memory store is only honest without auth in a test. The API keeps
		// requiring a secret anyway when one is set.
	case BackendUpstash:
		if c.RedisURL == "" {
			return fmt.Errorf("UPSTASH_REDIS_REST_URL is required when INBOX_BACKEND=%s", c.Backend)
		}
		parsed, err := url.Parse(c.RedisURL)
		if err != nil || parsed.Scheme != "https" {
			return fmt.Errorf("UPSTASH_REDIS_REST_URL must be an https:// REST endpoint")
		}
		if c.RedisToken == "" {
			return fmt.Errorf("UPSTASH_REDIS_REST_TOKEN is required when INBOX_BACKEND=%s", c.Backend)
		}
	default:
		return fmt.Errorf("INBOX_BACKEND must be %q or %q, got %q", BackendUpstash, BackendMemory, c.Backend)
	}

	if len(c.Secrets) == 0 && c.Env != "development" {
		return fmt.Errorf("INBOX_SHARED_SECRET is required outside development")
	}
	if c.InboxTTL <= 0 {
		return fmt.Errorf("INBOX_TTL must be positive")
	}
	if c.InboxMaxEvents < 1 {
		return fmt.Errorf("INBOX_MAX_EVENTS must be at least 1")
	}
	if c.EndpointTTL <= 0 {
		return fmt.Errorf("INBOX_ENDPOINT_TTL must be positive")
	}
	if c.MaxBodyBytes < 1024 {
		return fmt.Errorf("INBOX_MAX_BODY_BYTES must be at least 1024")
	}
	if c.ReadLimitDefault < 1 || c.ReadLimitMax < c.ReadLimitDefault {
		return fmt.Errorf("INBOX_READ_LIMIT must be positive and at most INBOX_READ_LIMIT_MAX")
	}
	if c.SignatureSkew < 30*time.Second {
		return fmt.Errorf("INBOX_SIGNATURE_SKEW must be at least 30s")
	}
	return nil
}

// Addr is the listen address.
func (c Config) Addr() string { return c.Host + ":" + c.Port }

func env(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func envBool(name string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return parsed
}

func envInt64(name string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func envDuration(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fallback
	}
	return parsed
}
