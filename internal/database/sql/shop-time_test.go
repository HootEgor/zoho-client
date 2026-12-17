package sql

import (
	"testing"
	"time"
)

// OpenCart's own rows hold the shop's wall clock; ours must sort among them (T45a0c307: order
// 200120's API rows at 15:15 UTC sat before the shop's 17:03 Kyiv row written two minutes later).
func TestShopTime(t *testing.T) {
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Fatal(err)
	}
	warsaw, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		at   time.Time
		loc  *time.Location
		want string
	}{
		{"kyiv winter", time.Date(2026, 12, 16, 15, 15, 27, 0, time.UTC), kyiv, "2026-12-16 17:15:27"},
		{"kyiv summer", time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC), kyiv, "2026-07-01 12:00:00"},
		{"warsaw winter", time.Date(2026, 12, 16, 15, 15, 27, 0, time.UTC), warsaw, "2026-12-16 16:15:27"},
		{"zone of the input is irrelevant", time.Date(2026, 12, 16, 17, 15, 27, 0, kyiv), warsaw, "2026-12-16 16:15:27"},
		{"no zone configured", time.Date(2026, 12, 16, 15, 15, 27, 0, time.UTC), nil, "2026-12-16 15:15:27"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shopTime(tt.at, tt.loc); got != tt.want {
				t.Errorf("shopTime() = %q, want %q", got, tt.want)
			}
		})
	}
}
