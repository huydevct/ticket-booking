package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

func TestNewSeats(t *testing.T) {
	t.Parallel()

	eventID := uuid.New()
	tests := []struct {
		name       string
		rows       []domain.SeatRow
		wantCount  int
		wantFields []string // nil = valid
	}{
		{
			name:      "expands ranges",
			rows:      []domain.SeatRow{{Section: "A", Row: "1", FromNumber: 1, ToNumber: 10, PriceAmount: 500_000}, {Section: "A", Row: "2", FromNumber: 5, ToNumber: 5}},
			wantCount: 11,
		},
		{name: "empty", rows: nil, wantFields: []string{"rows"}},
		{
			name:       "invalid row fields",
			rows:       []domain.SeatRow{{Section: "", Row: "12345678901", FromNumber: 0, ToNumber: -1, PriceAmount: -1}},
			wantFields: []string{"rows[0].section", "rows[0].row", "rows[0].from", "rows[0].to", "rows[0].price"},
		},
		{
			name:       "too many seats",
			rows:       []domain.SeatRow{{Section: "A", Row: "1", FromNumber: 1, ToNumber: 5001}},
			wantFields: []string{"rows"},
		},
		{
			name:       "duplicate within request",
			rows:       []domain.SeatRow{{Section: "A", Row: "1", FromNumber: 1, ToNumber: 5}, {Section: "A", Row: "1", FromNumber: 5, ToNumber: 6}},
			wantFields: []string{"rows"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			seats, err := domain.NewSeats(eventID, tt.rows, uuid.New, now)
			if tt.wantFields != nil {
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("want validation error, got %v", err)
				}
				if got := fieldsOf(err); strings.Join(got, ",") != strings.Join(tt.wantFields, ",") {
					t.Errorf("invalid fields = %v, want %v", got, tt.wantFields)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(seats) != tt.wantCount {
				t.Fatalf("got %d seats, want %d", len(seats), tt.wantCount)
			}
			for _, s := range seats {
				if s.EventID != eventID || s.Status != domain.SeatAvailable || s.ID == uuid.Nil {
					t.Errorf("bad seat: %+v", s)
				}
			}
		})
	}
}
