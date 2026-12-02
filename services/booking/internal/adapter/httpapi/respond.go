package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

const maxBodyBytes = 1 << 20 // 1 MiB

// problem is an RFC 9457 "Problem Details for HTTP APIs" response body.
type problem struct {
	Type      string                  `json:"type"`
	Title     string                  `json:"title"`
	Status    int                     `json:"status"`
	Detail    string                  `json:"detail,omitempty"`
	Instance  string                  `json:"instance,omitempty"`
	RequestID string                  `json:"request_id,omitempty"`
	Errors    []domain.FieldViolation `json:"errors,omitempty"`
}

var kindStatus = map[domain.ErrorKind]int{
	domain.KindValidation:      http.StatusBadRequest,
	domain.KindNotFound:        http.StatusNotFound,
	domain.KindConflict:        http.StatusConflict,
	domain.KindUnauthenticated: http.StatusUnauthorized,
	domain.KindForbidden:       http.StatusForbidden,
	domain.KindUnprocessable:   http.StatusUnprocessableEntity,
	domain.KindPaymentRequired: http.StatusPaymentRequired,
	domain.KindUnavailable:     http.StatusServiceUnavailable,
}

// retryAfterSeconds is suggested to clients on 503 responses.
const retryAfterSeconds = "2"

// writeError maps err to a problem response. Domain errors expose their (client-safe) message;
// anything else is logged and reported as a generic 500 so internals never leak.
func writeError(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	ctx := r.Context()
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		logger.InfoContext(ctx, "request cancelled by client")
		return
	}

	p := problem{Type: "about:blank", Instance: r.URL.Path, RequestID: logx.RequestID(ctx)}
	var derr *domain.Error
	if errors.As(err, &derr) {
		p.Status = kindStatus[derr.Kind]
		p.Detail = derr.Message
		p.Errors = derr.Fields
	}
	if p.Status == 0 {
		p.Status = http.StatusInternalServerError
		p.Detail = "an unexpected error occurred"
		logger.ErrorContext(ctx, "request failed", slog.Any("error", err))
	}
	p.Title = http.StatusText(p.Status)

	switch p.Status {
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer realm="ticket-booking"`)
	case http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", retryAfterSeconds)
	}
	writeJSONType(w, p.Status, "application/problem+json", p)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	writeJSONType(w, status, "application/json", v)
}

func writeJSONType(w http.ResponseWriter, status int, contentType string, v any) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client may be gone; nothing useful to do with the error
}

// decodeJSON reads exactly one JSON object into dst, rejecting unknown fields and oversized bodies.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		var (
			syntaxErr *json.SyntaxError
			typeErr   *json.UnmarshalTypeError
			maxErr    *http.MaxBytesError
		)
		switch {
		case errors.Is(err, io.EOF):
			return domain.Invalid("body", "must not be empty")
		case errors.As(err, &syntaxErr), errors.Is(err, io.ErrUnexpectedEOF):
			return domain.Invalid("body", "must be valid JSON")
		case errors.As(err, &typeErr):
			return domain.Invalid(typeErr.Field, "has the wrong type, expected "+typeErr.Type.String())
		case errors.As(err, &maxErr):
			return domain.Invalid("body", "must be at most 1 MiB")
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			return domain.Invalid(strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`), "unknown field")
		case strings.HasPrefix(err.Error(), "parsing time "):
			return domain.Invalid("body", "timestamps must be RFC 3339, e.g. 2030-01-31T19:00:00Z")
		default:
			return domain.Invalid("body", "could not be decoded")
		}
	}
	if dec.More() {
		return domain.Invalid("body", "must contain a single JSON object")
	}
	return nil
}

func pathID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return uuid.Nil, domain.Invalid("id", "must be a UUID")
	}
	return id, nil
}

func queryLimit(r *http.Request) (int, error) {
	s := r.URL.Query().Get("limit")
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 100 {
		return 0, domain.Invalid("limit", "must be an integer between 1 and 100")
	}
	return n, nil
}

// Cursors are opaque to clients: base64url-encoded JSON of the last item's sort key.

func encodeCursor(v any) *string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("encode cursor: %v", err)) // cursor types are plain structs; cannot fail
	}
	s := base64.RawURLEncoding.EncodeToString(b)
	return &s
}

func decodeCursor(r *http.Request, dst any) (bool, error) {
	s := r.URL.Query().Get("cursor")
	if s == "" {
		return false, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(b, dst) != nil {
		return false, domain.Invalid("cursor", "is invalid")
	}
	return true, nil
}
