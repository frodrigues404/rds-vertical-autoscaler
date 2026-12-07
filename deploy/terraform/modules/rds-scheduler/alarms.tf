# CloudWatch alarms built from the scale_up and scale_down rules of each
# policy. They are the scaling conditions: the evaluator scales up when the
# <db>-scale-up composite is in ALARM (any rule) and scales down, inside the
# maintenance window only, when <db>-scale-down is in ALARM (every rule).
#
# Names follow <name>-<db>-<kind>; internal/alarms/alarms.go relies on them:
# up-<metric>-<pct>pct-<minutes>m, down-<metric>, scale-up, scale-down, with
# "_" in the metric written "-" (free_memory -> down-free-memory).
#
# Memory, connection, IOPS and free memory rules depend on the instance
# (memory size, connection limit, storage, memory of the class it would scale
# down to). Terraform creates them with a threshold that never breaches and
# the evaluator sets the real one on its next run, and again after every
# class change. CPU and swap thresholds are fixed and set here.
#
# Policies with scale_down.peak_hours get no scale down alarms: the evaluator
# checks those rules over the peak hours with GetMetricData.

locals {
  policy_docs = { for id, doc in var.policies : id => jsondecode(doc) }

  # iops has no single RDS metric: it is ReadIOPS + WriteIOPS (metric math,
  # see the iops resource). swap and free_memory are scale down only.
  metrics = {
    cpu         = { name = "CPUUtilization", stat = "Average", what = "CPU" }
    memory      = { name = "FreeableMemory", stat = "Average", what = "memory usage" }
    connections = { name = "DatabaseConnections", stat = "Average", what = "connections" }
    swap        = { name = "SwapUsage", stat = "Maximum", what = "swap usage" }
    iops        = { name = "", stat = "Average", what = "read + write IOPS (share of the volume IOPS)" }
    free_memory = { name = "FreeableMemory", stat = "Average", what = "free memory (share of the memory of the scale down target class)" }
  }

  # Up rules breach at or above the percentage, down rules below it. Memory is
  # watched through free memory, so its comparisons are inverted; free_memory
  # breaches above its share and swap only at zero. Placeholders never breach
  # until the evaluator sets the threshold.
  comparison = {
    up = { cpu = "GreaterThanOrEqualToThreshold", memory = "LessThanOrEqualToThreshold", connections = "GreaterThanOrEqualToThreshold" }
    down = {
      cpu  = "LessThanThreshold", memory = "GreaterThanThreshold", connections = "LessThanOrEqualToThreshold"
      swap = "LessThanOrEqualToThreshold", iops = "LessThanThreshold", free_memory = "GreaterThanThreshold"
    }
  }
  placeholder = {
    up   = { memory = -1, connections = 1e9 }
    down = { memory = 1e15, connections = -1, iops = -1, free_memory = 1e15 }
  }

  rules = flatten([
    for id, p in local.policy_docs : concat(
      flatten([
        for metric in keys(local.metrics) : [
          for r in try(p.scale_up[metric], []) : {
            db         = id, metric = metric, dir = "up", pct = r.above_pct, minutes = r.minutes
            kind       = "up-${metric}-${r.above_pct}pct-${r.minutes}m", max_mb = 0
            datapoints = try(r.datapoints, 0)
          }
        ]
      ]),
      [
        for metric in keys(local.metrics) : {
          db         = id, metric = metric, dir = "down", minutes = p.scale_down[metric].minutes
          pct        = try(p.scale_down[metric].below_pct, p.scale_down[metric].above_pct, 0)
          max_mb     = try(p.scale_down[metric].max_mb, 0)
          kind       = "down-${replace(metric, "_", "-")}"
          datapoints = try(p.scale_down[metric].datapoints, 0)
        } if try(p.scale_down[metric], null) != null && try(p.scale_down.peak_hours, null) == null
      ],
    )
  ])

  # Same windows as policy.Rule: one-minute periods up to an hour, five
  # minutes beyond; every period must breach unless datapoints says less.
  alarms = {
    for r in local.rules : "${r.db}-${r.kind}" => merge(r, {
      period  = r.minutes > 60 ? 300 : 60
      periods = r.minutes > 60 ? r.minutes / 5 : r.minutes
      what = r.metric == "swap" ? format("%s at most %s MiB for %d minutes", local.metrics[r.metric].what, r.max_mb, r.minutes) : format(
        "%s %s %s%% for %d minutes", local.metrics[r.metric].what,
        r.dir == "up" ? "at or above" : (r.metric == "free_memory" ? "above" : "below"),
      r.pct, r.minutes)
    })
  }

  fixed_alarms          = { for k, a in local.alarms : k => a if contains(["cpu", "swap"], a.metric) }
  class_relative_alarms = { for k, a in local.alarms : k => a if !contains(["cpu", "swap", "iops"], a.metric) }
  iops_alarms           = { for k, a in local.alarms : k => a if a.metric == "iops" }
}

# Holds the swap alarms too since they were added.
moved {
  from = aws_cloudwatch_metric_alarm.cpu
  to   = aws_cloudwatch_metric_alarm.fixed
}

resource "aws_cloudwatch_metric_alarm" "fixed" {
  for_each = local.fixed_alarms

  alarm_name        = "${var.name}-${each.key}"
  alarm_description = "rds-scheduler: ${each.value.db} scale ${each.value.dir} rule, ${each.value.what}."

  namespace   = "AWS/RDS"
  metric_name = local.metrics[each.value.metric].name
  dimensions  = { DBInstanceIdentifier = each.value.db }
  statistic   = local.metrics[each.value.metric].stat
  period      = each.value.period

  evaluation_periods  = each.value.periods
  datapoints_to_alarm = each.value.datapoints > 0 ? each.value.datapoints : each.value.periods
  comparison_operator = local.comparison[each.value.dir][each.value.metric]
  # Swap: the largest value of each period, in bytes, within max_mb.
  threshold = each.value.metric == "swap" ? each.value.max_mb * 1048576 : each.value.pct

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

# Read + write IOPS against the volume IOPS, which the evaluator reads from
# the instance storage and sets as the threshold.
resource "aws_cloudwatch_metric_alarm" "iops" {
  for_each = local.iops_alarms

  alarm_name        = "${var.name}-${each.key}"
  alarm_description = "rds-scheduler: ${each.value.db} scale ${each.value.dir} rule, ${each.value.what}. The threshold is set by the evaluator from the instance storage."

  metric_query {
    id          = "iops"
    expression  = "FILL(r, 0) + FILL(w, 0)"
    label       = "ReadIOPS + WriteIOPS"
    return_data = true
  }

  dynamic "metric_query" {
    for_each = { r = "ReadIOPS", w = "WriteIOPS" }
    content {
      id = metric_query.key
      metric {
        namespace   = "AWS/RDS"
        metric_name = metric_query.value
        dimensions  = { DBInstanceIdentifier = each.value.db }
        stat        = local.metrics.iops.stat
        period      = each.value.period
      }
    }
  }

  evaluation_periods  = each.value.periods
  datapoints_to_alarm = each.value.datapoints > 0 ? each.value.datapoints : each.value.periods
  comparison_operator = local.comparison[each.value.dir][each.value.metric]
  threshold           = local.placeholder[each.value.dir][each.value.metric]

  treat_missing_data = "notBreaching"

  tags = local.tags

  lifecycle {
    ignore_changes = [threshold]
  }
}

locals {
  alarm_names = merge(
    { for k, a in aws_cloudwatch_metric_alarm.fixed : k => a.alarm_name },
    { for k, a in aws_cloudwatch_metric_alarm.class_relative : k => a.alarm_name },
    { for k, a in aws_cloudwatch_metric_alarm.iops : k => a.alarm_name },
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
