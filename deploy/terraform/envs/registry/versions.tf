terraform {
  required_version = ">= 1.10"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }

  # Local state: keep terraform.tfstate safe (it is not in git). For a team,
  # switch to a shared backend such as "s3" with use_lockfile = true.
  backend "local" {
    path = "terraform.tfstate"
  }
}

# Credentials come from the environment (make ecr-plan exports them from the
# AWS CLI profile). allowed_account_ids stops an apply on the wrong account.
provider "aws" {
  region              = var.region
  allowed_account_ids = [var.account_id]

  # Applied to every taggable resource, including those of the module.
  default_tags {
    tags = merge(local.base_tags, var.tags)
  }
}
