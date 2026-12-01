// Command executor is the Lambda that runs the acquire, prepare, modify,
// finalize and fail steps of the scaling state machine.
package main

import (
	"context"
	"os"

	"github.com/aws/aws-lambda-go/lambda"

	"rds-scheduler/internal/audit"
	"rds-scheduler/internal/workflow"
)

func main() {
	log := audit.NewLogger(os.Stdout)
	h, err := workflow.FromEnv(context.Background(), log)
	if err != nil {
		log.Error("startup failed", "error", err.Error())
		os.Exit(1)
	}
	lambda.Start(h.Execute)
}
