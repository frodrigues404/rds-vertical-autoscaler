output "table_name" {
  value = aws_dynamodb_table.this.name
}

output "state_machine_arn" {
  value = aws_sfn_state_machine.scaling.arn
}

output "lambda_functions" {
  value = {
    avaliador = aws_lambda_function.avaliador.function_name
    executor  = aws_lambda_function.executor.function_name
    consulta  = aws_lambda_function.consulta.function_name
  }
}

output "log_groups" {
  value = merge(
    { for k, g in aws_cloudwatch_log_group.lambda : k => g.name },
    { for g in aws_cloudwatch_log_group.sfn : "scaling" => g.name },
  )
}

output "lock_operator_policy_json" {
  description = "IAM policy to attach to people who use the trava CLI."
  value       = data.aws_iam_policy_document.lock_operator.json
}

output "alarm_names" {
  description = "Scaling alarms by instance, for the CloudWatch console."
  value = {
    for id in keys(var.policies) : id => concat(
      [for k, a in aws_cloudwatch_composite_alarm.scale : a.alarm_name if local.composite[k].db == id],
      [for k, name in local.alarm_names : name if local.alarms[k].db == id],
    )
  }
}
