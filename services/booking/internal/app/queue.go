package app

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// QueueService runs the waiting rooms of flash-sale events (ADR-0014): buyers join a queue, are
// admitted at a fixed rate, and get an admission token that PlaceOrder requires.
type QueueService struct {
	repos  Repositories
	room   WaitingRoom // nil when Valkey is not configured
	tokens AdmissionTokens
	clock  Clock
}

// NewQueueService builds a QueueService. room may be nil: every call then reports Unavailable.
func NewQueueService(repos Repositories, room WaitingRoom, tokens AdmissionTokens, clk Clock) *QueueService {
	return &QueueService{repos: repos, room: room, tokens: tokens, clock: clk}
}

// QueueStatus is what a buyer sees while waiting.
type QueueStatus struct {
	EventID  uuid.UUID
	Place    QueuePlace
	Token    string     // set once admitted
	TokenExp *time.Time // set once admitted
}

// Join puts the caller in the waiting room of the event (idempotent: a second call keeps the place).
func (s *QueueService) Join(ctx context.Context, p Principal, eventID uuid.UUID) (QueueStatus, error) {
	e, now, err := s.check(ctx, p, eventID)
	if err != nil {
		return QueueStatus{}, err
	}
	place, err := s.room.Enter(ctx, e.ID, p.UserID, now, e.StartsAt)
	if err != nil {
		return QueueStatus{}, err
	}
	return s.status(e.ID, p.UserID, place, now)
}

// Status returns the caller's place in the queue, with an admission token once admitted.
func (s *QueueService) Status(ctx context.Context, p Principal, eventID uuid.UUID) (QueueStatus, error) {
	e, now, err := s.check(ctx, p, eventID)
	if err != nil {
		return QueueStatus{}, err
	}
	place, ok, err := s.room.Place(ctx, e.ID, p.UserID, now)
	if err != nil {
		return QueueStatus{}, err
	}
	if !ok {
		return QueueStatus{}, domain.NotFound("queue place")
	}
	return s.status(e.ID, p.UserID, place, now)
}

func (s *QueueService) check(ctx context.Context, p Principal, eventID uuid.UUID) (domain.Event, time.Time, error) {
	if !p.IsAuthenticated() {
		return domain.Event{}, time.Time{}, domain.Unauthenticated("authentication required")
	}
	e, err := s.repos.Events.Get(ctx, eventID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && !e.IsPublic()) {
		return domain.Event{}, time.Time{}, domain.NotFound("event")
	}
	if err != nil {
		return domain.Event{}, time.Time{}, err
	}
	now := s.clock.Now()
	switch {
	case !e.WaitingRoom:
		return domain.Event{}, time.Time{}, domain.Conflict("event has no waiting room; place orders directly")
	case !e.IsOnSale(now):
		return domain.Event{}, time.Time{}, domain.Conflict("event is not on sale")
	case s.room == nil:
		return domain.Event{}, time.Time{}, domain.Unavailable("waiting room is not available")
	}
	return e, now, nil
}

func (s *QueueService) status(eventID, userID uuid.UUID, place QueuePlace, now time.Time) (QueueStatus, error) {
	st := QueueStatus{EventID: eventID, Place: place}
	if !place.Admitted {
		return st, nil
	}
	token, exp, err := s.tokens.Issue(eventID, userID, now)
	if err != nil {
		return QueueStatus{}, err
	}
	st.Token, st.TokenExp = token, &exp
	return st, nil
}
