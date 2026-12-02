// Package domain holds the core business model of the booking service:
// entities, value objects and the rules that keep them valid.
//
// It is pure Go: no database, HTTP or framework imports.
package domain

import (
	"errors"
	"strings"
)

// ErrorKind classifies domain errors so outer layers can map them
// (e.g. to HTTP status codes) without string matching.
type ErrorKind uint8

// Error kinds.
const (
	KindValidation ErrorKind = iota + 1
	KindNotFound
	KindConflict
	KindUnauthenticated
	KindForbidden
	KindUnprocessable   // well-formed but semantically unusable, e.g. idempotency key reused with another body
	KindPaymentRequired // the payment was declined
	KindUnavailable     // a dependency is unavailable; the request may be retried later
)

// Error is the single error type produced by the domain and application layers.
// Message must always be safe to show to API clients.
type Error struct {
	Kind    ErrorKind
	Message string
	Fields  []FieldViolation
}

// FieldViolation describes one invalid input field.
type FieldViolation struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if len(e.Fields) == 0 {
		return e.Message
	}
	parts := make([]string, 0, len(e.Fields))
	for _, f := range e.Fields {
		parts = append(parts, f.Field+": "+f.Message)
	}
	return e.Message + " (" + strings.Join(parts, "; ") + ")"
}

// Is lets errors.Is(err, ErrNotFound) match any *Error of the same kind.
func (e *Error) Is(target error) bool {
	var t *Error
	if !errors.As(target, &t) {
		return false
	}
	return t.Message == "" && t.Kind == e.Kind
}

// Sentinel values for errors.Is checks. They carry no message on purpose.
var (
	ErrValidation      = &Error{Kind: KindValidation}
	ErrNotFound        = &Error{Kind: KindNotFound}
	ErrConflict        = &Error{Kind: KindConflict}
	ErrUnauthenticated = &Error{Kind: KindUnauthenticated}
	ErrForbidden       = &Error{Kind: KindForbidden}
	ErrUnprocessable   = &Error{Kind: KindUnprocessable}
	ErrPaymentRequired = &Error{Kind: KindPaymentRequired}
	ErrUnavailable     = &Error{Kind: KindUnavailable}
)

// NotFound reports that the named resource does not exist (or is not visible to the caller).
func NotFound(resource string) error {
	return &Error{Kind: KindNotFound, Message: resource + " not found"}
}

// Conflict reports that the request is valid but conflicts with the current state.
func Conflict(msg string) error {
	return &Error{Kind: KindConflict, Message: msg}
}

// Unauthenticated reports missing or invalid credentials.
func Unauthenticated(msg string) error {
	return &Error{Kind: KindUnauthenticated, Message: msg}
}

// Forbidden reports that the caller is authenticated but not allowed to do this.
func Forbidden(msg string) error {
	return &Error{Kind: KindForbidden, Message: msg}
}

// Unprocessable reports a request that is well-formed but cannot be processed as sent.
func Unprocessable(msg string) error {
	return &Error{Kind: KindUnprocessable, Message: msg}
}

// PaymentRequired reports that the payment for the request was declined.
func PaymentRequired(msg string) error {
	return &Error{Kind: KindPaymentRequired, Message: msg}
}

// Unavailable reports a temporary failure of a dependency; retrying later is safe.
func Unavailable(msg string) error {
	return &Error{Kind: KindUnavailable, Message: msg}
}

// Invalid reports a single invalid field.
func Invalid(field, msg string) error {
	return &Error{Kind: KindValidation, Message: "validation failed", Fields: []FieldViolation{{Field: field, Message: msg}}}
}

// Validator collects field violations so all problems are reported at once.
type Validator struct {
	fields []FieldViolation
}

// Check records a violation for field when ok is false.
func (v *Validator) Check(ok bool, field, msg string) {
	if !ok {
		v.fields = append(v.fields, FieldViolation{Field: field, Message: msg})
	}
}

// Valid reports whether no violation has been recorded.
func (v *Validator) Valid() bool { return len(v.fields) == 0 }

// Err returns a validation error, or nil when there is no violation.
func (v *Validator) Err() error {
	if v.Valid() {
		return nil
	}
	return &Error{Kind: KindValidation, Message: "validation failed", Fields: v.fields}
}
