// Package evaluator runs one evaluation cycle over every registered instance.
package evaluator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"rds-scheduler/internal/alarms"
	"rds-scheduler/internal/audit"
	"rds-scheduler/internal/classes"
	"rds-scheduler/internal/decision"
	"rds-scheduler/internal/notify"
	"rds-scheduler/internal/policy"
	"rds-scheduler/internal/rdsx"
	"rds-scheduler/internal/store"
	"rds-scheduler/internal/window"
)

// Store is the persistence used by the evaluator.
type Store interface {
	Policies(ctx context.Context) ([]store.PolicyItem, error)
	Instance(ctx context.Context, id string) (store.State, *store.Lock, error)
	RecordEvaluation(ctx context.Context, id string, ev store.Evaluation) error
}

// RDS reads live instance state.
type RDS interface {
	Describe(ctx context.Context, id string) (rdsx.Instance, error)
	Orderable(ctx context.Context, inst rdsx.Instance) (map[string]bool, error)
	MaxConnections(ctx context.Context, inst rdsx.Instance, memoryBytes float64, vcpu int) (float64, error)
}

// Alarms returns the state of every scheduler alarm by name and updates the
// class-relative thresholds.
type Alarms interface {
	States(ctx context.Context) (map[string]alarms.Alarm, error)
	SetThreshold(ctx context.Context, a alarms.Alarm, threshold float64) error
}

// Starter starts the scaling workflow.
type Starter interface {
	Start(ctx context.Context, d decision.Decision, at time.Time) (string, error)
}

// Config holds the evaluator settings.
type Config struct {
	// AlarmPrefix is the prefix of the alarm names created by Terraform.
	AlarmPrefix string
	Concurrency int
	// ForceSimulation overrides every policy to simulation mode (kill switch).
	ForceSimulation bool
}

// Evaluator evaluates every registered instance.
type Evaluator struct {
	Store  Store
	RDS    RDS
	Alarms Alarms
	// Starter may be nil when the workflow is not deployed; automatic
	// decisions then fail instead of being silently dropped.
	Starter Starter
	Audit   *audit.Logger
	// Notify reports workflows that could not be started. Nil disables it.
	Notify notify.Notifier
	Now    func() time.Time
	Config
}

// Summary counts the outcomes of a cycle.
type Summary struct {
	Evaluated int            `json:"evaluated"`
	Outcomes  map[string]int `json:"outcomes"`
}

const outcomeError = "error"

// Run evaluates every policy. Per-instance failures are logged and counted;
// only a failure to load the policies or the alarms is returned.
func (e *Evaluator) Run(ctx context.Context) (Summary, error) {
	items, err := e.Store.Policies(ctx)
	if err != nil {
		return Summary{}, err
	}
	states, err := e.Alarms.States(ctx)
	if err != nil {
		return Summary{}, err
	}
	now := e.Now().UTC()
	results := make([]string, len(items))

	sem := make(chan struct{}, max(1, e.Concurrency))
	var wg sync.WaitGroup
	for i, it := range items {
		if it.Err != nil {
			e.Audit.Error(ctx, it.ID, "load_policy", it.Err, nil)
			results[i] = outcomeError
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = e.evaluate(ctx, it.Policy, states, now)
		})
	}
	wg.Wait()

	s := Summary{Evaluated: len(items), Outcomes: map[string]int{}}
	for _, r := range results {
		s.Outcomes[r]++
	}
	return s, nil
}

func (e *Evaluator) evaluate(ctx context.Context, p policy.Policy, states map[string]alarms.Alarm, now time.Time) string {
	if e.ForceSimulation {
		p.Mode = policy.ModeSimulation
	}
	id := p.DBInstanceID
	fail := func(stage string, err error, d *decision.Decision) string {
		e.Audit.Error(ctx, id, stage, err, d)
		return outcomeError
	}

	inst, err := e.RDS.Describe(ctx, id)
	if err != nil {
		return fail("describe_instance", err, nil)
	}
	state, lock, err := e.Store.Instance(ctx, id)
	if err != nil {
		return fail("load_state", err, nil)
	}
	locked := lock.Active(now)
	lockedBy := ""
	if locked {
		lockedBy = fmt.Sprintf("%s until %s (%s)", lock.Owner, time.Unix(lock.ExpiresAt, 0).UTC().Format(time.RFC3339), lock.Reason)
	}

	// A class change seen while nothing holds the lock was made outside the
	// automation: start a cooldown so the new class is observed before acting.
	cooldown := state.CooldownUntil
	var newCooldown *time.Time
	if state.KnownClass != "" && state.KnownClass != inst.Class && !locked && inst.Status == "available" {
		e.Audit.ManualChange(ctx, p, state.KnownClass, inst.Class)
		if c := now.Add(time.Duration(p.CooldownMinutes) * time.Minute); c.After(cooldown) {
			cooldown, newCooldown = c, &c
		}
	}

	in := decision.Input{
		Policy:        p,
		Instance:      inst.Instance,
		Now:           now,
		CooldownUntil: cooldown,
		Locked:        locked,
		LockedBy:      lockedBy,
	}
	// Thresholds follow the current class even while the instance cannot
	// be scaled, so they are right as soon as it can.
	updated, err := e.syncThresholds(ctx, p, inst, states)
	if err != nil {
		return fail("sync_thresholds", err, nil)
	}

	d, done := decision.Precheck(in)
	switch {
	case done:
	case len(updated) > 0:
		// The alarm states still reflect the old thresholds.
		d = decision.Decision{
			DBInstanceID: id, Mode: p.Mode, Action: decision.ActionNone, Outcome: decision.OutcomeNoChange,
			CurrentClass: inst.Class,
			Reason:       fmt.Sprintf("updated alarm thresholds for %s (%s); evaluating on the next run", inst.Class, strings.Join(updated, ", ")),
		}
	default:
		firing, err := alarms.Read(e.AlarmPrefix, p, states)
		if err != nil {
			return fail("alarms", err, nil)
		}
		in.ScaleUp, in.ScaleDown = firing.ScaleUp, firing.ScaleDown
		if in.MaintenanceWindow = inst.MaintenanceWindow; len(in.ScaleDown) > 0 {
			w, err := window.Parse(inst.MaintenanceWindow)
			if err != nil {
				return fail("maintenance_window", err, nil)
			}
			in.InMaintenanceWindow = w.Contains(now)
		}
		orderable, err := e.RDS.Orderable(ctx, inst)
		if err != nil {
			return fail("orderable_classes", err, nil)
		}
		in.Orderable = func(c string) bool { return orderable[c] }
		d = decision.Evaluate(in)
	}

	outcome := string(d.Outcome)
	var execution string
	if d.Outcome == decision.OutcomeScaleRequested {
		if e.Starter == nil {
			err = errors.New("scaling workflow is not configured (STATE_MACHINE_ARN)")
		} else {
			execution, err = e.Starter.Start(ctx, d, now)
		}
		if err != nil {
			outcome = fail("start_scaling", err, &d)
			e.notifyStartFailure(ctx, d, err)
		}
	}
	if outcome != outcomeError {
		e.Audit.Decision(ctx, p, d, execution)
	}
	if d.Outcome == decision.OutcomeSimulated && newSimulation(state, d) {
		e.notifySimulation(ctx, d)
	}

	err = e.Store.RecordEvaluation(ctx, id, store.Evaluation{
		At:            now,
		KnownClass:    inst.Class,
		Outcome:       outcome,
		Action:        string(d.Action),
		TargetClass:   d.TargetClass,
		Reason:        d.Reason,
		CooldownUntil: newCooldown,
	})
	if err != nil {
		return fail("record_evaluation", fmt.Errorf("decision %s: %w", d.Outcome, err), &d)
	}
	return outcome
}

// syncThresholds sets the thresholds of the memory and connection alarms for
// the current class and connection limit. It returns the updated alarms.
func (e *Evaluator) syncThresholds(ctx context.Context, p policy.Policy, inst rdsx.Instance, states map[string]alarms.Alarm) ([]string, error) {
	cls, err := classes.Parse(inst.Class)
	if err != nil {
		return nil, nil // the precheck reports unsupported classes
	}
	spec, err := cls.Spec()
	if err != nil {
		return nil, nil
	}
	maxConn := p.MaxConnections
	if maxConn == 0 && p.UsesConnections() {
		if maxConn, err = e.RDS.MaxConnections(ctx, inst, spec.MemoryBytes(), spec.VCPU); err != nil {
			return nil, err
		}
	}

	var updated []string
	for _, r := range alarms.Rules(e.AlarmPrefix, p) {
		if !r.ClassRelative() {
			continue
		}
		a, ok := states[r.Name]
		if !ok {
			return nil, fmt.Errorf("alarm %s not found (was the policy applied with Terraform?)", r.Name)
		}
		want := r.Threshold(spec.MemoryBytes(), maxConn)
		if alarms.SameThreshold(a.Threshold, want) {
			continue
		}
		if err := e.Alarms.SetThreshold(ctx, a, want); err != nil {
			return nil, err
		}
		e.Audit.ThresholdUpdated(ctx, p.DBInstanceID, r.Name, inst.Class, a.Threshold, want)
		updated = append(updated, strings.TrimPrefix(r.Name, alarms.Name(e.AlarmPrefix, p.DBInstanceID, "")))
	}
	return updated, nil
}

// newSimulation reports whether a simulated decision differs from the last
// evaluation, so a simulation is announced once when it starts (or changes
// target) and not on every run while the alarm stays in ALARM.
func newSimulation(last store.State, d decision.Decision) bool {
	return last.LastOutcome != string(decision.OutcomeSimulated) ||
		last.LastAction != string(d.Action) || last.LastTargetClass != d.TargetClass
}

func (e *Evaluator) notifySimulation(ctx context.Context, d decision.Decision) {
	if e.Notify == nil {
		return
	}
	err := e.Notify.Notify(ctx, notify.Message{
		Level: notify.LevelSimulation,
		Title: fmt.Sprintf("SIMULAÇÃO – RDS %s: %s", d.Action.Label(), d.DBInstanceID),
		Summary: "Apenas simulação: a classe NÃO foi alterada. Em modo automático, a troca abaixo seria feita agora. " +
			"Este aviso não se repete enquanto a condição continuar.",
		Facts: []notify.Fact{
			{Title: "Instância", Value: d.DBInstanceID},
			{Title: "Classe", Value: d.CurrentClass + " → " + d.TargetClass + " (não aplicada)"},
			{Title: "Modo", Value: "simulação"},
			{Title: "Motivo", Value: d.Reason},
		},
	})
	if err != nil {
		e.Audit.Error(ctx, d.DBInstanceID, "notify", err, &d)
	}
}

func (e *Evaluator) notifyStartFailure(ctx context.Context, d decision.Decision, cause error) {
	if e.Notify == nil {
		return
	}
	err := e.Notify.Notify(ctx, notify.Message{
		Level:   notify.LevelFailure,
		Title:   fmt.Sprintf("RDS %s: %s falhou", d.Action.Label(), d.DBInstanceID),
		Summary: "A troca de classe foi decidida, mas o workflow não pôde ser iniciado. Nada foi alterado.",
		Facts: []notify.Fact{
			{Title: "Classe", Value: d.CurrentClass + " → " + d.TargetClass},
			{Title: "Motivo", Value: d.Reason},
			{Title: "Erro", Value: cause.Error()},
		},
	})
	if err != nil {
		e.Audit.Error(ctx, d.DBInstanceID, "notify", err, &d)
	}
}
