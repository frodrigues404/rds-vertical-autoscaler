// Package store persists policies, instance state and locks in a single
// DynamoDB table.
//
// Layout (pk / sk):
//
//	POLICY      / <db_instance_id>  policy (JSON document written by Terraform)
//	DB#<id>     / STATE             last evaluation, known class, cooldown
//	DB#<id>     / LOCK              exclusive lock (automation or maintenance)
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"rds-scheduler/internal/policy"
)

const (
	policyPK = "POLICY"
	skState  = "STATE"
	skLock   = "LOCK"
)

func instancePK(id string) string { return "DB#" + id }

// API is the subset of the DynamoDB client used by the store.
type API interface {
	dynamodb.QueryAPIClient
	GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
	DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
}

// Store reads and writes the scheduler table.
type Store struct {
	api   API
	table string
}

// New returns a store for the given table.
func New(api API, table string) *Store { return &Store{api: api, table: table} }

// PolicyItem is a stored policy; Err is set when the document is invalid.
type PolicyItem struct {
	ID     string
	Policy policy.Policy
	Err    error
}

// State is the automation state of an instance.
type State struct {
	KnownClass      string    `dynamodbav:"known_class"`
	CooldownUntil   time.Time `dynamodbav:"cooldown_until"`
	LastOutcome     string    `dynamodbav:"last_outcome"`
	LastAction      string    `dynamodbav:"last_action"`
	LastTargetClass string    `dynamodbav:"last_target_class"`
	LastReason      string    `dynamodbav:"last_reason"`
	LastEvaluatedAt time.Time `dynamodbav:"last_evaluated_at"`
	// ClassChangedAt is when the evaluator saw a class change made outside
	// the automation.
	ClassChangedAt time.Time `dynamodbav:"class_changed_at"`
	// Peak is the last peak hours check, reused until a new peak period
	// ends or the class or rules change.
	PeakKey     string    `dynamodbav:"peak_key"`
	PeakThrough time.Time `dynamodbav:"peak_through"`
	PeakOK      bool      `dynamodbav:"peak_ok"`
	PeakReason  string    `dynamodbav:"peak_reason"`

	// Written by the scaling workflow.
	ScalingExecution  string    `dynamodbav:"scaling_execution"`
	LastScalingResult string    `dynamodbav:"last_scaling_result"`
	LastScalingAt     time.Time `dynamodbav:"last_scaling_at"`
}

// Lock is an exclusive lock on an instance, held by the scaling workflow or
// by an external maintenance pipeline.
type Lock struct {
	Owner      string    `dynamodbav:"owner"`
	Reason     string    `dynamodbav:"reason"`
	AcquiredAt time.Time `dynamodbav:"acquired_at"`
	// ExpiresAt is in Unix seconds and is also the table TTL attribute.
	ExpiresAt int64 `dynamodbav:"expires_at"`
}

// Active reports whether the lock exists and has not expired.
func (l *Lock) Active(now time.Time) bool { return l != nil && now.Unix() < l.ExpiresAt }

// Policies returns every stored policy. Invalid documents are returned with
// Err set so the caller can report them without skipping the others.
func (s *Store) Policies(ctx context.Context) ([]PolicyItem, error) {
	p := dynamodb.NewQueryPaginator(s.api, &dynamodb.QueryInput{
		TableName:                 aws.String(s.table),
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: policyPK}},
	})
	var items []PolicyItem
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("query policies: %w", err)
		}
		for _, raw := range page.Items {
			var doc struct {
				SK     string `dynamodbav:"sk"`
				Policy string `dynamodbav:"policy"`
			}
			item := PolicyItem{}
			if err := attributevalue.UnmarshalMap(raw, &doc); err != nil {
				item.Err = fmt.Errorf("decode policy item: %w", err)
			} else if item.ID = doc.SK; doc.Policy == "" {
				item.Err = fmt.Errorf("policy %q has no policy attribute", doc.SK)
			} else if item.Policy, item.Err = policy.Parse([]byte(doc.Policy)); item.Err == nil && item.Policy.DBInstanceID != doc.SK {
				item.Err = fmt.Errorf("policy key %q does not match db_instance_id %q", doc.SK, item.Policy.DBInstanceID)
			}
			items = append(items, item)
		}
	}
	return items, nil
}

// Policy returns the stored policy of one instance.
func (s *Store) Policy(ctx context.Context, id string) (policy.Policy, error) {
	out, err := s.api.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		Key:            key(policyPK, id),
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return policy.Policy{}, fmt.Errorf("get policy of %s: %w", id, err)
	}
	doc, ok := out.Item["policy"].(*types.AttributeValueMemberS)
	if !ok {
		return policy.Policy{}, fmt.Errorf("policy of %s not found", id)
	}
	p, err := policy.Parse([]byte(doc.Value))
	if err != nil {
		return policy.Policy{}, err
	}
	if p.DBInstanceID != id {
		return policy.Policy{}, fmt.Errorf("policy key %q does not match db_instance_id %q", id, p.DBInstanceID)
	}
	return p, nil
}

// Instance returns the state and lock of an instance. A missing lock is nil.
func (s *Store) Instance(ctx context.Context, id string) (State, *Lock, error) {
	out, err := s.api.Query(ctx, &dynamodb.QueryInput{
		TableName:                 aws.String(s.table),
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: instancePK(id)}},
		ConsistentRead:            aws.Bool(true),
	})
	if err != nil {
		return State{}, nil, fmt.Errorf("query instance %s: %w", id, err)
	}
	var (
		state State
		lock  *Lock
	)
	for _, raw := range out.Items {
		sk, _ := raw["sk"].(*types.AttributeValueMemberS)
		if sk == nil {
			continue
		}
		switch sk.Value {
		case skState:
			err = attributevalue.UnmarshalMap(raw, &state)
		case skLock:
			lock = &Lock{}
			err = attributevalue.UnmarshalMap(raw, lock)
		}
		if err != nil {
			return State{}, nil, fmt.Errorf("decode %s item of %s: %w", sk.Value, id, err)
		}
	}
	return state, lock, nil
}

// Evaluation is the result of one evaluation, written to the STATE item.
type Evaluation struct {
	At          time.Time
	KnownClass  string
	Outcome     string
	Action      string
	TargetClass string
	Reason      string
	// CooldownUntil, when set, starts a cooldown (e.g. after a manual change).
	CooldownUntil *time.Time
	// ClassChangedAt, when set, records a class change made outside the
	// automation.
	ClassChangedAt *time.Time
	// Peak, when set, records a new peak hours check.
	Peak *PeakCheck
}

// PeakCheck is the result of a peak hours check (see State).
type PeakCheck struct {
	Key     string
	Through time.Time
	OK      bool
	Reason  string
}

// RecordEvaluation updates only the evaluator-owned attributes of STATE, so
// it never overwrites what the scaling workflow writes.
func (s *Store) RecordEvaluation(ctx context.Context, id string, ev Evaluation) error {
	update := "SET known_class = :kc, last_outcome = :o, last_action = :a, last_target_class = :t, last_reason = :r, last_evaluated_at = :at"
	values := map[string]types.AttributeValue{
		":kc": str(ev.KnownClass),
		":o":  str(ev.Outcome),
		":a":  str(ev.Action),
		":t":  str(ev.TargetClass),
		":r":  str(ev.Reason),
		":at": str(ev.At.UTC().Format(time.RFC3339Nano)),
	}
	if ev.CooldownUntil != nil {
		update += ", cooldown_until = :cd"
		values[":cd"] = str(ev.CooldownUntil.UTC().Format(time.RFC3339Nano))
	}
	if ev.ClassChangedAt != nil {
		update += ", class_changed_at = :cc"
		values[":cc"] = str(ev.ClassChangedAt.UTC().Format(time.RFC3339Nano))
	}
	if pc := ev.Peak; pc != nil {
		update += ", peak_key = :pk, peak_through = :pt, peak_ok = :pok, peak_reason = :pr"
		values[":pk"] = str(pc.Key)
		values[":pt"] = str(pc.Through.UTC().Format(time.RFC3339Nano))
		values[":pok"] = &types.AttributeValueMemberBOOL{Value: pc.OK}
		values[":pr"] = str(pc.Reason)
	}
	_, err := s.api.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 aws.String(s.table),
		Key:                       key(instancePK(id), skState),
		UpdateExpression:          aws.String(update),
		ExpressionAttributeValues: values,
	})
	if err != nil {
		return fmt.Errorf("record evaluation of %s: %w", id, err)
	}
	return nil
}

// RecordScalingStarted marks the class change requested by an execution.
func (s *Store) RecordScalingStarted(ctx context.Context, id, execution, from, to string, at time.Time) error {
	_, err := s.api.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        aws.String(s.table),
		Key:              key(instancePK(id), skState),
		UpdateExpression: aws.String("SET scaling_execution = :e, scaling_from = :f, scaling_to = :t, scaling_started_at = :at"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":e": str(execution), ":f": str(from), ":t": str(to), ":at": str(at.UTC().Format(time.RFC3339Nano)),
		},
	})
	if err != nil {
		return fmt.Errorf("record scaling start of %s: %w", id, err)
	}
	return nil
}

// ScalingResult is the outcome of a scaling execution.
type ScalingResult struct {
	At time.Time
	// Class is the class observed on the instance, so the evaluator does not
	// mistake the change for a manual one.
	Class         string
	Result        string
	Detail        string
	CooldownUntil time.Time
}

// RecordScalingResult stores the outcome and starts the cooldown.
func (s *Store) RecordScalingResult(ctx context.Context, id string, r ScalingResult) error {
	_, err := s.api.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.table),
		Key:       key(instancePK(id), skState),
		UpdateExpression: aws.String("SET known_class = :c, last_scaling_result = :r, last_scaling_detail = :d, " +
			"last_scaling_at = :at, cooldown_until = :cd REMOVE scaling_execution"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":c":  str(r.Class),
			":r":  str(r.Result),
			":d":  str(r.Detail),
			":at": str(r.At.UTC().Format(time.RFC3339Nano)),
			":cd": str(r.CooldownUntil.UTC().Format(time.RFC3339Nano)),
		},
	})
	if err != nil {
		return fmt.Errorf("record scaling result of %s: %w", id, err)
	}
	return nil
}

func key(pk, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": str(pk), "sk": str(sk)}
}

func str(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
