resource "aws_ecr_repository" "this" {
  name                 = var.repository_name
  image_tag_mutability = "IMMUTABLE"

  encryption_configuration {
    encryption_type = "AES256"
  }

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_lifecycle_policy" "this" {
  repository = aws_ecr_repository.this.name
  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Keep the last 30 images"
      selection    = { tagStatus = "any", countType = "imageCountMoreThan", countNumber = 30 }
      action       = { type = "expire" }
    }]
  })
}

# Only needed when the Lambdas run in other accounts. Cross-account pull for
# Lambda needs both statements: the account principal (used when the
# function is created or updated) and the Lambda service (used when it pulls
# the image), limited to rds-scheduler functions.
resource "aws_ecr_repository_policy" "this" {
  count      = length(var.consumer_account_ids) > 0 ? 1 : 0
  repository = aws_ecr_repository.this.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "ConsumerAccountsPull"
        Effect    = "Allow"
        Principal = { AWS = [for id in var.consumer_account_ids : "arn:aws:iam::${id}:root"] }
        Action    = ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"]
      },
      {
        Sid       = "LambdaServicePull"
        Effect    = "Allow"
        Principal = { Service = "lambda.amazonaws.com" }
        Action    = ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"]
        Condition = {
          StringLike = {
            "aws:sourceArn" = [for id in var.consumer_account_ids : "arn:aws:lambda:${var.region}:${id}:function:rds-scheduler-*"]
          }
        }
      },
    ]
  })
}

output "ecr_repository_url" {
  value = aws_ecr_repository.this.repository_url
}
