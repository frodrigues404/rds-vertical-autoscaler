package policy

import (
	"strings"
	"testing"
	"time"

	"rds-scheduler/internal/classes"
)

const valid = `{
  "db_instance_id": "orders-db",
  "enabled": true,
  "baseline_class": "db.r6g.2xlarge",
  "apply_immediately": true,
  "cooldown_minutes": 15,
  "scale_up": {
    "cpu": [{"above_pct": 85, "minutes": 20}, {"above_pct": 95, "minutes": 15}, {"above_pct": 99, "minutes": 10}],
    "memory": [{"above_pct": 85, "minutes": 20}, {"above_pct": 95, "minutes": 15}],
    "connections": [{"above_pct": 100, "minutes": 10}]
  },
  "scale_down": {
    "cpu": {"below_pct": 30, "minutes": 120},
    "memory": {"below_pct": 35, "minutes": 120},
    "connections": {"below_pct": 50, "minutes": 120},
    "swap": {"minutes": 120},
    "iops": {"below_pct": 50, "minutes": 120},
    "free_memory": {"above_pct": 25, "minutes": 120}
  }
}`

func TestParseDefaults(t *testing.T) {
	p, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if p.Mode != ModeSimulation || p.MaxStepsUp != 2 || p.MaxStepsDown != 2 {
		t.Errorf("defaults: mode = %q, steps = %d/%d", p.Mode, p.MaxStepsUp, p.MaxStepsDown)
	}
	if !p.UsesConnections() {
		t.Error("connection rules not detected")
	}
	minC, maxC, _ := p.Bounds()
	if minC.String() != "db.r6g.large" || maxC.String() != "db.r6g.8xlarge" {
		t.Errorf("bounds = %s..%s", minC, maxC)
	}
}

func TestRuleWindows(t *testing.T) {
	short := Rule{AbovePct: 85, Minutes: 20}
	if short.PeriodSeconds() != 60 || short.Periods() != 20 || short.DatapointsToAlarm() != 20 {
		t.Errorf("short rule: %d s x %d, %d datapoints", short.PeriodSeconds(), short.Periods(), short.DatapointsToAlarm())
	}
	long := Rule{BelowPct: 30, Minutes: 120, Datapoints: 22}
	if long.PeriodSeconds() != 300 || long.Periods() != 24 || long.DatapointsToAlarm() != 22 {
		t.Errorf("long rule: %d s x %d, %d datapoints", long.PeriodSeconds(), long.Periods(), long.DatapointsToAlarm())
	}
}

func TestParseRejectsUnknownAndRemovedFields(t *testing.T) {
	for name, doc := range map[string]string{
		"typo":      strings.Replace(valid, `"enabled": true`, `"enabled": true, "cpu": 1`, 1),
		"old min":   strings.Replace(valid, `"enabled": true`, `"enabled": true, "min_class": "db.r6g.large"`, 1),
		"old scale": strings.Replace(valid, `"cpu": [`, `"cpu_above_pct": 80, "cpu": [`, 1),
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestValidate(t *testing.T) {
	base, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		mutate func(*Policy)
	}{
		{"missing id", func(p *Policy) { p.DBInstanceID = "" }},
		{"bad mode", func(p *Policy) { p.Mode = "yolo" }},
		{"bad baseline", func(p *Policy) { p.BaselineClass = "db.zz9.large" }},
		{"allowed outside limits", func(p *Policy) { p.AllowedClasses = []string{"db.r6g.16xlarge"} }},
		{"no scale up rule", func(p *Policy) { p.ScaleUp = ScaleUp{} }},
		{"zero minutes", func(p *Policy) { p.ScaleUp.CPU = []Rule{{AbovePct: 85}} }},
		{"too long", func(p *Policy) { p.ScaleUp.CPU = []Rule{{AbovePct: 85, Minutes: 1445}} }},
		{"long window not multiple of 5", func(p *Policy) { p.ScaleUp.CPU = []Rule{{AbovePct: 85, Minutes: 61}} }},
		{"datapoints above window", func(p *Policy) { p.ScaleUp.CPU = []Rule{{AbovePct: 85, Minutes: 10, Datapoints: 11}} }},
		{"pct above 100", func(p *Policy) { p.ScaleUp.Memory = []Rule{{AbovePct: 101, Minutes: 10}} }},
		{"up rule with below", func(p *Policy) { p.ScaleUp.CPU = []Rule{{BelowPct: 10, Minutes: 10}} }},
		{"down rule with above", func(p *Policy) { p.ScaleDown.CPU = &Rule{AbovePct: 10, Minutes: 120} }},
		{"empty scale down", func(p *Policy) { p.ScaleDown = &ScaleDown{} }},
		{"swap with pct", func(p *Policy) { p.ScaleDown.Swap = &Rule{BelowPct: 1, Minutes: 120} }},
		{"iops with above", func(p *Policy) { p.ScaleDown.IOPS = &Rule{AbovePct: 50, Minutes: 120} }},
		{"free memory with below", func(p *Policy) { p.ScaleDown.FreeMemory = &Rule{BelowPct: 25, Minutes: 120} }},
		{"free memory without pct", func(p *Policy) { p.ScaleDown.FreeMemory = &Rule{Minutes: 120} }},
		{"max_mb outside swap", func(p *Policy) { p.ScaleDown.CPU = &Rule{BelowPct: 30, Minutes: 120, MaxMB: 1} }},
		{"negative max_mb", func(p *Policy) { p.ScaleDown.Swap = &Rule{Minutes: 120, MaxMB: -1} }},
		{"peak with minutes", func(p *Policy) {
			p.ScaleDown.PeakHours = &PeakHours{Start: "02:00", End: "18:00", Timezone: "UTC", LookbackDays: 7}
		}},
		{"negative max connections", func(p *Policy) { p.MaxConnections = -1 }},
	}
	for _, tt := range tests {
		p := base
		down := *base.ScaleDown
		p.ScaleDown = &down
		tt.mutate(&p)
		if err := p.Validate(); err == nil {
			t.Errorf("%s: expected validation error", tt.name)
		}
	}
}

func TestScaleDownOnlyNewRules(t *testing.T) {
	p, _ := Parse([]byte(valid))
	p.ScaleDown = &ScaleDown{Swap: &Rule{Minutes: 120}}
	if err := p.Validate(); err != nil {
		t.Fatalf("swap only: %v", err)
	}
}

func TestOptionalScaleDown(t *testing.T) {
	p, _ := Parse([]byte(valid))
	p.ScaleDown = nil
	p.ScaleUp.Connections = nil
	if err := p.Validate(); err != nil || p.UsesConnections() {
		t.Fatalf("scale up only policy: err = %v, uses connections = %v", err, p.UsesConnections())
	}
}

func TestBoundsStopAtTheLadderEnds(t *testing.T) {
	p, _ := Parse([]byte(valid))
	p.BaselineClass = "db.t3.micro"
	minC, maxC, _ := p.Bounds()
	if minC.String() != "db.t3.micro" || maxC.String() != "db.t3.medium" {
		t.Errorf("bounds = %s..%s", minC, maxC)
	}
}

func TestAllows(t *testing.T) {
	p, _ := Parse([]byte(valid))
	p.AllowedClasses = []string{"db.r6g.large", "db.r6g.2xlarge", "db.r6g.8xlarge"}
	for name, want := range map[string]bool{
		"db.r6g.large":    true,
		"db.r6g.xlarge":   false, // not in allow list
		"db.r6g.2xlarge":  true,
		"db.r6g.8xlarge":  true,
		"db.r6g.12xlarge": false, // above the limit
		"db.m6g.large":    false, // other family
	} {
		c, _ := classes.Parse(name)
		if got := p.Allows(c); got != want {
			t.Errorf("Allows(%s) = %v, want %v", name, got, want)
		}
	}
}

const peakPolicy = `{
  "db_instance_id": "orders-db",
  "enabled": true,
  "baseline_class": "db.r6g.2xlarge",
  "apply_immediately": true,
  "scale_up": {"cpu": [{"above_pct": 85, "minutes": 20}]},
  "scale_down": {
    "peak_hours": {"start": "02:00", "end": "18:00", "timezone": "America/Sao_Paulo"},
    "cpu": {"below_pct": 30},
    "swap": {"max_mb": 64},
    "free_memory": {"above_pct": 25}
  }
}`

func TestPeakHours(t *testing.T) {
	p, err := Parse([]byte(peakPolicy))
	if err != nil {
		t.Fatal(err)
	}
	h := p.ScaleDown.PeakHours
	if h.LookbackDays != 7 || strings.Join(h.Days, ",") != "mon,tue,wed,thu,fri" || h.Warmup() != time.Hour || h.IncludeBackupWindow {
		t.Fatalf("defaults: %+v", h)
	}
	for name, mutate := range map[string]func(*PeakHours){
		"bad start":    func(h *PeakHours) { h.Start = "2h" },
		"not 5 min":    func(h *PeakHours) { h.End = "18:03" },
		"equal":        func(h *PeakHours) { h.End = h.Start },
		"bad timezone": func(h *PeakHours) { h.Timezone = "Mars/Base" },
		"bad day":      func(h *PeakHours) { h.Days = []string{"monday"} },
		"lookback":     func(h *PeakHours) { h.LookbackDays = 40 },
		"warmup":       func(h *PeakHours) { w := 7; h.WarmupMinutes = &w },
	} {
		q, _ := Parse([]byte(peakPolicy))
		mutate(q.ScaleDown.PeakHours)
		if err := q.Validate(); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
