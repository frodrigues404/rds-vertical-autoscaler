// Package audit writes structured audit events to CloudWatch Logs (stdout).
package audit

import (
	"context"
	"io"
	"log/slog"
	"time"

	"rds-scheduler/internal/decision"
	"rds-scheduler/internal/policy"
)

// Event is the audit event type.
type Event string

const (
	EventNoChange         Event = "evaluation_no_change"
	EventScalingRequested Event = "scaling_requested"
	EventScalingCompleted Event = "scaling_completed"
	EventBlocked          Event = "operational_block"
	EventSimulation       Event = "simulation"
	EventManualChange     Event = "manual_change_detected"
	EventThreshold        Event = "alarm_threshold_updated"
	EventError            Event = "error"
)

// EventFor maps a decision outcome to its audit event.
func EventFor(o decision.Outcome) Event {
	switch o {
	case decision.OutcomeScaleRequested:
		return EventScalingRequested
	case decision.OutcomeSimulated:
		return EventSimulation
	case decision.OutcomeBlocked:
		return EventBlocked
	default:
		return EventNoChange
	}
}

// NewLogger returns a JSON logger.
func NewLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, nil))
}

// Logger writes audit events.
type Logger struct {
	log *slog.Logger
}

// New returns an audit logger.
func New(log *slog.Logger) *Logger { return &Logger{log: log} }

// Decision logs the result of an evaluation.
func (l *Logger) Decision(ctx context.Context, p policy.Policy, d decision.Decision, executionARN string) {
	ev := EventFor(d.Outcome)
	level := slog.LevelInfo
	if ev == EventBlocked {
		level = slog.LevelWarn
	}
	attrs := append(decisionAttrs(d), slog.Any("policy", p))
	if executionARN != "" {
		attrs = append(attrs, slog.String("execution_arn", executionARN))
	}
	l.log.LogAttrs(ctx, level, string(ev), append([]slog.Attr{slog.String("event", string(ev))}, attrs...)...)
}

// ManualChange logs a class change not made by the automation.
func (l *Logger) ManualChange(ctx context.Context, p policy.Policy, from, to string) {
	l.log.LogAttrs(ctx, slog.LevelWarn, string(EventManualChange),
		slog.String("event", string(EventManualChange)),
		slog.String("db_instance_id", p.DBInstanceID),
		slog.String("previous_class", from),
		slog.String("current_class", to),
		slog.Int("cooldown_minutes", p.CooldownMinutes),
	)
}

// ThresholdUpdated logs a class-relative alarm threshold set for a class.
func (l *Logger) ThresholdUpdated(ctx context.Context, id, alarm, class string, from, to float64) {
	l.log.LogAttrs(ctx, slog.LevelInfo, string(EventThreshold),
		slog.String("event", string(EventThreshold)),
		slog.String("db_instance_id", id),
		slog.String("alarm", alarm),
		slog.String("current_class", class),
		slog.Float64("previous_threshold", from),
		slog.Float64("threshold", to),
	)
}

// Error logs a failure. d may be nil when no decision was reached.
func (l *Logger) Error(ctx context.Context, id, stage string, err error, d *decision.Decision) {
	attrs := []slog.Attr{
		slog.String("event", string(EventError)),
		slog.String("db_instance_id", id),
		slog.String("stage", stage),
		slog.String("error", err.Error()),
	}
	if d != nil {
		attrs = append(attrs, decisionAttrs(*d)[1:]...)
	}
	l.log.LogAttrs(ctx, slog.LevelError, string(EventError), attrs...)
}

func decisionAttrs(d decision.Decision) []slog.Attr {
	return []slog.Attr{
		slog.String("db_instance_id", d.DBInstanceID),
		slog.String("mode", string(d.Mode)),
		slog.String("action", string(d.Action)),
		slog.String("outcome", string(d.Outcome)),
		slog.String("block_reason", string(d.BlockReason)),
		slog.String("current_class", d.CurrentClass),
		slog.String("target_class", d.TargetClass),
		slog.String("reason", d.Reason),
		slog.Any("triggers", d.Triggers),
	}
}

// Scaling identifies a class change handled by the workflow.
type Scaling struct {
	DBInstanceID string
	From, To     string
	Action       string
	Execution    string
}

func (s Scaling) attrs() []slog.Attr {
	return []slog.Attr{
		slog.String("db_instance_id", s.DBInstanceID),
		slog.String("action", s.Action),
		slog.String("current_class", s.From),
		slog.String("target_class", s.To),
		slog.String("execution_arn", s.Execution),
	}
}

// ScalingStarted logs that ModifyDBInstance was requested.
func (l *Logger) ScalingStarted(ctx context.Context, s Scaling) {
	l.log.LogAttrs(ctx, slog.LevelInfo, "scaling_started",
		append([]slog.Attr{slog.String("event", "scaling_started")}, s.attrs()...)...)
}

// ScalingCompleted logs a class change confirmed on the instance.
func (l *Logger) ScalingCompleted(ctx context.Context, s Scaling, took time.Duration, cooldownUntil time.Time) {
	l.log.LogAttrs(ctx, slog.LevelInfo, string(EventScalingCompleted), append([]slog.Attr{
		slog.String("event", string(EventScalingCompleted)),
		slog.String("outcome", "succeeded"),
		slog.Int("duration_seconds", int(took.Seconds())),
		slog.Time("cooldown_until", cooldownUntil),
	}, s.attrs()...)...)
}

// ScalingFailed logs a failed workflow. When the lock is kept the instance
// may still be changing and needs a manual check.
func (l *Logger) ScalingFailed(ctx context.Context, s Scaling, cause string, observedStatus string, lockKeptUntil time.Time) {
	attrs := append([]slog.Attr{
		slog.String("event", string(EventError)),
		slog.String("stage", "scaling"),
		slog.String("outcome", "failed"),
		slog.String("error", cause),
		slog.String("instance_status", observedStatus),
		slog.Bool("lock_kept", !lockKeptUntil.IsZero()),
	}, s.attrs()...)
	if !lockKeptUntil.IsZero() {
		attrs = append(attrs, slog.Time("lock_expires_at", lockKeptUntil),
			slog.String("action_required", "instance may still be changing: check it before releasing the lock"))
	}
	l.log.LogAttrs(ctx, slog.LevelError, string(EventError), attrs...)
}

// LockBlocked logs a workflow that could not take the lock.
func (l *Logger) LockBlocked(ctx context.Context, s Scaling, err error) {
	l.log.LogAttrs(ctx, slog.LevelWarn, string(EventBlocked), append([]slog.Attr{
		slog.String("event", string(EventBlocked)),
		slog.String("block_reason", "locked"),
		slog.String("reason", err.Error()),
	}, s.attrs()...)...)
}
