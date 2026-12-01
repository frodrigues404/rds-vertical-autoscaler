variable "account_id" {
  description = "Account this stack may be applied to. Guards against applying to the wrong account."
  type        = string
}

variable "region" {
  type    = string
  default = "us-east-1"
}

variable "images" {
  description = "Image URIs pinned by digest. Written to images.auto.tfvars.json by make push-images; null until the first push."
  type = object({
    avaliador = string
    executor  = string
    consulta  = string
  })
  default = null
}

variable "evaluation_interval_minutes" {
  description = "Minutes between evaluator runs (1 to 60)."
  type        = number
  default     = 5
}

variable "modifiable_db_instances" {
  description = "Instances the automation may really modify. Policies of other instances only simulate."
  type        = list(string)
  default     = []
}

variable "notification_webhook_url" {
  description = "Power Automate flow URL that posts the notifications to Teams. Set it in secret.auto.tfvars, which git ignores (it carries the flow signature). Empty disables notifications."
  type        = string
  default     = ""
  sensitive   = true
}

variable "notification_format" {
  description = "card (bare Adaptive Card) or message (card inside message/attachments, Teams webhook template)."
  type        = string
  default     = "card"
}

variable "state_machine_logs_enabled" {
  type    = bool
  default = true
}

variable "tags" {
  description = "Tags added to every taggable resource (e.g. Owner, CostCenter)."
  type        = map(string)
  default     = {}
}

locals {
  base_tags = {
    Project   = "rds-scheduler"
    ManagedBy = "terraform"
  }
}

variable "table_deletion_protection" {
  description = "Protects the DynamoDB table from deletion. make tf-destroy turns it off before destroying."
  type        = bool
  default     = true
}
