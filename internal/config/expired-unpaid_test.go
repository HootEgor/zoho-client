package config

import (
	"slices"
	"testing"
)

func TestExpiredUnpaidSettings(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		codes    []string
		days     int
		statuses []int
		paid     []int
		notify   bool
		wantNil  bool
		wantErr  bool
	}{
		{name: "off", mode: "off", wantNil: true},
		{name: "empty mode is off", mode: "", wantNil: true},
		{name: "dry-run without notify", mode: "dry-run", codes: []string{"filterit.0"}, days: 7, statuses: []int{1, 2}},
		{name: "on", mode: "on", codes: []string{"filterit.0"}, days: 7, statuses: []int{1, 2}, notify: true},
		{name: "on needs notify", mode: "on", codes: []string{"filterit.0"}, days: 7, statuses: []int{1}, wantErr: true},
		{name: "unknown mode", mode: "yes", wantErr: true},
		{name: "no payment codes", mode: "dry-run", codes: []string{" "}, days: 7, statuses: []int{1}, wantErr: true},
		{name: "no statuses", mode: "dry-run", codes: []string{"filterit.0"}, days: 7, wantErr: true},
		{name: "zero days", mode: "dry-run", codes: []string{"filterit.0"}, statuses: []int{1}, wantErr: true},
		{name: "canceled counted as awaiting", mode: "dry-run", codes: []string{"filterit.0"}, days: 7,
			statuses: []int{1, 7}, wantErr: true},
		{name: "paid statuses", mode: "dry-run", codes: []string{"filterit.0"}, days: 7,
			statuses: []int{1, 2, 19}, paid: []int{17}},
		{name: "paid status also awaiting", mode: "dry-run", codes: []string{"filterit.0"}, days: 7,
			statuses: []int{1, 2, 5, 19}, paid: []int{17, 5}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{}
			c.Notify.Enabled = tt.notify
			e := &c.Notify.ExpiredUnpaid
			e.Mode, e.PaymentCodes, e.Days, e.AwaitingStatuses = tt.mode, tt.codes, tt.days, tt.statuses
			e.PaidStatuses = tt.paid
			s, err := c.ExpiredUnpaidSettings(7)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if (s == nil) != tt.wantNil {
				t.Fatalf("settings = %+v, want nil %v", s, tt.wantNil)
			}
			if s != nil && s.Interval <= 0 {
				t.Errorf("interval = %v", s.Interval)
			}
			if s != nil && !slices.Equal(s.PaidStatuses, tt.paid) {
				t.Errorf("paid statuses = %v, want %v", s.PaidStatuses, tt.paid)
			}
		})
	}
}
