# The repository's release machinery: its environments and their
# protections, the main branch and v* tag rules, the OIDC subject template,
# and the AWS roles Ship, Node images and the Go checks run as. Apply after platform-core
# and platform-deployment, with a repository administrator's GITHUB_TOKEN.

data "terraform_remote_state" "core" {
  backend = "s3"
  config  = merge(jsondecode(file(var.terraform_backend_config)), { key = "platform-core/lazycloud.tfstate" })
}

data "terraform_remote_state" "deployment" {
  backend = "s3"
  config  = merge(jsondecode(file(var.terraform_backend_config)), { key = "platform-deployment/${var.deployment}.tfstate" })
}

locals {
  repository = split("/", var.github_repository)[1]
  core       = data.terraform_remote_state.core.outputs
  # Every environment admits jobs from main only, and the workflows that use
  # them refuse anyone but a repository admin; release publishes the Python
  # package and the public repositories.
  environments = toset(["images", "release", "prod"])
  environment_variables = {
    images  = { AWS_IMAGE_RELEASE_ROLE_ARN = aws_iam_role.workflow["ship"].arn, AWS_NODE_IMAGE_ROLE_ARN = aws_iam_role.workflow["node-images"].arn, IMAGE_REGISTRY = local.core.release_registry }
    release = {}
    prod    = { AWS_DEPLOY_ROLE_ARN = data.terraform_remote_state.deployment.outputs.deploy_role_arn }
  }
  public_repositories = {
    go = {
      description = "LazyCloud for Go: define, deploy and call functions, endpoints, web apps, pods and sandboxes."
      homepage    = "https://docs.lazycloud.dev"
    }
    examples = {
      description = "Working LazyCloud projects in Python and Go: websites, business tools, reports, and GPU and agent systems."
      homepage    = "https://docs.lazycloud.dev/examples"
    }
    connector = {
      description = "The LazyCloud plugin: skills for Claude Code, Codex and other coding agents."
      homepage    = "https://docs.lazycloud.dev/getting-started/agents"
    }
  }
  variables = merge([for environment, values in local.environment_variables : {
    for name, value in merge(values, { AWS_REGION = local.core.region }) : "${environment}/${name}" => { environment = environment, name = name, value = value }
  }]...)
}

resource "github_repository_environment" "environment" {
  for_each    = local.environments
  repository  = local.repository
  environment = each.key

  deployment_branch_policy {
    protected_branches     = false
    custom_branch_policies = true
  }
}

resource "github_repository_environment_deployment_policy" "main" {
  for_each       = github_repository_environment.environment
  repository     = local.repository
  environment    = each.value.environment
  branch_pattern = "main"
}

resource "github_actions_environment_variable" "environment" {
  for_each      = local.variables
  repository    = local.repository
  environment   = github_repository_environment.environment[each.value.environment].environment
  variable_name = each.value.name
  value         = each.value.value
}

# Release tags: Ship's version job creates v* tags with the workflow token,
# and only administrators (repository role 5) move or delete one. Deploy
# refuses a tag whose commit is not on main, so a tag made elsewhere cannot
# reach prod. GitHub does not accept the Actions integration as a bypass on
# a repository ruleset, so creation itself stays open to writers.
resource "github_repository_ruleset" "release_tags" {
  name        = "release tags"
  repository  = local.repository
  target      = "tag"
  enforcement = "active"

  conditions {
    ref_name {
      include = ["refs/tags/v*"]
      exclude = []
    }
  }

  bypass_actors {
    actor_id    = 5
    actor_type  = "RepositoryRole"
    bypass_mode = "always"
  }

  rules {
    update           = true
    deletion         = true
    non_fast_forward = true
  }
}

# prod is what Argo CD runs. Only Deploy pushes it, with this deploy key,
# which lives in the prod environment and so only in jobs from main that
# the environment admits; no workflow token and no person but an
# administrator can push it.
resource "tls_private_key" "prod_deploy" {
  algorithm = "ED25519"
}

resource "github_repository_deploy_key" "prod_deploy" {
  repository = local.repository
  title      = "Deploy: prod branch"
  key        = tls_private_key.prod_deploy.public_key_openssh
  read_only  = false
}

resource "github_actions_environment_secret" "prod_deploy_key" {
  repository      = local.repository
  environment     = github_repository_environment.environment["prod"].environment
  secret_name     = "PROD_DEPLOY_KEY"
  plaintext_value = tls_private_key.prod_deploy.private_key_openssh
}

# Ship publishes each of these folders to its own public repository,
# <repository>-<folder>. Nothing is edited there, and GitHub's provider has no
# setting that turns pull requests off (deploy/terraform/README.md).
resource "github_repository" "public" {
  for_each     = local.public_repositories
  name         = "${local.repository}-${each.key}"
  description  = each.value.description
  homepage_url = each.value.homepage
  visibility   = "public"
  has_issues   = false
  has_projects = false
  has_wiki     = false

  lifecycle {
    prevent_destroy = true
  }
}

resource "tls_private_key" "public" {
  for_each  = local.public_repositories
  algorithm = "ED25519"
}

resource "github_repository_deploy_key" "public" {
  for_each   = local.public_repositories
  repository = github_repository.public[each.key].name
  title      = "Ship: releases"
  key        = tls_private_key.public[each.key].public_key_openssh
  read_only  = false
}

resource "github_actions_environment_secret" "public_deploy_key" {
  for_each        = local.public_repositories
  repository      = local.repository
  environment     = github_repository_environment.environment["release"].environment
  secret_name     = "${upper(each.key)}_DEPLOY_KEY"
  plaintext_value = tls_private_key.public[each.key].private_key_openssh
}

# Only a release, or an administrator (repository role 5), writes to a public
# repository. Go's module proxy and checksum database keep the first commit
# they see under a tag, so a tag never moves.
resource "github_repository_ruleset" "public" {
  for_each = {
    for pair in setproduct(keys(local.public_repositories), ["branch", "tag"]) : "${pair[0]}/${pair[1]}" => { repository = pair[0], target = pair[1] }
  }
  name        = "releases only: ${each.value.target}"
  repository  = github_repository.public[each.value.repository].name
  target      = each.value.target
  enforcement = "active"

  conditions {
    ref_name {
      include = ["~ALL"]
      exclude = []
    }
  }

  bypass_actors {
    actor_id    = 5
    actor_type  = "RepositoryRole"
    bypass_mode = "always"
  }

  bypass_actors {
    actor_type  = "DeployKey"
    bypass_mode = "always"
  }

  rules {
    creation         = true
    update           = true
    deletion         = true
    non_fast_forward = true
  }
}

moved {
  from = github_repository.go_sdk
  to   = github_repository.public["go"]
}

moved {
  from = tls_private_key.go_sdk
  to   = tls_private_key.public["go"]
}

moved {
  from = github_repository_deploy_key.go_sdk
  to   = github_repository_deploy_key.public["go"]
}

moved {
  from = github_actions_environment_secret.go_sdk_deploy_key
  to   = github_actions_environment_secret.public_deploy_key["go"]
}

import {
  to = github_repository.public["connector"]
  id = "lazycloud-connector"
}

# Main changes only through squash-merged pull requests whose owner checks
# passed on a branch up to date with main, so main's head has passed every
# check and neither main nor Ship runs them again. Each owner workflow ends
# in a job that reports even when the pull request changes nothing it checks.
# An administrator (repository role 5) may merge a pull request past the
# checks, confirming the bypass on GitHub; main still changes only through
# pull requests.
resource "github_repository_ruleset" "main" {
  name        = "main"
  repository  = local.repository
  target      = "branch"
  enforcement = "active"

  conditions {
    ref_name {
      include = ["~DEFAULT_BRANCH"]
      exclude = []
    }
  }

  bypass_actors {
    actor_id    = 5
    actor_type  = "RepositoryRole"
    bypass_mode = "pull_request"
  }

  rules {
    deletion         = true
    non_fast_forward = true

    pull_request {
      allowed_merge_methods             = ["squash"]
      required_approving_review_count   = 0
      dismiss_stale_reviews_on_push     = false
      require_code_owner_review         = false
      require_last_push_approval        = false
      required_review_thread_resolution = false
    }

    required_status_checks {
      strict_required_status_checks_policy = true

      dynamic "required_check" {
        for_each = toset(["Go passed", "Python passed", "Web passed", "Deployment checks passed"])
        content {
          context        = required_check.value
          integration_id = 15368 # GitHub Actions
        }
      }
    }
  }
}

resource "github_repository_ruleset" "prod" {
  name        = "prod branch"
  repository  = local.repository
  target      = "branch"
  enforcement = "active"

  conditions {
    ref_name {
      include = ["refs/heads/prod"]
      exclude = []
    }
  }

  bypass_actors {
    actor_id    = 5
    actor_type  = "RepositoryRole"
    bypass_mode = "always"
  }

  bypass_actors {
    actor_type  = "DeployKey"
    bypass_mode = "always"
  }

  rules {
    creation         = true
    update           = true
    deletion         = true
    non_fast_forward = true
  }
}

# Subjects read repo:<repo>:environment:<env>:job_workflow_ref:<repo>/.github/workflows/<file>@<ref>,
# so each AWS role trusts one workflow file on main in one environment.
resource "github_actions_repository_oidc_subject_claim_customization_template" "repository" {
  repository         = local.repository
  use_default        = false
  include_claim_keys = ["repo", "context", "job_workflow_ref"]
}

data "aws_iam_openid_connect_provider" "github" {
  url = "https://token.actions.githubusercontent.com"
}

resource "aws_iam_role" "workflow" {
  for_each = toset(["ship", "node-images"])
  name     = "${var.name}-${each.key}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Federated = data.aws_iam_openid_connect_provider.github.arn }
      Action    = "sts:AssumeRoleWithWebIdentity"
      Condition = { StringEquals = {
        "token.actions.githubusercontent.com:aud" = "sts.amazonaws.com"
        "token.actions.githubusercontent.com:sub" = "repo:${var.github_repository}:environment:images:job_workflow_ref:${var.github_repository}/.github/workflows/${each.key}.yml@refs/heads/main"
      } }
    }]
  })
  depends_on = [github_repository_environment_deployment_policy.main, github_actions_repository_oidc_subject_claim_customization_template.repository]
}

# Ship pushes the release images.
resource "aws_iam_role_policy" "ship" {
  name = "push-release-images"
  role = aws_iam_role.workflow["ship"].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = "ecr:GetAuthorizationToken", Resource = "*" },
      {
        Effect   = "Allow"
        Action   = ["ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer", "ecr:InitiateLayerUpload", "ecr:UploadLayerPart", "ecr:CompleteLayerUpload", "ecr:PutImage"]
        Resource = values(local.core.release_repositories)
      },
    ]
  })
}

# The Go checks sign in to the public registry, whose limit on anonymous
# pulls a shared runner address exhausts. Pull requests have no environment,
# so the role trusts the workflow file on any pull request or branch and may
# only fetch that login.
resource "aws_iam_role" "test_images" {
  name = "${var.name}-test-images"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Federated = data.aws_iam_openid_connect_provider.github.arn }
      Action    = "sts:AssumeRoleWithWebIdentity"
      Condition = {
        StringEquals = { "token.actions.githubusercontent.com:aud" = "sts.amazonaws.com" }
        StringLike = { "token.actions.githubusercontent.com:sub" = [
          "repo:${var.github_repository}:pull_request:job_workflow_ref:${var.github_repository}/.github/workflows/go.yml@refs/pull/*/merge",
          "repo:${var.github_repository}:ref:refs/heads/*:job_workflow_ref:${var.github_repository}/.github/workflows/go.yml@refs/heads/*",
        ] }
      }
    }]
  })
  depends_on = [github_actions_repository_oidc_subject_claim_customization_template.repository]
}

resource "aws_iam_role_policy" "test_images" {
  name = "public-registry-login"
  role = aws_iam_role.test_images.id
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = ["ecr-public:GetAuthorizationToken", "sts:GetServiceBearerToken"], Resource = "*" }]
  })
}

resource "github_actions_variable" "test_images_role" {
  repository    = local.repository
  variable_name = "AWS_TEST_IMAGES_ROLE_ARN"
  value         = aws_iam_role.test_images.arn
}

# Node images launches one tagged bake instance, images it once it has
# stopped and copies the image to the other fleet regions.
data "aws_iam_policy_document" "node_images" {
  statement {
    actions   = ["ec2:DescribeImages", "ec2:DescribeInstances", "ec2:DescribeInstanceTypeOfferings", "ec2:DescribeSubnets", "ec2:DescribeSecurityGroups", "ssm:GetParameters"]
    resources = ["*"]
  }

  statement {
    actions   = ["ec2:RunInstances"]
    resources = ["arn:aws:ec2:*:*:instance/*", "arn:aws:ec2:*:*:volume/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/lazycloud:node-image-bake"
      values   = ["true"]
    }
  }

  # Tags only what a launch creates, so no other instance can be tagged
  # into the bake's terminate rights.
  statement {
    actions   = ["ec2:CreateTags"]
    resources = ["arn:aws:ec2:*:*:instance/*", "arn:aws:ec2:*:*:volume/*"]
    condition {
      test     = "StringEquals"
      variable = "ec2:CreateAction"
      values   = ["RunInstances"]
    }
  }

  statement {
    actions   = ["ec2:RunInstances"]
    resources = ["arn:aws:ec2:*:*:subnet/*", "arn:aws:ec2:*:*:security-group/*", "arn:aws:ec2:*:*:network-interface/*", "arn:aws:ec2:*::image/*"]
  }

  statement {
    actions   = ["ec2:GetConsoleOutput", "ec2:StopInstances", "ec2:TerminateInstances", "ec2:CreateImage"]
    resources = ["arn:aws:ec2:*:*:instance/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:node-image-bake"
      values   = ["true"]
    }
  }

  statement {
    actions   = ["ec2:CreateImage", "ec2:CopyImage"]
    resources = ["arn:aws:ec2:*::image/*", "arn:aws:ec2:*::snapshot/*"]
  }

  statement {
    actions   = ["ec2:CreateTags"]
    resources = ["arn:aws:ec2:*::image/*", "arn:aws:ec2:*::snapshot/*"]
    condition {
      test     = "StringEquals"
      variable = "ec2:CreateAction"
      values   = ["CreateImage", "CopyImage"]
    }
  }
}

resource "aws_iam_role_policy" "node_images" {
  name   = "bake-node-images"
  role   = aws_iam_role.workflow["node-images"].id
  policy = data.aws_iam_policy_document.node_images.json
}
