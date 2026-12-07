// Package workflow implements the steps of the per-instance scaling state
// machine. The executor Lambda runs acquire, prepare, modify, finalize and
// fail; the status Lambda runs check between Step Functions waits.
package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"rds-scheduler/internal/audit"
	"rds-scheduler/internal/classes"
	"rds-scheduler/internal/decision"
	"rds-scheduler/internal/notify"
	"rds-scheduler/internal/policy"
	"rds-scheduler/internal/rdsx"
	"rds-scheduler/internal/store"
	"rds-scheduler/internal/window"
)

// Job is the state carried between the steps of one execution.
type Job struct {
	Decision    decision.Decision `json:"decision"`
	Execution   string            `json:"execution,omitempty"`
	StartedAt   time.Time         `json:"started_at,omitzero"`
	TargetClass string            `json:"target_class,omitempty"`
	Attempt     int               `json:"attempt"`
	Done        bool              `json:"done"`
	Status      string            `json:"status,omitempty"`
	Class       string            `json:"class,omitempty"`
	// Error is set by the Step Functions Catch before the fail step.
	Error *TaskError `json:"error,omitempty"`
}

// TaskError is the error object Step Functions adds in a Catch.
type TaskError struct {
	Error string `json:"Error"`
	Cause string `json:"Cause"`
}

// Request is the executor Lambda payload.
type Request struct {
	Action    string `json:"action"`
	Execution string `json:"execution,omitempty"`
	Job       Job    `json:"job"`
}

// Store is the persistence used by the workflow.
type Store interface {
	Policy(ctx context.Context, id string) (policy.Policy, error)
	AcquireLock(ctx context.Context, id, owner, reason string, ttl time.Duration, now time.Time) (store.Lock, error)
	ReleaseLock(ctx context.Context, id, owner string) error
	RecordScalingStarted(ctx context.Context, id, execution, from, to string, at time.Time) error
	RecordScalingResult(ctx context.Context, id string, r store.ScalingResult) error
}

// RDS reads and changes instances.
type RDS interface {
	Describe(ctx context.Context, id string) (rdsx.Instance, error)
	Orderable(ctx context.Context, inst rdsx.Instance) (map[string]bool, error)
	ModifyClass(ctx context.Context, id, class string) error
}

// Config holds the workflow settings.
type Config struct {
	// ForceSimulation blocks every class change (kill switch).
	ForceSimulation bool
	// AllowedInstances limits which instances may be modified. Nil allows all.
	AllowedInstances map[string]bool
	// LockTTL must outlast the whole execution.
	LockTTL time.Duration
	// StuckLockTTL is how long the lock is kept when a failed execution may
	// have left the instance changing.
	StuckLockTTL time.Duration
	// DefaultCooldown applies after a failure when the policy cannot be read.
	DefaultCooldown time.Duration
	// ConflictCooldown applies when someone else undid or contested the
	// change, so the instance is not resized back and forth (each change
	// causes downtime) until the conflict is fixed.
	ConflictCooldown time.Duration
}

// Handler runs the workflow steps.
type Handler struct {
	Store Store
	RDS   RDS
	Audit *audit.Logger
	// Notify announces each class change, its success and its failure. Nil
	// disables notifications.
	Notify notify.Notifier
	Now    func() time.Time
	Config
}

// Results recorded in the instance state.
const (
	ResultSucceeded = "succeeded"
	ResultFailed    = "failed"
	ResultStuck     = "stuck"
)

// Execute runs one executor action.
func (h *Handler) Execute(ctx context.Context, req Request) (Job, error) {
	job := req.Job
	if job.Decision.DBInstanceID == "" {
		return job, errors.New("job has no db_instance_id")
	}
	switch req.Action {
	case "acquire":
		return h.acquire(ctx, job, req.Execution)
	case "prepare":
		return h.prepare(ctx, job)
	case "modify":
		return h.modify(ctx, job)
	case "finalize":
		return h.finalize(ctx, job)
	case "fail":
		return h.fail(ctx, job)
	default:
		return job, fmt.Errorf("unknown action %q", req.Action)
	}
}

func (h *Handler) scaling(job Job) audit.Scaling {
	return audit.Scaling{
		DBInstanceID: job.Decision.DBInstanceID,
		From:         job.Decision.CurrentClass,
		To:           job.Decision.TargetClass,
		Action:       string(job.Decision.Action),
		Execution:    job.Execution,
	}
}

func (h *Handler) acquire(ctx context.Context, job Job, execution string) (Job, error) {
	if execution == "" {
		return job, errors.New("execution id is required to own the lock")
	}
	job.Execution = execution
	job.StartedAt = h.Now().UTC()
	d := job.Decision
	reason := fmt.Sprintf("scaling %s -> %s", d.CurrentClass, d.TargetClass)
	if _, err := h.Store.AcquireLock(ctx, d.DBInstanceID, execution, reason, h.LockTTL, job.StartedAt); err != nil {
		h.Audit.LockBlocked(ctx, h.scaling(job), err)
		return job, err
	}
	return job, nil
}

// prepare revalidates the decision against the current policy and the live
// instance, since both may have changed after the evaluation.
func (h *Handler) prepare(ctx context.Context, job Job) (Job, error) {
	d := job.Decision
	id := d.DBInstanceID
	switch {
	case h.ForceSimulation:
		return job, errors.New("class changes are disabled (FORCE_SIMULATION)")
	case h.AllowedInstances != nil && !h.AllowedInstances[id]:
		return job, fmt.Errorf("instance %s is not in ALLOWED_DB_INSTANCES", id)
	}

	p, err := h.Store.Policy(ctx, id)
	if err != nil {
		return job, err
	}
	switch {
	case !p.Enabled:
		return job, errors.New("policy is disabled")
	case p.Mode != policy.ModeAutomatic:
		return job, fmt.Errorf("policy mode is %q", p.Mode)
	case !p.ApplyImmediately:
		return job, errors.New("apply_immediately is not authorized")
	}

	inst, err := h.RDS.Describe(ctx, id)
	if err != nil {
		return job, err
	}
	switch {
	case inst.Status != "available":
		return job, fmt.Errorf("instance status is %q", inst.Status)
	case inst.PendingModifications:
		return job, errors.New("instance has pending modifications")
	case inst.Class != d.CurrentClass:
		return job, fmt.Errorf("instance class changed from %s to %s since the decision", d.CurrentClass, inst.Class)
	case d.Action == decision.ActionScaleUp && !inst.MultiAZ && !p.AllowSingleAZScaleUp:
		return job, errors.New("scaling up a Single-AZ instance is not authorized (allow_single_az_scale_up)")
	}
	if d.Action == decision.ActionScaleDown {
		w, err := window.Parse(inst.MaintenanceWindow)
		if err != nil {
			return job, err
		}
		if !w.Contains(h.Now()) {
			return job, fmt.Errorf("scaling down is only allowed in the maintenance window %s", w)
		}
	}

	dir := map[decision.Action]int{decision.ActionScaleUp: +1, decision.ActionScaleDown: -1}[d.Action]
	if dir == 0 {
		return job, fmt.Errorf("unsupported action %q", d.Action)
	}
	cur, err := classes.Parse(inst.Class)
	if err != nil {
		return job, err
	}
	orderable, err := h.RDS.Orderable(ctx, inst)
	if err != nil {
		return job, err
	}
	// The target must still be the next allowed and orderable size.
	next, ok := classes.Step(cur, dir, func(c classes.Class) bool { return p.Allows(c) && orderable[c.String()] })
	if !ok || next.String() != d.TargetClass {
		return job, fmt.Errorf("target class %s is no longer the next allowed class (now %q)", d.TargetClass, next.String())
	}
	job.TargetClass = d.TargetClass
	return job, nil
}

// modify requests the change. It is idempotent: a retry after the request was
// accepted finds the instance changing and does not call RDS again.
func (h *Handler) modify(ctx context.Context, job Job) (Job, error) {
	id := job.Decision.DBInstanceID
	if job.TargetClass == "" {
		return job, errors.New("job has no target class")
	}
	inst, err := h.RDS.Describe(ctx, id)
	if err != nil {
		return job, err
	}
	alreadyRequested := inst.Class == job.TargetClass || inst.Status == "modifying" || inst.PendingModifications
	if !alreadyRequested {
		if err := h.RDS.ModifyClass(ctx, id, job.TargetClass); err != nil {
			return job, err
		}
	}
	if err := h.Store.RecordScalingStarted(ctx, id, job.Execution, job.Decision.CurrentClass, job.TargetClass, h.Now()); err != nil {
		return job, err
	}
	h.Audit.ScalingStarted(ctx, h.scaling(job))
	h.notify(ctx, job, notify.LevelInfo, "iniciado",
		"A troca de classe foi solicitada. A instância pode ficar indisponível por alguns minutos.")
	return job, nil
}

// TerminalStatusError reports an RDS state that will not recover by waiting.
// Step Functions matches it by name to skip retries.
type TerminalStatusError struct {
	Status string
}

func (e *TerminalStatusError) Error() string {
	return fmt.Sprintf("instance entered status %q", e.Status)
}

// ConflictError reports that the class change was undone or contested by
// someone else, typically an infrastructure-as-code tool (Crossplane,
// Terraform) correcting what it sees as drift. Waiting will not help.
type ConflictError struct {
	Reason string
}

func (e *ConflictError) Error() string { return e.Reason }

// terminalStatus reports RDS states that will not recover by waiting.
func terminalStatus(s string) bool {
	return s == "failed" || s == "restore-error" ||
		strings.HasPrefix(s, "incompatible-") || strings.HasPrefix(s, "inaccessible-encryption-credentials")
}

// Check reports whether the class change finished. It is the status Lambda.
func (h *Handler) Check(ctx context.Context, job Job) (Job, error) {
	inst, err := h.RDS.Describe(ctx, job.Decision.DBInstanceID)
	if err != nil {
		return job, err
	}
	job.Attempt++
	job.Status = inst.Status
	job.Class = inst.Class
	if terminalStatus(inst.Status) {
		return job, &TerminalStatusError{Status: inst.Status}
	}
	if inst.PendingClass != "" && inst.PendingClass != job.TargetClass {
		return job, &ConflictError{Reason: fmt.Sprintf(
			"another change to class %s is pending (infrastructure as code reverting the scaling?)", inst.PendingClass)}
	}
	if inst.Status == "available" {
		switch {
		case inst.Class == job.TargetClass && !inst.PendingModifications:
			job.Done = true
		case inst.Class != job.TargetClass && inst.PendingClass == "":
			// ModifyDBInstance sets the pending class at once, so a stable
			// instance without it means the change was undone or dropped.
			return job, &ConflictError{Reason: fmt.Sprintf(
				"instance is available as %s without a pending change to %s: the scaling was undone", inst.Class, job.TargetClass)}
		}
	}
	return job, nil
}

func (h *Handler) cooldown(ctx context.Context, id string) time.Duration {
	if p, err := h.Store.Policy(ctx, id); err == nil {
		return time.Duration(p.CooldownMinutes) * time.Minute
	}
	return h.DefaultCooldown
}

func (h *Handler) finalize(ctx context.Context, job Job) (Job, error) {
	id := job.Decision.DBInstanceID
	now := h.Now().UTC()
	until := now.Add(h.cooldown(ctx, id))
	err := h.Store.RecordScalingResult(ctx, id, store.ScalingResult{
		At: now, Class: job.TargetClass, Result: ResultSucceeded,
		Detail: fmt.Sprintf("%s -> %s", job.Decision.CurrentClass, job.TargetClass), CooldownUntil: until,
	})
	if err != nil {
		return job, err
	}
	if err := h.Store.ReleaseLock(ctx, id, job.Execution); err != nil {
		return job, err
	}
	h.Audit.ScalingCompleted(ctx, h.scaling(job), now.Sub(job.StartedAt), until)
	h.notify(ctx, job, notify.LevelSuccess, "concluído",
		fmt.Sprintf("A instância está disponível como %s. Nova ação automática só depois de %s UTC.",
			job.TargetClass, until.Format("02/01 15:04")),
		notify.Fact{Title: "Duração", Value: now.Sub(job.StartedAt).Round(time.Second).String()})
	return job, nil
}

// fail handles any failure after the lock was taken. If the instance is not
// clearly stable, the lock is kept so nothing else changes it until someone
// checks; otherwise the failure is recorded and the lock released.
func (h *Handler) fail(ctx context.Context, job Job) (Job, error) {
	id := job.Decision.DBInstanceID
	now := h.Now().UTC()
	cause := "unknown error"
	if job.Error != nil {
		cause = strings.TrimSpace(job.Error.Error + ": " + job.Error.Cause)
	}

	inst, err := h.RDS.Describe(ctx, id)
	stable := err == nil && inst.Status == "available" && !inst.PendingModifications
	class := cmp.Or(inst.Class, job.Decision.CurrentClass)

	if !stable {
		status := inst.Status
		if err != nil {
			status = "unknown: " + err.Error()
		}
		until := now.Add(h.StuckLockTTL)
		if _, lockErr := h.Store.AcquireLock(ctx, id, job.Execution, "scaling did not finish: manual check required", h.StuckLockTTL, now); lockErr != nil {
			return job, lockErr
		}
		if err := h.Store.RecordScalingResult(ctx, id, store.ScalingResult{
			At: now, Class: class, Result: ResultStuck, Detail: cause, CooldownUntil: until,
		}); err != nil {
			return job, err
		}
		h.Audit.ScalingFailed(ctx, h.scaling(job), cause, status, until)
		h.notify(ctx, job, notify.LevelFailure, "falhou",
			fmt.Sprintf("A instância não ficou estável (status %s). Ela foi travada até %s UTC: verifique antes de liberar a trava.",
				status, until.Format("02/01 15:04")),
			notify.Fact{Title: "Erro", Value: cause})
		return job, nil
	}

	cooldown := h.cooldown(ctx, id)
	if job.Error != nil && job.Error.Error == "ConflictError" {
		cooldown = max(cooldown, h.ConflictCooldown)
	}
	if err := h.Store.RecordScalingResult(ctx, id, store.ScalingResult{
		At: now, Class: class, Result: ResultFailed, Detail: cause, CooldownUntil: now.Add(cooldown),
	}); err != nil {
		return job, err
	}
	if err := h.Store.ReleaseLock(ctx, id, job.Execution); err != nil {
		return job, err
	}
	h.Audit.ScalingFailed(ctx, h.scaling(job), cause, inst.Status, time.Time{})
	h.notify(ctx, job, notify.LevelFailure, "falhou",
		fmt.Sprintf("A classe não foi alterada; a instância segue disponível como %s.", class),
		notify.Fact{Title: "Erro", Value: cause})
	return job, nil
}

// notify sends a notification about the job. A notification failure is
// logged and never fails the workflow.
func (h *Handler) notify(ctx context.Context, job Job, level notify.Level, what, summary string, extra ...notify.Fact) {
	if h.Notify == nil {
		return
	}
	d := job.Decision
	facts := []notify.Fact{
		{Title: "Instância", Value: d.DBInstanceID},
		{Title: "Classe", Value: d.CurrentClass + " → " + cmp.Or(job.TargetClass, d.TargetClass)},
	}
	// arn:aws:states:<region>:<account>:execution:<state machine>:<name>
	if parts := strings.Split(job.Execution, ":"); len(parts) == 8 {
		facts = append(facts,
			notify.Fact{Title: "Conta / região", Value: parts[4] + " / " + parts[3]},
			notify.Fact{Title: "Execução", Value: parts[7]})
	}
	if d.Reason != "" {
		facts = append(facts, notify.Fact{Title: "Motivo", Value: d.Reason})
	}
	facts = append(facts, extra...)
	m := notify.Message{
		Level:   level,
		Title:   fmt.Sprintf("RDS %s: %s %s", d.Action.Label(), d.DBInstanceID, what),
		Summary: summary,
		Facts:   facts,
	}
	if err := h.Notify.Notify(ctx, m); err != nil {
		h.Audit.Error(ctx, d.DBInstanceID, "notify", err, &d)
	}
}
