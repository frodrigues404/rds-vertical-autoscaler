variable "account_id" {
  description = "Account that holds the ECR repository. Guards against applying to the wrong account."
  type        = string
}

variable "region" {
  description = "Must be the region of the Lambdas: Lambda only pulls images from the same region."
  type        = string
  default     = "us-east-1"
}

variable "repository_name" {
  type    = string
  default = "rds-scheduler"
}

variable "consumer_account_ids" {
  description = "Other accounts whose Lambdas pull the images. Leave empty when the Lambdas run in this same account."
  type        = list(string)
  default     = []
}

variable "tags" {
  description = "Tags added to every taggable resource."
  type        = map(string)
  default     = {}
}

locals {
  base_tags = {
    Project   = "rds-scheduler"
    ManagedBy = "terraform"
  }
}
