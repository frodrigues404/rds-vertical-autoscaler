// Command consulta is the Lambda that checks whether a class change finished.
// Step Functions calls it between waits, so no Lambda runs during the change.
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
	lambda.Start(h.Check)
}
