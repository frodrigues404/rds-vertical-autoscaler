package decision

import (
	"strings"
	"testing"
	"time"

	"rds-scheduler/internal/alarms"
	"rds-scheduler/internal/policy"
)

var now = time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)

func basePolicy() policy.Policy {
	return policy.Policy{
		DBInstanceID:     "orders-db",
		Enabled:          true,
		Mode:             policy.ModeAutomatic,
		BaselineClass:    "db.r6g.xlarge", // limits: large to 4xlarge
		MaxStepsUp:       2,
		MaxStepsDown:     2,
		ApplyImmediately: true,
		CooldownMinutes:  15,
		ScaleUp:          policy.ScaleUp{CPU: []policy.Rule{{AbovePct: 85, Minutes: 20}}},
		ScaleDown:        &policy.ScaleDown{CPU: &policy.Rule{BelowPct: 30, Minutes: 120}},
	}
}

func baseInput() Input {
	return Input{
		Policy:   basePolicy(),
		Instance: Instance{ID: "orders-db", Class: "db.r6g.xlarge", Status: "available", MultiAZ: true},
		Now:      now,
	}
}

func cpuAlarm(in *Input) {
	in.ScaleUp = []alarms.Alarm{{Name: "rds-scheduler-orders-db-up-cpu-85pct-20m", State: "ALARM", UpdatedAt: now.Add(-3 * time.Minute)}}
}

func idleAlarm(in *Input) {
	in.ScaleDown = []alarms.Alarm{{Name: "rds-scheduler-orders-db-down-cpu", State: "ALARM", UpdatedAt: now.Add(-time.Hour)}}
	in.MaintenanceWindow = "tue:20:00-tue:20:30"
}

func TestEvaluate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Input)
		action  Action
		outcome Outcome
		block   BlockReason
		target  string
		reason  string
	}{
		{
			name:    "no alarm",
			mutate:  func(*Input) {},
			action:  ActionNone,
			outcome: OutcomeNoChange,
			reason:  "no scaling alarm",
		},
		{
			name:    "alarm scales up one size",
			mutate:  cpuAlarm,
			action:  ActionScaleUp,
			outcome: OutcomeScaleRequested,
			target:  "db.r6g.2xlarge",
			reason:  "rds-scheduler-orders-db-up-cpu-85pct-20m in ALARM since 2026-10-27T19:57:00Z",
		},
		{
			name: "simulation reports without requesting",
			mutate: func(in *Input) {
				cpuAlarm(in)
				in.Policy.Mode = policy.ModeSimulation
			},
			action:  ActionScaleUp,
			outcome: OutcomeSimulated,
			target:  "db.r6g.2xlarge",
		},
		{
			name: "not authorized only records",
			mutate: func(in *Input) {
				cpuAlarm(in)
				in.Policy.ApplyImmediately = false
			},
			action:  ActionScaleUp,
			outcome: OutcomeBlocked,
			block:   BlockNotAuthorized,
			target:  "db.r6g.2xlarge",
		},
		{
			name: "at max class",
			mutate: func(in *Input) {
				cpuAlarm(in)
				in.Instance.Class = "db.r6g.4xlarge"
			},
			action:  ActionScaleUp,
			outcome: OutcomeBlocked,
			block:   BlockAtMaxClass,
		},
		{
			name: "non orderable class is skipped",
			mutate: func(in *Input) {
				cpuAlarm(in)
				in.Orderable = func(c string) bool { return c != "db.r6g.2xlarge" }
			},
			action:  ActionScaleUp,
			outcome: OutcomeScaleRequested,
			target:  "db.r6g.4xlarge",
		},
		{
			name: "alarm during cooldown",
			mutate: func(in *Input) {
				cpuAlarm(in)
				in.CooldownUntil = now.Add(10 * time.Minute)
			},
			action:  ActionNone,
			outcome: OutcomeBlocked,
			block:   BlockCooldown,
		},
		{
			name: "alarm while locked",
			mutate: func(in *Input) {
				cpuAlarm(in)
				in.Locked, in.LockedBy = true, "manual:ana until ... (patch)"
			},
			action:  ActionNone,
			outcome: OutcomeBlocked,
			block:   BlockLocked,
			reason:  "manual:ana",
		},
		{
			name:    "instance modifying",
			mutate:  func(in *Input) { cpuAlarm(in); in.Instance.Status = "modifying" },
			action:  ActionNone,
			outcome: OutcomeBlocked,
			block:   BlockInstanceNotAvailable,
		},
		{
			name:    "pending modification",
			mutate:  func(in *Input) { cpuAlarm(in); in.Instance.PendingModifications = true },
			action:  ActionNone,
			outcome: OutcomeBlocked,
			block:   BlockPendingModification,
		},
		{
			name:    "policy disabled",
			mutate:  func(in *Input) { cpuAlarm(in); in.Policy.Enabled = false },
			action:  ActionNone,
			outcome: OutcomeNoChange,
		},
		{
			name:    "idle outside the maintenance window waits",
			mutate:  idleAlarm,
			action:  ActionScaleDown,
			outcome: OutcomeBlocked,
			block:   BlockOutsideWindow,
			reason:  "tue:20:00-tue:20:30",
		},
		{
			name:    "idle in the maintenance window scales down one size",
			mutate:  func(in *Input) { idleAlarm(in); in.InMaintenanceWindow = true },
			action:  ActionScaleDown,
			outcome: OutcomeScaleRequested,
			target:  "db.r6g.large",
			reason:  "rds-scheduler-orders-db-down-cpu in ALARM",
		},
		{
			name: "at min class",
			mutate: func(in *Input) {
				idleAlarm(in)
				in.InMaintenanceWindow = true
				in.Instance.Class = "db.r6g.large"
			},
			action:  ActionScaleDown,
			outcome: OutcomeBlocked,
			block:   BlockAtMinClass,
		},
		{
			name:    "scale up wins over scale down",
			mutate:  func(in *Input) { idleAlarm(in); in.InMaintenanceWindow = true; cpuAlarm(in) },
			action:  ActionScaleUp,
			outcome: OutcomeScaleRequested,
			target:  "db.r6g.2xlarge",
		},
		{
			name:    "single-az scale up is refused by default",
			mutate:  func(in *Input) { cpuAlarm(in); in.Instance.MultiAZ = false },
			action:  ActionScaleUp,
			outcome: OutcomeBlocked,
			block:   BlockSingleAZ,
			target:  "db.r6g.2xlarge",
			reason:  "Single-AZ",
		},
		{
			name: "single-az scale up is simulated as blocked",
			mutate: func(in *Input) {
				cpuAlarm(in)
				in.Instance.MultiAZ = false
				in.Policy.Mode = policy.ModeSimulation
			},
			action:  ActionScaleUp,
			outcome: OutcomeBlocked,
			block:   BlockSingleAZ,
			target:  "db.r6g.2xlarge",
		},
		{
			name: "single-az scale up when the policy allows it",
			mutate: func(in *Input) {
				cpuAlarm(in)
				in.Instance.MultiAZ = false
				in.Policy.AllowSingleAZScaleUp = true
			},
			action:  ActionScaleUp,
			outcome: OutcomeScaleRequested,
			target:  "db.r6g.2xlarge",
		},
		{
			name: "single-az scale down is not affected",
			mutate: func(in *Input) {
				idleAlarm(in)
				in.InMaintenanceWindow = true
				in.Instance.MultiAZ = false
			},
			action:  ActionScaleDown,
			outcome: OutcomeScaleRequested,
			target:  "db.r6g.large",
		},
		{
			name:    "manual change beyond the limits is respected",
			mutate:  func(in *Input) { cpuAlarm(in); in.Instance.Class = "db.r6g.8xlarge" },
			action:  ActionNone,
			outcome: OutcomeBlocked,
			block:   BlockOutsideLimits,
		},
		{
			name:    "manual change to another family",
			mutate:  func(in *Input) { cpuAlarm(in); in.Instance.Class = "db.m6g.xlarge" },
			action:  ActionNone,
			outcome: OutcomeBlocked,
			block:   BlockUnsupportedClass,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := baseInput()
			tt.mutate(&in)
			d := Evaluate(in)
			if d.Action != tt.action || d.Outcome != tt.outcome || d.BlockReason != tt.block || d.TargetClass != tt.target {
				t.Errorf("got action=%s outcome=%s block=%s target=%q reason=%q, want action=%s outcome=%s block=%s target=%q",
					d.Action, d.Outcome, d.BlockReason, d.TargetClass, d.Reason, tt.action, tt.outcome, tt.block, tt.target)
			}
			if !strings.Contains(d.Reason, tt.reason) {
				t.Errorf("reason %q does not contain %q", d.Reason, tt.reason)
			}
			if d.DBInstanceID != "orders-db" || d.CurrentClass != in.Instance.Class {
				t.Errorf("decision missing identification: %+v", d)
			}
		})
	}
}
