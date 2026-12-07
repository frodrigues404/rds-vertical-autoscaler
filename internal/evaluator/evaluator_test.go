package evaluator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"rds-scheduler/internal/alarms"
	"rds-scheduler/internal/audit"
	"rds-scheduler/internal/decision"
	"rds-scheduler/internal/notify"
	"rds-scheduler/internal/peak"
	"rds-scheduler/internal/policy"
	"rds-scheduler/internal/rdsx"
	"rds-scheduler/internal/store"
)

var now = time.Date(2026, 10, 27, 20, 0, 30, 0, time.UTC)

const (
	cpuUp   = "rds-scheduler-my-database-up-cpu-85pct-20m"
	memUp   = "rds-scheduler-my-database-up-memory-85pct-20m"
	scaleUp = "rds-scheduler-my-database-scale-up"
	cpuDown = "rds-scheduler-my-database-down-cpu"
	down    = "rds-scheduler-my-database-scale-down"
	gib     = 1 << 30
)

type fakeStore struct {
	items []store.PolicyItem
	state store.State
	lock  *store.Lock

	mu       sync.Mutex
	recorded map[string]store.Evaluation
}

func (f *fakeStore) Policies(context.Context) ([]store.PolicyItem, error) { return f.items, nil }
func (f *fakeStore) Instance(context.Context, string) (store.State, *store.Lock, error) {
	return f.state, f.lock, nil
}
func (f *fakeStore) RecordEvaluation(_ context.Context, id string, ev store.Evaluation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recorded == nil {
		f.recorded = map[string]store.Evaluation{}
	}
	f.recorded[id] = ev
	return nil
}

type fakeRDS struct {
	inst    rdsx.Instance
	maxConn float64
}

func (f fakeRDS) Describe(_ context.Context, id string) (rdsx.Instance, error) {
	i := f.inst
	i.ID = id
	return i, nil
}
func (f fakeRDS) Orderable(context.Context, rdsx.Instance) (map[string]bool, error) {
	return map[string]bool{"db.t3.micro": true, "db.t3.small": true, "db.t3.medium": true}, nil
}
func (f fakeRDS) MaxConnections(context.Context, rdsx.Instance, float64, int) (float64, error) {
	return f.maxConn, nil
}

type fakeAlarms struct {
	states map[string]alarms.Alarm
	err    error
	set    map[string]float64
}

func (f *fakeAlarms) States(context.Context) (map[string]alarms.Alarm, error) { return f.states, f.err }
func (f *fakeAlarms) SetThreshold(_ context.Context, a alarms.Alarm, v float64) error {
	if f.set == nil {
		f.set = map[string]float64{}
	}
	f.set[a.Name] = v
	return nil
}

// setState sets the state of an alarm, keeping its threshold.
func (f *fakeAlarms) setState(name, state string) {
	a := f.states[name]
	a.Name, a.State, a.UpdatedAt = name, state, now.Add(-time.Minute)
	f.states[name] = a
}

type fakeStarter struct{ started []decision.Decision }

func (f *fakeStarter) Start(_ context.Context, d decision.Decision, _ time.Time) (string, error) {
	f.started = append(f.started, d)
	return "arn:aws:states:exec", nil
}

func testPolicy(mode policy.Mode) policy.Policy {
	return policy.Policy{
		DBInstanceID: "my-database", Enabled: true, Mode: mode,
		BaselineClass: "db.t3.small", MaxStepsUp: 2, MaxStepsDown: 2,
		ApplyImmediately: true, CooldownMinutes: 60,
		ScaleUp: policy.ScaleUp{
			CPU:    []policy.Rule{{AbovePct: 85, Minutes: 20}},
			Memory: []policy.Rule{{AbovePct: 85, Minutes: 20}},
		},
		ScaleDown: &policy.ScaleDown{CPU: &policy.Rule{BelowPct: 30, Minutes: 120}},
	}
}

// alarmStates returns every alarm of p in OK, with thresholds already set
// for a db.t3.small (2 GiB), and the CPU scale up rule in cpuState.
func alarmStates(p policy.Policy, cpuState string) *fakeAlarms {
	f := &fakeAlarms{states: map[string]alarms.Alarm{}}
	for _, r := range alarms.Rules("rds-scheduler", p) {
		f.states[r.Name] = alarms.Alarm{Name: r.Name, State: "OK", Threshold: r.Threshold(alarms.Capacity{MemoryBytes: 2 * gib, MaxConnections: 200, TargetMemoryBytes: 1 * gib, IOPS: 3000})}
	}
	f.setState(scaleUp, cpuState)
	f.setState(cpuUp, cpuState)
	f.setState(down, "OK")
	return f
}

func setup(p policy.Policy, cpuState string) (*Evaluator, *fakeStore, *bytes.Buffer) {
	var buf bytes.Buffer
	st := &fakeStore{items: []store.PolicyItem{{ID: p.DBInstanceID, Policy: p}}}
	ev := &Evaluator{
		Store: st,
		RDS: fakeRDS{inst: rdsx.Instance{
			Instance:          decision.Instance{Class: "db.t3.small", Status: "available", MultiAZ: true},
			MaintenanceWindow: "sun:05:00-sun:05:30",
		}},
		Alarms: alarmStates(p, cpuState),
		Audit:  audit.New(audit.NewLogger(&buf)),
		Now:    func() time.Time { return now },
		Config: Config{AlarmPrefix: "rds-scheduler", Concurrency: 2},
	}
	return ev, st, &buf
}

func events(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func TestSimulationIsLoggedAndRecorded(t *testing.T) {
	ev, st, buf := setup(testPolicy(policy.ModeSimulation), "ALARM")
	s, err := ev.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Outcomes["simulated"] != 1 {
		t.Fatalf("summary = %+v", s)
	}
	e := events(t, buf)[0]
	if e["event"] != "simulation" || e["target_class"] != "db.t3.medium" || e["policy"] == nil {
		t.Errorf("unexpected audit event: %v", e)
	}
	if trig, _ := e["triggers"].([]any); len(trig) != 1 || trig[0] != cpuUp {
		t.Errorf("triggers = %v", e["triggers"])
	}
	if r := st.recorded["my-database"]; r.Outcome != "simulated" || r.KnownClass != "db.t3.small" {
		t.Errorf("recorded = %+v", r)
	}
}

func TestNoAlarmNoChange(t *testing.T) {
	ev, _, _ := setup(testPolicy(policy.ModeAutomatic), "OK")
	starter := &fakeStarter{}
	ev.Starter = starter
	if s, _ := ev.Run(context.Background()); s.Outcomes["no_change"] != 1 || len(starter.started) != 0 {
		t.Errorf("summary = %+v", s)
	}
}

func TestForceSimulationOverridesAutomatic(t *testing.T) {
	ev, _, _ := setup(testPolicy(policy.ModeAutomatic), "ALARM")
	starter := &fakeStarter{}
	ev.Starter = starter
	ev.ForceSimulation = true
	s, _ := ev.Run(context.Background())
	if s.Outcomes["simulated"] != 1 || len(starter.started) != 0 {
		t.Errorf("summary = %+v, started = %d", s, len(starter.started))
	}
}

func TestAutomaticStartsWorkflow(t *testing.T) {
	ev, _, buf := setup(testPolicy(policy.ModeAutomatic), "ALARM")
	starter := &fakeStarter{}
	ev.Starter = starter
	s, _ := ev.Run(context.Background())
	if s.Outcomes["scale_requested"] != 1 || len(starter.started) != 1 {
		t.Fatalf("summary = %+v", s)
	}
	if e := events(t, buf)[0]; e["execution_arn"] != "arn:aws:states:exec" {
		t.Errorf("event = %v", e)
	}
}

func TestAutomaticWithoutWorkflowIsAnError(t *testing.T) {
	ev, st, buf := setup(testPolicy(policy.ModeAutomatic), "ALARM")
	s, _ := ev.Run(context.Background())
	if s.Outcomes["error"] != 1 {
		t.Fatalf("summary = %+v", s)
	}
	if e := events(t, buf)[0]; e["event"] != "error" || e["stage"] != "start_scaling" {
		t.Errorf("event = %v", e)
	}
	if st.recorded["my-database"].Outcome != "error" {
		t.Errorf("recorded = %+v", st.recorded["my-database"])
	}
}

func TestMissingAlarmIsAnError(t *testing.T) {
	ev, _, buf := setup(testPolicy(policy.ModeAutomatic), "OK")
	delete(ev.Alarms.(*fakeAlarms).states, cpuDown)
	s, _ := ev.Run(context.Background())
	if s.Outcomes["error"] != 1 {
		t.Fatalf("summary = %+v", s)
	}
	if e := events(t, buf)[0]; e["stage"] != "alarms" || !strings.Contains(e["error"].(string), "down-cpu") {
		t.Errorf("event = %v", e)
	}
}

func TestThresholdsFollowTheClass(t *testing.T) {
	ev, st, buf := setup(testPolicy(policy.ModeAutomatic), "ALARM")
	fa := ev.Alarms.(*fakeAlarms)
	a := fa.states[memUp]
	a.Threshold = 0 // as created by Terraform
	fa.states[memUp] = a
	starter := &fakeStarter{}
	ev.Starter = starter

	s, _ := ev.Run(context.Background())
	if want := 0.15 * 2 * gib; !alarms.SameThreshold(fa.set[memUp], want) || len(fa.set) != 1 {
		t.Fatalf("set = %v, want %s = %v", fa.set, memUp, want)
	}
	// The states are stale: nothing is decided in this run.
	if s.Outcomes["no_change"] != 1 || len(starter.started) != 0 {
		t.Fatalf("summary = %+v", s)
	}
	if e := events(t, buf)[0]; e["event"] != "alarm_threshold_updated" || e["alarm"] != memUp {
		t.Errorf("event = %v", e)
	}
	if r := st.recorded["my-database"]; !strings.Contains(r.Reason, "up-memory-85pct-20m") {
		t.Errorf("reason = %q", r.Reason)
	}
}

func TestConnectionLimitFromParameterGroup(t *testing.T) {
	p := testPolicy(policy.ModeAutomatic)
	p.ScaleUp.Connections = []policy.Rule{{AbovePct: 95, Minutes: 10}}
	ev, _, _ := setup(p, "OK")
	ev.RDS = fakeRDS{inst: rdsx.Instance{Instance: decision.Instance{Class: "db.t3.small", Status: "available"}}, maxConn: 300}
	ev.Run(context.Background())
	if got := ev.Alarms.(*fakeAlarms).set["rds-scheduler-my-database-up-connections-95pct-10m"]; got != 285 {
		t.Fatalf("connections threshold = %v, want 285", got)
	}

	// The policy value wins over the parameter group.
	p.MaxConnections = 100
	ev, _, _ = setup(p, "OK")
	ev.Run(context.Background())
	if got := ev.Alarms.(*fakeAlarms).set["rds-scheduler-my-database-up-connections-95pct-10m"]; got != 95 {
		t.Fatalf("connections threshold = %v, want 95", got)
	}
}

func TestScaleDownOnlyInMaintenanceWindow(t *testing.T) {
	ev, st, _ := setup(testPolicy(policy.ModeAutomatic), "OK")
	fa := ev.Alarms.(*fakeAlarms)
	fa.setState(cpuDown, "ALARM")
	fa.setState(down, "ALARM")
	starter := &fakeStarter{}
	ev.Starter = starter

	// now is a Tuesday; the window is on Sunday.
	if s, _ := ev.Run(context.Background()); s.Outcomes["blocked"] != 1 || len(starter.started) != 0 {
		t.Fatalf("outside window: %+v", s)
	}
	if r := st.recorded["my-database"]; r.Action != "scale_down" || !strings.Contains(r.Reason, "maintenance window") {
		t.Fatalf("recorded = %+v", r)
	}

	ev.RDS = fakeRDS{inst: rdsx.Instance{
		Instance:          decision.Instance{Class: "db.t3.small", Status: "available"},
		MaintenanceWindow: "tue:19:45-tue:20:15",
	}}
	if s, _ := ev.Run(context.Background()); s.Outcomes["scale_requested"] != 1 || starter.started[0].TargetClass != "db.t3.micro" {
		t.Fatalf("inside window: %+v %+v", s, starter.started)
	}
}

func TestAlarmReadFailureFailsTheCycle(t *testing.T) {
	ev, _, _ := setup(testPolicy(policy.ModeAutomatic), "ALARM")
	ev.Alarms = &fakeAlarms{err: errors.New("throttled")}
	if _, err := ev.Run(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestLockSkipsAlarms(t *testing.T) {
	ev, st, _ := setup(testPolicy(policy.ModeSimulation), "ALARM")
	st.lock = &store.Lock{Owner: "manual:alice", ExpiresAt: now.Add(time.Hour).Unix()}
	if s, _ := ev.Run(context.Background()); s.Outcomes["blocked"] != 1 {
		t.Errorf("summary = %+v", s)
	}
}

func TestManualChangeStartsCooldown(t *testing.T) {
	ev, st, buf := setup(testPolicy(policy.ModeSimulation), "ALARM")
	st.state = store.State{KnownClass: "db.t3.micro"}
	s, _ := ev.Run(context.Background())
	if s.Outcomes["blocked"] != 1 {
		t.Fatalf("summary = %+v", s)
	}
	es := events(t, buf)
	if es[0]["event"] != "manual_change_detected" || es[1]["block_reason"] != "cooldown" {
		t.Errorf("events = %v", es)
	}
	r := st.recorded["my-database"]
	if r.CooldownUntil == nil || !r.CooldownUntil.Equal(now.Add(time.Hour)) {
		t.Errorf("cooldown = %v", r.CooldownUntil)
	}
}

func TestInvalidPolicyDoesNotStopOthers(t *testing.T) {
	ev, st, _ := setup(testPolicy(policy.ModeSimulation), "OK")
	st.items = append(st.items, store.PolicyItem{ID: "broken", Err: errors.New("bad document")})
	s, err := ev.Run(context.Background())
	if err != nil || s.Evaluated != 2 || s.Outcomes["error"] != 1 || s.Outcomes["no_change"] != 1 {
		t.Errorf("summary = %+v, err = %v", s, err)
	}
}

type fakeNotifier struct{ sent []notify.Message }

func (f *fakeNotifier) Notify(_ context.Context, m notify.Message) error {
	f.sent = append(f.sent, m)
	return nil
}

func TestSimulationIsNotifiedOnce(t *testing.T) {
	ev, st, _ := setup(testPolicy(policy.ModeSimulation), "ALARM")
	n := &fakeNotifier{}
	ev.Notify = n

	if _, err := ev.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(n.sent) != 1 {
		t.Fatalf("sent %d notifications, want 1", len(n.sent))
	}
	m := n.sent[0]
	if m.Level != notify.LevelSimulation || !strings.Contains(m.Title, "SIMULAÇÃO") || !strings.Contains(m.Summary, "NÃO foi alterada") {
		t.Fatalf("message = %+v", m)
	}

	// Still in ALARM on the next run: no new notification.
	rec := st.recorded["my-database"]
	st.state = store.State{KnownClass: rec.KnownClass, LastOutcome: rec.Outcome, LastAction: rec.Action, LastTargetClass: rec.TargetClass}
	if _, err := ev.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(n.sent) != 1 {
		t.Fatalf("sent %d notifications after a repeated simulation, want 1", len(n.sent))
	}

	// The condition cleared and came back: notified again.
	st.state.LastOutcome = string(decision.OutcomeNoChange)
	if _, err := ev.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(n.sent) != 2 {
		t.Fatalf("sent %d notifications after a new simulation, want 2", len(n.sent))
	}
}

func TestAutomaticDoesNotNotifySimulation(t *testing.T) {
	ev, _, _ := setup(testPolicy(policy.ModeAutomatic), "ALARM")
	ev.Starter = &fakeStarter{}
	n := &fakeNotifier{}
	ev.Notify = n
	if _, err := ev.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(n.sent) != 0 {
		t.Fatalf("sent %v", n.sent)
	}
}

func TestScaleDownPreconditionThresholds(t *testing.T) {
	p := testPolicy(policy.ModeAutomatic)
	p.ScaleDown.Swap = &policy.Rule{Minutes: 120}
	p.ScaleDown.IOPS = &policy.Rule{BelowPct: 50, Minutes: 120}
	p.ScaleDown.FreeMemory = &policy.Rule{AbovePct: 25, Minutes: 120}
	const (
		iopsDown = "rds-scheduler-my-database-down-iops"
		freeDown = "rds-scheduler-my-database-down-free-memory"
		swapDown = "rds-scheduler-my-database-down-swap"
	)
	ev, _, _ := setup(p, "OK")
	ev.RDS = fakeRDS{inst: rdsx.Instance{
		Instance:    decision.Instance{Class: "db.t3.medium", Status: "available"},
		StorageType: "gp2", AllocatedStorage: 100,
	}}
	ev.Run(context.Background())
	set := ev.Alarms.(*fakeAlarms).set
	// gp2 100 GiB = 300 IOPS; a db.t3.medium (4 GiB) scales down to a db.t3.small (2 GiB).
	if set[iopsDown] != 150 || !alarms.SameThreshold(set[freeDown], 0.5*gib) {
		t.Fatalf("set = %v", set)
	}
	if _, ok := set[swapDown]; ok {
		t.Error("the swap threshold is fixed by Terraform")
	}

	// At the smallest allowed class there is no target: the rule never breaches.
	ev, _, _ = setup(p, "OK")
	ev.RDS = fakeRDS{inst: rdsx.Instance{
		Instance:    decision.Instance{Class: "db.t3.micro", Status: "available"},
		StorageType: "gp3", AllocatedStorage: 20, IOPS: 3000,
	}}
	ev.Run(context.Background())
	if got := ev.Alarms.(*fakeAlarms).set[freeDown]; got != alarms.NeverBreaches {
		t.Fatalf("free memory threshold at the minimum = %v", got)
	}
}

type fakeMetrics struct {
	calls int
	value map[string]float64
}

func (f *fakeMetrics) Fetch(_ context.Context, _ string, metrics []string, start, end time.Time) (map[string][]peak.Point, error) {
	f.calls++
	out := map[string][]peak.Point{}
	for _, m := range metrics {
		for at := start; at.Before(end); at = at.Add(peak.Step) {
			out[m] = append(out[m], peak.Point{At: at, Value: f.value[m]})
		}
	}
	return out, nil
}

// peakSetup evaluates a db.t3.small with peak hours 02:00-16:00 in São Paulo;
// now is Tuesday 17:00 there, after the peak of the day.
func peakSetup(t *testing.T, mw string) (*Evaluator, *fakeStore, *fakeMetrics, *fakeNotifier) {
	t.Helper()
	p := testPolicy(policy.ModeAutomatic)
	p.ScaleDown = &policy.ScaleDown{
		CPU:        &policy.Rule{BelowPct: 30},
		Swap:       &policy.Rule{MaxMB: 64},
		FreeMemory: &policy.Rule{AbovePct: 25},
		PeakHours: &policy.PeakHours{Start: "02:00", End: "16:00", Timezone: "America/Sao_Paulo",
			Days: policy.DefaultPeakDays, LookbackDays: 7},
	}
	ev, st, _ := setup(p, "OK")
	ev.RDS = fakeRDS{inst: rdsx.Instance{
		Instance:          decision.Instance{Class: "db.t3.small", Status: "available"},
		MaintenanceWindow: mw,
	}}
	m := &fakeMetrics{value: map[string]float64{alarms.CPU: 12, alarms.Swap: 8 << 20, alarms.FreeMemory: 0.9 * gib}}
	n := &fakeNotifier{}
	ev.Metrics, ev.Notify, ev.Starter = m, n, &fakeStarter{}
	return ev, st, m, n
}

// remember copies what the evaluator recorded into the state it reads next.
func remember(st *fakeStore) {
	r := st.recorded["my-database"]
	st.state.KnownClass, st.state.LastOutcome, st.state.LastAction = r.KnownClass, r.Outcome, r.Action
	if pc := r.Peak; pc != nil {
		st.state.PeakKey, st.state.PeakThrough, st.state.PeakOK, st.state.PeakReason = pc.Key, pc.Through, pc.OK, pc.Reason
	}
}

func TestPeakHoursPlansScaleDownForTheWindow(t *testing.T) {
	ev, st, m, n := peakSetup(t, "sun:05:00-sun:05:30")

	// Outside the window: blocked, announced once, CloudWatch read once.
	for range 3 {
		if s, _ := ev.Run(context.Background()); s.Outcomes["blocked"] != 1 {
			t.Fatalf("summary = %+v, recorded = %+v", s, st.recorded)
		}
		remember(st)
	}
	r := st.recorded["my-database"]
	if r.Action != "scale_down" || !strings.Contains(r.Reason, "met in all 5 peak periods") {
		t.Fatalf("recorded = %+v", r)
	}
	if m.calls != 1 {
		t.Errorf("metrics read %d times, want 1 (cached in the state)", m.calls)
	}
	if len(n.sent) != 1 || !strings.Contains(n.sent[0].Title, "previsto") {
		t.Fatalf("notifications = %+v", n.sent)
	}
	if f := n.sent[0].Facts; f[1].Value != "db.t3.small → db.t3.micro" || f[2].Value != "2026-11-01 02:00 -03" {
		t.Errorf("facts = %+v", f)
	}

	// Inside the window it scales down.
	ev.RDS = fakeRDS{inst: rdsx.Instance{
		Instance:          decision.Instance{Class: "db.t3.small", Status: "available"},
		MaintenanceWindow: "tue:19:45-tue:20:15",
	}}
	if s, _ := ev.Run(context.Background()); s.Outcomes["scale_requested"] != 1 {
		t.Fatalf("in window: %+v", s)
	}
	if d := ev.Starter.(*fakeStarter).started[0]; d.TargetClass != "db.t3.micro" || d.Triggers[0] != "peak_hours" {
		t.Fatalf("started = %+v", d)
	}
}

func TestPeakHoursRulesNotMet(t *testing.T) {
	ev, st, m, n := peakSetup(t, "tue:19:45-tue:20:15")
	m.value[alarms.CPU] = 45
	if s, _ := ev.Run(context.Background()); s.Outcomes["no_change"] != 1 {
		t.Fatalf("summary = %+v", s)
	}
	if r := st.recorded["my-database"]; !strings.Contains(r.Reason, "not met in the peak hours: CPU was 45.0%") {
		t.Fatalf("reason = %q", r.Reason)
	}
	if len(n.sent) != 0 {
		t.Errorf("notifications = %+v", n.sent)
	}
}

func TestPeakHoursNeedTheWholeLookbackOnTheCurrentClass(t *testing.T) {
	ev, st, m, _ := peakSetup(t, "tue:19:45-tue:20:15")
	st.state.LastScalingAt = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	if s, _ := ev.Run(context.Background()); s.Outcomes["no_change"] != 1 || m.calls != 0 {
		t.Fatalf("summary = %+v, metric calls = %d", s, m.calls)
	}
	if r := st.recorded["my-database"]; !strings.Contains(r.Reason, "db.t3.small runs only since 2026-10-25 09:00 -03") {
		t.Fatalf("reason = %q", r.Reason)
	}
}
