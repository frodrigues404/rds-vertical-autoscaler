# How it works

**Vertical** autoscaling of Amazon RDS instances: the autoscaler changes the
instance class **one size up** when the database is under pressure and **one
size down** when it is idle (e.g. `db.r6g.xlarge` ⇄ `db.r6g.2xlarge`).

The default rules are:

- **Scale up** at **any time**, up to **2 sizes above** the database's baseline
  class (`baseline_class`).
- **Scale down** **only in the RDS maintenance window**, up to **2 sizes below**
  the baseline class.
- After any change, **15 min** without a new action.
- Manual changes are respected (they count against the 2-size limit).
- It only acts when the instance is healthy (`available`, nothing pending).
- Every action (start, success and failure) can send a **Teams notification**
  (through Power Automate).

What it does **not** do:

- Change storage, Multi-AZ or any other instance setting.
- Aurora (only "classic" RDS: PostgreSQL, MySQL, MariaDB, Oracle, SQL Server).

---

## Overview

![Architecture](img/architecture.png)

```
                CloudWatch (RDS metrics)
                          │
         Alarms per database: scale-up and scale-down rules
                          │ <db>-scale-up goes into ALARM
                          ▼
EventBridge ──────► evaluator Lambda ◄────── EventBridge Scheduler (every 5 min)
 (immediately)            │
                          │ sets the alarm thresholds for the current class
                          │ checks the safeguards (lock, cooldown, status, limits, window...)
                          │ decides: nothing | blocked | simulation | scale
                          ▼
                Step Functions (one execution per database)
     Lock → Revalidate → ModifyDBInstance → Wait 60s ⟲ Check → Finalize
                          │                                       │
                          ▼                                       ▼
                     DynamoDB                         Teams (Power Automate)
        policies · state of each database · locks · cooldown
```

| Component | Role |
|---|---|
| **CloudWatch alarms** | Evaluate each database's rules. They are the "when to scale". |
| **EventBridge (alarm rule)** | Invokes the evaluator **immediately** when `<db>-scale-up` goes into `ALARM`. |
| **EventBridge Scheduler** | Invokes the evaluator every 5 min: re-evaluates alarms that stay in `ALARM`, updates alarm thresholds and checks scale-down inside the maintenance window. |
| **Evaluator Lambda** (`avaliador`) | Reads policies, state and alarms; applies the safeguards; decides; starts Step Functions. |
| **Step Functions** | Applies one database's class change safely, waiting between checks without keeping a Lambda running. |
| **Executor Lambda** (`executor`) | Step Functions tasks: lock, revalidation, `ModifyDBInstance`, finalization, failure handling and Teams notifications. |
| **Status Lambda** (`consulta`) | Checks every 60 s whether the change finished. |
| **DynamoDB** (`rds-scheduler`) | Policies, state of each database, cooldown and locks. |
| **`trava` CLI** | Manual lock of a database (maintenance). |

Everything is created by Terraform (`deploy/terraform`), one deployment per AWS
account. The Lambda images live in the ECR repository of `envs/registry`, in the
same account or in a central one.

---

## When it scales: the rules

Each database with a policy gets one CloudWatch alarm **per rule**, plus two
**composite** alarms that combine the rules of each direction:

| Composite | Rule | When it acts |
|---|---|---|
| `<db>-scale-up` | **any** scale-up rule in `ALARM` (OR) | at any time |
| `<db>-scale-down` | **all** scale-down rules in `ALARM` (AND) | only inside the maintenance window |

If both directions hold at the same time, **scaling up wins**.

### Scale up (any time)

| Metric | Rule | Alarm |
|---|---|---|
| CPU | >= 85% for 20 min | `up-cpu-85pct-20m` |
| CPU | >= 95% for 15 min | `up-cpu-95pct-15m` |
| CPU | >= 99% for 10 min | `up-cpu-99pct-10m` |
| Memory (in use) | >= 85% for 20 min | `up-memory-85pct-20m` |
| Memory (in use) | >= 95% for 15 min | `up-memory-95pct-15m` |
| Connections | >= 95% of the connection limit for 10 min | `up-connections-95pct-10m` |

### Scale down (maintenance window only, all together)

| Metric | Rule | Alarm |
|---|---|---|
| CPU | < 30% for 2 h | `down-cpu` |
| Connections | <= 50% of the connection limit for 2 h (the limit is twice the connected sessions) | `down-connections` |
| Swap | `SwapUsage` <= 64 MiB for 2 h (maximum of each 5 min) | `down-swap` |
| IOPS | `ReadIOPS + WriteIOPS` < 50% of the volume IOPS for 2 h | `down-iops` |
| Free memory | `FreeableMemory` > 25% of the **target class** memory for 2 h | `down-free-memory` |

The full alarm name is `rds-scheduler-<db>-<alarm>`.

The last three rules answer "does the current load fit in the smaller class?"
better than memory usage alone:

- **Volume IOPS**: on `io1`/`io2`/`gp3`, the provisioned IOPS (on `gp3`, RDS
  reports the baseline: 3,000, or 12,000 from 400 GiB on some engines); on
  `gp2`, the baseline of 3 IOPS per GiB (min 100, max 64,000), without burst.
  Magnetic storage (`standard`) has no baseline IOPS: a policy with `iops` on
  such a database fails in the evaluator.
- **Free memory of the target class**: what the database uses today must fit
  in the smaller class with room to spare. E.g. from `db.r6g.xlarge` (32 GiB) to
  `db.r6g.large` (16 GiB), free memory must stay above 4 GiB. The target class
  is the one the scale down would pick (limits, `allowed_classes` and classes
  RDS offers); with no smaller class possible, the rule never holds.
- **Swap**: idle databases often keep a few MiB of swap untouched for days, so
  "swap = 0" would block the scale down forever. The rule accepts up to `max_mb`
  (64 MiB in the default rules); `max_mb` missing or 0 = no swap at all.

The old rule "memory in use < 35% for 2 h" (`memory` in `scale_down`) is still
supported, but it is no longer in the default rules.

### Scale down over the peak hours (`peak_hours`)

The maintenance window is usually at night, when any database looks idle: the
2 h before it do not show whether the smaller class holds the day. With
`peak_hours` in the policy, the scale-down rules are evaluated **only within the
peak hours** given by the database owners, and the change still happens **in
the maintenance window**:

```
02:00 ──────── peak hours (owners) ──────── 18:00        20:00 maintenance window
      every scale-down rule, every 5 min point                └─► scale down
```

```json
"scale_down": {
  "peak_hours": {"start": "02:00", "end": "18:00", "timezone": "America/Sao_Paulo",
                 "days": ["mon", "tue", "wed", "thu", "fri"], "lookback_days": 7},
  "cpu": {"below_pct": 30},
  "connections": {"below_pct": 50},
  "swap": {"max_mb": 64},
  "iops": {"below_pct": 50},
  "free_memory": {"above_pct": 25}
}
```

- **Which periods**: every peak period on the `days` (default Mon–Fri) within the
  last `lookback_days` days (default 7, max 31, today included) that has
  already ended. **All** of them must pass: one quiet holiday is not enough.
- **How it measures**: every 5 min average of every period must meet every rule
  (swap: the maximum of each 5 min). If a period misses more than 10% of its
  points, it does not scale down (missing data never allows it).
- **Current class only**: every evaluated period must have run on the current
  class. After a change (automatic or manual), the database needs
  `lookback_days` days of peak on the new class before scaling down again: **at
  most one size per observation period**.
- **Points not evaluated** (and not counted in the coverage), on any database:
  - **the RDS backup window** (the instance's `PreferredBackupWindow`): the
    automated backup raises CPU and IOPS every day and is not application load.
    To evaluate these points too: `"include_backup_window": true`;
  - **the warm-up after the instance starts** (`warmup_minutes`, default **60**;
    0 = evaluate everything): when the instance comes back after more than 15 min
    without metrics (stopped by an office-hours scheduler, rebooted, restored),
    the first minutes have cold caches and recompilations (an Oracle instance
    started every morning stayed at 43–72% CPU for ~35 min). An instance that
    stays up never has points skipped for this.
  The result says how many points were skipped. Time with the instance stopped
  still counts as missing data: a peak that starts long before the instance
  does fails the 90% coverage.
- **No `minutes`**: the rules have no window of their own (the peak is the window).
- **No scale-down alarms**: CloudWatch cannot evaluate only part of the day. The
  evaluator reads the metrics with `GetMetricData`, once when each peak period
  ends (the result is kept in the database state, fields `peak_*`), and reuses
  it until the next period, a class change or a rule change.
- **Notice**: when the peak passes the rules outside the window, Teams gets
  "Scale down previsto" (scale down planned) with the target class and the time
  of the next window (once; again only if the situation changes). In
  `simulation`, the notice says it will only be simulated.
- Scale up does not change: alarms, at any time.

The template is in `examples/templates/default-rules-peak-hours.json`.

### How each rule is measured

- **"for N minutes" = every datapoint of the window** must cross the threshold
  (average of each minute; for windows above 1 h, average of each 5 min). A
  single minute below resets the count. To tolerate oscillation, a rule accepts
  `"datapoints"` (e.g. `{"above_pct": 85, "minutes": 20, "datapoints": 18}` = 18
  of the 20 minutes).
- **Missing data never fires** (`treat_missing_data = notBreaching`).
- **Memory** = share of the class memory in use: `1 − FreeableMemory / class memory`
  (e.g. on a `db.r6g.xlarge`, 32 GiB, "usage >= 85%" = free memory <= 4.8 GiB).
- **Connections** = `DatabaseConnections` against the parameter group limit:
  `max_connections`, or `processes` on Oracle (each dedicated session is a
  process, so it is reached before `sessions`). If the value is a formula (AWS
  default, e.g. `LEAST({DBInstanceClassMemory/9531392},5000)`), it is computed
  with the class memory. AWS reserves a little memory for the OS, so the
  computed limit is slightly above the real one. For an exact value, set
  `max_connections` in the policy.
- Delay: on top of the rule window, CloudWatch publishes metrics with ~1–2 min
  of delay.

### Thresholds that depend on the class

Memory, connection, IOPS and free-memory thresholds **change with the class**
(or with the storage, for IOPS) (memory and the connection limit double with
each size). So:

1. Terraform creates these alarms with a threshold that **never fires**.
2. On every run, the evaluator computes the right threshold for the current
   class and **updates the alarm** when it differs (event `alarm_threshold_updated`).
3. In the run where a threshold changes, the evaluator **does not decide** (the
   alarm state still reflects the old threshold) and evaluates again on the next run.

So right after a `terraform apply`, and after every class change, the memory,
connection, IOPS and free-memory rules take effect within ~5 min. CPU and swap
thresholds are fixed and live in Terraform.

---

## What happens when a rule fires

### 1. Evaluator: safeguards before deciding

The alarm says "should it scale?". The evaluator still checks, in this order:

| Check | If it fails |
|---|---|
| Policy enabled (`enabled`) | nothing happens |
| Instance `available` | `blocked: instance_not_available` |
| No pending modifications in RDS | `blocked: pending_modification` |
| No lock (manual or from another change) | `blocked: locked` |
| Outside the **cooldown** | `blocked: cooldown` |
| Current class in the same family as `baseline_class` | `blocked: unsupported_class` |
| Current class within the limits (baseline ± 2) | `blocked: outside_policy_limits` |
| Scale down: inside the maintenance window | `blocked: outside_maintenance_window` |
| A larger/smaller allowed and compatible class exists | `blocked: at_max_class` / `at_min_class` |
| Scale up: the instance is Multi-AZ, or `allow_single_az_scale_up: true` | `blocked: single_az` |
| `apply_immediately: true` | `blocked: not_authorized` (only logged) |

If everything passes:

- `mode: simulation` → logs **what it would do** (`simulated`) without changing
  anything.
- `mode: automatic` → starts Step Functions (`scale_requested`).

Each action is always **one size at a time**, within the limits, the
`allowed_classes` list (if any) and the classes RDS offers for the database's
engine/version/storage.

### Size limits and manual changes

Limits are counted from `baseline_class` (the database's "normal" size), not
from the current class. Example with `baseline_class: db.r6g.xlarge`:

```
db.r6g.large ← db.r6g.xlarge → db.r6g.2xlarge → db.r6g.4xlarge
  (minimum)      (baseline)                       (maximum)
```

- If someone scales the database **by hand** to `4xlarge`, the autoscaler does
  not go further up (it is at the maximum).
- If someone moves the database **by hand outside** the limits (e.g. `8xlarge`,
  or another family), the autoscaler **leaves it alone** in both directions
  (`outside_policy_limits`).
- Every detected manual change also starts the cooldown.

### 2. Step Functions: the class change

| Step | What it does |
|---|---|
| **AcquireLock** | Locks the database in DynamoDB (atomic: one execution per database). If it is already locked, ends without touching anything. |
| **Prepare** | Revalidates everything with current data: policy, RDS status, class, target class compatibility, kill switch, allowed instances and, for scale-down, the maintenance window. |
| **Modify** | `ModifyDBInstance` with `ApplyImmediately`. If retried, it does not request the change twice. **Teams: started.** |
| **Wait + Check** | Waits 60 s and checks RDS, until the new class is `available` with nothing pending. At most 90 checks (~90 min). |
| **Finalize** | Records the new class, starts the **cooldown** and releases the lock. **Teams: completed.** |
| **HandleFailure** | On any error (see "Failures"). **Teams: failed.** |

> ⚠️ A class change **takes the database down for a few minutes**. Single-AZ:
> a restart of a couple of minutes inside a 10–15 min change. Multi-AZ: only the
> failover (~1–2 min); measured at about 1 minute in a stress test.

---

## Notifications (Teams, optional)

Without a URL, notifications are off and scaling works the same. The executor
sends an **Adaptive Card** (version 1.4) to a Power Automate flow, which posts it
to a Teams channel or chat. The request body depends on the flow
(`notification_format` in the module):

- `card` (default): the Adaptive Card itself at the root (`"type": "AdaptiveCard"`),
  for flows that pass the body straight to "Post card in a chat or channel";
- `message`: the card inside `message`/`attachments`, as in the Teams template
  "Post to a channel when a webhook request is received".

The error `Property 'type' must be 'AdaptiveCard'` means the flow expects `card`.

| When | Color | Content |
|---|---|---|
| Change started | blue | database, class from → to, account/region, execution, reason (rules in ALARM) |
| Change completed | green | the same + duration and end of the cooldown |
| Change failed | red | the same + error and what to do (e.g. database locked for review) |
| Simulation (`mode: simulation`) | yellow | "SIMULAÇÃO": the change that would be made, marked as not applied, and the reason. Once when the condition starts (or changes target), not on every run |
| Scale down planned (`peak_hours`) | blue | "Scale down previsto": the peak hours passed the rules; target class and the next maintenance window. Once, outside the window |

It also notifies when the evaluator decided to scale but could not start Step
Functions. A failure to send a notification is logged and **never** stops the
change. The card texts are in Portuguese (`internal/workflow`,
`internal/evaluator`).

**Setup:** the flow URL carries the access signature, so it stays out of the
repository. Test the URL and write it to the environment's
`secret.auto.tfvars` (git-ignored and read automatically by Terraform, so it is
not lost on a later apply):

```bash
scripts/notify-test.sh 'https://...'            # sends a test card (card format)
echo 'notification_webhook_url = "https://..."' > deploy/terraform/envs/<env>/secret.auto.tfvars
make tf-plan ENV=<env> && make tf-apply ENV=<env>
```

---

## Cooldown

### What it is

A **waiting period after a class change**, during which the autoscaler **does
not act on that database again**, even if an alarm is in `ALARM`. It is set per
database in `cooldown_minutes` (default rules: **15 min**).

### Why it exists

Right after a change, the metrics do not reflect the new class yet: the
database has just restarted (cold cache, connections coming back) and the alarm
windows still include minutes of the old class. The cooldown gives the new
class time to show whether it solved the problem. If it did not, the next size
comes after.

### When the cooldown starts

| Situation | Duration |
|---|---|
| Change completed successfully | policy `cooldown_minutes` |
| Change failed and the database stayed stable | policy `cooldown_minutes` |
| **Change undone by another tool** (e.g. Crossplane/Terraform reverting it) | **24 h**: avoids flipping the class back and forth, taking the database down every time |
| Failure with the database possibly still changing | **12 h**, together with a lock (see "Failures") |
| Class changed by hand (outside the autoscaler) | policy `cooldown_minutes` |

### How to see it

```bash
make trava ARGS='status -db my-database'
```

### Cooldown vs. lock

| | Cooldown | Lock |
|---|---|---|
| Created by | the autoscaler itself, after a change | a change in progress, or a person (`trava lock`) |
| Purpose | wait for the new class to settle | prevent changes during an operation or maintenance |
| Ends | on its own, at the recorded time | when released (`trava unlock`) or when it expires |

---

## Manual lock (maintenance)

Before a maintenance (patch, upgrade, migration), lock the database so the
autoscaler does not touch it:

```bash
make trava ARGS='lock   -db orders-db -ttl 2h -reason "patch 18.5"'
make trava ARGS='status -db orders-db'
make trava ARGS='unlock -db orders-db'
make trava ARGS='unlock -db orders-db -force'   # removes a lock held by someone else or an execution
```

- The lock is **atomic**: if the database is already locked (by someone else or
  by a change in progress), `lock` fails and says who holds it and until when.
- Every lock **expires** (`-ttl`, default 2 h, maximum 7 days): a forgotten lock
  does not block the database forever.
- Only the owner releases it; `-force` removes any lock (careful: if it belongs
  to a change in progress, check the database in the console first).

> The RDS maintenance window is also where AWS applies patches. If an AWS
> maintenance is pending, the instance has pending modifications and the
> autoscaler does not act (`pending_modification`).

---

## Failures

| Situation | What happens |
|---|---|
| Database locked when the execution starts | Ends without touching anything (`LockNotAcquired`). |
| Revalidation fails (policy changed, class changed, left the window, kill switch...) | Records the failure, releases the lock, starts the cooldown, notifies Teams. |
| RDS enters an unrecoverable state (`incompatible-*`, `failed`...) | Fails immediately, without waiting for the limit. |
| Change **undone** by another tool (IaC) | Fails immediately (`ConflictError`), **24 h** cooldown. |
| Change does not finish in ~90 min | Fails on timeout. |
| Any failure **with the database possibly still changing** | **Keeps the lock for 12 h** and marks it `stuck`: nothing touches the database until someone checks it. |

> Databases managed by Crossplane or Terraform: the IaC tool reverts the change.
> In Crossplane, move `instanceClass` to `spec.initProvider`; in Terraform, use
> `lifecycle { ignore_changes = [instance_class] }`.

---

## Database policy

File `deploy/terraform/envs/<env>/policies/<db>.json` (one per database).
Terraform creates the alarms from it and stores the policy in DynamoDB. A
template with the default rules is in `examples/templates/default-rules.json`.

```json
{
  "db_instance_id": "my-database",
  "enabled": true,
  "mode": "automatic",
  "baseline_class": "db.t3.micro",
  "max_steps_up": 2,
  "max_steps_down": 2,
  "apply_immediately": true,
  "cooldown_minutes": 15,
  "scale_up": {
    "cpu": [
      {"above_pct": 85, "minutes": 20},
      {"above_pct": 95, "minutes": 15},
      {"above_pct": 99, "minutes": 10}
    ],
    "memory": [
      {"above_pct": 85, "minutes": 20},
      {"above_pct": 95, "minutes": 15}
    ],
    "connections": [
      {"above_pct": 95, "minutes": 10}
    ]
  },
  "scale_down": {
    "cpu": {"below_pct": 30, "minutes": 120},
    "connections": {"below_pct": 50, "minutes": 120},
    "swap": {"max_mb": 64, "minutes": 120},
    "iops": {"below_pct": 50, "minutes": 120},
    "free_memory": {"above_pct": 25, "minutes": 120}
  }
}
```

| Field | Meaning |
|---|---|
| `enabled` | Turns the autoscaler on/off for the database. |
| `mode` | `simulation` (only logs what it would do; **default**) or `automatic`. |
| `baseline_class` | The database's reference size; limits are counted from it. |
| `max_steps_up` / `max_steps_down` | How many sizes above/below the baseline (default **2**). |
| `allowed_classes` | Optional: restricts to a list of classes. |
| `apply_immediately` | Authorizes the immediate change. `false` = only logs the decision. |
| `cooldown_minutes` | Wait after a change (see "Cooldown"). |
| `allow_single_az_scale_up` | Optional, default `false`: allows scaling up a **Single-AZ** instance. A Single-AZ instance is offline for the whole class change (10 to 15 min), and a scale up happens under load, so it is refused by default (`blocked: single_az`). Scale down, in the maintenance window, is not affected. |
| `max_connections` | Optional: connection limit, instead of the one read from the parameter group. |
| `scale_up.cpu` / `memory` / `connections` | Lists of scale-up rules (any one is enough). `above_pct` + `minutes` (+ optional `datapoints`). |
| `scale_down` | Optional (without it, the database only scales up). Scale-down rules, all together, each optional: `cpu`, `memory`, `connections` and `iops` with `below_pct`; `free_memory` with `above_pct` (of the target class memory); `swap` with `max_mb` (MiB tolerated, default 0). All with `minutes` (above 60 min, a multiple of 5) and optional `datapoints`, except with `peak_hours`. |
| `scale_down.peak_hours` | Optional: evaluates the scale down over the peak hours (see "Scale down over the peak hours"): `start`/`end` (`HH:MM`, multiples of 5 min; `end` <= `start` = ends the next day), `timezone`, `days` (default Mon–Fri), `lookback_days` (default 7), `warmup_minutes` (default 60) and `include_backup_window` (default `false`). |

Unknown fields are **rejected** (catches typos), and the test
`internal/policy/files_test.go` validates every policy file in the repository.
Changing a rule's percentage or time changes the alarm name: Terraform
recreates that alarm.

---

## Global safety switches

| Control | Where | Effect |
|---|---|---|
| `force_simulation` | Terraform (per account) | Kill switch: forces **every** policy into simulation. |
| `modifiable_db_instances` | Terraform (per account) | Only these databases can be modified; enforced in **IAM** and in the Lambda. |
| `schedule_enabled` | Terraform | Turns off the periodic schedule (and with it, scale-down). |
| `mode`, `enabled`, `apply_immediately` | Policy | Per-database control. |

---

## Operations

```bash
# Deploy / update (review the plan before applying)
make push-images            # build + push the images to ECR (envs/registry)
# Teams notifications: URL in deploy/terraform/envs/<env>/secret.auto.tfvars
make tf-plan && make tf-apply

# Destroy the account's stack (keeps ECR and the images)
make tf-destroy

# State of a database
make trava ARGS='status -db my-database'

# Test the whole flow without load (REALLY scales if mode=automatic)
aws cloudwatch set-alarm-state --profile <profile> --region us-east-1 \
  --alarm-name rds-scheduler-my-database-scale-up \
  --state-value ALARM --state-reason "manual test"
```

Where to look:

- **CloudWatch → Alarms**, filter `rds-scheduler-<db>`: the `scale-up`/`scale-down`
  composites and each rule, with graph, threshold and history.
- **CloudWatch → Log groups → `/aws/lambda/rds-scheduler-avaliador`**: one
  decision per database and run. Logs Insights example:
  `fields @timestamp, db_instance_id, outcome, block_reason, reason | filter ispresent(outcome) | sort @timestamp desc`
- **Step Functions → `rds-scheduler-scaling`**: each change, step by step, with
  input/output and errors (90-day history).
- **DynamoDB → `rds-scheduler`**: state of each database (`DB#<db>` / `STATE`).
- **Teams**: the notifications of each change.

---

## Known limitations

- **Organization SCPs may block logs**: if an SCP denies `logs:CreateLogStream`
  or `logs:CreateLogDelivery`, the Lambdas or Step Functions run without logs
  (set `state_machine_logs_enabled = false`). Decisions stay visible in DynamoDB
  (last decision), Step Functions and the Teams notifications.
- **Scale-down and formula-based connection limits**: when the connection limit
  comes from a formula, it halves together with the memory. A database with
  connections at 50% of the limit can get close to 100% of the new limit after
  scaling down and trigger the scale-up rule. Review databases with many
  connections.
- **Oracle memory**: with `memory_target` at 3/4 of the RAM, memory in use stays
  around 75–80% on any class, so the old `memory` scale-down rule never holds.
  The default rules use `free_memory`, `swap` and `iops` instead.
- **The maintenance window must be longer than the schedule interval** (5 min).
  The change starts inside the window but may finish after it.
- **`t3`/`t4g` instances** use CPU credits: without credits (`standard` mode), CPU
  is capped at the baseline and the CPU rules do not fire. `m`/`r` families do
  not have this problem.
- **Validate every new database in `simulation`** before switching to `automatic`.

## Cost

About US$ 2.20 per database per month: 11 metric alarms, the IOPS one billed as
2 metrics (~US$ 1.20), 2 composites (~US$ 1.00) and Lambda/DynamoDB (cents).
With `peak_hours` there are no scale-down alarms (one composite and 5 metric
alarms less) and a few `GetMetricData` calls per day. The relevant cost is the **larger
instance** while the database stays scaled up; scaling down in the maintenance
window gives that back.
