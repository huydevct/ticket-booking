package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

var now = time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)

func validDetails() domain.EventDetails {
	return domain.EventDetails{
		Name:     "Rock Night",
		StartsAt: now.Add(7 * 24 * time.Hour),
		EndsAt:   now.Add(7*24*time.Hour + 3*time.Hour),
	}
}

func newDraft(t *testing.T) domain.Event {
	t.Helper()
	e, err := domain.NewEvent(uuid.New(), uuid.New(), validDetails(), "vnd", now)
	if err != nil {
		t.Fatalf("NewEvent: %v", err)
	}
	return e
}

func fieldsOf(err error) []string {
	var derr *domain.Error
	if !errors.As(err, &derr) {
		return nil
	}
	out := make([]string, 0, len(derr.Fields))
	for _, f := range derr.Fields {
		out = append(out, f.Field)
	}
	return out
}

func TestNewEvent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		mutate     func(d *domain.EventDetails, venue *uuid.UUID, currency *string)
		wantFields []string // nil = valid
	}{
		{"valid", func(*domain.EventDetails, *uuid.UUID, *string) {}, nil},
		{"missing name", func(d *domain.EventDetails, _ *uuid.UUID, _ *string) { d.Name = "   " }, []string{"name"}},
		{"name too long", func(d *domain.EventDetails, _ *uuid.UUID, _ *string) { d.Name = strings.Repeat("x", 201) }, []string{"name"}},
		{"starts in the past", func(d *domain.EventDetails, _ *uuid.UUID, _ *string) { d.StartsAt = now.Add(-time.Minute) }, []string{"starts_at"}},
		{"ends before start", func(d *domain.EventDetails, _ *uuid.UUID, _ *string) { d.EndsAt = d.StartsAt }, []string{"ends_at"}},
		{"too long", func(d *domain.EventDetails, _ *uuid.UUID, _ *string) { d.EndsAt = d.StartsAt.Add(31 * 24 * time.Hour) }, []string{"ends_at"}},
		{"missing times", func(d *domain.EventDetails, _ *uuid.UUID, _ *string) { d.StartsAt, d.EndsAt = time.Time{}, time.Time{} }, []string{"starts_at", "ends_at"}},
		{"bad currency", func(_ *domain.EventDetails, _ *uuid.UUID, c *string) { *c = "dong" }, []string{"currency"}},
		{"missing venue", func(_ *domain.EventDetails, v *uuid.UUID, _ *string) { *v = uuid.Nil }, []string{"venue_id"}},
		{"reports all problems at once", func(d *domain.EventDetails, v *uuid.UUID, c *string) {
			d.Name, *v, *c = "", uuid.Nil, "x"
		}, []string{"venue_id", "name", "currency"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d, venue, currency := validDetails(), uuid.New(), "vnd"
			tt.mutate(&d, &venue, &currency)

			e, err := domain.NewEvent(uuid.New(), venue, d, currency, now)
			if tt.wantFields == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if e.Status != domain.EventDraft || e.Currency != "VND" {
					t.Errorf("want draft event in VND, got %s %s", e.Status, e.Currency)
				}
				return
			}
			if got := fieldsOf(err); strings.Join(got, ",") != strings.Join(tt.wantFields, ",") {
				t.Errorf("invalid fields = %v, want %v (err: %v)", got, tt.wantFields, err)
			}
		})
	}
}

func TestEventLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("publish needs seats", func(t *testing.T) {
		t.Parallel()
		e := newDraft(t)
		if err := e.Publish(0, now); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("want conflict, got %v", err)
		}
	})

	t.Run("publish draft with seats", func(t *testing.T) {
		t.Parallel()
		e := newDraft(t)
		if err := e.Publish(10, now); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		if e.Status != domain.EventPublished || e.PublishedAt == nil || !e.IsPublic() || !e.IsOnSale(now) {
			t.Errorf("unexpected state after publish: %+v", e)
		}
	})

	t.Run("cannot publish after start", func(t *testing.T) {
		t.Parallel()
		e := newDraft(t)
		if err := e.Publish(10, e.StartsAt); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("want conflict, got %v", err)
		}
	})

	t.Run("published event is frozen", func(t *testing.T) {
		t.Parallel()
		e := newDraft(t)
		_ = e.Publish(1, now)
		if err := e.UpdateDetails(validDetails(), now); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("UpdateDetails: want conflict, got %v", err)
		}
		if err := e.EnsureSeatsEditable(); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("EnsureSeatsEditable: want conflict, got %v", err)
		}
		if err := e.Publish(1, now); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("Publish twice: want conflict, got %v", err)
		}
	})

	t.Run("update draft", func(t *testing.T) {
		t.Parallel()
		e := newDraft(t)
		d := validDetails()
		d.Name = "  Jazz Night "
		if err := e.UpdateDetails(d, now.Add(time.Minute)); err != nil {
			t.Fatalf("UpdateDetails: %v", err)
		}
		if e.Name != "Jazz Night" || !e.UpdatedAt.Equal(now.Add(time.Minute)) {
			t.Errorf("unexpected event after update: %+v", e)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		t.Parallel()
		e := newDraft(t)
		_ = e.Publish(1, now)
		if err := e.Cancel(now); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if e.IsPublic() || e.IsOnSale(now) {
			t.Error("cancelled event must not be public or on sale")
		}
		if err := e.Cancel(now); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("cancel twice: want conflict, got %v", err)
		}
	})

	t.Run("cannot cancel ended event", func(t *testing.T) {
		t.Parallel()
		e := newDraft(t)
		if err := e.Cancel(e.EndsAt); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("want conflict, got %v", err)
		}
	})
}

func TestParseEventStatus(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"draft", "published", "cancelled"} {
		if _, err := domain.ParseEventStatus(s); err != nil {
			t.Errorf("ParseEventStatus(%q): %v", s, err)
		}
	}
	if _, err := domain.ParseEventStatus("DRAFT"); !errors.Is(err, domain.ErrValidation) {
		t.Errorf("want validation error, got %v", err)
	}
}
