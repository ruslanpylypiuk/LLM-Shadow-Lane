# Shared by every unit of this stack: where state lives and how the AWS
# provider is configured. Set TF_STATE_BUCKET to a bucket you own before any
# command that touches state.
locals {
  name   = "shadowlane-sandbox"
  region = get_env("AWS_REGION", "eu-central-1")
  tags = {
    Project   = "shadowlane"
    Stack     = local.name
    ManagedBy = "terragrunt"
  }
}

remote_state {
  backend = "s3"
  generate = {
    path      = "backend.tf"
    if_exists = "overwrite_terragrunt"
  }
  config = {
    bucket       = get_env("TF_STATE_BUCKET", "set-TF_STATE_BUCKET-first")
    key          = "${local.name}/${path_relative_to_include()}/terraform.tfstate"
    region       = local.region
    encrypt      = true
    use_lockfile = true
  }
}

generate "provider" {
  path      = "provider.tf"
  if_exists = "overwrite_terragrunt"
  contents  = <<-EOT
    provider "aws" {
      region = "${local.region}"

      default_tags {
        tags = ${jsonencode(local.tags)}
      }
    }
  EOT
}
