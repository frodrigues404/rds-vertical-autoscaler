// Package policy defines the per-instance vertical scaling policy.
//
// The same JSON document is read by Terraform, which creates the CloudWatch
// alarms from scale_up and scale_down, and stored in DynamoDB, where the
// Lambdas read it. The JSON tags below are the external contract.
package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"rds-scheduler/internal/classes"
)

// Mode controls whether decisions are applied to RDS.
type Mode string

const (
	ModeSimulation Mode = "simulation"
	ModeAutomatic  Mode = "automatic"
)

// Defaults of the database team rules.
const (
	DefaultMaxSteps = 2
	// MaxRuleMinutes keeps every alarm within the CloudWatch limit of one day.
	MaxRuleMinutes = 1440
)

// Policy is the scaling policy of one RDS instance.
type Policy struct {
	DBInstanceID string `json:"db_instance_id"`
	Enabled      bool   `json:"enabled"`
	Mode         Mode   `json:"mode"`
	// BaselineClass is the usual class of the instance. The automation keeps
	// the class within MaxStepsDown below and MaxStepsUp above it; manual
	// changes count against these limits.
	BaselineClass  string   `json:"baseline_class"`
	MaxStepsUp     int      `json:"max_steps_up,omitempty"`
	MaxStepsDown   int      `json:"max_steps_down,omitempty"`
	AllowedClasses []string `json:"allowed_classes,omitempty"`
	// ApplyImmediately authorizes ModifyDBInstance with ApplyImmediately=true.
	// When false, decisions are only recorded.
	ApplyImmediately bool `json:"apply_immediately"`
	CooldownMinutes  int  `json:"cooldown_minutes"`
	// AllowSingleAZScaleUp authorizes scaling up a Single-AZ instance. A class
	// change takes a Single-AZ instance offline for the whole change (10 to 15
	// minutes), and a scale up happens when the instance is under load, so it
	// is refused by default. Scaling down, inside the maintenance window, is
	// not affected.
	AllowSingleAZScaleUp bool `json:"allow_single_az_scale_up,omitempty"`
	// MaxConnections overrides the connection limit read from the parameter
	// group (max_connections). Needed when the parameter is a formula the
	// automation cannot resolve exactly.
	MaxConnections float64    `json:"max_connections,omitempty"`
	ScaleUp        ScaleUp    `json:"scale_up"`
	ScaleDown      *ScaleDown `json:"scale_down,omitempty"`
}

// Rule is one alarm condition: the metric beyond Pct during Minutes. By
// default every datapoint of the window must breach; Datapoints accepts
// fewer ("M of N"). Missing data never breaches.
type Rule struct {
	AbovePct   float64 `json:"above_pct,omitempty"`
	BelowPct   float64 `json:"below_pct,omitempty"`
	Minutes    int     `json:"minutes,omitempty"`
	Datapoints int     `json:"datapoints,omitempty"`
	// MaxMB is the swap rule tolerance: the swap in use may not exceed it.
	// Zero means no swap at all.
	MaxMB float64 `json:"max_mb,omitempty"`
}

// Pct returns the threshold of the rule, whichever side it uses.
func (r Rule) Pct() float64 { return r.AbovePct + r.BelowPct }

// PeriodSeconds is the alarm period: one minute up to an hour, five minutes
// beyond, so long windows stay within the CloudWatch limits.
func (r Rule) PeriodSeconds() int {
	if r.Minutes > 60 {
		return 300
	}
	return 60
}

// Periods is the number of alarm periods in the window.
func (r Rule) Periods() int { return r.Minutes * 60 / r.PeriodSeconds() }

// DatapointsToAlarm is the number of breaching periods needed.
func (r Rule) DatapointsToAlarm() int {
	if r.Datapoints > 0 {
		return r.Datapoints
	}
	return r.Periods()
}

// ScaleUp holds the conditions that scale up, at any time. Any one of them
// triggers. Memory is the used share of the class memory; connections are a
// share of the connection limit.
type ScaleUp struct {
	CPU         []Rule `json:"cpu,omitempty"`
	Memory      []Rule `json:"memory,omitempty"`
	Connections []Rule `json:"connections,omitempty"`
}

// ScaleDown holds the conditions that scale down, only inside the instance
// maintenance window. All configured conditions must hold together.
type ScaleDown struct {
	CPU         *Rule `json:"cpu,omitempty"`
	Memory      *Rule `json:"memory,omitempty"`
	Connections *Rule `json:"connections,omitempty"`
	// Swap holds while the instance uses no swap at all (SwapUsage = 0). It
	// takes only minutes (and datapoints).
	Swap *Rule `json:"swap,omitempty"`
	// IOPS holds while ReadIOPS + WriteIOPS stay below_pct of the IOPS of the
	// volume: the provisioned IOPS (io1, io2, gp3) or the gp2 baseline.
	IOPS *Rule `json:"iops,omitempty"`
	// FreeMemory holds while FreeableMemory stays above above_pct of the
	// memory of the class the instance would scale down to, so the smaller
	// class still has room for what the instance uses now.
	FreeMemory *Rule `json:"free_memory,omitempty"`
	// PeakHours, when set, evaluates the rules only inside the peak hours of
	// the instance (every 5 minute point of every peak period of the last
	// days) instead of over the last minutes of each rule, so the quiet
	// night before the maintenance window does not decide alone. The rules
	// then take no minutes.
	PeakHours *PeakHours `json:"peak_hours,omitempty"`
}

// PeakHours is the daily busy period of an instance, given by its owners.
type PeakHours struct {
	// Start and End are "HH:MM" in Timezone, multiples of 5 minutes. An End
	// at or before Start ends on the next day.
	Start    string `json:"start"`
	End      string `json:"end"`
	Timezone string `json:"timezone"`
	// Days are the weekdays (of the start) with a peak; default mon to fri.
	Days []string `json:"days,omitempty"`
	// LookbackDays is how many days back (today included) are evaluated;
	// every peak period in them must meet the rules. Default 7.
	LookbackDays int `json:"lookback_days,omitempty"`
	// WarmupMinutes after each start of the instance (no metrics for more
	// than StartGap before) are not evaluated: a cold start (empty caches,
	// recompilations) is not the daily load. Nil means DefaultWarmupMinutes;
	// 0 evaluates every point.
	WarmupMinutes *int `json:"warmup_minutes,omitempty"`
	// IncludeBackupWindow evaluates the points inside the daily automated
	// backup window of the instance too. By default they are not evaluated:
	// the backup is routine, not load of the applications.
	IncludeBackupWindow bool `json:"include_backup_window,omitempty"`
}

// Warmup returns the warm-up after each start of the instance.
func (h PeakHours) Warmup() time.Duration {
	if h.WarmupMinutes == nil {
		return DefaultWarmupMinutes * time.Minute
	}
	return time.Duration(*h.WarmupMinutes) * time.Minute
}

// Peak defaults and limits.
const (
	DefaultLookbackDays = 7
	// MaxLookbackDays keeps the 5 minute CloudWatch data (kept 63 days) and
	// a single GetMetricData call within limits.
	MaxLookbackDays = 31
	// DefaultWarmupMinutes covers the start of the instances seen so far
	// (Oracle took about 35 minutes to settle after a daily start).
	DefaultWarmupMinutes = 60
	MaxWarmupMinutes     = 240
)

// DefaultPeakDays are the peak weekdays when none are given.
var DefaultPeakDays = []string{"mon", "tue", "wed", "thu", "fri"}

// Weekdays maps the day names used in policies.
var Weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

// ClockMinutes parses "HH:MM" into minutes after midnight.
func ClockMinutes(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("invalid time %q, want HH:MM", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func (h PeakHours) validate() error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf("scale_down.peak_hours: "+format, args...))
		}
	}
	for _, v := range []string{h.Start, h.End} {
		m, err := ClockMinutes(v)
		check(err == nil, "%v", err)
		check(err != nil || m%5 == 0, "%s is not a multiple of 5 minutes", v)
	}
	check(h.Start != h.End, "start and end are equal")
	_, err := time.LoadLocation(h.Timezone)
	check(h.Timezone != "" && err == nil, "invalid timezone %q", h.Timezone)
	for _, d := range h.Days {
		_, ok := Weekdays[d]
		check(ok, "invalid day %q (use sun, mon, ..., sat)", d)
	}
	check(h.LookbackDays >= 1 && h.LookbackDays <= MaxLookbackDays, "lookback_days must be in [1, %d]", MaxLookbackDays)
	if w := h.WarmupMinutes; w != nil {
		check(*w >= 0 && *w <= MaxWarmupMinutes && *w%5 == 0, "warmup_minutes must be a multiple of 5 in [0, %d]", MaxWarmupMinutes)
	}
	return errors.Join(errs...)
}

// rules returns the configured rules by JSON name, with the threshold side
// each one takes.
func (d ScaleDown) rules() []namedRule {
	all := []namedRule{
		{"cpu", d.CPU, sideBelow}, {"memory", d.Memory, sideBelow}, {"connections", d.Connections, sideBelow},
		{"swap", d.Swap, sideNone}, {"iops", d.IOPS, sideBelow}, {"free_memory", d.FreeMemory, sideAbove},
	}
	var out []namedRule
	for _, r := range all {
		if r.rule != nil {
			out = append(out, r)
		}
	}
	return out
}

type side int

const (
	sideNone side = iota
	sideAbove
	sideBelow
)

type namedRule struct {
	name string
	rule *Rule
	side side
}

// UsesConnections reports whether any rule needs the connection limit.
func (p Policy) UsesConnections() bool {
	return len(p.ScaleUp.Connections) > 0 || (p.ScaleDown != nil && p.ScaleDown.Connections != nil)
}

// Parse decodes a policy document, applies defaults and validates it.
func Parse(data []byte) (Policy, error) {
	var p Policy
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Policy{}, fmt.Errorf("decode policy: %w", err)
	}
	if p.Mode == "" {
		p.Mode = ModeSimulation
	}
	if p.MaxStepsUp == 0 {
		p.MaxStepsUp = DefaultMaxSteps
	}
	if p.MaxStepsDown == 0 {
		p.MaxStepsDown = DefaultMaxSteps
	}
	if p.ScaleDown != nil && p.ScaleDown.PeakHours != nil {
		h := p.ScaleDown.PeakHours
		if len(h.Days) == 0 {
			h.Days = slices.Clone(DefaultPeakDays)
		}
		if h.LookbackDays == 0 {
			h.LookbackDays = DefaultLookbackDays
		}
	}
	if err := p.Validate(); err != nil {
		return Policy{}, fmt.Errorf("policy %q: %w", p.DBInstanceID, err)
	}
	return p, nil
}

// Bounds returns the smallest and largest classes the automation may use:
// MaxStepsDown and MaxStepsUp sizes of the family away from the baseline.
func (p Policy) Bounds() (minC, maxC classes.Class, err error) {
	base, err := classes.Parse(p.BaselineClass)
	if err != nil {
		return minC, maxC, fmt.Errorf("baseline_class: %w", err)
	}
	walk := func(dir, steps int) classes.Class {
		c := base
		for range steps {
			next, ok := classes.Step(c, dir, nil)
			if !ok {
				break
			}
			c = next
		}
		return c
	}
	return walk(-1, p.MaxStepsDown), walk(+1, p.MaxStepsUp), nil
}

// Allows reports whether c is within the policy limits and allow list.
func (p Policy) Allows(c classes.Class) bool {
	minC, maxC, err := p.Bounds()
	if err != nil || c.Family != minC.Family || c.Rank() < minC.Rank() || c.Rank() > maxC.Rank() {
		return false
	}
	if len(p.AllowedClasses) == 0 {
		return true
	}
	for _, a := range p.AllowedClasses {
		if a == c.String() {
			return true
		}
	}
	return false
}

// Validate checks the policy for inconsistent or unsafe values.
func (p Policy) Validate() error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}

	check(p.DBInstanceID != "", "db_instance_id is required")
	check(p.Mode == ModeSimulation || p.Mode == ModeAutomatic, "invalid mode %q", p.Mode)
	check(p.CooldownMinutes >= 0, "cooldown_minutes must be >= 0")
	check(p.MaxStepsUp >= 0 && p.MaxStepsDown >= 0, "max_steps_up and max_steps_down must be >= 0")
	check(p.MaxConnections >= 0, "max_connections must be >= 0")

	minC, maxC, err := p.Bounds()
	if err != nil {
		errs = append(errs, err)
	} else {
		for _, a := range p.AllowedClasses {
			c, err := classes.Parse(a)
			if err != nil {
				errs = append(errs, fmt.Errorf("allowed_classes: %w", err))
				continue
			}
			check(c.Family == minC.Family && c.Rank() >= minC.Rank() && c.Rank() <= maxC.Rank(),
				"allowed class %s is outside the baseline limits (%s to %s)", a, minC, maxC)
		}
	}

	up := p.ScaleUp
	check(len(up.CPU)+len(up.Memory)+len(up.Connections) > 0, "scale_up needs at least one rule")
	for name, rules := range map[string][]Rule{"cpu": up.CPU, "memory": up.Memory, "connections": up.Connections} {
		for i, r := range rules {
			errs = append(errs, r.validate(fmt.Sprintf("scale_up.%s[%d]", name, i), sideAbove, false))
			check(r.MaxMB == 0, "scale_up.%s[%d]: max_mb is for the swap rule", name, i)
		}
	}
	if down := p.ScaleDown; down != nil {
		rules := down.rules()
		check(len(rules) > 0, "scale_down needs at least one rule")
		peak := down.PeakHours != nil
		for _, r := range rules {
			errs = append(errs, r.rule.validate("scale_down."+r.name, r.side, peak))
			check(r.name == "swap" || r.rule.MaxMB == 0, "scale_down.%s: max_mb is for the swap rule", r.name)
		}
		if peak {
			errs = append(errs, down.PeakHours.validate())
		}
	}

	return errors.Join(errs...)
}

// validate checks a rule. Rules evaluated over peak hours take no window.
func (r Rule) validate(where string, s side, peak bool) error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(where+": "+format, args...))
		}
	}
	switch s {
	case sideAbove:
		check(r.BelowPct == 0, "this rule uses above_pct")
		check(r.AbovePct > 0 && r.AbovePct <= 100, "above_pct must be in (0, 100]")
	case sideBelow:
		check(r.AbovePct == 0, "this rule uses below_pct")
		check(r.BelowPct > 0 && r.BelowPct <= 100, "below_pct must be in (0, 100]")
	default:
		check(r.AbovePct == 0 && r.BelowPct == 0, "this rule takes no percentage")
		check(r.MaxMB >= 0, "max_mb must be >= 0")
	}
	if peak {
		check(r.Minutes == 0 && r.Datapoints == 0, "with peak_hours the rule is evaluated over the peak hours: remove minutes and datapoints")
		return errors.Join(errs...)
	}
	check(r.Minutes >= 1 && r.Minutes <= MaxRuleMinutes, "minutes must be in [1, %d]", MaxRuleMinutes)
	check(r.Minutes <= 60 || r.Minutes%5 == 0, "minutes above 60 must be a multiple of 5")
	if r.Minutes >= 1 {
		check(r.Datapoints >= 0 && r.Datapoints <= r.Periods(), "datapoints must be in [1, %d]", r.Periods())
	}
	return errors.Join(errs...)
}
