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
	Minutes    int     `json:"minutes"`
	Datapoints int     `json:"datapoints,omitempty"`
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
			errs = append(errs, r.validate(fmt.Sprintf("scale_up.%s[%d]", name, i), true))
		}
	}
	if down := p.ScaleDown; down != nil {
		check(down.CPU != nil || down.Memory != nil || down.Connections != nil, "scale_down needs at least one rule")
		for name, r := range map[string]*Rule{"cpu": down.CPU, "memory": down.Memory, "connections": down.Connections} {
			if r != nil {
				errs = append(errs, r.validate("scale_down."+name, false))
			}
		}
	}

	return errors.Join(errs...)
}

func (r Rule) validate(where string, up bool) error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(where+": "+format, args...))
		}
	}
	if up {
		check(r.BelowPct == 0, "scale up rules use above_pct")
		check(r.AbovePct > 0 && r.AbovePct <= 100, "above_pct must be in (0, 100]")
	} else {
		check(r.AbovePct == 0, "scale down rules use below_pct")
		check(r.BelowPct > 0 && r.BelowPct <= 100, "below_pct must be in (0, 100]")
	}
	check(r.Minutes >= 1 && r.Minutes <= MaxRuleMinutes, "minutes must be in [1, %d]", MaxRuleMinutes)
	check(r.Minutes <= 60 || r.Minutes%5 == 0, "minutes above 60 must be a multiple of 5")
	if r.Minutes >= 1 {
		check(r.Datapoints >= 0 && r.Datapoints <= r.Periods(), "datapoints must be in [1, %d]", r.Periods())
	}
	return errors.Join(errs...)
}
