package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

func TestSagaTransitions(t *testing.T) {
	t.Parallel()
	deadline := now.Add(30 * time.Second)
	tests := []struct {
		name      string
		act       func(s *domain.Saga) error
		wantErr   error
		wantState domain.SagaState
	}{
		{"payment succeeded", func(s *domain.Saga) error { return s.Complete("pay-1", now) }, nil, domain.SagaCompleted},
		{"payment failed", func(s *domain.Saga) error { return s.Abort("declined", now) }, nil, domain.SagaAborted},
		{"timed out → compensate", func(s *domain.Saga) error { return s.Compensate("timeout", deadline, now) }, nil, domain.SagaCompensating},
		{"compensation finished", func(s *domain.Saga) error {
			_ = s.Compensate("timeout", deadline, now)
			return s.Compensated(now)
		}, nil, domain.SagaCompensated},
		{"late success after compensating is not applied", func(s *domain.Saga) error {
			_ = s.Compensate("timeout", deadline, now)
			return s.Complete("pay-1", now)
		}, domain.ErrConflict, domain.SagaCompensating},
		{"duplicate success", func(s *domain.Saga) error {
			_ = s.Complete("pay-1", now)
			return s.Complete("pay-1", now)
		}, domain.ErrConflict, domain.SagaCompleted},
		{"cannot finish compensating without compensating", func(s *domain.Saga) error { return s.Compensated(now) }, domain.ErrConflict, domain.SagaAwaitingPayment},
		{"finished saga does not retry", func(s *domain.Saga) error {
			_ = s.Abort("declined", now)
			return s.Retry(deadline, now)
		}, domain.ErrConflict, domain.SagaAborted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := domain.NewSaga(uuid.New(), now.Add(time.Second), now)
			err := tt.act(&s)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("got %v, want %v", err, tt.wantErr)
			}
			if s.State != tt.wantState {
				t.Errorf("state = %s, want %s", s.State, tt.wantState)
			}
		})
	}
}

func TestSagaTimeoutsAndRetries(t *testing.T) {
	t.Parallel()
	s := domain.NewSaga(uuid.New(), now.Add(30*time.Second), now)
	if s.IsDue(now.Add(29*time.Second)) || !s.IsDue(now.Add(30*time.Second)) {
		t.Fatal("a step is due exactly at its deadline")
	}
	if err := s.Retry(now.Add(time.Minute), now.Add(30*time.Second)); err != nil || s.Attempts != 2 {
		t.Fatalf("retry: attempts %d, %v", s.Attempts, err)
	}
	if err := s.Compensate("timeout", now.Add(2*time.Minute), now.Add(time.Minute)); err != nil || s.Attempts != 1 {
		t.Fatalf("compensating restarts the attempt count: %d, %v", s.Attempts, err)
	}
	if !s.IsActive() {
		t.Fatal("a compensating saga is still running")
	}
	_ = s.Compensated(now)
	if s.IsActive() || s.IsDue(now.Add(time.Hour)) {
		t.Fatal("a finished saga never times out")
	}
}
