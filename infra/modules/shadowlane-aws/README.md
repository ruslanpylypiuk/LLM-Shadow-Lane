# shadowlane-aws

A private, encrypted RDS PostgreSQL for shadowlane, next to an EKS cluster and VPC you already have.

**Status: validated, never applied.** `terraform validate` passes with the AWS provider 6.x. No `plan` or `apply` has been run against an AWS account, so treat it as a reviewed starting point and read the plan before you apply it.

## What it creates

| Resource | Notes |
|---|---|
| `aws_db_instance` | PostgreSQL 17, gp3, not publicly accessible, storage autoscaling, Performance Insights, logs to CloudWatch |
| `aws_kms_key`, `aws_kms_alias` | One key, rotated yearly, for storage, backups, Performance Insights and the master secret |
| Master password | Generated and rotated by RDS in Secrets Manager (`manage_master_user_password`). It never enters Terraform state or an output |
| `aws_security_group` | Port 5432 from the security groups you list, and nothing else. No egress rules |
| `aws_db_parameter_group` | `rds.force_ssl = 1`: plaintext connections are refused |
| `aws_db_subnet_group` | Your private subnets |
| `aws_iam_policy` | Read access to the master secret, for the one role that needs it |

## Use

```hcl
module "shadowlane_db" {
  source = "github.com/ruslanpylypiuk/LLM-Shadow-Lane//infra/modules/shadowlane-aws?ref=<commit>"

  vpc_id                     = module.vpc.vpc_id
  subnet_ids                 = module.vpc.private_subnets
  allowed_security_group_ids = [module.eks.node_security_group_id]
}
```

[`infra/live/example`](../../live/example) is a Terragrunt stack that composes it with a VPC and an EKS cluster.

## Getting the URL into the cluster

The chart reads the database URL from a Kubernetes Secret with the key `url`. Build that Secret from the master secret with a secret manager integration, not by hand. With [External Secrets Operator](https://external-secrets.io), attach `secret_reader_policy_arn` to the operator's role and template the URL:

```yaml
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata: {name: shadowlane-db, namespace: shadowlane}
spec:
  secretStoreRef: {name: aws-secrets-manager, kind: ClusterSecretStore}
  target:
    name: shadowlane-db
    template:
      data:
        url: "postgres://{{ .username | urlquery }}:{{ .password | urlquery }}@<address>:5432/shadowlane?sslmode=require"
  dataFrom:
    - extract: {key: "<master_user_secret_arn>"}
```

`sslmode=require` encrypts without checking the server's certificate. For `verify-full`, mount the [RDS certificate bundle](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/UsingWithRDS.SSL.html) and add `sslrootcert`.

## What is missing

- **Login users for the scoped roles.** `shadowlane migrate` creates a capture role for the proxy and a worker role ([docs/database-roles.md](../../../docs/database-roles.md)), and the chart can give each pod its own Secret. This module still produces one credential, the master user's. Creating the two login users on RDS and storing their passwords in Secrets Manager is not built, so a deployment from this module alone connects every pod as the master user.
- **A NetworkPolicy path to RDS.** The chart denies egress by default. List the database subnets under `networkPolicy.databaseEgressTo` as an `ipBlock`.

## Cost and teardown

The defaults (one `db.t4g.small`, 20 GB gp3, single AZ, 7 days of backups) cost a few tens of US dollars a month, and the KMS key about one more. Check current prices. `multi_az = true` roughly doubles the instance part.

`deletion_protection` defaults to `true`. To remove the database, set it to `false`, apply, then destroy. Destroy takes a final snapshot named `<name>-final`, which stays in the account, and so do automated backups until their retention ends. Captured prompts live in this database: decide what happens to those snapshots before you destroy, and delete them yourself if retention rules require it. The KMS key is scheduled for deletion 30 days later. Snapshots encrypted with it become unreadable once it is gone.

## Inputs and outputs

See [`variables.tf`](variables.tf) and [`outputs.tf`](outputs.tf). Every variable has a description.
