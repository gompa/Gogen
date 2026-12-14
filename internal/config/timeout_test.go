package config

import (
	"testing"
	"time"
)

// TestSecondsDuration pins the guarded seconds→Duration conversion: a value
// that would overflow int64 into a negative duration (an immediately expired
// deadline for every timeout consumer) is clamped to a day instead.
func TestSecondsDuration(t *testing.T) {
	tests := []struct {
		name string
		secs int
		want time.Duration
	}{
		{name: "zero is zero", secs: 0, want: 0},
		{name: "negative is zero", secs: -30, want: 0},
		{name: "seconds are seconds", secs: 45, want: 45 * time.Second},
		{name: "a day is exact", secs: MaxTimeoutSecs, want: 24 * time.Hour},
		{name: "an absurd value is clamped to a day", secs: 1 << 40, want: 24 * time.Hour},
		{name: "the overflow point is clamped, not wrapped", secs: int(^uint(0) >> 1), want: 24 * time.Hour},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SecondsDuration(tc.secs)
			if got != tc.want {
				t.Fatalf("SecondsDuration(%d) = %v, want %v", tc.secs, got, tc.want)
			}
			if got < 0 {
				t.Fatalf("SecondsDuration(%d) is negative: %v", tc.secs, got)
			}
		})
	}
}
