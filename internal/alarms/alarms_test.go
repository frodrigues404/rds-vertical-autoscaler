package alarms

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"rds-scheduler/internal/policy"
)

type fakeAPI struct {
	pages []*cloudwatch.DescribeAlarmsOutput
	calls int
	input *cloudwatch.DescribeAlarmsInput
	put   *cloudwatch.PutMetricAlarmInput
}

func (f *fakeAPI) DescribeAlarms(_ context.Context, in *cloudwatch.DescribeAlarmsInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.DescribeAlarmsOutput, error) {
	f.input = in
	page := f.pages[f.calls]
	f.calls++
	return page, nil
}

func (f *fakeAPI) PutMetricAlarm(_ context.Context, in *cloudwatch.PutMetricAlarmInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.PutMetricAlarmOutput, error) {
	f.put = in
	return &cloudwatch.PutMetricAlarmOutput{}, nil
}

func testPolicy() policy.Policy {
	return policy.Policy{
		DBInstanceID: "db1",
		ScaleUp: policy.ScaleUp{
			CPU:         []policy.Rule{{AbovePct: 85, Minutes: 20}, {AbovePct: 99.5, Minutes: 10}},
			Memory:      []policy.Rule{{AbovePct: 85, Minutes: 20}},
			Connections: []policy.Rule{{AbovePct: 100, Minutes: 10}},
		},
		ScaleDown: &policy.ScaleDown{
			CPU:         &policy.Rule{BelowPct: 30, Minutes: 120},
			Connections: &policy.Rule{BelowPct: 50, Minutes: 120},
		},
	}
}

func TestStatesReadsMetricAndCompositeAlarmsAcrossPages(t *testing.T) {
	api := &fakeAPI{pages: []*cloudwatch.DescribeAlarmsOutput{
		{
			MetricAlarms: []types.MetricAlarm{{AlarmName: aws.String("rds-scheduler-db1-down-cpu"), StateValue: types.StateValueAlarm, Threshold: aws.Float64(30)}},
			NextToken:    aws.String("next"),
		},
		{
			CompositeAlarms: []types.CompositeAlarm{{AlarmName: aws.String("rds-scheduler-db1-scale-up"), StateValue: types.StateValueOk}},
		},
	}}
	got, err := NewReader(api, "rds-scheduler").States(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if api.calls != 2 || aws.ToString(api.input.AlarmNamePrefix) != "rds-scheduler-" {
		t.Fatalf("calls = %d, prefix = %q", api.calls, aws.ToString(api.input.AlarmNamePrefix))
	}
	if a := got["rds-scheduler-db1-down-cpu"]; a.State != "ALARM" || a.Threshold != 30 {
		t.Fatalf("states = %+v", got)
	}
	if got["rds-scheduler-db1-scale-up"].State != "OK" {
		t.Fatalf("states = %+v", got)
	}
}

func TestSetThresholdKeepsTheDefinition(t *testing.T) {
	api := &fakeAPI{pages: []*cloudwatch.DescribeAlarmsOutput{{MetricAlarms: []types.MetricAlarm{{
		AlarmName: aws.String("rds-scheduler-db1-up-memory-85pct-20m"), MetricName: aws.String("FreeableMemory"),
		Namespace: aws.String("AWS/RDS"), Period: aws.Int32(60), EvaluationPeriods: aws.Int32(20),
		DatapointsToAlarm: aws.Int32(20), ComparisonOperator: types.ComparisonOperatorLessThanThreshold,
		TreatMissingData: aws.String("notBreaching"), Threshold: aws.Float64(0),
	}}}}}
	r := NewReader(api, "rds-scheduler")
	states, _ := r.States(context.Background())
	if err := r.SetThreshold(context.Background(), states["rds-scheduler-db1-up-memory-85pct-20m"], 1234); err != nil {
		t.Fatal(err)
	}
	p := api.put
	if aws.ToFloat64(p.Threshold) != 1234 || aws.ToString(p.MetricName) != "FreeableMemory" || aws.ToInt32(p.EvaluationPeriods) != 20 ||
		p.ComparisonOperator != types.ComparisonOperatorLessThanThreshold || aws.ToString(p.TreatMissingData) != "notBreaching" {
		t.Fatalf("put = %+v", p)
	}
}

func TestRulesNamesAndThresholds(t *testing.T) {
	var names []string
	for _, r := range Rules("rds-scheduler", testPolicy()) {
		names = append(names, strings.TrimPrefix(r.Name, "rds-scheduler-db1-"))
	}
	want := "up-cpu-85pct-20m up-cpu-99.5pct-10m up-memory-85pct-20m up-connections-100pct-10m down-cpu down-connections"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("names = %s", got)
	}

	rules := Rules("rds-scheduler", testPolicy())
	const gib = 1 << 30
	if got := rules[2].Threshold(4*gib, 0); !SameThreshold(got, 0.15*4*gib) {
		t.Errorf("memory threshold = %v", got)
	}
	if got := rules[3].Threshold(0, 300); got != 300 {
		t.Errorf("connections up threshold = %v", got)
	}
	if got := rules[5].Threshold(0, 300); got != 150 {
		t.Errorf("connections down threshold = %v", got)
	}
	if rules[0].ClassRelative() || !rules[2].ClassRelative() || !rules[5].ClassRelative() {
		t.Error("class relative rules")
	}
}

func TestRead(t *testing.T) {
	p := testPolicy()
	states := map[string]Alarm{}
	for _, r := range Rules("rds-scheduler", p) {
		states[r.Name] = Alarm{Name: r.Name, State: "OK"}
	}
	set := func(kind, state string) {
		n := Name("rds-scheduler", "db1", kind)
		states[n] = Alarm{Name: n, State: state}
	}
	set(ScaleUp, "OK")
	set(ScaleDown, "OK")

	if f, err := Read("rds-scheduler", p, states); err != nil || len(f.ScaleUp)+len(f.ScaleDown) != 0 {
		t.Fatalf("idle: %+v, %v", f, err)
	}

	// A rule in ALARM counts only when its composite is in ALARM.
	set("up-cpu-85pct-20m", "ALARM")
	if f, _ := Read("rds-scheduler", p, states); len(f.ScaleUp) != 0 {
		t.Fatalf("composite OK: %+v", f)
	}
	set(ScaleUp, "ALARM")
	if f, _ := Read("rds-scheduler", p, states); len(f.ScaleUp) != 1 || !strings.HasSuffix(f.ScaleUp[0].Name, "up-cpu-85pct-20m") {
		t.Fatalf("scale up: %+v", f)
	}

	set("down-cpu", "ALARM")
	set("down-connections", "ALARM")
	set(ScaleDown, "ALARM")
	if f, _ := Read("rds-scheduler", p, states); len(f.ScaleDown) != 2 {
		t.Fatalf("scale down: %+v", f)
	}

	// A missing alarm is an error, never a silent "no change".
	delete(states, Name("rds-scheduler", "db1", "down-cpu"))
	if _, err := Read("rds-scheduler", p, states); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
}
