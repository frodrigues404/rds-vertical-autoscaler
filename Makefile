APPS ?= avaliador executor consulta
TAG  ?= dev
# Lambda runs on arm64; use ARCH=amd64 to run the image locally without emulation.
ARCH ?= arm64

# ENV selects deploy/terraform/envs/<ENV>; AWS_PROFILE is the AWS CLI profile
# of that account (e.g. make tf-plan ENV=prod AWS_PROFILE=prod).
ENV            ?= example
AWS_PROFILE    ?= default
AWS_REGION     ?= us-east-1
TABLE_NAME     ?= rds-scheduler
# Credentials are exported by the AWS CLI, which also resolves SSO settings
# the Go SDK does not (e.g. sso_role_name inside an sso-session section).
LOCAL_ENV = AWS_REGION=$(AWS_REGION) TABLE_NAME=$(TABLE_NAME) \
	DYNAMODB_ENDPOINT=http://localhost:8000 FORCE_SIMULATION=true

.PHONY: test test-integration vet fmt build $(APPS) ddb-local ddb-state ddb-stop run-avaliador run-avaliador-docker \
	ecr-init ecr-plan ecr-apply tf-init tf-plan tf-apply tf-destroy push-images trava

test:
	go test ./...

# Includes the lock tests against DynamoDB Local (make ddb-local first).
test-integration:
	DYNAMODB_ENDPOINT=http://localhost:8000 go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

build: $(APPS)

$(APPS):
	docker build --platform linux/$(ARCH) --build-arg APP=$@ -t rds-scheduler/$@:$(TAG) .

# DynamoDB Local with the table and the policies in examples/policies.
ddb-local:
	./scripts/local-ddb.sh

ddb-state:
	AWS_ACCESS_KEY_ID=local AWS_SECRET_ACCESS_KEY=local AWS_REGION=$(AWS_REGION) \
	aws dynamodb scan --endpoint-url http://localhost:8000 --table-name $(TABLE_NAME) --output json

ddb-stop:
	docker stop rds-scheduler-ddb

# One evaluation cycle against real RDS/CloudWatch and DynamoDB Local.
run-avaliador:
	$(AWS_CREDS) && \
	$(LOCAL_ENV) go run ./cmd/avaliador

# Runs the evaluator image under the Lambda Runtime Interface Emulator and
# invokes it once. Requires ARCH matching the host (amd64 on x86 machines).
RIE_DIR ?= $(HOME)/.aws-lambda-rie
run-avaliador-docker:
	@test -x $(RIE_DIR)/aws-lambda-rie || (mkdir -p $(RIE_DIR) && \
		curl -sSLo $(RIE_DIR)/aws-lambda-rie https://github.com/aws/aws-lambda-runtime-interface-emulator/releases/latest/download/aws-lambda-rie$(if $(filter arm64,$(ARCH)),-arm64,) && \
		chmod +x $(RIE_DIR)/aws-lambda-rie)
	$(AWS_CREDS) && \
	docker run -d --rm --name rds-scheduler-avaliador --network host \
		-v $(RIE_DIR):/aws-lambda --entrypoint /aws-lambda/aws-lambda-rie \
		-e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_SESSION_TOKEN \
		$(foreach v,$(LOCAL_ENV),-e $(v)) \
		rds-scheduler/avaliador:$(TAG) /bootstrap >/dev/null
	@sleep 2
	curl -s -XPOST http://localhost:8080/2015-03-31/functions/function/invocations -d '{}'; echo
	@docker logs rds-scheduler-avaliador 2>&1 | grep '"event"' || true
	@docker stop rds-scheduler-avaliador >/dev/null

# --- Deploy (local state). ENV selects deploy/terraform/envs/<ENV>, deployed
# with AWS_PROFILE. Images live in the ECR repository of envs/registry, in the
# same account by default (set ECR_PROFILE to use a central registry account).
ENV_DIR  = deploy/terraform/envs/$(ENV)
ECR_PROFILE ?= $(AWS_PROFILE)
ECR_DIR      = deploy/terraform/envs/registry
# Stops with the real error (e.g. expired SSO login) instead of running
# Terraform without credentials.
creds = creds="$$(aws configure export-credentials --profile $(1) --format env)" || \
	{ echo "no credentials for profile $(1): run aws sso login --profile $(1)" >&2; exit 1; }; eval "$$creds"
AWS_CREDS = $(call creds,$(AWS_PROFILE))
ECR_CREDS = $(call creds,$(ECR_PROFILE))

# ECR repository (envs/registry).
ecr-init:
	terraform -chdir=$(ECR_DIR) init

ecr-plan:
	$(ECR_CREDS) && terraform -chdir=$(ECR_DIR) plan -out=tfplan

ecr-apply:
	$(ECR_CREDS) && terraform -chdir=$(ECR_DIR) apply tfplan

tf-init:
	terraform -chdir=$(ENV_DIR) init

tf-plan:
	$(AWS_CREDS) && terraform -chdir=$(ENV_DIR) plan -out=tfplan

# Applies the plan saved by tf-plan, so what is applied is what was reviewed.
tf-apply:
	$(AWS_CREDS) && terraform -chdir=$(ENV_DIR) apply tfplan

# Destroys the environment (not the central ECR, so the images stay for the
# next deploy). Two steps, each shown and confirmed by Terraform: turn off the
# table deletion protection, then destroy everything.
tf-destroy:
	$(AWS_CREDS) && \
	terraform -chdir=$(ENV_DIR) apply -var table_deletion_protection=false \
		-target='module.rds_scheduler[0].aws_dynamodb_table.this' && \
	terraform -chdir=$(ENV_DIR) destroy -var table_deletion_protection=false

push-images:
	$(ECR_CREDS) && ./scripts/push-images.sh $(ECR_DIR) $(ENV_DIR)

# Manual lock, e.g.: make trava ARGS='lock -db my-database -ttl 2h -reason "patch"'
trava:
	@$(AWS_CREDS) && TABLE_NAME=$(TABLE_NAME) AWS_REGION=$(AWS_REGION) go run ./cmd/trava $(ARGS)
