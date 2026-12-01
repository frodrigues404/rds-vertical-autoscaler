variable "aws_profile" {
  description = "AWS CLI profile of the test account."
  type        = string
}

variable "region" {
  description = "AWS region of the test instance."
  type        = string
  default     = "us-east-1"
}

variable "identifier" {
  description = "RDS instance identifier."
  type        = string
  default     = "rds-scheduler-test"
}

variable "instance_class" {
  description = "Initial instance class. Kept small: the autoscaler will resize it during tests."
  type        = string
  default     = "db.t4g.micro"
}

variable "vpc_id" {
  description = "VPC of the instance. Empty uses the default VPC."
  type        = string
  default     = ""
}

variable "subnet_ids" {
  description = "Private subnets for the DB subnet group (at least two AZs). Empty uses the VPC subnets."
  type        = list(string)
  default     = []
}

variable "allowed_cidr_blocks" {
  description = "CIDRs allowed to connect on 5432 (e.g. to generate load with pgbench). Empty allows none."
  type        = list(string)
  default     = []
}
