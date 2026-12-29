variable "name" {
  description = "Name of the database instance and prefix of everything else this module creates."
  type        = string
  default     = "shadowlane"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{0,40}[a-z0-9]$", var.name))
    error_message = "Use lowercase letters, digits and hyphens, starting with a letter, at most 42 characters."
  }
}

variable "vpc_id" {
  description = "VPC of the EKS cluster that runs shadowlane."
  type        = string
}

variable "subnet_ids" {
  description = "Private subnets for the database, in at least two availability zones."
  type        = list(string)

  validation {
    condition     = length(var.subnet_ids) >= 2
    error_message = "RDS needs subnets in at least two availability zones."
  }
}

variable "allowed_security_group_ids" {
  description = "Security groups that may connect to PostgreSQL, normally the one of the nodes or pods that run the proxy and the worker. Nothing else is let in."
  type        = list(string)
}

variable "engine_version" {
  description = "PostgreSQL version. A major version alone follows minor releases."
  type        = string
  default     = "17"
}

variable "instance_class" {
  description = "RDS instance class."
  type        = string
  default     = "db.t4g.small"
}

variable "allocated_storage_gb" {
  description = "Storage at creation."
  type        = number
  default     = 20
}

variable "max_allocated_storage_gb" {
  description = "Ceiling for storage autoscaling."
  type        = number
  default     = 100
}

variable "multi_az" {
  description = "Keep a standby in a second availability zone. Roughly doubles the instance cost."
  type        = bool
  default     = false
}

variable "backup_retention_days" {
  description = "Days of automated backups. Captured prompts live here, so this also bounds how long a deleted payload survives in backups."
  type        = number
  default     = 7

  validation {
    condition     = var.backup_retention_days >= 1 && var.backup_retention_days <= 35
    error_message = "Between 1 and 35 days."
  }
}

variable "deletion_protection" {
  description = "Refuse to delete the instance until this is set to false and applied."
  type        = bool
  default     = true
}

variable "database_name" {
  description = "Database created in the instance."
  type        = string
  default     = "shadowlane"
}

variable "master_username" {
  description = "Master user. Its password is generated and rotated by RDS in Secrets Manager and never enters Terraform state."
  type        = string
  default     = "shadowlane_admin"
}

variable "tags" {
  description = "Tags for every resource."
  type        = map(string)
  default     = {}
}
