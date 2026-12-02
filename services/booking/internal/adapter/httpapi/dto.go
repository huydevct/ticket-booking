package httpapi

import (
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// Request and response bodies. They are separate from domain types so the API contract
// (see api/openapi.yaml) can evolve independently of the internal model.

type credentialsRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

type userResponse struct {
	ID        uuid.UUID `json:"id"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

func toUserResponse(u domain.User) userResponse {
	return userResponse{ID: u.ID, Email: u.Email, Role: string(u.Role), CreatedAt: utc(u.CreatedAt)}
}

type tokenResponse struct {
	AccessToken           string    `json:"access_token"`
	TokenType             string    `json:"token_type"`
	ExpiresIn             int64     `json:"expires_in"`
	RefreshToken          string    `json:"refresh_token"`
	RefreshTokenExpiresAt time.Time `json:"refresh_token_expires_at"`
}

func toTokenResponse(p app.TokenPair, now time.Time) tokenResponse {
	return tokenResponse{
		AccessToken:           p.AccessToken,
		TokenType:             "Bearer",
		ExpiresIn:             int64(p.AccessExpiresAt.Sub(now).Seconds()),
		RefreshToken:          p.RefreshToken,
		RefreshTokenExpiresAt: utc(p.RefreshExpiresAt),
	}
}

type venueRequest struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type venueResponse struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Address   string    `json:"address"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func toVenueResponse(v domain.Venue) venueResponse {
	return venueResponse{ID: v.ID, Name: v.Name, Address: v.Address, CreatedAt: utc(v.CreatedAt), UpdatedAt: utc(v.UpdatedAt)}
}

type eventDetailsRequest struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	StartsAt    time.Time `json:"starts_at"`
	EndsAt      time.Time `json:"ends_at"`
	WaitingRoom bool      `json:"waiting_room"`
}

func (r eventDetailsRequest) toDomain() domain.EventDetails {
	return domain.EventDetails{
		Name: r.Name, Description: r.Description, StartsAt: r.StartsAt, EndsAt: r.EndsAt, WaitingRoom: r.WaitingRoom,
	}
}

type createEventRequest struct {
	VenueID  uuid.UUID `json:"venue_id"`
	Currency string    `json:"currency"`
	eventDetailsRequest
}

type eventResponse struct {
	ID          uuid.UUID  `json:"id"`
	VenueID     uuid.UUID  `json:"venue_id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	StartsAt    time.Time  `json:"starts_at"`
	EndsAt      time.Time  `json:"ends_at"`
	Currency    string     `json:"currency"`
	Status      string     `json:"status"`
	PublishedAt *time.Time `json:"published_at"`
	WaitingRoom bool       `json:"waiting_room"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func toEventResponse(e domain.Event) eventResponse {
	return eventResponse{
		ID: e.ID, VenueID: e.VenueID, Name: e.Name, Description: e.Description,
		StartsAt: utc(e.StartsAt), EndsAt: utc(e.EndsAt), Currency: e.Currency, Status: string(e.Status),
		PublishedAt: utcPtr(e.PublishedAt), WaitingRoom: e.WaitingRoom, CreatedAt: utc(e.CreatedAt), UpdatedAt: utc(e.UpdatedAt),
	}
}

type seatRowRequest struct {
	Section string `json:"section"`
	Row     string `json:"row"`
	From    int    `json:"from"`
	To      int    `json:"to"`
	Price   int64  `json:"price"`
}

type addSeatsRequest struct {
	Rows []seatRowRequest `json:"rows"`
}

type seatResponse struct {
	ID      uuid.UUID `json:"id"`
	Section string    `json:"section"`
	Row     string    `json:"row"`
	Number  int       `json:"number"`
	Price   int64     `json:"price"`
	Status  string    `json:"status"`
	Version int64     `json:"version"`
}

type seatsResponse struct {
	EventID uuid.UUID      `json:"event_id"`
	Items   []seatResponse `json:"items"`
}

// toSeatsResponse shows the effective status: a seat whose hold has expired is reported as available.
func toSeatsResponse(eventID uuid.UUID, seats []domain.Seat, now time.Time) seatsResponse {
	items := make([]seatResponse, len(seats))
	for i, s := range seats {
		items[i] = seatResponse{
			ID: s.ID, Section: s.Section, Row: s.Row, Number: s.Number, Price: s.PriceAmount,
			Status: string(s.EffectiveStatus(now)), Version: s.Version,
		}
	}
	return seatsResponse{EventID: eventID, Items: items}
}

type listResponse[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// utc normalizes timestamps for responses: the API always answers in UTC, whatever the
// time zone the database driver used when scanning.
func utc(t time.Time) time.Time { return t.UTC() }

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func mapSlice[S, T any](in []S, f func(S) T) []T {
	out := make([]T, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}

type placeOrderRequest struct {
	EventID uuid.UUID   `json:"event_id"`
	SeatIDs []uuid.UUID `json:"seat_ids"`
}

type orderItemResponse struct {
	SeatID uuid.UUID `json:"seat_id"`
	Price  int64     `json:"price"`
}

type orderResponse struct {
	ID      uuid.UUID `json:"id"`
	EventID uuid.UUID `json:"event_id"`
	Status  string    `json:"status"`
	// FailureReason explains a failed order, e.g. payment_declined:insufficient_funds.
	FailureReason string              `json:"failure_reason,omitempty"`
	Items         []orderItemResponse `json:"items"`
	TotalAmount   int64               `json:"total_amount"`
	Currency      string              `json:"currency"`
	ExpiresAt     time.Time           `json:"expires_at"`
	CreatedAt     time.Time           `json:"created_at"`
	UpdatedAt     time.Time           `json:"updated_at"`
}

func toOrderResponse(o domain.Order) orderResponse {
	items := make([]orderItemResponse, len(o.Items))
	for i, it := range o.Items {
		items[i] = orderItemResponse{SeatID: it.SeatID, Price: it.PriceAmount}
	}
	return orderResponse{
		ID: o.ID, EventID: o.EventID, Status: string(o.Status), FailureReason: o.FailureReason, Items: items, TotalAmount: o.TotalAmount,
		Currency: o.Currency, ExpiresAt: utc(o.ExpiresAt), CreatedAt: utc(o.CreatedAt), UpdatedAt: utc(o.UpdatedAt),
	}
}

type queueResponse struct {
	EventID uuid.UUID `json:"event_id"`
	Status  string    `json:"status"` // waiting | admitted
	// Position is 1 for the next user to be admitted; 0 once admitted.
	Position             int        `json:"position"`
	QueueSize            int        `json:"queue_size"`
	EstimatedWaitSeconds int        `json:"estimated_wait_seconds"`
	AdmissionToken       *string    `json:"admission_token"`
	AdmissionExpiresAt   *time.Time `json:"admission_expires_at"`
}

func toQueueResponse(st app.QueueStatus) queueResponse {
	r := queueResponse{EventID: st.EventID, Status: "waiting", QueueSize: st.Place.Size}
	if st.Place.Admitted {
		r.Status = "admitted"
		r.AdmissionToken, r.AdmissionExpiresAt = &st.Token, utcPtr(st.TokenExp)
		return r
	}
	r.Position = st.Place.Ahead + 1
	r.EstimatedWaitSeconds = int(math.Ceil(st.Place.Wait.Seconds()))
	return r
}
