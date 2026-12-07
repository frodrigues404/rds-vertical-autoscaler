// Package decision decides whether an RDS instance should scale up or down.
// The scaling conditions are evaluated by CloudWatch alarms; this package
// applies the safety checks and picks the target class. It is pure: all
// inputs are passed in.
package decision

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"rds-scheduler/internal/alarms"
	"rds-scheduler/internal/classes"
	"rds-scheduler/internal/policy"
)

// Action is the scaling direction.
type Action string

const (
	ActionNone      Action = "none"
	ActionScaleUp   Action = "scale_up"
	ActionScaleDown Action = "scale_down"
)

// Label is the human name of the action, for notifications.
func (a Action) Label() string {
	return map[Action]string{ActionScaleUp: "Scale up", ActionScaleDown: "Scale down"}[a]
}

// Outcome is the result of the evaluation.
type Outcome string

const (
	OutcomeNoChange       Outcome = "no_change"
	OutcomeBlocked        Outcome = "blocked"
	OutcomeScaleRequested Outcome = "scale_requested"
	OutcomeSimulated      Outcome = "simulated"
)

// BlockReason explains why a needed change was not requested.
type BlockReason string

const (
	BlockInstanceNotAvailable BlockReason = "instance_not_available"
	BlockPendingModification  BlockReason = "pending_modification"
	BlockLocked               BlockReason = "locked"
	BlockUnsupportedClass     BlockReason = "unsupported_class"
	BlockCooldown             BlockReason = "cooldown"
	BlockOutsideLimits        BlockReason = "outside_policy_limits"
	BlockAtMaxClass           BlockReason = "at_max_class"
	BlockAtMinClass           BlockReason = "at_min_class"
	BlockOutsideWindow        BlockReason = "outside_maintenance_window"
	BlockNotAuthorized        BlockReason = "not_authorized"
	BlockSingleAZ             BlockReason = "single_az"
)

// Instance is the live RDS state relevant for the decision.
type Instance struct {
	ID                   string
	Class                string
	Status               string
	PendingModifications bool
	MultiAZ              bool
}

// Input is everything the engine needs to decide.
type Input struct {
	Policy        policy.Policy
	Instance      Instance
	Now           time.Time
	CooldownUntil time.Time
	Locked        bool
	// LockedBy describes the lock holder for the audit log.
	LockedBy string
	// ScaleUp and ScaleDown are the rule alarms in ALARM of each direction
	// (see alarms.Read). Scale up wins when both are set.
	ScaleUp   []alarms.Alarm
	ScaleDown []alarms.Alarm
	// PeakScaleDown asks to scale down when the rules held over the peak
	// hours (policies with peak_hours); it is the reason. PeakNotMet says
	// why they did not.
	PeakScaleDown string
	PeakNotMet    string
	// InMaintenanceWindow allows scaling down; MaintenanceWindow describes it.
	InMaintenanceWindow bool
	MaintenanceWindow   string
	// Orderable reports whether a class can be used by this instance's
	// engine, version and configuration. Nil skips the check.
	Orderable func(class string) bool
}

// Decision is the auditable result of an evaluation.
type Decision struct {
	DBInstanceID string      `json:"db_instance_id"`
	Mode         policy.Mode `json:"mode"`
	Action       Action      `json:"action"`
	Outcome      Outcome     `json:"outcome"`
	BlockReason  BlockReason `json:"block_reason,omitempty"`
	CurrentClass string      `json:"current_class"`
	TargetClass  string      `json:"target_class,omitempty"`
	Reason       string      `json:"reason"`
	// Triggers are the alarms that asked for the change.
	Triggers []string `json:"triggers,omitempty"`
}

// Precheck returns a decision when the instance cannot be scaled whatever
// the alarms say.
func Precheck(in Input) (Decision, bool) {
	d := newDecision(in)
	p := in.Policy
	switch {
	case !p.Enabled:
		return d.noChange("policy disabled"), true
	case in.Instance.Status != "available":
		return d.block(BlockInstanceNotAvailable, "instance status is %q", in.Instance.Status), true
	case in.Instance.PendingModifications:
		return d.block(BlockPendingModification, "instance has pending modifications"), true
	case in.Locked:
		return d.block(BlockLocked, "instance is locked: %s", cmp.Or(in.LockedBy, "unknown owner")), true
	case in.Now.Before(in.CooldownUntil):
		return d.block(BlockCooldown, "cooldown until %s", in.CooldownUntil.UTC().Format(time.RFC3339)), true
	}
	cur, err := classes.Parse(in.Instance.Class)
	if err != nil {
		return d.block(BlockUnsupportedClass, "%v", err), true
	}
	minC, maxC, err := p.Bounds()
	if err != nil || cur.Family != minC.Family {
		return d.block(BlockUnsupportedClass, "current class %s is not in the family of baseline %s", cur, p.BaselineClass), true
	}
	// Someone changed the class beyond the limits by hand: respect it.
	if cur.Rank() < minC.Rank() || cur.Rank() > maxC.Rank() {
		return d.block(BlockOutsideLimits, "current class %s is outside the policy limits (%s to %s)", cur, minC, maxC), true
	}
	return Decision{}, false
}

// Evaluate runs the prechecks and, when the rules of a direction are in
// ALARM, picks the next class and applies the authorization checks. Scaling
// up happens at any time; scaling down only inside the maintenance window.
func Evaluate(in Input) Decision {
	if d, done := Precheck(in); done {
		return d
	}
	d := newDecision(in)
	firing, dir := in.ScaleUp, +1
	switch {
	case len(in.ScaleUp) > 0:
		d.Action = ActionScaleUp
	case len(in.ScaleDown) > 0 || in.PeakScaleDown != "":
		d.Action, firing, dir = ActionScaleDown, in.ScaleDown, -1
	case in.PeakNotMet != "":
		return d.noChange("no scale up alarm in ALARM; scale down rules not met in the peak hours: " + in.PeakNotMet)
	default:
		return d.noChange("no scaling alarm in ALARM")
	}

	var reasons []string
	if in.PeakScaleDown != "" && len(firing) == 0 {
		d.Triggers = append(d.Triggers, "peak_hours")
		reasons = append(reasons, in.PeakScaleDown)
	}
	for _, a := range firing {
		d.Triggers = append(d.Triggers, a.Name)
		reasons = append(reasons, fmt.Sprintf("%s in ALARM since %s", a.Name, a.UpdatedAt.UTC().Format(time.RFC3339)))
	}
	reason := strings.Join(reasons, "; ")

	if d.Action == ActionScaleDown && !in.InMaintenanceWindow {
		return d.block(BlockOutsideWindow, "%s, but scaling down waits for the maintenance window %s", reason, in.MaintenanceWindow)
	}

	cur, _ := classes.Parse(in.Instance.Class)
	target, found := classes.Step(cur, dir, func(c classes.Class) bool {
		return in.Policy.Allows(c) && (in.Orderable == nil || in.Orderable(c.String()))
	})
	if !found {
		if dir > 0 {
			return d.block(BlockAtMaxClass, "%s, but no larger allowed class is available", reason)
		}
		return d.block(BlockAtMinClass, "%s, but no smaller allowed class is available", reason)
	}
	d.TargetClass = target.String()

	if d.Action == ActionScaleUp && !in.Instance.MultiAZ && !in.Policy.AllowSingleAZScaleUp {
		return d.block(BlockSingleAZ, "%s, but the instance is Single-AZ: the class change would take it offline "+
			"for the whole change (10 to 15 min) while it is under load; set allow_single_az_scale_up to allow it", reason)
	}

	// A simulation goes through the same checks, so it reports exactly what
	// automatic mode would do.
	if !in.Policy.ApplyImmediately {
		return d.block(BlockNotAuthorized, "%s, but apply_immediately is not authorized", reason)
	}
	d.Reason = reason
	if in.Policy.Mode == policy.ModeAutomatic {
		d.Outcome = OutcomeScaleRequested
	} else {
		d.Outcome = OutcomeSimulated
	}
	return d
}

func newDecision(in Input) Decision {
	return Decision{
		DBInstanceID: in.Instance.ID,
		Mode:         in.Policy.Mode,
		Action:       ActionNone,
		CurrentClass: in.Instance.Class,
	}
}

func (d Decision) noChange(reason string) Decision {
	d.Outcome = OutcomeNoChange
	d.Reason = reason
	return d
}

func (d Decision) block(r BlockReason, format string, args ...any) Decision {
	d.Outcome = OutcomeBlocked
	d.BlockReason = r
	d.Reason = fmt.Sprintf(format, args...)
	return d
}
