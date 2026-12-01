package domain

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Venue is a physical location where events take place.
type Venue struct {
	ID        uuid.UUID
	Name      string
	Address   string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// VenueDetails is the user-editable part of a venue.
type VenueDetails struct {
	Name    string
	Address string
}

// NewVenue validates details and creates a venue.
func NewVenue(id uuid.UUID, d VenueDetails, now time.Time) (Venue, error) {
	d.Name = strings.TrimSpace(d.Name)
	d.Address = strings.TrimSpace(d.Address)

	var v Validator
	v.Check(d.Name != "", "name", "is required")
	v.Check(utf8.RuneCountInString(d.Name) <= 200, "name", "must be at most 200 characters")
	v.Check(d.Address != "", "address", "is required")
	v.Check(utf8.RuneCountInString(d.Address) <= 500, "address", "must be at most 500 characters")
	if err := v.Err(); err != nil {
		return Venue{}, err
	}

	return Venue{ID: id, Name: d.Name, Address: d.Address, CreatedAt: now, UpdatedAt: now}, nil
}
