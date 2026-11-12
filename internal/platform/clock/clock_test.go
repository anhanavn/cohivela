package clock

import (
	"testing"
	"time"
)

func TestNormalizeIsUTCAndMicroseconds(t *testing.T) {
	t.Parallel()
	in := time.Date(2026, 11, 12, 10, 0, 0, 123456789, time.FixedZone("ICT", 7*3600))
	got := Normalize(in)
	want := time.Date(2026, 11, 12, 3, 0, 0, 123456000, time.UTC)
	if !got.Equal(want) || got.Location() != time.UTC || got.Nanosecond() != 123456000 {
		t.Errorf("Normalize = %v, want %v", got, want)
	}
}

func TestSystemNowIsNormalized(t *testing.T) {
	t.Parallel()
	now := System{}.Now()
	if now.Location() != time.UTC || now.Nanosecond()%1000 != 0 {
		t.Errorf("System.Now = %v, want UTC truncated to microseconds", now)
	}
}
