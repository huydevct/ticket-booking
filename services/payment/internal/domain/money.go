package domain

import (
	"fmt"
	"regexp"
)

// MaxAmount bounds every amount so sums of many entries cannot overflow int64.
const MaxAmount int64 = 1_000_000_000_000_000 // 10^15 minor units

var currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

// Money is a positive amount in the minor unit of an ISO 4217 currency.
// Integers, never floats: 0.1 + 0.2 != 0.3 in floating point.
type Money struct {
	Amount   int64
	Currency string
}

// NewMoney validates and returns a Money.
func NewMoney(amount int64, currency string) (Money, error) {
	var problems []string
	if amount <= 0 || amount > MaxAmount {
		problems = append(problems, fmt.Sprintf("amount: must be between 1 and %d", MaxAmount))
	}
	if !currencyRE.MatchString(currency) {
		problems = append(problems, "currency: must be a 3-letter ISO 4217 code")
	}
	if len(problems) > 0 {
		return Money{}, Invalid(problems...)
	}
	return Money{Amount: amount, Currency: currency}, nil
}

func (m Money) String() string { return fmt.Sprintf("%d %s", m.Amount, m.Currency) }
