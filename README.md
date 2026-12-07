# RDS vertical autoscaler

Changes the instance class of Amazon RDS databases (non-Aurora) automatically:
one size up when the database is under pressure, one size down when it is idle,
within limits you define per database.

![Architecture](docs/img/architecture.png)

- **CloudWatch alarms decide.** One alarm per rule ("CPU above 85% for 20 min"),
  plus two composite alarms per database: `scale-up` (any rule) and
  `scale-down` (all rules).
- **A Go Lambda (evaluator)** runs when `scale-up` fires and every 5 minutes. It
  checks the safeguards and picks the next class.
- **Step Functions** applies the change: lock, revalidate, `ModifyDBInstance`,
  wait until `available`, record the cooldown.
- **DynamoDB** holds the policies, the state of each database and the locks.
- **Teams notifications** (optional) through a Power Automate flow.

Everything is deployed with Terraform from one JSON policy per database.

## Default rules

| Direction | When | Condition |
|---|---|---|
| Up, max 2 sizes | any time, any rule | CPU >= 85% for 20 min, >= 95% for 15 min, >= 99% for 10 min; memory in use >= 85% for 20 min, >= 95% for 15 min; connections >= 95% of the limit for 10 min |
| Down, max 2 sizes | maintenance window only, all rules for 2 h | CPU < 30%, connections <= 50% of the limit, swap <= 64 MiB, IOPS < 50% of the volume IOPS, free memory > 25% of the target class memory |

Optionally, the scale-down rules can be evaluated over the database's **peak
hours** (e.g. 08:00–18:00 on weekdays, for the last 7 days) instead of the 2 h
before a night-time maintenance window; the change still happens in the window.
See [`docs/how-it-works.md`](docs/how-it-works.md#scale-down-over-the-peak-hours-peak_hours).

Safeguards: one size per action, 15 minutes between actions, only when the
instance is `available`, never outside `baseline_class` ± `max_steps`, and it
stops acting if someone moves the class outside that range by hand. Scale up
of a **Single-AZ** instance is refused unless the policy sets
`allow_single_az_scale_up: true` (it would be offline for the whole change).

Rules are per database and fully configurable: see
[`examples/`](examples/) and [`docs/how-it-works.md`](docs/how-it-works.md).

## Requirements

- AWS account with permissions to create IAM roles, Lambda, Step Functions,
  EventBridge, DynamoDB, CloudWatch alarms and ECR
- [Terraform](https://developer.hashicorp.com/terraform/install) >= 1.10
- [AWS CLI v2](https://docs.aws.amazon.com/cli/latest/userguide/getting-started-install.html), with a profile for the account
- Docker able to build `linux/arm64` images (native on ARM, or QEMU/buildx on x86)
- Go 1.27 (only to run the tests), `jq`, `make`

## Deploy

All commands run from the repository root. `AWS_PROFILE` is your AWS CLI
profile; it defaults to `default`.

### 1. Create the image repository (ECR)

```bash
cp deploy/terraform/envs/registry/terraform.tfvars.example deploy/terraform/envs/registry/terraform.tfvars
# edit account_id (and region)

make ecr-init
make ecr-plan  AWS_PROFILE=my-profile
make ecr-apply AWS_PROFILE=my-profile
```

To keep the images in a central account, deploy `envs/registry` there, list the
other accounts in `consumer_account_ids` and pass `ECR_PROFILE=<central profile>`
to `make push-images`.

### 2. Write the policy of each database

One JSON file per database in `deploy/terraform/envs/example/policies/`:

```bash
cp examples/templates/default-rules.json deploy/terraform/envs/example/policies/my-database.json
```

Set at least:

- `db_instance_id`: the RDS instance identifier;
- `baseline_class`: the usual class of the instance. The automation stays within
  `max_steps_down` below and `max_steps_up` above it;
- `mode`: start with `simulation`.

For several accounts or environments, copy `envs/example` to `envs/<name>` and
use `ENV=<name>` in the commands below.

### 3. Configure the environment

```bash
cp deploy/terraform/envs/example/terraform.tfvars.example deploy/terraform/envs/example/terraform.tfvars
# edit account_id; keep modifiable_db_instances = [] for now
```

### 4. Build the images and deploy

```bash
make push-images AWS_PROFILE=my-profile   # builds, pushes and writes images.auto.tfvars.json
make tf-init
make tf-plan  AWS_PROFILE=my-profile      # review the plan
make tf-apply AWS_PROFILE=my-profile
```

`tf-apply` applies exactly the plan saved by `tf-plan`.

Keep `images.auto.tfvars.json` and `terraform.tfstate` safe: they are not in
git, and without the images file a plan removes the stack. For a team, move
the state to an S3 backend in `versions.tf`.

### 5. Check it

On the first run (up to 5 minutes), the evaluator only writes the class-dependent
connection thresholds for the current class. Decisions start on the next run.

- **CloudWatch → Alarms**, filter `rds-scheduler-`: the rules and the
  `scale-up`/`scale-down` composites;
- **CloudWatch → Log groups → `/aws/lambda/rds-scheduler-avaliador`**: one
  decision per database and run (`no_change`, `simulated`, `blocked`, `scale_requested`).

### 6. Turn it on

When the simulations look right, set `"mode": "automatic"` in the policy, add
the instance to `modifiable_db_instances` in `terraform.tfvars` and run
`make tf-plan` / `make tf-apply`. Both switches are needed for a real change.

To test the whole flow without load (this **really changes the class** when the
database is in automatic mode):

```bash
aws cloudwatch set-alarm-state --profile my-profile \
  --alarm-name rds-scheduler-my-database-scale-up \
  --state-value ALARM --state-reason "manual test"
```

A class change restarts the instance. With Multi-AZ, the downtime is the
failover (about 1 minute); with Single-AZ, it lasts the whole change (10 to 15
minutes). That is why scale up of a Single-AZ instance is blocked
(`blocked: single_az`) unless its policy sets `"allow_single_az_scale_up": true`;
the test instance in `deploy/terraform/test-rds` is Single-AZ, so set it there
before this test.

## Teams notifications (optional)

Without a URL, notifications are off and scaling works the same. They currently
work with a Power Automate flow triggered by an HTTP request that posts an
Adaptive Card to a Teams channel or chat.

```bash
scripts/notify-test.sh 'https://...flow-url...'          # sends a test card
echo 'notification_webhook_url = "https://...flow-url..."' > deploy/terraform/envs/example/secret.auto.tfvars
make tf-plan AWS_PROFILE=my-profile && make tf-apply AWS_PROFILE=my-profile
```

`secret.auto.tfvars` is git-ignored: the URL carries the flow signature. If the
flow uses the Teams "webhook request" template, set `notification_format =
"message"` (the default `card` posts the bare Adaptive Card). The card texts
are in Portuguese (`internal/workflow`, `internal/evaluator`).

Cards: started (blue), completed (green), failed (red) and simulation (yellow,
once per occurrence).

## Operations

```bash
# Lock a database (e.g. during maintenance), see its state, unlock
make trava ARGS='lock -db my-database -ttl 2h -reason "patching"' AWS_PROFILE=my-profile
make trava ARGS='status -db my-database' AWS_PROFILE=my-profile
make trava ARGS='unlock -db my-database' AWS_PROFILE=my-profile

# Remove the stack (keeps the ECR repository and images)
make tf-destroy AWS_PROFILE=my-profile
```

## Cost

About **US$ 2.20 per database per month** (11 metric alarms at US$ 0.10, the
IOPS one billed as 2 metrics, and 2 composite alarms at US$ 0.50). Lambda, Step Functions, DynamoDB and EventBridge
cost cents and mostly fit in the free tier. The real cost is the larger
instance while it stays scaled up.

## Good to know

- **Oracle:** the connection limit is read from `processes`. Oracle reserves
  3/4 of the RAM (`memory_target`), so memory usage stays around 75-80% on any
  class: the default scale-down rules use free memory against the target
  class, swap and IOPS instead of memory usage.
- **PostgreSQL:** 100% of `max_connections` is unreachable (superuser slots),
  so the default rule uses 95%.
- **"For 20 minutes" means 20 consecutive minutes** above the threshold. Use
  `"datapoints"` in a rule (e.g. 8 of 10) to accept bursts.
- **SCPs:** if your organization denies `logs:CreateLogDelivery`, set
  `state_machine_logs_enabled = false`.

## Development

```bash
make test        # unit tests
make ddb-local   # DynamoDB Local with the example policies
make test-integration
make run-avaliador AWS_PROFILE=my-profile   # one evaluation against real RDS/CloudWatch, local DynamoDB, simulation only
```

Layout:

```text
cmd/            Lambda entry points (avaliador = evaluator, executor, consulta = status check) and the lock CLI (trava)
internal/       policy, alarms, decision, evaluator, peak (peak-hours check), workflow, notify, RDS and DynamoDB clients
deploy/         Terraform module, environments (registry, example) and a pgbench load test
examples/       policy examples and templates
docs/           detailed documentation and the architecture diagram
```
