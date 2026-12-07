package peak

import (
	"strings"
	"testing"
	"time"

	"rds-scheduler/internal/alarms"
	"rds-scheduler/internal/policy"
)

var sp, _ = time.LoadLocation("America/Sao_Paulo")

func hours(lookback int, days ...string) policy.PeakHours {
	if len(days) == 0 {
		days = policy.DefaultPeakDays
	}
	return policy.PeakHours{Start: "02:00", End: "18:00", Timezone: "America/Sao_Paulo", Days: days, LookbackDays: lookback}
}

func TestPeriods(t *testing.T) {
	// Monday 2026-12-07 20:00 BRT, after the peak of the day.
	now := time.Date(2026, 12, 7, 20, 0, 0, 0, sp)
	got, err := Periods(hours(7), now)
	if err != nil {
		t.Fatal(err)
	}
	var days []string
	for _, p := range got {
		days = append(days, p.Start.Format("Mon 02 15:04")+"-"+p.End.Format("15:04"))
	}
	// Tue 1 to Fri 4 and Mon 7; the weekend is not a peak day.
	want := "Tue 01 02:00-18:00 Wed 02 02:00-18:00 Thu 03 02:00-18:00 Fri 04 02:00-18:00 Mon 07 02:00-18:00"
	if s := strings.Join(days, " "); s != want {
		t.Fatalf("periods = %s", s)
	}

	// Before 18:00 the peak of the day has not ended yet.
	got, _ = Periods(hours(1), time.Date(2026, 12, 7, 17, 0, 0, 0, sp))
	if len(got) != 0 {
		t.Fatalf("unfinished peak: %v", got)
	}

	// A peak that crosses midnight ends on the next day.
	h := hours(2, "sun", "mon", "tue", "wed", "thu", "fri", "sat")
	h.Start, h.End = "22:00", "04:00"
	got, _ = Periods(h, time.Date(2026, 12, 7, 5, 0, 0, 0, sp))
	if len(got) != 1 || !got[0].Start.Equal(time.Date(2026, 12, 6, 22, 0, 0, 0, sp)) || !got[0].End.Equal(time.Date(2026, 12, 7, 4, 0, 0, 0, sp)) {
		t.Fatalf("overnight: %v", got)
	}
}

func series(p Period, v func(i int) float64) []Point {
	var out []Point
	for i, at := 0, p.Start; at.Before(p.End); i, at = i+1, at.Add(Step) {
		out = append(out, Point{At: at, Value: v(i)})
	}
	return out
}

func TestCheck(t *testing.T) {
	p := Period{Start: time.Date(2026, 12, 7, 2, 0, 0, 0, sp), End: time.Date(2026, 12, 7, 18, 0, 0, 0, sp)}
	rules := []alarms.Rule{
		{Metric: alarms.CPU, Rule: policy.Rule{BelowPct: 30}},
		{Metric: alarms.FreeMemory, Rule: policy.Rule{AbovePct: 25}},
		{Metric: alarms.Swap, Rule: policy.Rule{MaxMB: 64}},
	}
	th := map[string]float64{alarms.CPU: 30, alarms.FreeMemory: 1 << 30, alarms.Swap: 64 << 20}
	data := func() map[string][]Point {
		return map[string][]Point{
			alarms.CPU:        series(p, func(int) float64 { return 15 }),
			alarms.FreeMemory: series(p, func(int) float64 { return 1.5 * (1 << 30) }),
			alarms.Swap:       series(p, func(int) float64 { return 8.5 * (1 << 20) }),
		}
	}

	if r := Check(rules, th, []Period{p}, data()); !r.OK || !strings.Contains(r.Reason, "CPU max 15.0%") || !strings.Contains(r.Reason, "swap max 8.5 MiB") {
		t.Fatalf("idle: %+v", r)
	}

	// One 5 minute point at the threshold blocks.
	d := data()
	d[alarms.CPU][100].Value = 30
	if r := Check(rules, th, []Period{p}, d); r.OK || !strings.Contains(r.Reason, "CPU was 30.0%") {
		t.Fatalf("cpu point: %+v", r)
	}

	// Points outside the peak do not count.
	d = data()
	d[alarms.CPU] = append(d[alarms.CPU], Point{At: p.End, Value: 99})
	if r := Check(rules, th, []Period{p}, d); !r.OK {
		t.Fatalf("outside point: %+v", r)
	}

	// Missing data blocks.
	d = data()
	d[alarms.Swap] = d[alarms.Swap][:100]
	if r := Check(rules, th, []Period{p}, d); r.OK || !strings.Contains(r.Reason, "not enough data") {
		t.Fatalf("missing data: %+v", r)
	}

	if r := Check(rules, th, nil, data()); r.OK {
		t.Fatal("no periods must not scale down")
	}
}
