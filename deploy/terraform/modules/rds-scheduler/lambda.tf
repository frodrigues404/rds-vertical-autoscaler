locals {
  lambdas = {
    avaliador = { timeout = 50, description = "Evaluates the scaling policies against their CloudWatch alarms" }
    executor  = { timeout = 60, description = "Revalidates and applies RDS class changes" }
    consulta  = { timeout = 30, description = "Checks the progress of a class change" }
  }
}

resource "aws_cloudwatch_log_group" "lambda" {
  for_each = local.lambdas

  name              = "/aws/lambda/${var.name}-${each.key}"
  retention_in_days = var.log_retention_days
  tags              = local.tags

  # Organization guardrails encrypt new log groups with their own KMS key;
  # leave it to them instead of removing it on every apply.
  lifecycle {
    ignore_changes = [kms_key_id]
  }
}

resource "aws_lambda_function" "avaliador" {
  function_name = "${var.name}-avaliador"
  description   = local.lambdas.avaliador.description
  role          = aws_iam_role.lambda["avaliador"].arn
  package_type  = "Image"
  image_uri     = var.images.avaliador
  architectures = ["arm64"]
  memory_size   = 256
  timeout       = local.lambdas.avaliador.timeout

  # One cycle at a time: overlapping cycles would evaluate twice.
  reserved_concurrent_executions = 1

  environment {
    variables = {
      TABLE_NAME         = aws_dynamodb_table.this.name
      STATE_MACHINE_ARN  = aws_sfn_state_machine.scaling.arn
      ALARM_PREFIX       = var.name
      FORCE_SIMULATION   = tostring(var.force_simulation)
      NOTIFY_WEBHOOK_URL = var.notification_webhook_url
      NOTIFY_FORMAT      = var.notification_format
    }
  }

  logging_config {
    log_format = "JSON"
    log_group  = aws_cloudwatch_log_group.lambda["avaliador"].name
  }

  tags = local.tags
}

resource "aws_lambda_function_event_invoke_config" "avaliador" {
  function_name = aws_lambda_function.avaliador.function_name

  # A missed run is replaced by the next alarm event or scheduled run.
  maximum_retry_attempts       = 0
  maximum_event_age_in_seconds = 60
}

resource "aws_lambda_function" "executor" {
  function_name = "${var.name}-executor"
  description   = local.lambdas.executor.description
  role          = aws_iam_role.lambda["executor"].arn
  package_type  = "Image"
  image_uri     = var.images.executor
  architectures = ["arm64"]
  memory_size   = 256
  timeout       = local.lambdas.executor.timeout

  environment {
    variables = {
      TABLE_NAME                = aws_dynamodb_table.this.name
      FORCE_SIMULATION          = tostring(var.force_simulation)
      ALLOWED_DB_INSTANCES      = join(",", var.modifiable_db_instances)
      LOCK_TTL_MINUTES          = tostring(local.lock_ttl_minutes)
      STUCK_LOCK_TTL_MINUTES    = tostring(var.stuck_lock_ttl_minutes)
      CONFLICT_COOLDOWN_MINUTES = tostring(var.conflict_cooldown_minutes)
      NOTIFY_WEBHOOK_URL        = var.notification_webhook_url
      NOTIFY_FORMAT             = var.notification_format
    }
  }

  logging_config {
    log_format = "JSON"
    log_group  = aws_cloudwatch_log_group.lambda["executor"].name
  }

  tags = local.tags
}

resource "aws_lambda_function" "consulta" {
  function_name = "${var.name}-consulta"
  description   = local.lambdas.consulta.description
  role          = aws_iam_role.lambda["consulta"].arn
  package_type  = "Image"
  image_uri     = var.images.consulta
  architectures = ["arm64"]
  memory_size   = 256
  timeout       = local.lambdas.consulta.timeout

  environment {
    variables = {
      TABLE_NAME = aws_dynamodb_table.this.name
    }
  }

  logging_config {
    log_format = "JSON"
    log_group  = aws_cloudwatch_log_group.lambda["consulta"].name
  }

  tags = local.tags
}
