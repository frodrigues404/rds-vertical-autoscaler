// Command trava manages the manual lock that stops the autoscaler from
// changing an instance, e.g. during a maintenance.
//
//	trava lock   -db orders-db -ttl 2h -reason "patch 18.5"
//	trava unlock -db orders-db
//	trava unlock -db orders-db -force   # removes a lock of any owner
//	trava status -db orders-db
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/user"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"

	"rds-scheduler/internal/env"
	"rds-scheduler/internal/store"
)

const usage = `usage: trava <lock|unlock|status> -db <instance> [flags]

  lock    -db X -ttl 2h -reason "..." [-owner manual:you]
  unlock  -db X [-owner manual:you] [-force]
  status  -db X

TABLE_NAME selects the table (default rds-scheduler).`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd := args[0]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	db := fs.String("db", "", "RDS instance identifier")
	owner := fs.String("owner", defaultOwner(), "lock owner")
	ttl := fs.Duration("ttl", 2*time.Hour, "lock duration (lock)")
	reason := fs.String("reason", "", "why the instance is locked (lock)")
	force := fs.Bool("force", false, "remove the lock whoever owns it (unlock)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *db == "" {
		return errors.New("-db is required\n\n" + usage)
	}

	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return fmt.Errorf("load AWS config: %w", err)
	}
	table := os.Getenv("TABLE_NAME")
	if table == "" {
		table = "rds-scheduler"
	}
	st := store.New(env.DynamoDB(cfg), table)
	now := time.Now()

	switch cmd {
	case "lock":
		if *reason == "" {
			return errors.New("-reason is required")
		}
		if *ttl <= 0 || *ttl > 7*24*time.Hour {
			return errors.New("-ttl must be between 0 and 168h")
		}
		lock, err := st.AcquireLock(ctx, *db, *owner, *reason, *ttl, now)
		if err != nil {
			return err
		}
		fmt.Printf("locked %s by %s until %s\n", *db, lock.Owner, expires(lock))
	case "unlock":
		if *force {
			old, err := st.ForceReleaseLock(ctx, *db)
			if err != nil {
				return err
			}
			if old == nil {
				fmt.Printf("%s was not locked\n", *db)
				return nil
			}
			fmt.Printf("removed lock of %s held by %s (%s)\n", *db, old.Owner, old.Reason)
			if !isManual(old.Owner) {
				fmt.Println("warning: the lock belonged to a scaling execution; check the instance in the RDS console")
			}
			return nil
		}
		if err := st.ReleaseLock(ctx, *db, *owner); err != nil {
			return fmt.Errorf("%w (use -force to remove a lock of another owner)", err)
		}
		fmt.Printf("unlocked %s\n", *db)
	case "status":
		state, lock, err := st.Instance(ctx, *db)
		if err != nil {
			return err
		}
		if lock.Active(now) {
			fmt.Printf("locked by %s until %s: %s\n", lock.Owner, expires(*lock), lock.Reason)
		} else {
			fmt.Println("not locked")
		}
		if state.KnownClass != "" {
			cooldown := "none"
			if state.CooldownUntil.After(now) {
				cooldown = "until " + state.CooldownUntil.Local().Format(time.DateTime)
			}
			fmt.Printf("class %s, last outcome %q, cooldown %s, last scaling %q\n",
				state.KnownClass, state.LastOutcome, cooldown, state.LastScalingResult)
		}
	default:
		return errors.New(usage)
	}
	return nil
}

func defaultOwner() string {
	if u, err := user.Current(); err == nil {
		return "manual:" + u.Username
	}
	return "manual"
}

func isManual(owner string) bool { return strings.HasPrefix(owner, "manual:") }

func expires(l store.Lock) string { return time.Unix(l.ExpiresAt, 0).Local().Format(time.DateTime) }
