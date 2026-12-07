package workflow

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"rds-scheduler/internal/audit"
	"rds-scheduler/internal/decision"
	"rds-scheduler/internal/notify"
	"rds-scheduler/internal/policy"
	"rds-scheduler/internal/rdsx"
	"rds-scheduler/internal/store"
)

var now = time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)

type fakeStore struct {
	policy   policy.Policy
	lock     *store.Lock
	started  []string
	results  []store.ScalingResult
	lockErr  error
	released []string
}

func (f *fakeStore) Policy(context.Context, string) (policy.Policy, error) { return f.policy, nil }
func (f *fakeStore) AcquireLock(_ context.Context, _, owner, reason string, ttl time.Duration, at time.Time) (store.Lock, error) {
	if f.lockErr != nil {
		return store.Lock{}, f.lockErr
	}
	f.lock = &store.Lock{Owner: owner, Reason: reason, ExpiresAt: at.Add(ttl).Unix()}
	return *f.lock, nil
}
func (f *fakeStore) ReleaseLock(_ context.Context, _, owner string) error {
	f.released = append(f.released, owner)
	f.lock = nil
	return nil
}
func (f *fakeStore) RecordScalingStarted(_ context.Context, _, execution, _, to string, _ time.Time) error {
	f.started = append(f.started, execution+"->"+to)
	return nil
}
func (f *fakeStore) RecordScalingResult(_ context.Context, _ string, r store.ScalingResult) error {
	f.results = append(f.results, r)
	return nil
}

type fakeRDS struct {
	inst      rdsx.Instance
	describeE error
	modified  []string
	modifyErr error
}

func (f *fakeRDS) Describe(context.Context, string) (rdsx.Instance, error) {
	return f.inst, f.describeE
}
func (f *fakeRDS) Orderable(context.Context, rdsx.Instance) (map[string]bool, error) {
	return map[string]bool{"db.t3.micro": true, "db.t3.small": true, "db.t3.medium": true}, nil
}
func (f *fakeRDS) ModifyClass(_ context.Context, _, class string) error {
	if f.modifyErr != nil {
		return f.modifyErr
	}
	f.modified = append(f.modified, class)
	return nil
}

func automaticPolicy() policy.Policy {
	return policy.Policy{
		DBInstanceID: "my-database", Enabled: true, Mode: policy.ModeAutomatic, ApplyImmediately: true,
		BaselineClass: "db.t3.micro", MaxStepsUp: 2, MaxStepsDown: 2, CooldownMinutes: 30,
	}
}

type fakeNotifier struct{ sent []notify.Message }

func (f *fakeNotifier) Notify(_ context.Context, m notify.Message) error {
	f.sent = append(f.sent, m)
	return nil
}

func setup() (*Handler, *fakeStore, *fakeRDS, *bytes.Buffer) {
	var buf bytes.Buffer
	st := &fakeStore{policy: automaticPolicy()}
	r := &fakeRDS{inst: rdsx.Instance{Instance: decision.Instance{ID: "my-database", Class: "db.t3.micro", Status: "available", MultiAZ: true}}}
	h := &Handler{
		Store: st, RDS: r, Audit: audit.New(audit.NewLogger(&buf)), Now: func() time.Time { return now },
		Config: Config{
			AllowedInstances: map[string]bool{"my-database": true},
			LockTTL:          3 * time.Hour, StuckLockTTL: 12 * time.Hour, DefaultCooldown: time.Hour,
			ConflictCooldown: 24 * time.Hour,
		},
	}
	return h, st, r, &buf
}

func job() Job {
	return Job{Decision: decision.Decision{
		DBInstanceID: "my-database", Mode: policy.ModeAutomatic, Action: decision.ActionScaleUp,
		Outcome: decision.OutcomeScaleRequested, CurrentClass: "db.t3.micro", TargetClass: "db.t3.small",
	}}
}

func run(t *testing.T, h *Handler, action string, j Job) Job {
	t.Helper()
	out, err := h.Execute(context.Background(), Request{Action: action, Execution: "arn:exec-1", Job: j})
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	return out
}

func TestHappyPath(t *testing.T) {
	h, st, r, buf := setup()

	j := run(t, h, "acquire", job())
	if st.lock == nil || st.lock.Owner != "arn:exec-1" || j.Execution != "arn:exec-1" {
		t.Fatalf("lock = %+v, job = %+v", st.lock, j)
	}
	j = run(t, h, "prepare", j)
	if j.TargetClass != "db.t3.small" {
		t.Fatalf("target = %q", j.TargetClass)
	}
	j = run(t, h, "modify", j)
	if len(r.modified) != 1 || r.modified[0] != "db.t3.small" || len(st.started) != 1 {
		t.Fatalf("modified = %v, started = %v", r.modified, st.started)
	}

	// Still changing.
	r.inst.Status = "modifying"
	j, _ = h.Check(context.Background(), j)
	if j.Done || j.Attempt != 1 {
		t.Fatalf("check while modifying: %+v", j)
	}
	// Applied.
	r.inst.Status, r.inst.Class = "available", "db.t3.small"
	j, _ = h.Check(context.Background(), j)
	if !j.Done || j.Attempt != 2 {
		t.Fatalf("check when done: %+v", j)
	}

	run(t, h, "finalize", j)
	res := st.results[0]
	if res.Result != ResultSucceeded || res.Class != "db.t3.small" || !res.CooldownUntil.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("result = %+v", res)
	}
	if st.lock != nil || len(st.released) != 1 {
		t.Fatalf("lock not released: %+v", st.lock)
	}
	if !strings.Contains(buf.String(), `"event":"scaling_completed"`) {
		t.Errorf("missing scaling_completed event: %s", buf.String())
	}
}

func TestAcquireBlockedByManualLock(t *testing.T) {
	h, st, _, buf := setup()
	st.lockErr = &store.LockedError{Lock: store.Lock{Owner: "manual:ana", Reason: "patch"}}
	_, err := h.Execute(context.Background(), Request{Action: "acquire", Execution: "arn:exec-1", Job: job()})
	var locked *store.LockedError
	if !errors.As(err, &locked) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(buf.String(), `"block_reason":"locked"`) {
		t.Errorf("missing block event: %s", buf.String())
	}
}

func TestPrepareRefuses(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Handler, *fakeStore, *fakeRDS)
		want   string
	}{
		{"kill switch", func(h *Handler, _ *fakeStore, _ *fakeRDS) { h.ForceSimulation = true }, "FORCE_SIMULATION"},
		{"instance not allowed", func(h *Handler, _ *fakeStore, _ *fakeRDS) { h.AllowedInstances = map[string]bool{"other": true} }, "ALLOWED_DB_INSTANCES"},
		{"policy back to simulation", func(_ *Handler, s *fakeStore, _ *fakeRDS) { s.policy.Mode = policy.ModeSimulation }, "mode"},
		{"not authorized", func(_ *Handler, s *fakeStore, _ *fakeRDS) { s.policy.ApplyImmediately = false }, "apply_immediately"},
		{"manual change meanwhile", func(_ *Handler, _ *fakeStore, r *fakeRDS) { r.inst.Class = "db.t3.medium" }, "class changed"},
		{"pending modification", func(_ *Handler, _ *fakeStore, r *fakeRDS) { r.inst.PendingModifications = true }, "pending"},
		{"max lowered", func(_ *Handler, s *fakeStore, _ *fakeRDS) { s.policy.MaxStepsUp = 0 }, "no longer the next"},
		{"single-az scale up", func(_ *Handler, _ *fakeStore, r *fakeRDS) { r.inst.MultiAZ = false }, "Single-AZ"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, st, r, _ := setup()
			tt.mutate(h, st, r)
			_, err := h.Execute(context.Background(), Request{Action: "prepare", Job: job()})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestPrepareScaleDownOnlyInMaintenanceWindow(t *testing.T) {
	h, st, r, _ := setup()
	st.policy.BaselineClass = "db.t3.small"
	r.inst.Class = "db.t3.small"
	j := job()
	j.Decision.Action, j.Decision.CurrentClass, j.Decision.TargetClass = decision.ActionScaleDown, "db.t3.small", "db.t3.micro"

	r.inst.MaintenanceWindow = "sun:05:00-sun:05:30" // now is a Tuesday
	if _, err := h.Execute(context.Background(), Request{Action: "prepare", Job: j}); err == nil || !strings.Contains(err.Error(), "maintenance window") {
		t.Fatalf("outside window: err = %v", err)
	}
	r.inst.MaintenanceWindow = "tue:19:45-tue:20:15"
	if out := run(t, h, "prepare", j); out.TargetClass != "db.t3.micro" {
		t.Fatalf("inside window: target = %q", out.TargetClass)
	}
}

func TestPrepareSingleAZScaleUpWhenAllowed(t *testing.T) {
	h, st, r, _ := setup()
	r.inst.MultiAZ = false
	st.policy.AllowSingleAZScaleUp = true
	if out := run(t, h, "prepare", job()); out.TargetClass != "db.t3.small" {
		t.Fatalf("target = %q", out.TargetClass)
	}
}

func TestNotifications(t *testing.T) {
	h, _, r, _ := setup()
	n := &fakeNotifier{}
	h.Notify = n
	j := job()
	j.Decision.Reason = "rds-scheduler-my-database-up-cpu-85pct-20m in ALARM"
	j.Execution = "arn:aws:states:us-east-1:123456789012:execution:rds-scheduler-scaling:my-database-20261027T2000"
	j.StartedAt = now.Add(-5 * time.Minute)
	j.TargetClass = "db.t3.small"

	if _, err := h.Execute(context.Background(), Request{Action: "modify", Job: j}); err != nil {
		t.Fatal(err)
	}
	r.inst.Class = "db.t3.small"
	if _, err := h.Execute(context.Background(), Request{Action: "finalize", Job: j}); err != nil {
		t.Fatal(err)
	}
	j.Error = &TaskError{Error: "TimedOut", Cause: "class change did not finish"}
	if _, err := h.Execute(context.Background(), Request{Action: "fail", Job: j}); err != nil {
		t.Fatal(err)
	}

	if len(n.sent) != 3 {
		t.Fatalf("sent = %+v", n.sent)
	}
	levels := []notify.Level{notify.LevelInfo, notify.LevelSuccess, notify.LevelFailure}
	for i, m := range n.sent {
		if m.Level != levels[i] || !strings.Contains(m.Title, "Scale up: my-database") {
			t.Errorf("message %d = %+v", i, m)
		}
	}
	facts := map[string]string{}
	for _, f := range n.sent[2].Facts {
		facts[f.Title] = f.Value
	}
	if facts["Conta / região"] != "123456789012 / us-east-1" || facts["Execução"] != "my-database-20261027T2000" ||
		facts["Classe"] != "db.t3.micro → db.t3.small" || !strings.Contains(facts["Erro"], "TimedOut") || facts["Motivo"] == "" {
		t.Errorf("facts = %v", facts)
	}
}

func TestModifyIsIdempotent(t *testing.T) {
	h, _, r, _ := setup()
	j := job()
	j.TargetClass = "db.t3.small"
	r.inst.Status = "modifying"
	run(t, h, "modify", j)
	if len(r.modified) != 0 {
		t.Fatalf("modify called again while instance is changing: %v", r.modified)
	}
}

func TestCheckFailsOnTerminalStatus(t *testing.T) {
	h, _, r, _ := setup()
	r.inst.Status = "incompatible-parameters"
	if _, err := h.Check(context.Background(), job()); err == nil {
		t.Fatal("expected error for terminal status")
	}
}

func TestFailReleasesWhenInstanceIsStable(t *testing.T) {
	h, st, _, buf := setup()
	j := run(t, h, "acquire", job())
	j.Error = &TaskError{Error: "Error", Cause: "policy mode is \"simulation\""}
	run(t, h, "fail", j)
	if st.lock != nil || st.results[0].Result != ResultFailed || st.results[0].Class != "db.t3.micro" {
		t.Fatalf("lock = %+v, results = %+v", st.lock, st.results)
	}
	if !strings.Contains(buf.String(), `"lock_kept":false`) {
		t.Errorf("event: %s", buf.String())
	}
}

func TestFailKeepsLockWhileInstanceChanges(t *testing.T) {
	h, st, r, buf := setup()
	j := run(t, h, "acquire", job())
	r.inst.Status = "modifying"
	j.Error = &TaskError{Error: "ScalingTimeout", Cause: "instance did not finish the class change in time"}
	run(t, h, "fail", j)
	if st.lock == nil || st.lock.ExpiresAt != now.Add(12*time.Hour).Unix() || len(st.released) != 0 {
		t.Fatalf("lock should be kept and extended: %+v", st.lock)
	}
	if st.results[0].Result != ResultStuck {
		t.Fatalf("result = %+v", st.results[0])
	}
	if !strings.Contains(buf.String(), "action_required") {
		t.Errorf("event: %s", buf.String())
	}
}

func TestFailKeepsLockWhenStatusIsUnknown(t *testing.T) {
	h, st, r, _ := setup()
	j := run(t, h, "acquire", job())
	r.describeE = errors.New("throttled")
	run(t, h, "fail", j)
	if st.lock == nil || st.results[0].Result != ResultStuck {
		t.Fatalf("lock = %+v, results = %+v", st.lock, st.results)
	}
}

func TestCheckDetectsConflicts(t *testing.T) {
	tests := []struct {
		name         string
		class        string
		status       string
		pending      bool
		pendingClass string
		wantDone     bool
		wantConflict bool
	}{
		{"request accepted, not started", "db.t3.micro", "available", true, "db.t3.small", false, false},
		{"modifying", "db.t3.micro", "modifying", true, "db.t3.small", false, false},
		{"done", "db.t3.small", "available", false, "", true, false},
		{"done but IaC queued a revert", "db.t3.small", "available", true, "db.t3.micro", false, true},
		{"reverted after it finished", "db.t3.micro", "available", false, "", false, true},
		{"done with other pending change", "db.t3.small", "available", true, "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, r, _ := setup()
			r.inst.Class, r.inst.Status = tt.class, tt.status
			r.inst.PendingModifications, r.inst.PendingClass = tt.pending, tt.pendingClass
			j := job()
			j.TargetClass = "db.t3.small"
			j, err := h.Check(context.Background(), j)
			var conflict *ConflictError
			if errors.As(err, &conflict) != tt.wantConflict || (err != nil && !tt.wantConflict) {
				t.Fatalf("err = %v, want conflict %v", err, tt.wantConflict)
			}
			if j.Done != tt.wantDone {
				t.Fatalf("done = %v, want %v", j.Done, tt.wantDone)
			}
		})
	}
}

func TestConflictStartsLongCooldown(t *testing.T) {
	h, st, _, _ := setup()
	j := run(t, h, "acquire", job())
	j.Error = &TaskError{Error: "ConflictError", Cause: "the scaling was undone"}
	run(t, h, "fail", j)
	if got := st.results[0].CooldownUntil; !got.Equal(now.Add(24 * time.Hour)) {
		t.Fatalf("cooldown until %v, want 24h", got)
	}
	if st.lock != nil {
		t.Fatal("lock should be released: the instance is stable")
	}
}
