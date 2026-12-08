// Package evaluator runs one evaluation cycle over every registered instance.
package evaluator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"rds-scheduler/internal/alarms"
	"rds-scheduler/internal/audit"
	"rds-scheduler/internal/classes"
	"rds-scheduler/internal/decision"
	"rds-scheduler/internal/notify"
	"rds-scheduler/internal/peak"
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

// Metrics reads the rule metrics of the peak hours.
type Metrics interface {
	Fetch(ctx context.Context, id string, metrics []string, start, end time.Time) (map[string][]peak.Point, error)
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
	// Metrics is needed by policies with peak hours.
	Metrics Metrics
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
	var newCooldown, classChangedAt *time.Time
	if state.KnownClass != "" && state.KnownClass != inst.Class && !locked && inst.Status == "available" {
		e.Audit.ManualChange(ctx, p, state.KnownClass, inst.Class)
		if c := now.Add(time.Duration(p.CooldownMinutes) * time.Minute); c.After(cooldown) {
			cooldown, newCooldown = c, &c
		}
		classChangedAt = &now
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
	capacity, updated, err := e.syncThresholds(ctx, p, inst, states)
	if err != nil {
		return fail("sync_thresholds", err, nil)
	}

	var peakCheck *store.PeakCheck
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
		if p.ScaleDown != nil && p.ScaleDown.PeakHours != nil && len(in.ScaleUp) == 0 {
			var res peak.Result
			res, peakCheck, err = e.checkPeak(ctx, p, inst, state, capacity, now, classChangedAt)
			if err != nil {
				return fail("peak_hours", err, nil)
			}
			if res.OK {
				in.PeakScaleDown = res.Reason
			} else {
				in.PeakNotMet = res.Reason
			}
		}
		if in.MaintenanceWindow = inst.MaintenanceWindow; len(in.ScaleDown) > 0 || in.PeakScaleDown != "" {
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
	if in.PeakScaleDown != "" && d.BlockReason == decision.BlockOutsideWindow &&
		(state.LastOutcome != string(d.Outcome) || state.LastAction != string(d.Action)) {
		e.notifyPlanned(ctx, p, d, capacity.TargetClass, inst.MaintenanceWindow, now)
	}

	err = e.Store.RecordEvaluation(ctx, id, store.Evaluation{
		At:             now,
		KnownClass:     inst.Class,
		Outcome:        outcome,
		Action:         string(d.Action),
		TargetClass:    d.TargetClass,
		Reason:         d.Reason,
		CooldownUntil:  newCooldown,
		ClassChangedAt: classChangedAt,
		Peak:           peakCheck,
	})
	if err != nil {
		return fail("record_evaluation", fmt.Errorf("decision %s: %w", d.Outcome, err), &d)
	}
	return outcome
}

// syncThresholds sets the thresholds of the alarms that depend on the
// instance (memory, connections, IOPS, free memory of the scale down target)
// for its current class and storage. It returns the capacity they were
// computed from and the updated alarms.
func (e *Evaluator) syncThresholds(ctx context.Context, p policy.Policy, inst rdsx.Instance, states map[string]alarms.Alarm) (alarms.Capacity, []string, error) {
	var c alarms.Capacity
	cls, err := classes.Parse(inst.Class)
	if err != nil {
		return c, nil, nil // the precheck reports unsupported classes
	}
	spec, err := cls.Spec()
	if err != nil {
		return c, nil, nil
	}
	c = alarms.Capacity{MemoryBytes: spec.MemoryBytes(), MaxConnections: p.MaxConnections}
	if c.MaxConnections == 0 && p.UsesConnections() {
		if c.MaxConnections, err = e.RDS.MaxConnections(ctx, inst, spec.MemoryBytes(), spec.VCPU); err != nil {
			return c, nil, err
		}
	}
	if p.ScaleDown != nil && p.ScaleDown.IOPS != nil {
		if c.IOPS, err = rdsx.BaselineIOPS(inst); err != nil {
			return c, nil, err
		}
	}
	if p.ScaleDown != nil {
		// The same choice as decision.Evaluate, so the rules are about the
		// class the instance would actually go to.
		orderable, err := e.RDS.Orderable(ctx, inst)
		if err != nil {
			return c, nil, err
		}
		target, ok := classes.Step(cls, -1, func(t classes.Class) bool { return p.Allows(t) && orderable[t.String()] })
		if ok {
			ts, err := target.Spec()
			if err != nil {
				return c, nil, err
			}
			c.TargetClass, c.TargetMemoryBytes = target.String(), ts.MemoryBytes()
		}
	}

	var updated []string
	for _, r := range alarms.Rules(e.AlarmPrefix, p) {
		if !r.ClassRelative() {
			continue
		}
		a, ok := states[r.Name]
		if !ok {
			return c, nil, fmt.Errorf("alarm %s not found (was the policy applied with Terraform?)", r.Name)
		}
		want := r.Threshold(c)
		if alarms.SameThreshold(a.Threshold, want) {
			continue
		}
		if err := e.Alarms.SetThreshold(ctx, a, want); err != nil {
			return c, nil, err
		}
		e.Audit.ThresholdUpdated(ctx, p.DBInstanceID, r.Name, inst.Class, a.Threshold, want)
		updated = append(updated, strings.TrimPrefix(r.Name, alarms.Name(e.AlarmPrefix, p.DBInstanceID, "")))
	}
	return c, updated, nil
}

// checkPeak checks the scale down rules over the peak hours. The result is
// kept in the state and reused until a new peak period ends or the class or
// the rules change, so CloudWatch is read about once a day. It returns the
// check to record, nil when reused.
func (e *Evaluator) checkPeak(ctx context.Context, p policy.Policy, inst rdsx.Instance, state store.State,
	c alarms.Capacity, now time.Time, classChangedAt *time.Time) (peak.Result, *store.PeakCheck, error) {
	h := *p.ScaleDown.PeakHours
	periods, err := peak.Periods(h, now)
	if err != nil {
		return peak.Result{}, nil, err
	}
	if len(periods) == 0 {
		return peak.Result{Reason: fmt.Sprintf("no completed peak period in the last %d days", h.LookbackDays)}, nil, nil
	}
	through := periods[len(periods)-1].End

	rules := alarms.DownRules(e.AlarmPrefix, p)
	thresholds := map[string]float64{}
	var metrics []string
	for _, r := range rules {
		thresholds[r.Metric] = r.Threshold(c)
		metrics = append(metrics, r.Metric)
	}
	rulesJSON, _ := json.Marshal(p.ScaleDown)
	key := fmt.Sprintf("%s|%s|%v|backup %s", inst.Class, rulesJSON, thresholds, inst.BackupWindow)
	if state.PeakKey == key && state.PeakThrough.Equal(through) {
		return peak.Result{OK: state.PeakOK, Reason: state.PeakReason}, nil, nil
	}

	// Every evaluated period must have run on the current class: after a
	// change the old class measurements say nothing about the new one.
	since := state.LastScalingAt
	for _, t := range []time.Time{state.ClassChangedAt, ptrTime(classChangedAt)} {
		if t.After(since) {
			since = t
		}
	}
	var res peak.Result
	switch {
	case c.TargetClass == "":
		res.Reason = "no smaller allowed class to scale down to"
	case periods[0].Start.Before(since):
		res.Reason = fmt.Sprintf("%s runs only since %s and every peak period of the last %d days must run on it",
			inst.Class, since.In(periods[0].Start.Location()).Format("2006-01-02 15:04 MST"), h.LookbackDays)
	default:
		if e.Metrics == nil {
			return peak.Result{}, nil, errors.New("peak hours need the CloudWatch metrics reader")
		}
		// Starts are seen in the CPU points, fetched from before the first
		// period so a start right at its beginning is seen too.
		warmup, from := h.Warmup(), periods[0].Start
		if warmup > 0 {
			from = from.Add(-warmup - peak.StartGap)
			metrics = append(metrics, alarms.CPU)
		}
		slices.Sort(metrics)
		data, err := e.Metrics.Fetch(ctx, p.DBInstanceID, slices.Compact(metrics), from, through)
		if err != nil {
			return peak.Result{}, nil, err
		}
		ignored := peak.Warmups(data[alarms.CPU], from, warmup)
		if !h.IncludeBackupWindow {
			backups, err := peak.BackupWindows(inst.BackupWindow, periods)
			if err != nil {
				return peak.Result{}, nil, err
			}
			ignored = append(ignored, backups...)
		}
		res = peak.Check(rules, thresholds, periods, data, ignored)
	}
	return res, &store.PeakCheck{Key: key, Through: through, OK: res.OK, Reason: res.Reason}, nil
}

func ptrTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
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

// notifyPlanned announces, once, a scale down that the peak hours allow and
// that waits for the maintenance window.
func (e *Evaluator) notifyPlanned(ctx context.Context, p policy.Policy, d decision.Decision, target, mw string, now time.Time) {
	if e.Notify == nil {
		return
	}
	when := mw
	if w, err := window.Parse(mw); err == nil {
		loc, _ := time.LoadLocation(p.ScaleDown.PeakHours.Timezone)
		when = w.Next(now).In(loc).Format("2006-01-02 15:04 MST")
	}
	title, summary := fmt.Sprintf("RDS Scale down previsto: %s", d.DBInstanceID),
		"O banco atendeu às regras de descida em todo o horário de pico. A troca será feita na próxima janela de manutenção, se nada mudar até lá."
	if d.Mode != policy.ModeAutomatic {
		title, summary = "SIMULAÇÃO – "+title, "Apenas simulação: na janela de manutenção a troca será só registrada, não aplicada."
	}
	err := e.Notify.Notify(ctx, notify.Message{
		Level: notify.LevelInfo, Title: title, Summary: summary,
		Facts: []notify.Fact{
			{Title: "Instância", Value: d.DBInstanceID},
			{Title: "Classe", Value: d.CurrentClass + " → " + target},
			{Title: "Janela", Value: when},
			{Title: "Motivo", Value: p.ScaleDown.PeakHours.Start + "–" + p.ScaleDown.PeakHours.End + " (" + p.ScaleDown.PeakHours.Timezone + "): " + d.Reason},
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
