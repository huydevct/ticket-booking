package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/pkg/outbox"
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
		PublishedAt: e.PublishedAt, WaitingRoom: e.WaitingRoom, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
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
		Status: string(e.Status), PublishedAt: e.PublishedAt, WaitingRoom: e.WaitingRoom, UpdatedAt: e.UpdatedAt,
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
		PublishedAt: r.PublishedAt, WaitingRoom: r.WaitingRoom, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// ---- seats ----

// seatRepo publishes every seat status change it makes (seat events for the realtime service,
// ADR-0013) through events, in the same transaction. Doing it here — the only place that writes
// seat statuses — means no use case can change a seat and forget to announce it.
type seatRepo struct {
	q      *sqlcgen.Queries
	events seatEvents
}

// seatEvents publishes seat status changes.
type seatEvents interface {
	Publish(ctx context.Context, changes []domain.SeatState) error
}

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
	return toSeats(rows), nil
}

func toSeats(rows []sqlcgen.Seat) []domain.Seat {
	out := make([]domain.Seat, len(rows))
	for i, row := range rows {
		out[i] = domain.Seat{
			ID: row.ID, EventID: row.EventID, Section: row.Section, Row: row.RowLabel, Number: int(row.Number),
			PriceAmount: row.PriceAmount, Status: domain.SeatStatus(row.Status),
			OrderID: row.OrderID, HeldUntil: row.HeldUntil, Version: row.Version, CreatedAt: row.CreatedAt,
		}
	}
	return out
}

func (r seatRepo) CountByEvent(ctx context.Context, eventID uuid.UUID) (int, error) {
	n, err := r.q.CountSeatsByEvent(ctx, eventID)
	return int(n), mapErr(err, "seat")
}

// ---- seat holds ----

func (r seatRepo) HoldConditional(ctx context.Context, req app.HoldRequest) ([]domain.Seat, error) {
	rows, err := r.q.HoldSeatsConditional(ctx, sqlcgen.HoldSeatsConditionalParams{
		OrderID: &req.OrderID, HeldUntil: &req.HeldUntil, EventID: req.EventID, SeatIds: req.SeatIDs, Now: &req.Now,
	})
	if err != nil {
		return nil, mapErr(err, "seat")
	}
	seats := toSeats(rows)
	changes := make([]domain.SeatState, len(seats))
	for i, s := range seats {
		changes[i] = domain.SeatState{SeatID: s.ID, EventID: s.EventID, Status: s.Status, Version: s.Version}
	}
	return seats, r.events.Publish(ctx, changes)
}

func (r seatRepo) LockForUpdate(ctx context.Context, eventID uuid.UUID, seatIDs []uuid.UUID) ([]domain.Seat, error) {
	rows, err := r.q.LockSeatsForUpdate(ctx, sqlcgen.LockSeatsForUpdateParams{EventID: eventID, SeatIds: seatIDs})
	if err != nil {
		return nil, mapErr(err, "seat")
	}
	return toSeats(rows), nil
}

func (r seatRepo) GetByIDs(ctx context.Context, eventID uuid.UUID, seatIDs []uuid.UUID) ([]domain.Seat, error) {
	rows, err := r.q.GetSeatsByIDs(ctx, sqlcgen.GetSeatsByIDsParams{EventID: eventID, SeatIds: seatIDs})
	if err != nil {
		return nil, mapErr(err, "seat")
	}
	return toSeats(rows), nil
}

func (r seatRepo) MarkHeld(ctx context.Context, req app.HoldRequest) ([]uuid.UUID, error) {
	rows, err := r.q.MarkSeatsHeld(ctx, sqlcgen.MarkSeatsHeldParams{
		OrderID: &req.OrderID, HeldUntil: &req.HeldUntil, Fence: req.Fence, SeatIds: req.SeatIDs,
	})
	if err != nil {
		return nil, mapErr(err, "seat")
	}
	ids := make([]uuid.UUID, len(rows))
	changes := make([]domain.SeatState, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
		changes[i] = seatState(row.ID, row.EventID, row.Status, row.Version)
	}
	return ids, r.events.Publish(ctx, changes)
}

func (r seatRepo) SellOrderSeats(ctx context.Context, orderID uuid.UUID) (int, error) {
	rows, err := r.q.SellOrderSeats(ctx, &orderID)
	if err != nil {
		return 0, mapErr(err, "seat")
	}
	changes := make([]domain.SeatState, len(rows))
	for i, row := range rows {
		changes[i] = seatState(row.ID, row.EventID, row.Status, row.Version)
	}
	return len(rows), r.events.Publish(ctx, changes)
}

func (r seatRepo) ReleaseOrderSeats(ctx context.Context, orderID uuid.UUID) (int, error) {
	rows, err := r.q.ReleaseOrderSeats(ctx, &orderID)
	if err != nil {
		return 0, mapErr(err, "seat")
	}
	changes := make([]domain.SeatState, len(rows))
	for i, row := range rows {
		changes[i] = seatState(row.ID, row.EventID, row.Status, row.Version)
	}
	return len(rows), r.events.Publish(ctx, changes)
}

func seatState(id, eventID uuid.UUID, status string, version int64) domain.SeatState {
	return domain.SeatState{SeatID: id, EventID: eventID, Status: domain.SeatStatus(status), Version: version}
}

func (r seatRepo) ExtendOrderHold(ctx context.Context, orderID uuid.UUID, until time.Time) (int, error) {
	n, err := r.q.ExtendOrderHold(ctx, sqlcgen.ExtendOrderHoldParams{OrderID: &orderID, HeldUntil: &until})
	return int(n), mapErr(err, "seat")
}

// ---- orders ----

type orderRepo struct{ q *sqlcgen.Queries }

func (r orderRepo) Create(ctx context.Context, o domain.Order) error {
	return mapErr(r.q.CreateOrder(ctx, sqlcgen.CreateOrderParams{
		ID: o.ID, UserID: o.UserID, EventID: o.EventID, Status: string(o.Status), TotalAmount: o.TotalAmount,
		Currency: o.Currency, ExpiresAt: o.ExpiresAt, IdempotencyKey: o.IdempotencyKey, RequestHash: o.RequestHash,
		CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt,
	}), "order")
}

func (r orderRepo) CreateItems(ctx context.Context, o domain.Order) error {
	params := make([]sqlcgen.CreateOrderItemsParams, len(o.Items))
	for i, it := range o.Items {
		params[i] = sqlcgen.CreateOrderItemsParams{OrderID: o.ID, SeatID: it.SeatID, PriceAmount: it.PriceAmount}
	}
	_, err := r.q.CreateOrderItems(ctx, params)
	return mapErr(err, "order item")
}

func (r orderRepo) Get(ctx context.Context, id uuid.UUID) (domain.Order, error) {
	row, err := r.q.GetOrder(ctx, id)
	return r.withItems(ctx, row, err)
}

func (r orderRepo) GetForUpdate(ctx context.Context, id uuid.UUID) (domain.Order, error) {
	row, err := r.q.GetOrderForUpdate(ctx, id)
	return r.withItems(ctx, row, err)
}

func (r orderRepo) GetByIdempotencyKey(ctx context.Context, userID uuid.UUID, key string) (domain.Order, error) {
	row, err := r.q.GetOrderByIdempotencyKey(ctx, sqlcgen.GetOrderByIdempotencyKeyParams{UserID: userID, IdempotencyKey: key})
	return r.withItems(ctx, row, err)
}

func (r orderRepo) withItems(ctx context.Context, row sqlcgen.Order, err error) (domain.Order, error) {
	if err != nil {
		return domain.Order{}, mapErr(err, "order")
	}
	o := toOrder(row)
	items, err := r.q.ListOrderItems(ctx, o.ID)
	if err != nil {
		return domain.Order{}, mapErr(err, "order item")
	}
	o.Items = make([]domain.OrderItem, len(items))
	for i, it := range items {
		o.Items[i] = domain.OrderItem{SeatID: it.SeatID, PriceAmount: it.PriceAmount}
	}
	return o, nil
}

func (r orderRepo) Update(ctx context.Context, o domain.Order) error {
	return mapErr(r.q.UpdateOrder(ctx, sqlcgen.UpdateOrderParams{
		ID: o.ID, Status: string(o.Status), TotalAmount: o.TotalAmount, FailureReason: optional(o.FailureReason),
		ExpiresAt: o.ExpiresAt, UpdatedAt: o.UpdatedAt,
	}), "order")
}

func (r orderRepo) ListDueForUpdate(ctx context.Context, now time.Time, limit int) ([]domain.Order, error) {
	rows, err := r.q.ListDueOrdersForUpdate(ctx, sqlcgen.ListDueOrdersForUpdateParams{
		Now: now, Lim: int32(limit), //nolint:gosec // batch size is a small configured value
	})
	if err != nil {
		return nil, mapErr(err, "order")
	}
	out := make([]domain.Order, len(rows))
	for i, row := range rows {
		out[i] = toOrder(row)
	}
	return out, nil
}

func toOrder(r sqlcgen.Order) domain.Order {
	return domain.Order{
		ID: r.ID, UserID: r.UserID, EventID: r.EventID, Status: domain.OrderStatus(r.Status),
		TotalAmount: r.TotalAmount, Currency: r.Currency, ExpiresAt: r.ExpiresAt, FailureReason: deref(r.FailureReason),
		IdempotencyKey: r.IdempotencyKey, RequestHash: r.RequestHash, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// ---- sagas ----

type sagaRepo struct{ q *sqlcgen.Queries }

func (r sagaRepo) Create(ctx context.Context, s domain.Saga) error {
	return mapErr(r.q.CreateSaga(ctx, sqlcgen.CreateSagaParams{
		OrderID: s.OrderID, State: string(s.State), Attempts: int32(s.Attempts), //nolint:gosec // small counter
		DeadlineAt: s.DeadlineAt, PaymentID: optional(s.PaymentID), FailureReason: optional(s.FailureReason),
		CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt,
	}), "saga")
}

func (r sagaRepo) Get(ctx context.Context, orderID uuid.UUID) (domain.Saga, error) {
	row, err := r.q.GetSaga(ctx, orderID)
	return toSaga(row), mapErr(err, "saga")
}

func (r sagaRepo) GetForUpdate(ctx context.Context, orderID uuid.UUID) (domain.Saga, error) {
	row, err := r.q.GetSagaForUpdate(ctx, orderID)
	return toSaga(row), mapErr(err, "saga")
}

func (r sagaRepo) Update(ctx context.Context, s domain.Saga) error {
	return mapErr(r.q.UpdateSaga(ctx, sqlcgen.UpdateSagaParams{
		OrderID: s.OrderID, State: string(s.State), Attempts: int32(s.Attempts), //nolint:gosec // small counter
		DeadlineAt: s.DeadlineAt, PaymentID: optional(s.PaymentID), FailureReason: optional(s.FailureReason),
		UpdatedAt: s.UpdatedAt,
	}), "saga")
}

func (r sagaRepo) ListDue(ctx context.Context, now time.Time, limit int) ([]uuid.UUID, error) {
	ids, err := r.q.ListDueSagas(ctx, sqlcgen.ListDueSagasParams{
		Now: now, Lim: int32(limit), //nolint:gosec // batch size is a small configured value
	})
	return ids, mapErr(err, "saga")
}

func toSaga(r sqlcgen.OrderSaga) domain.Saga {
	return domain.Saga{
		OrderID: r.OrderID, State: domain.SagaState(r.State), Attempts: int(r.Attempts), DeadlineAt: r.DeadlineAt,
		PaymentID: deref(r.PaymentID), FailureReason: deref(r.FailureReason), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// ---- inbox ----

type inbox struct {
	db  outbox.DBTX
	now func() time.Time
}

func (i inbox) Claim(ctx context.Context, consumer, messageID string) (bool, error) {
	return outbox.Claim(ctx, i.db, consumer, messageID, i.now())
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
