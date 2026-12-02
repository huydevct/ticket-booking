// Package svcauth authenticates calls between internal services.
//
// The calling service mints a short-lived JWT (HS256, shared secret) that names itself
// (iss/sub) and the service it calls (aud). The called service verifies the signature,
// the audience and the expiry, and checks the caller against an allowlist.
//
// This proves *which service* is calling — a request that merely reaches the port (e.g. from
// another pod in the cluster) cannot call the payment API. Transport encryption (mTLS) is a
// separate concern handled by the platform later.
package svcauth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// MinSecretLength is the minimum HMAC key size for HS256 (RFC 7518 §3.2).
const MinSecretLength = 32

// Errors returned by Verifier.Verify.
var (
	ErrUnauthenticated = errors.New("invalid service token")
	ErrForbidden       = errors.New("caller is not allowed")
)

// SignerConfig configures a Signer.
type SignerConfig struct {
	Secret   []byte
	Service  string // name of the calling service, e.g. "booking"
	Audience string // name of the called service, e.g. "payment"
	TTL      time.Duration
	Now      func() time.Time // nil = time.Now
}

// Signer mints service tokens and caches each one until it is close to expiry.
// It implements grpc credentials.PerRPCCredentials, so it can be passed to grpc.WithPerRPCCredentials.
type Signer struct {
	cfg SignerConfig

	mu      sync.Mutex
	token   string
	renewAt time.Time
}

// NewSigner validates cfg and returns a Signer.
func NewSigner(cfg SignerConfig) (*Signer, error) {
	if len(cfg.Secret) < MinSecretLength {
		return nil, fmt.Errorf("svcauth: secret must be at least %d bytes", MinSecretLength)
	}
	if cfg.Service == "" || cfg.Audience == "" {
		return nil, errors.New("svcauth: service and audience are required")
	}
	if cfg.TTL <= 0 {
		return nil, errors.New("svcauth: TTL must be positive")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Signer{cfg: cfg}, nil
}

// Token returns a valid token, minting a new one when the cached one has used 80% of its lifetime.
func (s *Signer) Token() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.cfg.Now()
	if s.token != "" && now.Before(s.renewAt) {
		return s.token, nil
	}
	claims := jwt.RegisteredClaims{
		Issuer:    s.cfg.Service,
		Subject:   s.cfg.Service,
		Audience:  jwt.ClaimStrings{s.cfg.Audience},
		IssuedAt:  jwt.NewNumericDate(now),
		NotBefore: jwt.NewNumericDate(now.Add(-time.Second)), // tolerate a little clock skew
		ExpiresAt: jwt.NewNumericDate(now.Add(s.cfg.TTL)),
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.cfg.Secret)
	if err != nil {
		return "", fmt.Errorf("svcauth: sign token: %w", err)
	}
	s.token = token
	s.renewAt = now.Add(s.cfg.TTL * 4 / 5)
	return token, nil
}

// GetRequestMetadata implements credentials.PerRPCCredentials.
func (s *Signer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	token, err := s.Token()
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + token}, nil
}

// RequireTransportSecurity implements credentials.PerRPCCredentials. Traffic stays inside the
// cluster network; encryption in transit is added at the platform level, not here.
func (s *Signer) RequireTransportSecurity() bool { return false }

// VerifierConfig configures a Verifier.
type VerifierConfig struct {
	Secret         []byte
	Audience       string   // this service's name
	AllowedCallers []string // services allowed to call
	Now            func() time.Time
}

// Verifier checks service tokens.
type Verifier struct {
	parser  *jwt.Parser
	secret  []byte
	allowed map[string]bool
}

// NewVerifier validates cfg and returns a Verifier.
func NewVerifier(cfg VerifierConfig) (*Verifier, error) {
	if len(cfg.Secret) < MinSecretLength {
		return nil, fmt.Errorf("svcauth: secret must be at least %d bytes", MinSecretLength)
	}
	if cfg.Audience == "" || len(cfg.AllowedCallers) == 0 {
		return nil, errors.New("svcauth: audience and at least one allowed caller are required")
	}
	opts := []jwt.ParserOption{
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), // never accept "none" or RSA confusion
		jwt.WithAudience(cfg.Audience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(5 * time.Second),
	}
	if cfg.Now != nil {
		opts = append(opts, jwt.WithTimeFunc(cfg.Now))
	}
	allowed := make(map[string]bool, len(cfg.AllowedCallers))
	for _, c := range cfg.AllowedCallers {
		allowed[c] = true
	}
	return &Verifier{parser: jwt.NewParser(opts...), secret: cfg.Secret, allowed: allowed}, nil
}

// Verify checks an "authorization" header value ("Bearer <token>") and returns the caller's name.
func (v *Verifier) Verify(authorization string) (string, error) {
	raw, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || raw == "" {
		return "", ErrUnauthenticated
	}
	var claims jwt.RegisteredClaims
	if _, err := v.parser.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) { return v.secret, nil }); err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	if claims.Subject == "" || claims.Issuer != claims.Subject {
		return "", ErrUnauthenticated
	}
	if !v.allowed[claims.Subject] {
		return claims.Subject, ErrForbidden
	}
	return claims.Subject, nil
}

type callerKey struct{}

// WithCaller returns a context carrying the authenticated caller's name.
func WithCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

// Caller returns the authenticated caller stored in ctx, or "".
func Caller(ctx context.Context) string {
	c, _ := ctx.Value(callerKey{}).(string)
	return c
}
