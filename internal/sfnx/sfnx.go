// Package sfnx starts the per-instance scaling workflow in Step Functions.
package sfnx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"

	"rds-scheduler/internal/decision"
	"rds-scheduler/internal/workflow"
)

// API is the subset of the Step Functions client used here.
type API interface {
	StartExecution(ctx context.Context, in *sfn.StartExecutionInput, opts ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
}

// Starter starts scaling executions.
type Starter struct {
	api API
	arn string
}

// New returns a starter for the given state machine.
func New(api API, stateMachineARN string) *Starter { return &Starter{api: api, arn: stateMachineARN} }

// ExecutionName is deterministic per instance and minute, so a repeated
// evaluation cannot start a second execution for the same decision.
func ExecutionName(id string, at time.Time) string {
	return fmt.Sprintf("%s-%s", id, at.UTC().Format("20060102T1504"))
}

// Start starts an execution for the decision and returns its ARN. An
// execution already started for the same minute is not an error.
func (s *Starter) Start(ctx context.Context, d decision.Decision, at time.Time) (string, error) {
	input, err := json.Marshal(workflow.Job{Decision: d})
	if err != nil {
		return "", fmt.Errorf("encode execution input: %w", err)
	}
	out, err := s.api.StartExecution(ctx, &sfn.StartExecutionInput{
		StateMachineArn: aws.String(s.arn),
		Name:            aws.String(ExecutionName(d.DBInstanceID, at)),
		Input:           aws.String(string(input)),
	})
	var exists *types.ExecutionAlreadyExists
	if errors.As(err, &exists) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("start scaling execution for %s: %w", d.DBInstanceID, err)
	}
	return aws.ToString(out.ExecutionArn), nil
}
