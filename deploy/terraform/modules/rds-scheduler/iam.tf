data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "lambda" {
  for_each = local.lambdas

  name               = "${var.name}-${each.key}"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = local.tags
}

locals {
  logs_statement = {
    for k in keys(local.lambdas) : k => {
      actions   = ["logs:CreateLogStream", "logs:PutLogEvents"]
      resources = ["${aws_cloudwatch_log_group.lambda[k].arn}:*"]
    }
  }
}

data "aws_iam_policy_document" "avaliador" {
  statement {
    actions   = local.logs_statement.avaliador.actions
    resources = local.logs_statement.avaliador.resources
  }
  statement {
    actions   = ["dynamodb:Query", "dynamodb:UpdateItem"]
    resources = [aws_dynamodb_table.this.arn]
  }
  statement {
    actions   = ["rds:DescribeDBInstances"]
    resources = ["${local.db_arn_prefix}:*"]
  }
  statement {
    # Does not support resource-level permissions.
    # GetMetricData: scale down rules over the peak hours.
    actions   = ["rds:DescribeOrderableDBInstanceOptions", "cloudwatch:DescribeAlarms", "cloudwatch:GetMetricData"]
    resources = ["*"]
  }
  statement {
    actions   = ["states:StartExecution"]
    resources = [aws_sfn_state_machine.scaling.arn]
  }
  # Sets the class-relative thresholds of the scheduler alarms.
  statement {
    actions   = ["cloudwatch:PutMetricAlarm"]
    resources = ["arn:${local.partition}:cloudwatch:${local.region}:${local.account}:alarm:${var.name}-*"]
  }
  # Reads max_connections for the connection rules.
  statement {
    actions   = ["rds:DescribeDBParameters"]
    resources = ["arn:${local.partition}:rds:${local.region}:${local.account}:pg:*"]
  }
}

data "aws_iam_policy_document" "executor" {
  statement {
    actions   = local.logs_statement.executor.actions
    resources = local.logs_statement.executor.resources
  }
  statement {
    actions   = ["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:UpdateItem", "dynamodb:DeleteItem", "dynamodb:Query"]
    resources = [aws_dynamodb_table.this.arn]
  }
  statement {
    actions   = ["rds:DescribeDBInstances"]
    resources = ["${local.db_arn_prefix}:*"]
  }
  statement {
    actions   = ["rds:DescribeOrderableDBInstanceOptions"]
    resources = ["*"]
  }
  # Only the listed instances can be modified.
  dynamic "statement" {
    for_each = length(var.modifiable_db_instances) > 0 ? [1] : []
    content {
      actions   = ["rds:ModifyDBInstance"]
      resources = [for id in var.modifiable_db_instances : "${local.db_arn_prefix}:${id}"]
    }
  }
}

data "aws_iam_policy_document" "consulta" {
  statement {
    actions   = local.logs_statement.consulta.actions
    resources = local.logs_statement.consulta.resources
  }
  statement {
    actions   = ["rds:DescribeDBInstances"]
    resources = ["${local.db_arn_prefix}:*"]
  }
}

resource "aws_iam_role_policy" "lambda" {
  for_each = {
    avaliador = data.aws_iam_policy_document.avaliador.json
    executor  = data.aws_iam_policy_document.executor.json
    consulta  = data.aws_iam_policy_document.consulta.json
  }

  name   = "${var.name}-${each.key}"
  role   = aws_iam_role.lambda[each.key].id
  policy = each.value
}

# Permissions for people who lock instances manually with the trava CLI.
data "aws_iam_policy_document" "lock_operator" {
  statement {
    actions   = ["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:DeleteItem", "dynamodb:Query"]
    resources = [aws_dynamodb_table.this.arn]
  }
}
