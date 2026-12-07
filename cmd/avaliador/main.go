// Command avaliador is the evaluator Lambda. It runs when a scale up alarm
// enters ALARM (EventBridge) and periodically (EventBridge Scheduler), keeps
// the class-relative alarm thresholds up to date and evaluates every policy
// against the current alarm states. Outside Lambda it
// runs a single cycle, which is the local test mode.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sfn"

	"rds-scheduler/internal/alarms"
	"rds-scheduler/internal/audit"
	"rds-scheduler/internal/env"
	"rds-scheduler/internal/evaluator"
	"rds-scheduler/internal/notify"
	"rds-scheduler/internal/peak"
	"rds-scheduler/internal/rdsx"
	"rds-scheduler/internal/sfnx"
	"rds-scheduler/internal/store"
)

func main() {
	log := audit.NewLogger(os.Stdout)
	ev, err := build(context.Background(), log)
	if err != nil {
		log.Error("startup failed", "error", err.Error())
		os.Exit(1)
	}

	// The trigger (schedule or alarm event) does not matter: every run
	// evaluates all policies against the current alarm states.
	handler := func(ctx context.Context, _ json.RawMessage) (evaluator.Summary, error) { return ev.Run(ctx) }

	if os.Getenv("AWS_LAMBDA_RUNTIME_API") != "" {
		lambda.Start(handler)
		return
	}
	summary, err := handler(context.Background(), nil)
	if err != nil {
		log.Error("evaluation failed", "error", err.Error())
		os.Exit(1)
	}
	out, _ := json.Marshal(summary)
	fmt.Fprintln(os.Stderr, string(out))
}

func build(ctx context.Context, log *slog.Logger) (*evaluator.Evaluator, error) {
	table, err := env.Required("TABLE_NAME")
	if err != nil {
		return nil, err
	}
	prefix := os.Getenv("ALARM_PREFIX")
	if prefix == "" {
		prefix = "rds-scheduler"
	}
	concurrency, err := env.Int("CONCURRENCY", 10)
	if err != nil {
		return nil, err
	}
	forceSim, err := env.Bool("FORCE_SIMULATION", false)
	if err != nil {
		return nil, err
	}

	notifier, err := notify.FromEnv()
	if err != nil {
		return nil, err
	}

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}

	cw := cloudwatch.NewFromConfig(cfg)
	ev := &evaluator.Evaluator{
		Store:   store.New(env.DynamoDB(cfg), table),
		RDS:     rdsx.New(rds.NewFromConfig(cfg)),
		Alarms:  alarms.NewReader(cw, prefix),
		Metrics: peak.NewFetcher(cw),
		Audit:   audit.New(log),
		Notify:  notifier,
		Now:     time.Now,
		Config: evaluator.Config{
			AlarmPrefix:     prefix,
			Concurrency:     concurrency,
			ForceSimulation: forceSim,
		},
	}
	if arn := os.Getenv("STATE_MACHINE_ARN"); arn != "" {
		ev.Starter = sfnx.New(sfn.NewFromConfig(cfg), arn)
	}
	log.Info("evaluator configured", "table", table, "alarm_prefix", prefix,
		"force_simulation", forceSim, "workflow_configured", ev.Starter != nil, "notifications", ev.Notify != nil)
	return ev, nil
}
