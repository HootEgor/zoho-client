package config

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Modes of the expired_unpaid timer.
const (
	ExpiredUnpaidOff    = "off"
	ExpiredUnpaidDryRun = "dry-run"
	ExpiredUnpaidOn     = "on"
)

// ExpiredUnpaidSettings is the resolved notify.expired_unpaid section.
type ExpiredUnpaidSettings struct {
	Mode         string
	PaymentCodes []string
	// After is the age of proforma_mail_sent_at from which an unpaid order expires.
	After            time.Duration
	AwaitingStatuses []int
	// PaidStatuses mark an order paid once it has ever been in one of them: an awaiting status
	// can also come after the payment (17 → 5 on orders 18461, 18524). Empty: history not read.
	PaidStatuses []int
	Interval     time.Duration
}

// DryRun reports whether candidates are only logged.
func (s *ExpiredUnpaidSettings) DryRun() bool {
	return s.Mode == ExpiredUnpaidDryRun
}

// Awaiting reports whether an order in this status still waits for its payment.
func (s *ExpiredUnpaidSettings) Awaiting(status int) bool {
	return slices.Contains(s.AwaitingStatuses, status)
}

// ExpiredUnpaidSettings resolves notify.expired_unpaid. It returns nil, nil when the timer is off.
// canceled is the status the letter moves the order to; it must not count as awaiting payment.
func (c *Config) ExpiredUnpaidSettings(canceled int) (*ExpiredUnpaidSettings, error) {
	e := c.Notify.ExpiredUnpaid
	mode := strings.TrimSpace(e.Mode)
	switch mode {
	case "", ExpiredUnpaidOff:
		return nil, nil
	case ExpiredUnpaidDryRun, ExpiredUnpaidOn:
	default:
		return nil, fmt.Errorf("notify.expired_unpaid.mode: unknown %q, want off, dry-run or on", e.Mode)
	}
	s := &ExpiredUnpaidSettings{
		Mode:             mode,
		After:            time.Duration(e.Days) * 24 * time.Hour,
		AwaitingStatuses: e.AwaitingStatuses,
		PaidStatuses:     e.PaidStatuses,
		Interval:         time.Duration(e.Interval) * time.Second,
	}
	for _, code := range e.PaymentCodes {
		if code = strings.TrimSpace(code); code != "" {
			s.PaymentCodes = append(s.PaymentCodes, code)
		}
	}
	if s.Interval <= 0 {
		s.Interval = time.Hour
	}
	if e.Days <= 0 {
		return nil, fmt.Errorf("notify.expired_unpaid.days must be positive")
	}
	if len(s.PaymentCodes) == 0 {
		return nil, fmt.Errorf("notify.expired_unpaid.payment_codes must be set")
	}
	if len(s.AwaitingStatuses) == 0 {
		return nil, fmt.Errorf("notify.expired_unpaid.awaiting_statuses must be set")
	}
	if s.Awaiting(canceled) {
		return nil, fmt.Errorf("notify.expired_unpaid.awaiting_statuses: %d is the canceled status", canceled)
	}
	for _, st := range s.PaidStatuses {
		if s.Awaiting(st) {
			return nil, fmt.Errorf("notify.expired_unpaid.paid_statuses: %d is also an awaiting status", st)
		}
	}
	if mode == ExpiredUnpaidOn && !c.Notify.Enabled {
		return nil, fmt.Errorf("notify.expired_unpaid.mode on needs notify.enabled")
	}
	return s, nil
}
