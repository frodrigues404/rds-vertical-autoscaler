# Some organizations deny logs:CreateLogDelivery through SCPs, which blocks
# Step Functions logging. The audit trail does not depend on it: the Lambdas
# log every event and Step Functions keeps the execution history for 90 days.
resource "aws_cloudwatch_log_group" "sfn" {
  count = var.state_machine_logs_enabled ? 1 : 0

  name              = "/aws/vendedlogs/states/${var.name}-scaling"
  retention_in_days = var.log_retention_days
  tags              = local.tags

  # Organization guardrails encrypt new log groups with their own KMS key;
  # leave it to them instead of removing it on every apply.
  lifecycle {
    ignore_changes = [kms_key_id]
  }
}

resource "aws_sfn_state_machine" "scaling" {
  name     = "${var.name}-scaling"
  type     = "STANDARD"
  role_arn = aws_iam_role.sfn.arn

  definition = templatefile("${path.module}/state-machine.asl.json", {
    executor_arn          = aws_lambda_function.executor.arn
    consulta_arn          = aws_lambda_function.consulta.arn
    poll_interval_seconds = var.poll_interval_seconds
    max_poll_attempts     = var.max_poll_attempts
    timeout_seconds       = local.execution_timeout_seconds
  })

  dynamic "logging_configuration" {
    for_each = var.state_machine_logs_enabled ? [1] : []
    content {
      log_destination        = "${aws_cloudwatch_log_group.sfn[0].arn}:*"
      include_execution_data = true
      level                  = "ERROR"
    }
  }

  tags = local.tags

  # CreateStateMachine checks the role can deliver logs, so its policy must
  # exist (and have propagated) first.
  depends_on = [time_sleep.sfn_role_propagation]
}

resource "time_sleep" "sfn_role_propagation" {
  depends_on      = [aws_iam_role_policy.sfn]
  create_duration = "15s"
}

data "aws_iam_policy_document" "sfn_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["states.amazonaws.com"]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [local.account]
    }
  }
}

resource "aws_iam_role" "sfn" {
  name               = "${var.name}-scaling"
  assume_role_policy = data.aws_iam_policy_document.sfn_assume.json
  tags               = local.tags
}

data "aws_iam_policy_document" "sfn" {
  statement {
    actions = ["lambda:InvokeFunction"]
    resources = [
      aws_lambda_function.executor.arn, "${aws_lambda_function.executor.arn}:*",
      aws_lambda_function.consulta.arn, "${aws_lambda_function.consulta.arn}:*",
    ]
  }
  dynamic "statement" {
    for_each = var.state_machine_logs_enabled ? [1] : []
    content {
      # Log delivery actions do not support resource-level permissions.
      actions = [
        "logs:CreateLogDelivery", "logs:GetLogDelivery", "logs:UpdateLogDelivery", "logs:DeleteLogDelivery",
        "logs:ListLogDeliveries", "logs:PutResourcePolicy", "logs:DescribeResourcePolicies", "logs:DescribeLogGroups",
      ]
      resources = ["*"]
    }
  }
}

resource "aws_iam_role_policy" "sfn" {
  name   = "${var.name}-scaling"
  role   = aws_iam_role.sfn.id
  policy = data.aws_iam_policy_document.sfn.json
}

# Keeps existing deployments from recreating the log group.
moved {
  from = aws_cloudwatch_log_group.sfn
  to   = aws_cloudwatch_log_group.sfn[0]
}
