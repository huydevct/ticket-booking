// Package domain holds the business model of the payment service: money, payments and the
// double-entry ledger. It is pure Go: no database, gRPC or HTTP imports.
package domain

import (
	"errors"
	"strings"
)

// ErrorKind classifies domain errors so adapters can map them (e.g. to gRPC codes).
type ErrorKind uint8

// Error kinds.
const (
	KindValidation ErrorKind = iota + 1 // the request is malformed
	KindNotFound
	KindConflict // the request is valid but conflicts with the current state
)

// Error is the error type of the domain and application layers. Message is safe to return to callers.
type Error struct {
	Kind    ErrorKind
	Message string
}

func (e *Error) Error() string { return e.Message }

// Is lets errors.Is(err, ErrNotFound) match any *Error of the same kind.
func (e *Error) Is(target error) bool {
	var t *Error
	if !errors.As(target, &t) {
		return false
	}
	return t.Message == "" && t.Kind == e.Kind
}

// Sentinels for errors.Is.
var (
	ErrValidation = &Error{Kind: KindValidation}
	ErrNotFound   = &Error{Kind: KindNotFound}
	ErrConflict   = &Error{Kind: KindConflict}
)

// Invalid reports invalid input fields ("field: message" pairs).
func Invalid(problems ...string) error {
	return &Error{Kind: KindValidation, Message: "invalid request: " + strings.Join(problems, "; ")}
}

// NotFound reports a missing resource.
func NotFound(resource string) error {
	return &Error{Kind: KindNotFound, Message: resource + " not found"}
}

// Conflict reports a request that conflicts with the current state.
func Conflict(msg string) error {
	return &Error{Kind: KindConflict, Message: msg}
}
