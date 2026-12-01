# CloudWatch alarms built from the scale_up and scale_down rules of each
# policy. They are the scaling conditions: the evaluator scales up when the
# <db>-scale-up composite is in ALARM (any rule) and scales down, inside the
# maintenance window only, when <db>-scale-down is in ALARM (every rule).
#
# Names follow <name>-<db>-<kind>; internal/alarms/alarms.go relies on them:
# up-<metric>-<pct>pct-<minutes>m, down-<metric>, scale-up, scale-down.
#
# Memory and connection rules depend on the class (memory size, connection
# limit). Terraform creates them with a threshold that never breaches and the
# evaluator sets the real one for the current class on its next run, and
# again after every class change.

locals {
  policy_docs = { for id, doc in var.policies : id => jsondecode(doc) }

  metrics = {
    cpu         = { name = "CPUUtilization", what = "CPU" }
    memory      = { name = "FreeableMemory", what = "memory usage" }
    connections = { name = "DatabaseConnections", what = "connections" }
  }

  # Up rules breach at or above the percentage, down rules below it. Memory is
  # watched through free memory, so its comparisons are inverted. Placeholders
  # never breach until the evaluator sets the threshold.
  comparison = {
    up   = { cpu = "GreaterThanOrEqualToThreshold", memory = "LessThanOrEqualToThreshold", connections = "GreaterThanOrEqualToThreshold" }
    down = { cpu = "LessThanThreshold", memory = "GreaterThanThreshold", connections = "LessThanOrEqualToThreshold" }
  }
  placeholder = {
    up   = { memory = -1, connections = 1e9 }
    down = { memory = 1e15, connections = -1 }
  }

  rules = flatten([
    for id, p in local.policy_docs : concat(
      flatten([
        for metric in keys(local.metrics) : [
          for r in try(p.scale_up[metric], []) : {
            db         = id, metric = metric, dir = "up", pct = r.above_pct, minutes = r.minutes
            kind       = "up-${metric}-${r.above_pct}pct-${r.minutes}m"
            datapoints = try(r.datapoints, 0)
          }
        ]
      ]),
      [
        for metric in keys(local.metrics) : {
          db         = id, metric = metric, dir = "down", pct = p.scale_down[metric].below_pct, minutes = p.scale_down[metric].minutes
          kind       = "down-${metric}"
          datapoints = try(p.scale_down[metric].datapoints, 0)
        } if try(p.scale_down[metric], null) != null
      ],
    )
  ])

  # Same windows as policy.Rule: one-minute periods up to an hour, five
  # minutes beyond; every period must breach unless datapoints says less.
  alarms = {
    for r in local.rules : "${r.db}-${r.kind}" => merge(r, {
      period  = r.minutes > 60 ? 300 : 60
      periods = r.minutes > 60 ? r.minutes / 5 : r.minutes
      what = format("%s %s %s%% for %d minutes", local.metrics[r.metric].what,
        r.dir == "up" ? "at or above" : "below",
      r.pct, r.minutes)
    })
  }

  cpu_alarms            = { for k, a in local.alarms : k => a if a.metric == "cpu" }
  class_relative_alarms = { for k, a in local.alarms : k => a if a.metric != "cpu" }
}

resource "aws_cloudwatch_metric_alarm" "cpu" {
  for_each = local.cpu_alarms

  alarm_name        = "${var.name}-${each.key}"
  alarm_description = "rds-scheduler: ${each.value.db} scale ${each.value.dir} rule, ${each.value.what}."

  namespace   = "AWS/RDS"
  metric_name = local.metrics[each.value.metric].name
  dimensions  = { DBInstanceIdentifier = each.value.db }
  statistic   = "Average"
  period      = each.value.period

  evaluation_periods  = each.value.periods
  datapoints_to_alarm = each.value.datapoints > 0 ? each.value.datapoints : each.value.periods
  comparison_operator = local.comparison[each.value.dir][each.value.metric]
  threshold           = each.value.pct

  # Missing data never triggers scaling.
  treat_missing_data = "notBreaching"

  tags = local.tags
}

resource "aws_cloudwatch_metric_alarm" "class_relative" {
  for_each = local.class_relative_alarms

  alarm_name        = "${var.name}-${each.key}"
  alarm_description = "rds-scheduler: ${each.value.db} scale ${each.value.dir} rule, ${each.value.what}. The threshold is set by the evaluator for the current class."

  namespace   = "AWS/RDS"
  metric_name = local.metrics[each.value.metric].name
  dimensions  = { DBInstanceIdentifier = each.value.db }
  statistic   = "Average"
  period      = each.value.period

  evaluation_periods  = each.value.periods
  datapoints_to_alarm = each.value.datapoints > 0 ? each.value.datapoints : each.value.periods
  comparison_operator = local.comparison[each.value.dir][each.value.metric]
  threshold           = local.placeholder[each.value.dir][each.value.metric]

  treat_missing_data = "notBreaching"

  tags = local.tags

  # Owned by the evaluator, which follows the instance class.
  lifecycle {
    ignore_changes = [threshold]
  }
}

locals {
  alarm_names = merge(
    { for k, a in aws_cloudwatch_metric_alarm.cpu : k => a.alarm_name },
    { for k, a in aws_cloudwatch_metric_alarm.class_relative : k => a.alarm_name },
  )

  composite = {
    for pair in flatten([
      for id in keys(local.policy_docs) : [
        for dir, op in { up = " OR ", down = " AND " } : {
          key               = "${id}-scale-${dir}", db = id, dir = dir, op = op
          children          = [for k, a in local.alarms : k if a.db == id && a.dir == dir]
        }
      ]
    ]) : pair.key => pair if length(pair.children) > 0
  }
}

resource "aws_cloudwatch_composite_alarm" "scale" {
  for_each = local.composite

  alarm_name = "${var.name}-${each.key}"
  alarm_description = each.value.dir == "up" ? (
    "rds-scheduler: ${each.value.db} scale up (any rule, at any time)."
    ) : (
    "rds-scheduler: ${each.value.db} scale down (every rule, applied only in the maintenance window)."
  )

  alarm_rule = join(each.value.op, [for k in each.value.children : format("ALARM(\"%s\")", local.alarm_names[k])])

  tags = local.tags
}
