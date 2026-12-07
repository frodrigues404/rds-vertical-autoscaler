// Package window parses RDS maintenance windows ("sun:05:00-sun:05:30", UTC).
package window

import (
	"fmt"
	"strings"
	"time"
)

const week = 7 * 24 * time.Hour

var days = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

// Window is a weekly UTC window, as offsets from Sunday 00:00.
type Window struct {
	start, end time.Duration
	raw        string
}

// Parse parses the PreferredMaintenanceWindow format of RDS.
func Parse(s string) (Window, error) {
	from, to, ok := strings.Cut(strings.ToLower(strings.TrimSpace(s)), "-")
	if !ok {
		return Window{}, fmt.Errorf("invalid maintenance window %q", s)
	}
	start, err := offset(from)
	if err != nil {
		return Window{}, fmt.Errorf("invalid maintenance window %q: %w", s, err)
	}
	end, err := offset(to)
	if err != nil {
		return Window{}, fmt.Errorf("invalid maintenance window %q: %w", s, err)
	}
	return Window{start: start, end: end, raw: s}, nil
}

func offset(s string) (time.Duration, error) {
	var day string
	var h, m int
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return 0, fmt.Errorf("want ddd:hh:mm, got %q", s)
	}
	day = parts[0]
	if _, err := fmt.Sscanf(parts[1]+":"+parts[2], "%d:%d", &h, &m); err != nil || h > 23 || m > 59 || h < 0 || m < 0 {
		return 0, fmt.Errorf("invalid time in %q", s)
	}
	wd, ok := days[day]
	if !ok {
		return 0, fmt.Errorf("invalid day in %q", s)
	}
	return time.Duration(wd)*24*time.Hour + time.Duration(h)*time.Hour + time.Duration(m)*time.Minute, nil
}

// Contains reports whether t is inside the window. Windows may wrap from
// Saturday to Sunday.
func (w Window) Contains(t time.Time) bool {
	t = t.UTC()
	at := time.Duration(t.Weekday())*24*time.Hour +
		time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute + time.Duration(t.Second())*time.Second
	if w.start <= w.end {
		return at >= w.start && at < w.end
	}
	return at >= w.start || at < w.end
}

// Next returns the next start of the window after t.
func (w Window) Next(t time.Time) time.Time {
	t = t.UTC()
	y, m, d := t.Date()
	sunday := time.Date(y, m, d-int(t.Weekday()), 0, 0, 0, 0, time.UTC)
	start := sunday.Add(w.start)
	for !start.After(t) {
		start = start.Add(week)
	}
	return start
}

// Length is the duration of the window.
func (w Window) Length() time.Duration { return ((w.end-w.start)%week + week) % week }

func (w Window) String() string { return w.raw }
