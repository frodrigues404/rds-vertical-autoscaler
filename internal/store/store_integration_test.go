package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// newLocalStore creates a fresh table in DynamoDB Local. Run with
// DYNAMODB_ENDPOINT=http://localhost:8000 (make ddb-local).
func newLocalStore(t *testing.T) *Store {
	t.Helper()
	ep := os.Getenv("DYNAMODB_ENDPOINT")
	if ep == "" {
		t.Skip("DYNAMODB_ENDPOINT not set")
	}
	api := dynamodb.New(dynamodb.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(ep),
		Credentials:  credentials.NewStaticCredentialsProvider("local", "local", ""),
	})
	table := fmt.Sprintf("test-%d", time.Now().UnixNano())
	ctx := context.Background()
	_, err := api.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName: aws.String(table),
		AttributeDefinitions: []types.AttributeDefinition{
			{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS},
			{AttributeName: aws.String("sk"), AttributeType: types.ScalarAttributeTypeS},
		},
		KeySchema: []types.KeySchemaElement{
			{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash},
			{AttributeName: aws.String("sk"), KeyType: types.KeyTypeRange},
		},
		BillingMode: types.BillingModePayPerRequest,
	})
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	t.Cleanup(func() { api.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String(table)}) })
	return New(api, table)
}

func TestLockLifecycle(t *testing.T) {
	s := newLocalStore(t)
	ctx := context.Background()
	now := time.Now()

	if _, err := s.AcquireLock(ctx, "db1", "manual:ana", "patch", time.Hour, now); err != nil {
		t.Fatalf("first acquire: %v", err)
	}

	// Another owner is refused and told who holds the lock.
	_, err := s.AcquireLock(ctx, "db1", "exec-1", "scaling", time.Hour, now)
	var locked *LockedError
	if !errors.As(err, &locked) || locked.Lock.Owner != "manual:ana" || locked.Lock.Reason != "patch" {
		t.Fatalf("second owner: err = %v", err)
	}

	// The same owner extends its lock.
	if _, err := s.AcquireLock(ctx, "db1", "manual:ana", "patch", 2*time.Hour, now); err != nil {
		t.Fatalf("re-acquire by owner: %v", err)
	}
	_, lock, _ := s.Instance(ctx, "db1")
	if lock == nil || lock.ExpiresAt != now.Add(2*time.Hour).Unix() {
		t.Fatalf("lock not extended: %+v", lock)
	}

	// Only the owner releases it.
	if err := s.ReleaseLock(ctx, "db1", "exec-1"); !errors.As(err, &locked) {
		t.Fatalf("release by other owner: err = %v", err)
	}
	if err := s.ReleaseLock(ctx, "db1", "manual:ana"); err != nil {
		t.Fatalf("release by owner: %v", err)
	}
	if err := s.ReleaseLock(ctx, "db1", "manual:ana"); err != nil {
		t.Fatalf("release of missing lock: %v", err)
	}
	if _, lock, _ := s.Instance(ctx, "db1"); lock != nil {
		t.Fatalf("lock still present: %+v", lock)
	}
}

func TestExpiredLockCanBeTaken(t *testing.T) {
	s := newLocalStore(t)
	ctx := context.Background()
	past := time.Now().Add(-3 * time.Hour)
	if _, err := s.AcquireLock(ctx, "db1", "exec-old", "scaling", time.Hour, past); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcquireLock(ctx, "db1", "exec-new", "scaling", time.Hour, time.Now()); err != nil {
		t.Fatalf("expired lock should be taken: %v", err)
	}
}

func TestConcurrentAcquireHasOneWinner(t *testing.T) {
	s := newLocalStore(t)
	ctx := context.Background()
	now := time.Now()
	errs := make(chan error, 10)
	for i := range 10 {
		go func() {
			_, err := s.AcquireLock(ctx, "db1", fmt.Sprintf("exec-%d", i), "scaling", time.Hour, now)
			errs <- err
		}()
	}
	wins := 0
	for range 10 {
		if <-errs == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("winners = %d, want 1", wins)
	}
}

func TestForceRelease(t *testing.T) {
	s := newLocalStore(t)
	ctx := context.Background()
	if old, err := s.ForceReleaseLock(ctx, "db1"); err != nil || old != nil {
		t.Fatalf("force release without lock: %v, %v", old, err)
	}
	s.AcquireLock(ctx, "db1", "exec-1", "scaling", time.Hour, time.Now())
	old, err := s.ForceReleaseLock(ctx, "db1")
	if err != nil || old == nil || old.Owner != "exec-1" {
		t.Fatalf("force release: %+v, %v", old, err)
	}
}

func TestScalingStateKeepsEvaluatorFields(t *testing.T) {
	s := newLocalStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s.RecordEvaluation(ctx, "db1", Evaluation{At: now, KnownClass: "db.t3.micro", Outcome: "scale_requested", Action: "scale_up"})
	s.RecordScalingStarted(ctx, "db1", "exec-1", "db.t3.micro", "db.t3.small", now)

	st, _, _ := s.Instance(ctx, "db1")
	if st.ScalingExecution != "exec-1" || st.LastOutcome != "scale_requested" {
		t.Fatalf("after start: %+v", st)
	}

	s.RecordScalingResult(ctx, "db1", ScalingResult{At: now, Class: "db.t3.small", Result: "succeeded", CooldownUntil: now.Add(30 * time.Minute)})
	st, _, _ = s.Instance(ctx, "db1")
	if st.ScalingExecution != "" || st.KnownClass != "db.t3.small" || st.LastScalingResult != "succeeded" ||
		!st.CooldownUntil.Equal(now.Add(30*time.Minute)) || st.LastOutcome != "scale_requested" {
		t.Fatalf("after result: %+v", st)
	}
}
