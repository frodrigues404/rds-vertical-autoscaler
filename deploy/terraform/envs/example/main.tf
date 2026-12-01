locals {
  # One JSON file per instance in policies/ (see examples/ for the format).
  policies = {
    for f in fileset("${path.module}/policies", "*.json") :
    jsondecode(file("${path.module}/policies/${f}")).db_instance_id => file("${path.module}/policies/${f}")
  }
}

# Created once the images exist: make push-images builds them, pushes them to
# the ECR repository of envs/registry and writes images.auto.tfvars.json here.
module "rds_scheduler" {
  source = "../../modules/rds-scheduler"
  count  = var.images == null ? 0 : 1

  images   = var.images
  policies = local.policies

  evaluation_interval_minutes = var.evaluation_interval_minutes
  notification_webhook_url    = var.notification_webhook_url
  notification_format         = var.notification_format

  # Second switch besides the policy mode: only these instances can really be
  # modified (enforced in IAM and in the executor). Empty means simulation only.
  force_simulation        = false
  modifiable_db_instances = var.modifiable_db_instances

  # Turn off if an organization SCP denies logs:CreateLogDelivery.
  state_machine_logs_enabled = var.state_machine_logs_enabled

  table_deletion_protection = var.table_deletion_protection
}

output "table_name" {
  value = one(module.rds_scheduler[*].table_name)
}

output "state_machine_arn" {
  value = one(module.rds_scheduler[*].state_machine_arn)
}

output "log_groups" {
  value = one(module.rds_scheduler[*].log_groups)
}

output "lock_operator_policy_json" {
  value = one(module.rds_scheduler[*].lock_operator_policy_json)
}
