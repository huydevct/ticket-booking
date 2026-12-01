package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres/sqlcgen"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// ---- users ----

type userRepo struct{ q *sqlcgen.Queries }

func (r userRepo) Create(ctx context.Context, u domain.User) error {
	return mapErr(r.q.CreateUser(ctx, sqlcgen.CreateUserParams{
		ID: u.ID, Email: u.Email, PasswordHash: u.PasswordHash, Role: string(u.Role),
		CreatedAt: u.CreatedAt, UpdatedAt: u.UpdatedAt,
	}), "user")
}

func (r userRepo) GetByEmail(ctx context.Context, email string) (domain.User, error) {
	row, err := r.q.GetUserByEmail(ctx, email)
	if err != nil {
		return domain.User{}, mapErr(err, "user")
	}
	return toUser(row), nil
}

func (r userRepo) GetByID(ctx context.Context, id uuid.UUID) (domain.User, error) {
	row, err := r.q.GetUserByID(ctx, id)
	if err != nil {
		return domain.User{}, mapErr(err, "user")
	}
	return toUser(row), nil
}

func toUser(r sqlcgen.User) domain.User {
	return domain.User{
		ID: r.ID, Email: r.Email, PasswordHash: r.PasswordHash, Role: domain.Role(r.Role),
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// ---- refresh tokens ----

type refreshTokenRepo struct{ q *sqlcgen.Queries }

func (r refreshTokenRepo) Create(ctx context.Context, t domain.RefreshToken) error {
	return mapErr(r.q.CreateRefreshToken(ctx, sqlcgen.CreateRefreshTokenParams{
		ID: t.ID, UserID: t.UserID, FamilyID: t.FamilyID, TokenHash: t.TokenHash,
		ExpiresAt: t.ExpiresAt, CreatedAt: t.CreatedAt,
	}), "refresh token")
}

func (r refreshTokenRepo) GetByHash(ctx context.Context, hash []byte) (domain.RefreshToken, error) {
	row, err := r.q.GetRefreshTokenByHash(ctx, hash)
	if err != nil {
		return domain.RefreshToken{}, mapErr(err, "refresh token")
	}
	return toRefreshToken(row), nil
}

func (r refreshTokenRepo) GetByHashForUpdate(ctx context.Context, hash []byte) (domain.RefreshToken, error) {
	row, err := r.q.GetRefreshTokenByHashForUpdate(ctx, hash)
	if err != nil {
		return domain.RefreshToken{}, mapErr(err, "refresh token")
	}
	return toRefreshToken(row), nil
}

func (r refreshTokenRepo) MarkReplaced(ctx context.Context, id, replacedBy uuid.UUID, at time.Time) error {
	return mapErr(r.q.MarkRefreshTokenReplaced(ctx, sqlcgen.MarkRefreshTokenReplacedParams{
		ID: id, ReplacedBy: &replacedBy, RevokedAt: &at,
	}), "refresh token")
}

func (r refreshTokenRepo) RevokeFamily(ctx context.Context, familyID uuid.UUID, at time.Time) error {
	return mapErr(r.q.RevokeRefreshTokenFamily(ctx, sqlcgen.RevokeRefreshTokenFamilyParams{
		FamilyID: familyID, RevokedAt: &at,
	}), "refresh token")
}

func toRefreshToken(r sqlcgen.RefreshToken) domain.RefreshToken {
	return domain.RefreshToken{
		ID: r.ID, UserID: r.UserID, FamilyID: r.FamilyID, TokenHash: r.TokenHash,
		ExpiresAt: r.ExpiresAt, RevokedAt: r.RevokedAt, ReplacedBy: r.ReplacedBy, CreatedAt: r.CreatedAt,
	}
}

// ---- venues ----

type venueRepo struct{ q *sqlcgen.Queries }

func (r venueRepo) Create(ctx context.Context, v domain.Venue) error {
	return mapErr(r.q.CreateVenue(ctx, sqlcgen.CreateVenueParams{
		ID: v.ID, Name: v.Name, Address: v.Address, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt,
	}), "venue")
}

func (r venueRepo) Get(ctx context.Context, id uuid.UUID) (domain.Venue, error) {
	row, err := r.q.GetVenue(ctx, id)
	if err != nil {
		return domain.Venue{}, mapErr(err, "venue")
	}
	return toVenue(row), nil
}

func (r venueRepo) List(ctx context.Context, after *uuid.UUID, limit int) ([]domain.Venue, error) {
	rows, err := r.q.ListVenues(ctx, sqlcgen.ListVenuesParams{AfterID: after, Lim: int32(limit)}) //nolint:gosec // limit is bounded by app.MaxPageSize
	if err != nil {
		return nil, mapErr(err, "venue")
	}
	out := make([]domain.Venue, len(rows))
	for i, row := range rows {
		out[i] = toVenue(row)
	}
	return out, nil
}

func toVenue(r sqlcgen.Venue) domain.Venue {
	return domain.Venue{ID: r.ID, Name: r.Name, Address: r.Address, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

// ---- events ----

type eventRepo struct{ q *sqlcgen.Queries }

func (r eventRepo) Create(ctx context.Context, e domain.Event) error {
	return mapErr(r.q.CreateEvent(ctx, sqlcgen.CreateEventParams{
		ID: e.ID, VenueID: e.VenueID, Name: e.Name, Description: e.Description,
		StartsAt: e.StartsAt, EndsAt: e.EndsAt, Currency: e.Currency, Status: string(e.Status),
		PublishedAt: e.PublishedAt, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}), "event")
}

func (r eventRepo) Get(ctx context.Context, id uuid.UUID) (domain.Event, error) {
	row, err := r.q.GetEvent(ctx, id)
	if err != nil {
		return domain.Event{}, mapErr(err, "event")
	}
	return toEvent(row), nil
}

func (r eventRepo) GetForUpdate(ctx context.Context, id uuid.UUID) (domain.Event, error) {
	row, err := r.q.GetEventForUpdate(ctx, id)
	if err != nil {
		return domain.Event{}, mapErr(err, "event")
	}
	return toEvent(row), nil
}

func (r eventRepo) Update(ctx context.Context, e domain.Event) error {
	return mapErr(r.q.UpdateEvent(ctx, sqlcgen.UpdateEventParams{
		ID: e.ID, Name: e.Name, Description: e.Description, StartsAt: e.StartsAt, EndsAt: e.EndsAt,
		Status: string(e.Status), PublishedAt: e.PublishedAt, UpdatedAt: e.UpdatedAt,
	}), "event")
}

func (r eventRepo) List(ctx context.Context, f app.EventFilter) ([]domain.Event, error) {
	statuses := make([]string, len(f.Statuses))
	for i, s := range f.Statuses {
		statuses[i] = string(s)
	}
	params := sqlcgen.ListEventsParams{Statuses: statuses, Lim: int32(f.Limit)} //nolint:gosec // limit is bounded by app.MaxPageSize
	if f.After != nil {
		params.AfterStartsAt, params.AfterID = &f.After.StartsAt, &f.After.ID
	}
	rows, err := r.q.ListEvents(ctx, params)
	if err != nil {
		return nil, mapErr(err, "event")
	}
	out := make([]domain.Event, len(rows))
	for i, row := range rows {
		out[i] = toEvent(row)
	}
	return out, nil
}

func toEvent(r sqlcgen.Event) domain.Event {
	return domain.Event{
		ID: r.ID, VenueID: r.VenueID, Name: r.Name, Description: r.Description,
		StartsAt: r.StartsAt, EndsAt: r.EndsAt, Currency: r.Currency, Status: domain.EventStatus(r.Status),
		PublishedAt: r.PublishedAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// ---- seats ----

type seatRepo struct{ q *sqlcgen.Queries }

func (r seatRepo) CreateMany(ctx context.Context, seats []domain.Seat) error {
	params := make([]sqlcgen.CreateSeatsParams, len(seats))
	for i, s := range seats {
		params[i] = sqlcgen.CreateSeatsParams{
			ID: s.ID, EventID: s.EventID, Section: s.Section, RowLabel: s.Row,
			Number:      int32(s.Number), //nolint:gosec // bounded by domain.MaxSeatNumber
			PriceAmount: s.PriceAmount, Status: string(s.Status), CreatedAt: s.CreatedAt,
		}
	}
	// COPY is much faster than row-by-row INSERT for bulk loads and still enforces constraints.
	_, err := r.q.CreateSeats(ctx, params)
	return mapErr(err, "seat")
}

func (r seatRepo) ListByEvent(ctx context.Context, eventID uuid.UUID) ([]domain.Seat, error) {
	rows, err := r.q.ListSeatsByEvent(ctx, eventID)
	if err != nil {
		return nil, mapErr(err, "seat")
	}
	out := make([]domain.Seat, len(rows))
	for i, row := range rows {
		out[i] = domain.Seat{
			ID: row.ID, EventID: row.EventID, Section: row.Section, Row: row.RowLabel, Number: int(row.Number),
			PriceAmount: row.PriceAmount, Status: domain.SeatStatus(row.Status), CreatedAt: row.CreatedAt,
		}
	}
	return out, nil
}

func (r seatRepo) CountByEvent(ctx context.Context, eventID uuid.UUID) (int, error) {
	n, err := r.q.CountSeatsByEvent(ctx, eventID)
	return int(n), mapErr(err, "seat")
}
