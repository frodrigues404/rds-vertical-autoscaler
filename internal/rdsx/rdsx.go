// Package rdsx reads the live state of RDS instances.
package rdsx

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"

	"rds-scheduler/internal/decision"
)

// OrderableTTL is how long orderable classes are cached across warm invocations.
const OrderableTTL = 6 * time.Hour

// ParameterTTL is how long the connection limit of a parameter group is cached.
const ParameterTTL = time.Hour

// API is the subset of the RDS client used here.
type API interface {
	DescribeDBInstances(ctx context.Context, in *rds.DescribeDBInstancesInput, opts ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error)
	rds.DescribeOrderableDBInstanceOptionsAPIClient
	rds.DescribeDBParametersAPIClient
	ModifyDBInstance(ctx context.Context, in *rds.ModifyDBInstanceInput, opts ...func(*rds.Options)) (*rds.ModifyDBInstanceOutput, error)
}

// Instance is the live state of an RDS instance.
type Instance struct {
	decision.Instance
	Engine        string
	EngineVersion string
	StorageType   string
	// AllocatedStorage is in GiB; IOPS is the provisioned IOPS, if any.
	AllocatedStorage int32
	IOPS             int32
	// PendingClass is the class of a pending modification, if any.
	PendingClass string
	// MaintenanceWindow is the weekly window in UTC, e.g. "sun:05:00-sun:05:30".
	MaintenanceWindow string
	// BackupWindow is the daily automated backup window in UTC, e.g. "22:00-23:00".
	BackupWindow   string
	ParameterGroup string
}

// Client describes instances and caches orderable classes.
type Client struct {
	api API
	now func() time.Time

	mu     sync.Mutex
	cache  map[string]cached
	params map[string]cachedParam
}

type cachedParam struct {
	value string
	at    time.Time
}

type cached struct {
	classes map[string]bool
	at      time.Time
}

// New returns a client.
func New(api API) *Client {
	return &Client{api: api, now: time.Now, cache: map[string]cached{}, params: map[string]cachedParam{}}
}

// Describe returns the live state of an instance.
func (c *Client) Describe(ctx context.Context, id string) (Instance, error) {
	out, err := c.api.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(id)})
	if err != nil {
		return Instance{}, fmt.Errorf("describe instance %s: %w", id, err)
	}
	if len(out.DBInstances) == 0 {
		return Instance{}, fmt.Errorf("instance %s not found", id)
	}
	db := out.DBInstances[0]
	if db.DBClusterIdentifier != nil {
		return Instance{}, fmt.Errorf("instance %s belongs to cluster %s: Aurora is not supported", id, *db.DBClusterIdentifier)
	}
	return Instance{
		Instance: decision.Instance{
			ID:                   id,
			Class:                aws.ToString(db.DBInstanceClass),
			Status:               aws.ToString(db.DBInstanceStatus),
			PendingModifications: hasPending(db.PendingModifiedValues),
			MultiAZ:              aws.ToBool(db.MultiAZ),
		},
		Engine:        aws.ToString(db.Engine),
		EngineVersion: aws.ToString(db.EngineVersion),
		StorageType:   aws.ToString(db.StorageType),

		AllocatedStorage: aws.ToInt32(db.AllocatedStorage),
		IOPS:             aws.ToInt32(db.Iops),
		PendingClass:     pendingClass(db.PendingModifiedValues),

		MaintenanceWindow: aws.ToString(db.PreferredMaintenanceWindow),
		BackupWindow:      aws.ToString(db.PreferredBackupWindow),
		ParameterGroup:    parameterGroup(db.DBParameterGroups),
	}, nil
}

// hasPending reports whether any pending modification is set. Every field
// counts: a pending change of any kind would be applied together with ours.
func hasPending(p *types.PendingModifiedValues) bool {
	if p == nil {
		return false
	}
	v := reflect.ValueOf(*p)
	for i := range v.NumField() {
		if !v.Type().Field(i).IsExported() {
			continue
		}
		f := v.Field(i)
		switch f.Kind() {
		case reflect.Slice, reflect.Map:
			if f.Len() > 0 {
				return true
			}
		default:
			if !f.IsZero() {
				return true
			}
		}
	}
	return false
}

func parameterGroup(groups []types.DBParameterGroupStatus) string {
	if len(groups) == 0 {
		return ""
	}
	return aws.ToString(groups[0].DBParameterGroupName)
}

func pendingClass(p *types.PendingModifiedValues) string {
	if p == nil {
		return ""
	}
	return aws.ToString(p.DBInstanceClass)
}

// Orderable returns the classes available for the instance engine, version,
// storage type and Multi-AZ configuration.
func (c *Client) Orderable(ctx context.Context, inst Instance) (map[string]bool, error) {
	key := fmt.Sprintf("%s|%s|%s|%t", inst.Engine, inst.EngineVersion, inst.StorageType, inst.MultiAZ)
	c.mu.Lock()
	hit, ok := c.cache[key]
	c.mu.Unlock()
	if ok && c.now().Sub(hit.at) < OrderableTTL {
		return hit.classes, nil
	}

	classes := map[string]bool{}
	p := rds.NewDescribeOrderableDBInstanceOptionsPaginator(c.api, &rds.DescribeOrderableDBInstanceOptionsInput{
		Engine:        aws.String(inst.Engine),
		EngineVersion: aws.String(inst.EngineVersion),
		MaxRecords:    aws.Int32(1000),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe orderable classes for %s %s: %w", inst.Engine, inst.EngineVersion, err)
		}
		for _, o := range page.OrderableDBInstanceOptions {
			if aws.ToString(o.StorageType) != inst.StorageType {
				continue
			}
			if inst.MultiAZ && !aws.ToBool(o.MultiAZCapable) {
				continue
			}
			classes[aws.ToString(o.DBInstanceClass)] = true
		}
	}

	c.mu.Lock()
	c.cache[key] = cached{classes: classes, at: c.now()}
	c.mu.Unlock()
	return classes, nil
}

// gp2 baseline: 3 IOPS per GiB, at least 100, at most 64,000 on RDS.
const (
	gp2IOPSPerGiB = 3
	gp2MinIOPS    = 100
	gp2MaxIOPS    = 64000
)

// BaselineIOPS returns the IOPS the storage of the instance sustains: the
// provisioned IOPS of io1, io2 and gp3 (RDS reports the gp3 baseline too),
// or the gp2 baseline, ignoring burst credits. Magnetic storage has none.
func BaselineIOPS(inst Instance) (float64, error) {
	switch {
	case inst.StorageType == "gp2":
		return float64(min(max(gp2IOPSPerGiB*int64(inst.AllocatedStorage), gp2MinIOPS), gp2MaxIOPS)), nil
	case inst.IOPS > 0:
		return float64(inst.IOPS), nil
	}
	return 0, fmt.Errorf("instance %s: storage type %q has no provisioned or baseline IOPS (remove the scale_down.iops rule)", inst.ID, inst.StorageType)
}

// ModifyClass requests an immediate class change. It may cause downtime.
func (c *Client) ModifyClass(ctx context.Context, id, class string) error {
	_, err := c.api.ModifyDBInstance(ctx, &rds.ModifyDBInstanceInput{
		DBInstanceIdentifier: aws.String(id),
		DBInstanceClass:      aws.String(class),
		ApplyImmediately:     aws.Bool(true),
	})
	if err != nil {
		return fmt.Errorf("modify class of %s to %s: %w", id, class, err)
	}
	return nil
}

// ConnectionParameter returns the parameter that limits client connections
// for an engine. On Oracle every dedicated server session is a process, so
// processes is reached before sessions (which also counts background and
// recursive sessions).
func ConnectionParameter(engine string) string {
	if strings.HasPrefix(engine, "oracle") {
		return "processes"
	}
	return "max_connections"
}

// MaxConnections returns the connection limit of the instance for the given
// class memory (see ConnectionParameter). Formulas use the class memory as
// DBInstanceClassMemory; RDS subtracts a little memory reserved for the
// operating system, so a formula limit is a slight overestimate.
func (c *Client) MaxConnections(ctx context.Context, inst Instance, memoryBytes float64, vcpu int) (float64, error) {
	if inst.ParameterGroup == "" {
		return 0, fmt.Errorf("instance %s has no parameter group", inst.ID)
	}
	name := ConnectionParameter(inst.Engine)
	value, err := c.parameter(ctx, inst.ParameterGroup, name)
	if err != nil {
		return 0, err
	}
	n, err := evalFormula(value, map[string]float64{"DBInstanceClassMemory": memoryBytes, "DBInstanceVCPU": float64(vcpu)})
	if err != nil {
		return 0, fmt.Errorf("%s of parameter group %s (set max_connections in the policy): %w", name, inst.ParameterGroup, err)
	}
	if n < 1 {
		return 0, fmt.Errorf("%s of parameter group %s is %v", name, inst.ParameterGroup, n)
	}
	return n, nil
}

func (c *Client) parameter(ctx context.Context, group, name string) (string, error) {
	key := group + "|" + name
	c.mu.Lock()
	hit, ok := c.params[key]
	c.mu.Unlock()
	if ok && c.now().Sub(hit.at) < ParameterTTL {
		return hit.value, nil
	}

	// DescribeDBParameters cannot filter by name.
	value := ""
	p := rds.NewDescribeDBParametersPaginator(c.api, &rds.DescribeDBParametersInput{
		DBParameterGroupName: aws.String(group),
		MaxRecords:           aws.Int32(100),
	})
	for p.HasMorePages() && value == "" {
		page, err := p.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("describe parameters of %s: %w", group, err)
		}
		for _, prm := range page.Parameters {
			if aws.ToString(prm.ParameterName) == name {
				if value = aws.ToString(prm.ParameterValue); value == "" {
					return "", fmt.Errorf("parameter %s of %s has no value", name, group)
				}
				break
			}
		}
	}
	if value == "" {
		return "", fmt.Errorf("parameter %s not found in %s", name, group)
	}

	c.mu.Lock()
	c.params[key] = cachedParam{value: value, at: c.now()}
	c.mu.Unlock()
	return value, nil
}
