package domain

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// EventStatus is the lifecycle state of an event.
//
//	draft ──publish──▶ published ──cancel──▶ cancelled
//	  └──────────────cancel──────────────────▲
type EventStatus string

// Event statuses.
const (
	EventDraft     EventStatus = "draft"
	EventPublished EventStatus = "published"
	EventCancelled EventStatus = "cancelled"
)

// MaxEventDuration bounds how long a single event may last.
const MaxEventDuration = 30 * 24 * time.Hour

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// ParseEventStatus validates a status string.
func ParseEventStatus(s string) (EventStatus, error) {
	switch st := EventStatus(s); st {
	case EventDraft, EventPublished, EventCancelled:
		return st, nil
	}
	return "", Invalid("status", "must be one of draft, published, cancelled")
}

// Event is a show at a venue with its own seat inventory.
type Event struct {
	ID          uuid.UUID
	VenueID     uuid.UUID
	Name        string
	Description string
	StartsAt    time.Time
	EndsAt      time.Time
	Currency    string // ISO 4217, all seat prices of the event use it
	Status      EventStatus
	PublishedAt *time.Time
	// WaitingRoom: buyers must queue for an admission token before placing an order (flash sale).
	WaitingRoom bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// EventDetails is the editable part of an event.
type EventDetails struct {
	Name        string
	Description string
	StartsAt    time.Time
	EndsAt      time.Time
	WaitingRoom bool
}

func (d *EventDetails) normalize() {
	d.Name = strings.TrimSpace(d.Name)
	d.Description = strings.TrimSpace(d.Description)
	d.StartsAt = d.StartsAt.UTC()
	d.EndsAt = d.EndsAt.UTC()
}

func (d EventDetails) validate(v *Validator, now time.Time) {
	v.Check(d.Name != "", "name", "is required")
	v.Check(utf8.RuneCountInString(d.Name) <= 200, "name", "must be at most 200 characters")
	v.Check(utf8.RuneCountInString(d.Description) <= 5000, "description", "must be at most 5000 characters")
	v.Check(!d.StartsAt.IsZero(), "starts_at", "is required")
	v.Check(!d.EndsAt.IsZero(), "ends_at", "is required")
	if d.StartsAt.IsZero() || d.EndsAt.IsZero() {
		return
	}
	v.Check(d.StartsAt.After(now), "starts_at", "must be in the future")
	v.Check(d.EndsAt.After(d.StartsAt), "ends_at", "must be after starts_at")
	v.Check(d.EndsAt.Sub(d.StartsAt) <= MaxEventDuration, "ends_at", "event must last at most 30 days")
}

// NewEvent creates a draft event.
func NewEvent(id, venueID uuid.UUID, d EventDetails, currency string, now time.Time) (Event, error) {
	d.normalize()
	currency = strings.ToUpper(strings.TrimSpace(currency))

	var v Validator
	v.Check(venueID != uuid.Nil, "venue_id", "is required")
	d.validate(&v, now)
	v.Check(currencyPattern.MatchString(currency), "currency", "must be a 3-letter ISO 4217 code")
	if err := v.Err(); err != nil {
		return Event{}, err
	}

	return Event{
		ID:          id,
		VenueID:     venueID,
		Name:        d.Name,
		Description: d.Description,
		StartsAt:    d.StartsAt,
		EndsAt:      d.EndsAt,
		Currency:    currency,
		Status:      EventDraft,
		WaitingRoom: d.WaitingRoom,
		CreatedAt:   now,
		UpdatedAt:   now,
	}, nil
}

// UpdateDetails replaces the editable fields. Only drafts can be edited,
// so published information never changes under buyers' feet.
func (e *Event) UpdateDetails(d EventDetails, now time.Time) error {
	if e.Status != EventDraft {
		return Conflict(fmt.Sprintf("event is %s; only draft events can be edited", e.Status))
	}
	d.normalize()
	var v Validator
	d.validate(&v, now)
	if err := v.Err(); err != nil {
		return err
	}
	e.Name, e.Description, e.StartsAt, e.EndsAt, e.WaitingRoom = d.Name, d.Description, d.StartsAt, d.EndsAt, d.WaitingRoom
	e.UpdatedAt = now
	return nil
}

// EnsureSeatsEditable returns an error unless seats can still be added to the event.
func (e *Event) EnsureSeatsEditable() error {
	if e.Status != EventDraft {
		return Conflict(fmt.Sprintf("event is %s; seats can only be added to draft events", e.Status))
	}
	return nil
}

// Publish opens the event for sale. It needs at least one seat and must not have started.
func (e *Event) Publish(seatCount int, now time.Time) error {
	if e.Status != EventDraft {
		return Conflict(fmt.Sprintf("event is %s; only draft events can be published", e.Status))
	}
	if seatCount == 0 {
		return Conflict("event has no seats; add seats before publishing")
	}
	if !e.StartsAt.After(now) {
		return Conflict("event has already started")
	}
	e.Status = EventPublished
	e.PublishedAt = &now
	e.UpdatedAt = now
	return nil
}

// Cancel cancels a draft or published event that has not ended yet.
func (e *Event) Cancel(now time.Time) error {
	if e.Status == EventCancelled {
		return Conflict("event is already cancelled")
	}
	if !now.Before(e.EndsAt) {
		return Conflict("event has already ended")
	}
	e.Status = EventCancelled
	e.UpdatedAt = now
	return nil
}

// IsPublic reports whether non-admin users may see the event.
func (e *Event) IsPublic() bool { return e.Status == EventPublished }

// IsOnSale reports whether tickets can be bought at now.
func (e *Event) IsOnSale(now time.Time) bool {
	return e.Status == EventPublished && now.Before(e.StartsAt)
}
