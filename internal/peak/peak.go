// Package peak evaluates the scale down rules over the peak hours of an
// instance: every 5 minute point of every peak period of the last days must
// meet every rule. The maintenance window is usually at night, when any
// instance looks idle; the peak hours show whether the smaller class holds
// the real load.
package peak

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"rds-scheduler/internal/alarms"
	"rds-scheduler/internal/policy"
)

// Step is the period of the evaluated points.
const Step = 5 * time.Minute

// MinCoverage is the share of the expected points a period must have for
// each metric. Missing data never allows a scale down, but a few points lost
// by CloudWatch should not block it for a whole week.
const MinCoverage = 0.9

// Period is one peak period.
type Period struct{ Start, End time.Time }

// Periods returns the peak periods of the last LookbackDays days (today, in
// the peak time zone, included) that have ended by now, oldest first.
func Periods(h policy.PeakHours, now time.Time) ([]Period, error) {
	loc, err := time.LoadLocation(h.Timezone)
	if err != nil {
		return nil, err
	}
	start, err := policy.ClockMinutes(h.Start)
	if err != nil {
		return nil, err
	}
	end, err := policy.ClockMinutes(h.End)
	if err != nil {
		return nil, err
	}
	days := map[time.Weekday]bool{}
	for _, d := range h.Days {
		days[policy.Weekdays[d]] = true
	}
	local := now.In(loc)
	var out []Period
	for i := h.LookbackDays - 1; i >= 0; i-- {
		y, m, d := local.AddDate(0, 0, -i).Date()
		p := Period{
			Start: time.Date(y, m, d, start/60, start%60, 0, 0, loc),
			End:   time.Date(y, m, d, end/60, end%60, 0, 0, loc),
		}
		if end <= start {
			p.End = time.Date(y, m, d+1, end/60, end%60, 0, 0, loc)
		}
		if days[p.Start.Weekday()] && !p.End.After(now) {
			out = append(out, p)
		}
	}
	return out, nil
}

// Point is the value of a metric over one Step.
type Point struct {
	At    time.Time
	Value float64
}

// Result is the outcome of a check.
type Result struct {
	OK     bool
	Reason string
}

// Check verifies every rule over every period. thresholds holds the
// threshold of each rule metric.
func Check(rules []alarms.Rule, thresholds map[string]float64, periods []Period, data map[string][]Point) Result {
	if len(periods) == 0 {
		return Result{Reason: "no completed peak period in the lookback days"}
	}
	var summary []string
	for _, r := range rules {
		limit := thresholds[r.Metric]
		worst, seen := math.NaN(), false
		for _, p := range periods {
			expected := int(p.End.Sub(p.Start) / Step)
			n := 0
			for _, pt := range data[r.Metric] {
				if pt.At.Before(p.Start) || pt.At.Add(Step).After(p.End) {
					continue
				}
				n++
				if !r.Holds(pt.Value, limit) {
					return Result{Reason: fmt.Sprintf("%s was %s at %s, rule %s %s",
						label(r.Metric), format(r.Metric, pt.Value), pt.At.In(p.Start.Location()).Format("2006-01-02 15:04 MST"),
						comparison(r.Metric), format(r.Metric, limit))}
				}
				if !seen || worse(r, pt.Value, worst) {
					worst, seen = pt.Value, true
				}
			}
			if float64(n) < MinCoverage*float64(expected) {
				return Result{Reason: fmt.Sprintf("%s has %d of %d points in the peak of %s: not enough data",
					label(r.Metric), n, expected, p.Start.Format("2006-01-02"))}
			}
		}
		summary = append(summary, fmt.Sprintf("%s %s %s (rule %s %s)", label(r.Metric), extreme(r), format(r.Metric, worst), comparison(r.Metric), format(r.Metric, limit)))
	}
	first, last := periods[0].Start, periods[len(periods)-1].Start
	return Result{OK: true, Reason: fmt.Sprintf("scale down rules met in all %d peak periods from %s to %s: %s",
		len(periods), first.Format("2006-01-02"), last.Format("2006-01-02"), strings.Join(summary, "; "))}
}

// worse reports whether v is closer to breaking the rule than w: the
// minimum for rules that hold above the threshold, the maximum otherwise.
func worse(r alarms.Rule, v, w float64) bool {
	if comparison(r.Metric) == ">" {
		return v < w
	}
	return v > w
}

func extreme(r alarms.Rule) string {
	if comparison(r.Metric) == ">" {
		return "min"
	}
	return "max"
}

func comparison(metric string) string {
	switch metric {
	case alarms.Memory, alarms.FreeMemory:
		return ">"
	case alarms.Connections, alarms.Swap:
		return "<="
	default:
		return "<"
	}
}

func label(metric string) string {
	return map[string]string{
		alarms.CPU: "CPU", alarms.Memory: "free memory", alarms.Connections: "connections",
		alarms.Swap: "swap", alarms.IOPS: "IOPS", alarms.FreeMemory: "free memory (target class)",
	}[metric]
}

func format(metric string, v float64) string {
	switch metric {
	case alarms.CPU:
		return fmt.Sprintf("%.1f%%", v)
	case alarms.Memory, alarms.FreeMemory:
		return fmt.Sprintf("%.2f GiB", v/(1<<30))
	case alarms.Swap:
		return fmt.Sprintf("%.1f MiB", v/(1<<20))
	default:
		return fmt.Sprintf("%.0f", v)
	}
}

// API is the subset of the CloudWatch client used here.
type API interface {
	cloudwatch.GetMetricDataAPIClient
}

// Fetcher reads the rule metrics of an instance from CloudWatch.
type Fetcher struct{ api API }

// NewFetcher returns a fetcher.
func NewFetcher(api API) *Fetcher { return &Fetcher{api: api} }

// queries are the CloudWatch queries of each rule metric, by query id.
var queries = map[string]struct {
	id, name, stat string
}{
	alarms.CPU:         {"cpu", "CPUUtilization", "Average"},
	alarms.Memory:      {"mem", "FreeableMemory", "Average"},
	alarms.FreeMemory:  {"mem", "FreeableMemory", "Average"},
	alarms.Connections: {"conn", "DatabaseConnections", "Average"},
	alarms.Swap:        {"swap", "SwapUsage", "Maximum"},
}

// Fetch returns the Step points of the metrics from start to end.
func (f *Fetcher) Fetch(ctx context.Context, id string, metrics []string, start, end time.Time) (map[string][]Point, error) {
	dims := []types.Dimension{{Name: aws.String("DBInstanceIdentifier"), Value: aws.String(id)}}
	stat := func(qid, name, stat string, ret bool) types.MetricDataQuery {
		return types.MetricDataQuery{
			Id: aws.String(qid), ReturnData: aws.Bool(ret),
			MetricStat: &types.MetricStat{
				Metric: &types.Metric{Namespace: aws.String("AWS/RDS"), MetricName: aws.String(name), Dimensions: dims},
				Period: aws.Int32(int32(Step.Seconds())), Stat: aws.String(stat),
			},
		}
	}
	var qs []types.MetricDataQuery
	byID := map[string][]string{} // query id -> metrics
	for _, m := range metrics {
		if m == alarms.IOPS {
			if _, ok := byID["iops"]; !ok {
				qs = append(qs, stat("r", "ReadIOPS", "Average", false), stat("w", "WriteIOPS", "Average", false),
					types.MetricDataQuery{Id: aws.String("iops"), Expression: aws.String("r + w"), ReturnData: aws.Bool(true)})
			}
			byID["iops"] = append(byID["iops"], m)
			continue
		}
		q, ok := queries[m]
		if !ok {
			return nil, fmt.Errorf("no query for metric %q", m)
		}
		if _, ok := byID[q.id]; !ok {
			qs = append(qs, stat(q.id, q.name, q.stat, true))
		}
		byID[q.id] = append(byID[q.id], m)
	}

	out := map[string][]Point{}
	p := cloudwatch.NewGetMetricDataPaginator(f.api, &cloudwatch.GetMetricDataInput{
		StartTime: aws.Time(start), EndTime: aws.Time(end),
		MetricDataQueries: qs, ScanBy: types.ScanByTimestampAscending,
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("get metric data of %s: %w", id, err)
		}
		for _, r := range page.MetricDataResults {
			for _, m := range byID[aws.ToString(r.Id)] {
				for i, at := range r.Timestamps {
					out[m] = append(out[m], Point{At: at, Value: r.Values[i]})
				}
			}
		}
	}
	for m := range out {
		slices.SortFunc(out[m], func(a, b Point) int { return a.At.Compare(b.At) })
	}
	return out, nil
}
