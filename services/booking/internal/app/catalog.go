package app

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// CatalogService manages venues, events and their seat inventory.
// Authorization is enforced here (not only in HTTP) so every entrypoint gets the same rules.
type CatalogService struct {
	repos Repositories
	uow   UnitOfWork
	clock Clock
}

// NewCatalogService builds a CatalogService.
func NewCatalogService(repos Repositories, uow UnitOfWork, clk Clock) *CatalogService {
	return &CatalogService{repos: repos, uow: uow, clock: clk}
}

// ---- Venues (admin only) ----

// CreateVenue creates a venue.
func (s *CatalogService) CreateVenue(ctx context.Context, p Principal, d domain.VenueDetails) (domain.Venue, error) {
	if err := requireAdmin(p); err != nil {
		return domain.Venue{}, err
	}
	v, err := domain.NewVenue(newID(), d, s.clock.Now())
	if err != nil {
		return domain.Venue{}, err
	}
	if err := s.repos.Venues.Create(ctx, v); err != nil {
		return domain.Venue{}, err
	}
	return v, nil
}

// GetVenue returns a venue.
func (s *CatalogService) GetVenue(ctx context.Context, p Principal, id uuid.UUID) (domain.Venue, error) {
	if err := requireAdmin(p); err != nil {
		return domain.Venue{}, err
	}
	return s.repos.Venues.Get(ctx, id)
}

// ListVenues returns a page of venues and the cursor of the next page (nil when there is none).
func (s *CatalogService) ListVenues(ctx context.Context, p Principal, after *uuid.UUID, limit int) ([]domain.Venue, *uuid.UUID, error) {
	if err := requireAdmin(p); err != nil {
		return nil, nil, err
	}
	limit = normalizeLimit(limit)
	venues, err := s.repos.Venues.List(ctx, after, limit+1) // fetch one extra to know if there is a next page
	if err != nil {
		return nil, nil, err
	}
	if len(venues) <= limit {
		return venues, nil, nil
	}
	venues = venues[:limit]
	next := venues[limit-1].ID
	return venues, &next, nil
}

// ---- Events ----

// CreateEvent creates a draft event at an existing venue.
func (s *CatalogService) CreateEvent(ctx context.Context, p Principal, venueID uuid.UUID, d domain.EventDetails, currency string) (domain.Event, error) {
	if err := requireAdmin(p); err != nil {
		return domain.Event{}, err
	}
	e, err := domain.NewEvent(newID(), venueID, d, currency, s.clock.Now())
	if err != nil {
		return domain.Event{}, err
	}
	if _, err := s.repos.Venues.Get(ctx, venueID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.Event{}, domain.Invalid("venue_id", "venue does not exist")
		}
		return domain.Event{}, err
	}
	if err := s.repos.Events.Create(ctx, e); err != nil {
		return domain.Event{}, err
	}
	return e, nil
}

// GetEvent returns an event. Non-admins only see published events; anything else is reported
// as not found so drafts do not leak.
func (s *CatalogService) GetEvent(ctx context.Context, p Principal, id uuid.UUID) (domain.Event, error) {
	e, err := s.repos.Events.Get(ctx, id)
	if err != nil {
		return domain.Event{}, err
	}
	if !e.IsPublic() && !p.IsAdmin() {
		return domain.Event{}, domain.NotFound("event")
	}
	return e, nil
}

// ListEventsQuery selects events to list. Status is honoured for admins only.
type ListEventsQuery struct {
	Status *domain.EventStatus
	After  *EventCursor
	Limit  int
}

// ListEvents returns a page of events ordered by start time, and the next cursor (nil when there is none).
func (s *CatalogService) ListEvents(ctx context.Context, p Principal, q ListEventsQuery) ([]domain.Event, *EventCursor, error) {
	statuses := []domain.EventStatus{domain.EventPublished}
	if p.IsAdmin() {
		statuses = []domain.EventStatus{domain.EventDraft, domain.EventPublished, domain.EventCancelled}
		if q.Status != nil {
			statuses = []domain.EventStatus{*q.Status}
		}
	}
	limit := normalizeLimit(q.Limit)
	events, err := s.repos.Events.List(ctx, EventFilter{Statuses: statuses, After: q.After, Limit: limit + 1})
	if err != nil {
		return nil, nil, err
	}
	if len(events) <= limit {
		return events, nil, nil
	}
	events = events[:limit]
	last := events[limit-1]
	return events, &EventCursor{StartsAt: last.StartsAt, ID: last.ID}, nil
}

// UpdateEvent replaces the details of a draft event.
func (s *CatalogService) UpdateEvent(ctx context.Context, p Principal, id uuid.UUID, d domain.EventDetails) (domain.Event, error) {
	return s.mutateEvent(ctx, p, id, func(_ context.Context, _ Repositories, e *domain.Event, now time.Time) error {
		return e.UpdateDetails(d, now)
	})
}

// PublishEvent puts a draft event on sale.
func (s *CatalogService) PublishEvent(ctx context.Context, p Principal, id uuid.UUID) (domain.Event, error) {
	return s.mutateEvent(ctx, p, id, func(ctx context.Context, repos Repositories, e *domain.Event, now time.Time) error {
		n, err := repos.Seats.CountByEvent(ctx, e.ID)
		if err != nil {
			return err
		}
		return e.Publish(n, now)
	})
}

// CancelEvent cancels an event.
func (s *CatalogService) CancelEvent(ctx context.Context, p Principal, id uuid.UUID) (domain.Event, error) {
	return s.mutateEvent(ctx, p, id, func(_ context.Context, _ Repositories, e *domain.Event, now time.Time) error {
		return e.Cancel(now)
	})
}

// mutateEvent loads an event with a row lock, applies fn and saves it, all in one transaction.
// The lock serializes concurrent changes (e.g. publish vs. adding seats) to the same event.
func (s *CatalogService) mutateEvent(ctx context.Context, p Principal, id uuid.UUID,
	fn func(ctx context.Context, repos Repositories, e *domain.Event, now time.Time) error,
) (domain.Event, error) {
	if err := requireAdmin(p); err != nil {
		return domain.Event{}, err
	}
	var out domain.Event
	err := s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		e, err := repos.Events.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if err := fn(ctx, repos, &e, s.clock.Now()); err != nil {
			return err
		}
		if err := repos.Events.Update(ctx, e); err != nil {
			return err
		}
		out = e
		return nil
	})
	return out, err
}

// ---- Seats ----

// AddSeats adds seats to a draft event.
func (s *CatalogService) AddSeats(ctx context.Context, p Principal, eventID uuid.UUID, rows []domain.SeatRow) ([]domain.Seat, error) {
	if err := requireAdmin(p); err != nil {
		return nil, err
	}
	var seats []domain.Seat
	err := s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		e, err := repos.Events.GetForUpdate(ctx, eventID)
		if err != nil {
			return err
		}
		if err := e.EnsureSeatsEditable(); err != nil {
			return err
		}
		seats, err = domain.NewSeats(e.ID, rows, newID, s.clock.Now())
		if err != nil {
			return err
		}
		return repos.Seats.CreateMany(ctx, seats)
	})
	if err != nil {
		return nil, err
	}
	return seats, nil
}

// ListSeats returns the seat map of an event visible to the caller.
func (s *CatalogService) ListSeats(ctx context.Context, p Principal, eventID uuid.UUID) ([]domain.Seat, error) {
	if _, err := s.GetEvent(ctx, p, eventID); err != nil {
		return nil, err
	}
	return s.repos.Seats.ListByEvent(ctx, eventID)
}
