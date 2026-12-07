package window

import (
	"testing"
	"time"
)

func TestContains(t *testing.T) {
	sun := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC) // a Sunday
	tests := []struct {
		window string
		at     time.Time
		want   bool
	}{
		{"sun:05:00-sun:05:30", sun.Add(5 * time.Hour), true},
		{"sun:05:00-sun:05:30", sun.Add(5*time.Hour + 29*time.Minute), true},
		{"sun:05:00-sun:05:30", sun.Add(5*time.Hour + 30*time.Minute), false},
		{"sun:05:00-sun:05:30", sun.Add(4*time.Hour + 59*time.Minute), false},
		{"sun:05:00-sun:05:30", sun.Add(24*time.Hour + 5*time.Hour), false}, // Monday
		{"Mon:23:30-Tue:00:30", sun.Add(24*time.Hour + 23*time.Hour + 45*time.Minute), true},
		{"Mon:23:30-Tue:00:30", sun.Add(48*time.Hour + 15*time.Minute), true},
		{"sat:23:30-sun:00:30", sun.Add(15 * time.Minute), true},  // wraps the week
		{"sat:23:30-sun:00:30", sun.Add(-15 * time.Minute), true}, // Saturday 23:45
		{"sat:23:30-sun:00:30", sun.Add(time.Hour), false},
	}
	for _, tt := range tests {
		w, err := Parse(tt.window)
		if err != nil {
			t.Fatal(err)
		}
		if got := w.Contains(tt.at); got != tt.want {
			t.Errorf("%s contains %s = %v, want %v", tt.window, tt.at.Format(time.RFC3339), got, tt.want)
		}
	}
	if w, _ := Parse("sat:23:30-sun:00:30"); w.Length() != time.Hour {
		t.Errorf("length = %s", w.Length())
	}
}

func TestParseErrors(t *testing.T) {
	for _, s := range []string{"", "sun:05:00", "xyz:05:00-sun:06:00", "sun:25:00-sun:26:00", "sun:05-sun:06"} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q): expected error", s)
		}
	}
}

func TestNext(t *testing.T) {
	w, _ := Parse("mon:23:00-tue:00:00")
	mon := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if got := w.Next(mon); !got.Equal(time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)) {
		t.Errorf("same day: %v", got)
	}
	if got := w.Next(mon.Add(11*time.Hour + 30*time.Minute)); !got.Equal(time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)) {
		t.Errorf("inside the window: %v", got)
	}
}
