variable "name" {
  description = "Prefix of every resource name."
  type        = string
  default     = "rds-scheduler"
}

variable "images" {
  description = "Image URIs pinned by digest (repo@sha256:...) of each Lambda."
  type = object({
    avaliador = string
    executor  = string
    consulta  = string
  })

  validation {
    condition     = alltrue([for uri in values(var.images) : strcontains(uri, "@sha256:")])
    error_message = "Images must be pinned by digest (repo@sha256:...)."
  }
}

variable "policies" {
  description = "Scaling policies as JSON documents, keyed by DB instance identifier."
  type        = map(string)
  default     = {}

  validation {
    condition     = alltrue([for id, doc in var.policies : try(jsondecode(doc).db_instance_id, "") == id])
    error_message = "Each policy key must match the db_instance_id inside the document."
  }
}

variable "modifiable_db_instances" {
  description = "Instances the executor may modify. IAM and the executor both deny any other instance."
  type        = list(string)
  default     = []
}

variable "notification_webhook_url" {
  description = "URL of the Power Automate flow that posts the scaling notifications to Teams. Empty disables notifications."
  type        = string
  default     = ""
  sensitive   = true

  validation {
    condition     = var.notification_webhook_url == "" || startswith(var.notification_webhook_url, "https://")
    error_message = "notification_webhook_url must be an https URL."
  }
}

variable "notification_format" {
  description = "Request body the flow expects: card (the Adaptive Card itself, for a flow that posts the request body as the card) or message (the card inside message/attachments, as in the Teams \"Post to a channel when a webhook request is received\" template)."
  type        = string
  default     = "card"

  validation {
    condition     = contains(["card", "message"], var.notification_format)
    error_message = "notification_format must be card or message."
  }
}

variable "force_simulation" {
  description = "Kill switch: when true no class is ever changed, whatever the policies say."
  type        = bool
  default     = true
}

variable "evaluation_interval_minutes" {
  description = "Minutes between periodic evaluator runs. Scale up alarms entering ALARM run it at once; the periodic run re-checks alarms that stay in ALARM (e.g. after a cooldown), keeps thresholds in sync and finds scale down inside maintenance windows (keep it well below the window length)."
  type        = number
  default     = 5

  validation {
    condition     = var.evaluation_interval_minutes >= 1 && var.evaluation_interval_minutes <= 60 && floor(var.evaluation_interval_minutes) == var.evaluation_interval_minutes
    error_message = "evaluation_interval_minutes must be a whole number between 1 and 60."
  }
}

variable "schedule_enabled" {
  description = "Pauses the evaluator when false."
  type        = bool
  default     = true
}

variable "poll_interval_seconds" {
  description = "Wait between status checks during a class change."
  type        = number
  default     = 60
}

variable "max_poll_attempts" {
  description = "Status checks before the change is treated as timed out."
  type        = number
  default     = 90
}

variable "stuck_lock_ttl_minutes" {
  description = "How long the lock is kept after a failure that may have left the instance changing."
  type        = number
  default     = 720
}

variable "state_machine_logs_enabled" {
  description = "Sends Step Functions errors to CloudWatch Logs. Disable where an SCP denies logs:CreateLogDelivery."
  type        = bool
  default     = true
}

variable "conflict_cooldown_minutes" {
  description = "Cooldown after a change is undone by someone else (e.g. Crossplane or Terraform drift correction), to avoid resizing back and forth."
  type        = number
  default     = 1440
}

variable "log_retention_days" {
  description = "Retention of the Lambda and Step Functions logs."
  type        = number
  default     = 90
}

variable "table_deletion_protection" {
  description = "Protects the DynamoDB table from deletion."
  type        = bool
  default     = true
}

variable "tags" {
  description = "Tags added to every resource."
  type        = map(string)
  default     = {}
}
