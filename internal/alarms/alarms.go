// Package alarms reads the CloudWatch alarms that trigger scaling and keeps
// the class-relative thresholds up to date.
//
// Terraform creates the alarms from each policy. Their names follow the
// convention below, which deploy/terraform/modules/rds-scheduler/alarms.tf
// must keep in sync. Memory and connection rules are relative to the class
// (memory size, connection limit), so Terraform creates those alarms with a
// threshold that never breaches and the evaluator sets the real one for the
// current class.
package alarms

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"rds-scheduler/internal/policy"
)

// Composite alarm kinds: ScaleUp is in ALARM when any scale up rule is,
// ScaleDown when every scale down rule is.
const (
	ScaleUp   = "scale-up"
	ScaleDown = "scale-down"
)

// Metrics of the rules. Swap, IOPS and FreeMemory are scale down only.
const (
	CPU         = "cpu"
	Memory      = "memory"
	Connections = "connections"
	Swap        = "swap"
	IOPS        = "iops"
	FreeMemory  = "free-memory"
)

// NeverBreaches is the threshold of a free memory rule when there is no
// smaller class to scale down to. It matches the Terraform placeholder.
const NeverBreaches = 1e15

// StateAlarm is the CloudWatch state of a breached alarm.
const StateAlarm = "ALARM"

// Name returns the alarm name of a kind for an instance.
func Name(prefix, id, kind string) string { return prefix + "-" + id + "-" + kind }

// Rule is a policy rule with the name of its alarm.
type Rule struct {
	Name   string
	Metric string
	Up     bool
	policy.Rule
}

// ClassRelative reports whether the threshold depends on the instance (its
// class, connection limit or storage), so the evaluator sets it. CPU and
// swap thresholds are fixed and set by Terraform.
func (r Rule) ClassRelative() bool { return r.Metric != CPU && r.Metric != Swap }

// Capacity is what the class-relative thresholds are computed from.
type Capacity struct {
	MemoryBytes    float64
	MaxConnections float64
	// TargetClass and TargetMemoryBytes are the class a scale down would
	// pick and its memory, empty when there is none.
	TargetClass       string
	TargetMemoryBytes float64
	// IOPS is the provisioned or baseline IOPS of the storage.
	IOPS float64
}

// Threshold returns the CloudWatch threshold of a rule for an instance with
// the given capacity. Memory rules are on the used share, so they watch
// FreeableMemory against the complementary share.
func (r Rule) Threshold(c Capacity) float64 {
	switch r.Metric {
	case Memory:
		return (1 - r.Pct()/100) * c.MemoryBytes
	case Connections:
		return r.Pct() / 100 * c.MaxConnections
	case IOPS:
		return r.Pct() / 100 * c.IOPS
	case FreeMemory:
		if c.TargetMemoryBytes <= 0 {
			return NeverBreaches
		}
		return r.Pct() / 100 * c.TargetMemoryBytes
	case Swap:
		return r.MaxMB * 1024 * 1024
	default:
		return r.Pct()
	}
}

func pct(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// Holds reports whether a scale down rule holds for a metric value against
// its threshold. It matches the comparisons of the scale down alarms in
// alarms.tf (memory watches free memory, so it holds above the threshold).
func (r Rule) Holds(value, threshold float64) bool {
	switch r.Metric {
	case Memory, FreeMemory:
		return value > threshold
	case Connections, Swap:
		return value <= threshold
	default:
		return value < threshold
	}
}

// Rules returns the alarm rules of a policy, scale up first. Names must match
// alarms.tf: up-<metric>-<pct>pct-<minutes>m and down-<metric>, where the
// free_memory rule is down-free-memory. Scale down rules evaluated over peak
// hours have no alarm and are left out.
func Rules(prefix string, p policy.Policy) []Rule {
	out := upRules(prefix, p)
	if p.ScaleDown != nil && p.ScaleDown.PeakHours == nil {
		out = append(out, DownRules(prefix, p)...)
	}
	return out
}

func upRules(prefix string, p policy.Policy) []Rule {
	var out []Rule
	for _, m := range []struct {
		metric string
		rules  []policy.Rule
	}{{CPU, p.ScaleUp.CPU}, {Memory, p.ScaleUp.Memory}, {Connections, p.ScaleUp.Connections}} {
		for _, r := range m.rules {
			kind := fmt.Sprintf("up-%s-%spct-%dm", m.metric, pct(r.AbovePct), r.Minutes)
			out = append(out, Rule{Name: Name(prefix, p.DBInstanceID, kind), Metric: m.metric, Up: true, Rule: r})
		}
	}
	return out
}

// DownRules returns the scale down rules of a policy, with or without peak
// hours.
func DownRules(prefix string, p policy.Policy) []Rule {
	var out []Rule
	if d := p.ScaleDown; d != nil {
		for _, m := range []struct {
			metric string
			rule   *policy.Rule
		}{{CPU, d.CPU}, {Memory, d.Memory}, {Connections, d.Connections}, {Swap, d.Swap}, {IOPS, d.IOPS}, {FreeMemory, d.FreeMemory}} {
			if m.rule != nil {
				out = append(out, Rule{Name: Name(prefix, p.DBInstanceID, "down-"+m.metric), Metric: m.metric, Rule: *m.rule})
			}
		}
	}
	return out
}

// Alarm is the current state of an alarm.
type Alarm struct {
	Name      string    `json:"name"`
	State     string    `json:"state"`
	Reason    string    `json:"reason"`
	UpdatedAt time.Time `json:"updated_at"`
	Threshold float64   `json:"-"`

	// metric is the full definition of a metric alarm, kept to update it.
	metric *types.MetricAlarm
}

// API is the subset of the CloudWatch client used here.
type API interface {
	cloudwatch.DescribeAlarmsAPIClient
	PutMetricAlarm(ctx context.Context, in *cloudwatch.PutMetricAlarmInput, opts ...func(*cloudwatch.Options)) (*cloudwatch.PutMetricAlarmOutput, error)
}

// Reader lists and updates the scheduler alarms.
type Reader struct {
	api    API
	prefix string
}

// NewReader returns a reader for alarms named "<prefix>-...".
func NewReader(api API, prefix string) *Reader {
	return &Reader{api: api, prefix: prefix}
}

// States returns every scheduler alarm by name, with one paginated call for
// all instances.
func (r *Reader) States(ctx context.Context) (map[string]Alarm, error) {
	p := cloudwatch.NewDescribeAlarmsPaginator(r.api, &cloudwatch.DescribeAlarmsInput{
		AlarmNamePrefix: aws.String(r.prefix + "-"),
		AlarmTypes:      []types.AlarmType{types.AlarmTypeMetricAlarm, types.AlarmTypeCompositeAlarm},
		MaxRecords:      aws.Int32(100),
	})
	out := map[string]Alarm{}
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe alarms: %w", err)
		}
		for _, a := range page.MetricAlarms {
			out[aws.ToString(a.AlarmName)] = Alarm{
				Name: aws.ToString(a.AlarmName), State: string(a.StateValue),
				Reason: aws.ToString(a.StateReason), UpdatedAt: aws.ToTime(a.StateUpdatedTimestamp),
				Threshold: aws.ToFloat64(a.Threshold), metric: &a,
			}
		}
		for _, a := range page.CompositeAlarms {
			out[aws.ToString(a.AlarmName)] = Alarm{
				Name: aws.ToString(a.AlarmName), State: string(a.StateValue),
				Reason: aws.ToString(a.StateReason), UpdatedAt: aws.ToTime(a.StateUpdatedTimestamp),
			}
		}
	}
	return out, nil
}

// SetThreshold rewrites a metric alarm with a new threshold and everything
// else unchanged. CloudWatch keeps the alarm state and re-evaluates it.
func (r *Reader) SetThreshold(ctx context.Context, a Alarm, threshold float64) error {
	m := a.metric
	if m == nil {
		return fmt.Errorf("alarm %s is not a metric alarm", a.Name)
	}
	_, err := r.api.PutMetricAlarm(ctx, &cloudwatch.PutMetricAlarmInput{
		AlarmName:                        m.AlarmName,
		AlarmDescription:                 m.AlarmDescription,
		ActionsEnabled:                   m.ActionsEnabled,
		AlarmActions:                     m.AlarmActions,
		OKActions:                        m.OKActions,
		InsufficientDataActions:          m.InsufficientDataActions,
		Namespace:                        m.Namespace,
		MetricName:                       m.MetricName,
		Dimensions:                       m.Dimensions,
		Statistic:                        m.Statistic,
		ExtendedStatistic:                m.ExtendedStatistic,
		Period:                           m.Period,
		Unit:                             m.Unit,
		Metrics:                          m.Metrics,
		EvaluationPeriods:                m.EvaluationPeriods,
		DatapointsToAlarm:                m.DatapointsToAlarm,
		ComparisonOperator:               m.ComparisonOperator,
		TreatMissingData:                 m.TreatMissingData,
		EvaluateLowSampleCountPercentile: m.EvaluateLowSampleCountPercentile,
		ThresholdMetricId:                m.ThresholdMetricId,
		Threshold:                        aws.Float64(threshold),
	})
	if err != nil {
		return fmt.Errorf("update threshold of %s: %w", a.Name, err)
	}
	return nil
}

// SameThreshold reports whether two thresholds are equal up to rounding.
func SameThreshold(a, b float64) bool {
	return math.Abs(a-b) <= 1e-9*math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
}

// Firing is the result of reading the alarms of one instance.
type Firing struct {
	// ScaleUp and ScaleDown hold the rules in ALARM when the composite
	// alarm of that direction is in ALARM, and are empty otherwise.
	ScaleUp   []Alarm
	ScaleDown []Alarm
}

// Read returns the firing rules of the policy. A missing alarm is an error:
// scaling must not depend on alarms that do not exist.
func Read(prefix string, p policy.Policy, states map[string]Alarm) (Firing, error) {
	get := func(name string) (Alarm, error) {
		a, ok := states[name]
		if !ok {
			return a, fmt.Errorf("alarm %s not found (was the policy applied with Terraform?)", name)
		}
		return a, nil
	}
	var f Firing
	up, err := get(Name(prefix, p.DBInstanceID, ScaleUp))
	if err != nil {
		return f, err
	}
	var down Alarm
	if p.ScaleDown != nil && p.ScaleDown.PeakHours == nil {
		if down, err = get(Name(prefix, p.DBInstanceID, ScaleDown)); err != nil {
			return f, err
		}
	}
	for _, r := range Rules(prefix, p) {
		a, err := get(r.Name)
		if err != nil {
			return f, err
		}
		switch {
		case a.State != StateAlarm:
		case r.Up && up.State == StateAlarm:
			f.ScaleUp = append(f.ScaleUp, a)
		case !r.Up && down.State == StateAlarm:
			f.ScaleDown = append(f.ScaleDown, a)
		}
	}
	// The composite may be in ALARM a moment before its children are read.
	if up.State == StateAlarm && len(f.ScaleUp) == 0 {
		f.ScaleUp = []Alarm{up}
	}
	if down.State == StateAlarm && len(f.ScaleDown) == 0 {
		f.ScaleDown = []Alarm{down}
	}
	return f, nil
}
