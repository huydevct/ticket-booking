// Package authn implements password hashing (argon2id) and access tokens (JWT).
package authn

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// Argon2idParams are the cost parameters of argon2id.
type Argon2idParams struct {
	Memory      uint32 // KiB
	Iterations  uint32
	Parallelism uint8
	SaltLength  uint32
	KeyLength   uint32
}

// DefaultArgon2idParams follow the OWASP Password Storage Cheat Sheet (m=19 MiB, t=2, p=1).
var DefaultArgon2idParams = Argon2idParams{Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32}

// Limits bound the memory argon2id may use at once: every hash allocates Memory KiB (19 MiB by
// default), so N concurrent logins need N × 19 MiB. Without a bound, a burst of 20 registrations
// got a 256 MiB pod OOM-killed (found by make k8s-chaos, Phase 10). Zero values mean no limit.
type Limits struct {
	// Concurrency is the number of hashes computed at the same time; the others wait for a slot.
	Concurrency int
	// MaxWait is how long a request waits for a slot before it is refused with 503 (load shedding:
	// better a quick "retry later" than a queue that grows until every client times out).
	MaxWait time.Duration
}

// ErrBusy is returned when no hashing slot frees up within Limits.MaxWait.
var ErrBusy = domain.Unavailable("too many logins at the same time, retry in a moment")

// Argon2id hashes passwords in the PHC string format:
//
//	$argon2id$v=19$m=19456,t=2,p=1$<salt b64>$<hash b64>
//
// Parameters are stored in the hash, so they can be raised later without breaking old hashes.
type Argon2id struct {
	params  Argon2idParams
	slots   chan struct{} // nil: unlimited
	maxWait time.Duration
}

// NewArgon2id returns a hasher using p, computing at most l.Concurrency hashes at once.
func NewArgon2id(p Argon2idParams, l Limits) *Argon2id {
	a := &Argon2id{params: p, maxWait: l.MaxWait}
	if l.Concurrency > 0 {
		a.slots = make(chan struct{}, l.Concurrency)
	}
	return a
}

// acquire takes a hashing slot; the returned func gives it back.
func (a *Argon2id) acquire(ctx context.Context) (func(), error) {
	if a.slots == nil {
		return func() {}, nil
	}
	select { // fast path: a free slot
	case a.slots <- struct{}{}:
		return func() { <-a.slots }, nil
	default:
	}
	var timeout <-chan time.Time
	if a.maxWait > 0 {
		t := time.NewTimer(a.maxWait)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case a.slots <- struct{}{}:
		return func() { <-a.slots }, nil
	case <-timeout:
		return nil, ErrBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Hash hashes password with a fresh random salt.
func (a *Argon2id) Hash(ctx context.Context, password string) (string, error) {
	release, err := a.acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	salt := make([]byte, a.params.SaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	p := a.params
	key := argon2.IDKey([]byte(password), salt, p.Iterations, p.Memory, p.Parallelism, p.KeyLength)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, p.Memory, p.Iterations, p.Parallelism, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// ErrInvalidHash is returned when an encoded hash cannot be parsed.
var ErrInvalidHash = errors.New("invalid argon2id hash")

// Verify reports whether password matches encodedHash, comparing in constant time.
func (a *Argon2id) Verify(ctx context.Context, password, encodedHash string) (bool, error) {
	p, salt, want, err := decodeHash(encodedHash)
	if err != nil {
		return false, err
	}
	release, err := a.acquire(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	got := argon2.IDKey([]byte(password), salt, p.Iterations, p.Memory, p.Parallelism, uint32(len(want))) //nolint:gosec // len of a decoded hash
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

func decodeHash(encoded string) (Argon2idParams, []byte, []byte, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return Argon2idParams{}, nil, nil, ErrInvalidHash
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return Argon2idParams{}, nil, nil, ErrInvalidHash
	}
	var p Argon2idParams
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.Memory, &p.Iterations, &p.Parallelism); err != nil {
		return Argon2idParams{}, nil, nil, ErrInvalidHash
	}
	b64 := base64.RawStdEncoding
	salt, err := b64.DecodeString(parts[4])
	if err != nil {
		return Argon2idParams{}, nil, nil, ErrInvalidHash
	}
	key, err := b64.DecodeString(parts[5])
	if err != nil || len(key) == 0 {
		return Argon2idParams{}, nil, nil, ErrInvalidHash
	}
	return p, salt, key, nil
}
