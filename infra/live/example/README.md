# Example stack

A Terragrunt stack that brings up a sandbox from nothing: a VPC, an EKS cluster, and the shadowlane database from [`infra/modules/shadowlane-aws`](../../modules/shadowlane-aws).

**Status: rendered, never applied.** `terragrunt hcl validate` and `terragrunt render` pass. No plan or apply has been run against an AWS account. The inputs of the two community modules were checked against the variables of the pinned versions (VPC 6.9.0, EKS 21.31.0), not against a live API.

| Unit | Source | Depends on |
|---|---|---|
| `vpc` | `terraform-aws-modules/vpc/aws` 6.9.0 | |
| `eks` | `terraform-aws-modules/eks/aws` 21.31.0, with the VPC CNI enforcing NetworkPolicies | `vpc` |
| `shadowlane-db` | this repository's module | `vpc`, `eks` |

## Run it

Needs Terraform 1.11 or later, Terragrunt 1.x, AWS credentials, and an S3 bucket for state.

```bash
export AWS_REGION=eu-central-1
export TF_STATE_BUCKET=<a bucket you own>

terragrunt run --all plan     # read all of it first
terragrunt run --all apply
```

A first `plan` of `eks` and `shadowlane-db` uses placeholder VPC and security group IDs, because the units they depend on have no outputs yet. Plan again after `vpc` and `eks` exist to see real values.

Then install the chart with Helm, or with the Argo CD [`Application`](../../../deploy/argocd/application.yaml).

## What it costs, and removing it

This is not free: an EKS control plane, two `m7i.large` nodes, a NAT gateway and the database, on the order of 300 US dollars a month in `eu-central-1` if left running. Check current prices. Take it down when you are done:

```bash
terragrunt run --all destroy
```

Destroy removes the cluster and the database. The database unit sets `deletion_protection = false` so that this works, which is right for a sandbox and wrong for data you care about. A final database snapshot is kept, as the module's README explains.
