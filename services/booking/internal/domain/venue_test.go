package domain_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

func TestNewVenue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		in         domain.VenueDetails
		wantFields []string
	}{
		{"valid and trimmed", domain.VenueDetails{Name: " Opera House ", Address: " 7 Cong Truong Lam Son "}, nil},
		{"missing everything", domain.VenueDetails{}, []string{"name", "address"}},
		{"too long", domain.VenueDetails{Name: strings.Repeat("n", 201), Address: strings.Repeat("a", 501)}, []string{"name", "address"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			v, err := domain.NewVenue(uuid.New(), tt.in, now)
			if tt.wantFields == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if v.Name != "Opera House" || v.Address != "7 Cong Truong Lam Son" {
					t.Errorf("fields not trimmed: %+v", v)
				}
				return
			}
			if got := fieldsOf(err); strings.Join(got, ",") != strings.Join(tt.wantFields, ",") {
				t.Errorf("invalid fields = %v, want %v", got, tt.wantFields)
			}
		})
	}
}
