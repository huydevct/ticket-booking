package httpapi

import (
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
	return userResponse{ID: u.ID, Email: u.Email, Role: string(u.Role), CreatedAt: u.CreatedAt}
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
		RefreshTokenExpiresAt: p.RefreshExpiresAt,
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
	return venueResponse{ID: v.ID, Name: v.Name, Address: v.Address, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt}
}

type eventDetailsRequest struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	StartsAt    time.Time `json:"starts_at"`
	EndsAt      time.Time `json:"ends_at"`
}

func (r eventDetailsRequest) toDomain() domain.EventDetails {
	return domain.EventDetails{Name: r.Name, Description: r.Description, StartsAt: r.StartsAt, EndsAt: r.EndsAt}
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
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func toEventResponse(e domain.Event) eventResponse {
	return eventResponse{
		ID: e.ID, VenueID: e.VenueID, Name: e.Name, Description: e.Description,
		StartsAt: e.StartsAt, EndsAt: e.EndsAt, Currency: e.Currency, Status: string(e.Status),
		PublishedAt: e.PublishedAt, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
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
}

type seatsResponse struct {
	EventID uuid.UUID      `json:"event_id"`
	Items   []seatResponse `json:"items"`
}

func toSeatsResponse(eventID uuid.UUID, seats []domain.Seat) seatsResponse {
	items := make([]seatResponse, len(seats))
	for i, s := range seats {
		items[i] = seatResponse{ID: s.ID, Section: s.Section, Row: s.Row, Number: s.Number, Price: s.PriceAmount, Status: string(s.Status)}
	}
	return seatsResponse{EventID: eventID, Items: items}
}

type listResponse[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

func mapSlice[S, T any](in []S, f func(S) T) []T {
	out := make([]T, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}
