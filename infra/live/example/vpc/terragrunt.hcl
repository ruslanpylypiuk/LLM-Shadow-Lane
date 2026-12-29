include "root" {
  path   = find_in_parent_folders("root.hcl")
  expose = true
}

terraform {
  source = "tfr:///terraform-aws-modules/vpc/aws?version=6.9.0"
}

locals {
  name   = include.root.locals.name
  region = include.root.locals.region
}

inputs = {
  name = local.name
  cidr = "10.40.0.0/16"
  azs  = ["${local.region}a", "${local.region}b"]

  private_subnets = ["10.40.0.0/20", "10.40.16.0/20"]
  public_subnets  = ["10.40.128.0/24", "10.40.129.0/24"]

  # One NAT gateway keeps a sandbox cheap. It is a single point of failure.
  enable_nat_gateway   = true
  single_nat_gateway   = true
  enable_dns_hostnames = true

  private_subnet_tags = { "kubernetes.io/role/internal-elb" = "1" }
  public_subnet_tags  = { "kubernetes.io/role/elb" = "1" }
}
