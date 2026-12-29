output "address" {
  description = "Hostname of the database."
  value       = aws_db_instance.this.address
}

output "port" {
  description = "Port of the database."
  value       = aws_db_instance.this.port
}

output "database_name" {
  description = "Database to connect to."
  value       = aws_db_instance.this.db_name
}

output "master_user_secret_arn" {
  description = "Secrets Manager secret with the master username and password, as JSON. The password itself is not an output."
  value       = aws_db_instance.this.master_user_secret[0].secret_arn
}

output "secret_reader_policy_arn" {
  description = "IAM policy that allows reading the master secret."
  value       = aws_iam_policy.read_master_secret.arn
}

output "security_group_id" {
  description = "Security group of the database."
  value       = aws_security_group.this.id
}

output "kms_key_arn" {
  description = "Key that encrypts storage, backups, Performance Insights and the master secret."
  value       = aws_kms_key.this.arn
}
