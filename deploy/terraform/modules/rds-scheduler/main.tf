data "aws_caller_identity" "current" {}
data "aws_region" "current" {}
data "aws_partition" "current" {}

locals {
  account   = data.aws_caller_identity.current.account_id
  region    = data.aws_region.current.region
  partition = data.aws_partition.current.partition

  db_arn_prefix = "arn:${local.partition}:rds:${local.region}:${local.account}:db"

  # The lock must outlast the whole execution.
  execution_timeout_seconds = var.poll_interval_seconds * var.max_poll_attempts + 900
  lock_ttl_minutes          = ceil(local.execution_timeout_seconds / 60) + 60

  tags = merge({ Project = var.name, ManagedBy = "terraform" }, var.tags)
}

resource "aws_dynamodb_table" "this" {
  name                        = var.name
  billing_mode                = "PAY_PER_REQUEST"
  hash_key                    = "pk"
  range_key                   = "sk"
  deletion_protection_enabled = var.table_deletion_protection

  attribute {
    name = "pk"
    type = "S"
  }

  attribute {
    name = "sk"
    type = "S"
  }

  # Only lock items carry expires_at; expired locks are already ignored by the
  # code, TTL just cleans them up.
  ttl {
    attribute_name = "expires_at"
    enabled        = true
  }

  point_in_time_recovery {
    enabled = true
  }

  tags = local.tags
}

resource "aws_dynamodb_table_item" "policy" {
  for_each = var.policies

  table_name = aws_dynamodb_table.this.name
  hash_key   = aws_dynamodb_table.this.hash_key
  range_key  = aws_dynamodb_table.this.range_key

  item = jsonencode({
    pk     = { S = "POLICY" }
    sk     = { S = each.key }
    policy = { S = jsonencode(jsondecode(each.value)) }
  })
}
