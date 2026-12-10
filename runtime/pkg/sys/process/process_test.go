//go:build !windows

package process

import (
	"os"
	"testing"
	"time"
)

func TestParsePSElapsed(t *testing.T) {
	cases := map[string]time.Duration{
		"00:05":       5 * time.Second,
		"01:23":       83 * time.Second,
		"01:02:03":    (3600 + 2*60 + 3) * time.Second,
		"2-03:04:05":  (2*24*3600 + 3*3600 + 4*60 + 5) * time.Second,
		"25-07:22:14": (25*24*3600 + 7*3600 + 22*60 + 14) * time.Second,
	}
	for in, want := range cases {
		got, ok := parsePSElapsed(in)
		if !ok || got != want {
			t.Fatalf("parsePSElapsed(%q) = %v,%v want %v", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "abc", "1:2:3:4", "1-2-3", "1:2:3:4:5", "x:12"} {
		if _, ok := parsePSElapsed(bad); ok {
			t.Fatalf("parsePSElapsed(%q) succeeded, want failure", bad)
		}
	}
}

func TestProcessStartTimeSelf(t *testing.T) {
	start, ok := ProcessStartTime(os.Getpid())
	if !ok {
		t.Skip("ProcessStartTime unavailable on this platform")
	}
	if elapsed := time.Since(start); elapsed < 0 || elapsed > time.Hour {
		t.Fatalf("ProcessStartTime(self) elapsed = %v, want within [0, 1h)", elapsed)
	}
}
