# Runs the evaluator as soon as a scale up composite alarm enters ALARM,
# instead of waiting for the next scheduled run. Alarm state change events are
# free. Scaling down waits for the maintenance window, so the scheduled runs
# are enough for it.
resource "aws_cloudwatch_event_rule" "alarm" {
  name        = "${var.name}-alarm"
  description = "rds-scheduler: a scale up alarm entered ALARM"

  event_pattern = jsonencode({
    source        = ["aws.cloudwatch"]
    "detail-type" = ["CloudWatch Alarm State Change"]
    detail = {
      alarmName = [{ wildcard = "${var.name}-*-scale-up" }]
      state     = { value = ["ALARM"] }
    }
  })

  tags = local.tags
}

resource "aws_cloudwatch_event_target" "alarm" {
  rule = aws_cloudwatch_event_rule.alarm.name
  arn  = aws_lambda_function.avaliador.arn

  retry_policy {
    maximum_event_age_in_seconds = 120
    maximum_retry_attempts       = 2
  }
}

resource "aws_lambda_permission" "alarm_event" {
  statement_id  = "AllowAlarmEvents"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.avaliador.function_name
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.alarm.arn
}
