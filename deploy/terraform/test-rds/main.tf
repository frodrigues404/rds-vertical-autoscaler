data "aws_vpc" "default" {
  count   = var.vpc_id == "" ? 1 : 0
  default = true
}

locals {
  vpc_id = var.vpc_id != "" ? var.vpc_id : data.aws_vpc.default[0].id
}

data "aws_subnets" "vpc" {
  count = length(var.subnet_ids) == 0 ? 1 : 0

  filter {
    name   = "vpc-id"
    values = [local.vpc_id]
  }
}

locals {
  subnet_ids = length(var.subnet_ids) > 0 ? var.subnet_ids : data.aws_subnets.vpc[0].ids
}

resource "aws_security_group" "db" {
  name        = "${var.identifier}-db"
  description = "rds-scheduler test instance"
  vpc_id      = local.vpc_id
}

resource "aws_vpc_security_group_ingress_rule" "postgres" {
  for_each = toset(var.allowed_cidr_blocks)

  security_group_id = aws_security_group.db.id
  cidr_ipv4         = each.value
  from_port         = 5432
  to_port           = 5432
  ip_protocol       = "tcp"
}

module "db" {
  source  = "terraform-aws-modules/rds/aws"
  version = "7.2.2"

  identifier = var.identifier

  engine               = "postgres"
  engine_version       = "17"
  family               = "postgres17"
  major_engine_version = "17"
  instance_class       = var.instance_class

  allocated_storage     = 20
  max_allocated_storage = 0
  storage_type          = "gp3"
  storage_encrypted     = true

  db_name  = "scheduler_test"
  username = "scheduler_admin"
  port     = 5432

  # Password generated and stored in Secrets Manager by RDS.
  manage_master_user_password = true

  multi_az               = false
  publicly_accessible    = false
  create_db_subnet_group = true
  subnet_ids             = local.subnet_ids
  vpc_security_group_ids = [aws_security_group.db.id]

  # The autoscaler must not compete with the RDS maintenance window.
  maintenance_window      = "Sun:06:00-Sun:07:00"
  backup_window           = "04:00-05:00"
  backup_retention_period = 1

  # Disposable test instance.
  skip_final_snapshot = true
  deletion_protection = false
  apply_immediately   = true

  performance_insights_enabled = false
  create_monitoring_role       = false
  monitoring_interval          = 0

  tags = {
    "rds-scheduler/autoscaling" = "enabled"
  }
}
