# The server and scheduler pods' identity, through Pod Identity. It is the
# principal customer connection roles trust (LAZYCLOUD_AWS_PRINCIPAL_ARN),
# so its name is an external contract once a customer connects. It holds
# what the binaries call: S3 for objects, layers and workspace buckets, STS
# for host storage grants and customer connections, ECR for workload
# images, EC2 for the fleet and for sharing node images with connected
# accounts.
resource "aws_iam_role" "control_plane" {
  name = "${var.deployment}-control-plane"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Principal = { Service = "pods.eks.amazonaws.com" }, Action = ["sts:AssumeRole", "sts:TagSession"] }]
  })
}

# The chart's service account names, which the Pod Identity associations
# and the secrets reader's trust name.
locals {
  service_accounts = yamldecode(file("${path.module}/../../helm/lazycloud/values.yaml")).serviceAccounts
}

# Session tags off: tags on a Pod Identity session are transitive, so every
# role assumed onward would have to allow sts:TagSession, and customer
# connection roles allow sts:AssumeRole alone.
resource "aws_eks_pod_identity_association" "control_plane" {
  for_each             = toset([local.service_accounts.server, local.service_accounts.scheduler])
  cluster_name         = local.core.cluster_name
  namespace            = var.deployment
  service_account      = each.value
  role_arn             = aws_iam_role.control_plane.arn
  disable_session_tags = true
}

# The trace collector's identity: it puts trace segments into X-Ray and
# nothing else.
resource "aws_iam_role" "traces" {
  name = "${var.deployment}-traces"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Principal = { Service = "pods.eks.amazonaws.com" }, Action = ["sts:AssumeRole", "sts:TagSession"] }]
  })
}

resource "aws_iam_role_policy" "traces" {
  name = "put-traces"
  role = aws_iam_role.traces.id
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = ["xray:PutTraceSegments", "xray:PutTelemetryRecords"], Resource = "*" }]
  })
}

resource "aws_eks_pod_identity_association" "traces" {
  cluster_name         = local.core.cluster_name
  namespace            = var.deployment
  service_account      = local.service_accounts.otelCollector
  role_arn             = aws_iam_role.traces.arn
  disable_session_tags = true
}

locals {
  objects_arn  = aws_s3_bucket.storage["objects"].arn
  workload_arn = "${local.arn_prefix}:ecr:${var.region}:${local.account_id}:repository/${local.core.workload_image_repository}/*"
  platform_arn = "${local.arn_prefix}:ecr:${var.region}:${local.account_id}:repository/${local.core.workload_image_repository}/platform/*"
  ec2_arn      = "${local.arn_prefix}:ec2:*:${local.account_id}"
  fleet_network_creates = [
    "ec2:CreateVpc", "ec2:CreateSubnet", "ec2:CreateInternetGateway", "ec2:CreateRouteTable", "ec2:CreateSecurityGroup",
    "ec2:CreateVpcEndpoint", "ec2:AuthorizeSecurityGroupIngress",
  ]
}

data "aws_iam_policy_document" "control_plane" {
  # Bucket names are global: every statement on these buckets holds only
  # while the platform's account owns them.
  statement {
    sid       = "Objects"
    actions   = ["s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts"]
    resources = ["${local.objects_arn}/*", "${local.workspace_bucket_arn}/*"]
    condition {
      test     = "StringEquals"
      variable = "s3:ResourceAccount"
      values   = [local.account_id]
    }
  }

  # The server sets the dashboard's CORS rule on every bucket it presigns
  # for, and creates each workspace bucket with its lifecycle rule.
  statement {
    sid       = "Buckets"
    actions   = ["s3:ListBucket", "s3:ListBucketMultipartUploads", "s3:PutBucketCORS"]
    resources = [local.objects_arn, local.workspace_bucket_arn]
    condition {
      test     = "StringEquals"
      variable = "s3:ResourceAccount"
      values   = [local.account_id]
    }
  }

  # Layer pairs: presigned uploads and reads, the server's own checks of
  # what hosts uploaded, and the sweep's aborts and deletes. Listing lets a
  # HEAD of a missing object answer 404 rather than 403.
  statement {
    sid       = "Layers"
    actions   = ["s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload"]
    resources = ["${local.layer_bucket_arn}/*"]
  }

  statement {
    sid       = "ListLayers"
    actions   = ["s3:ListBucket"]
    resources = concat([local.layer_bucket_arn], local.layer_replica_arns)
  }

  # Hosts read a layer from their region's copy once the server confirmed
  # it there with a HEAD.
  statement {
    sid       = "ReadLayerReplicas"
    actions   = ["s3:GetObject"]
    resources = [for arn in local.layer_replica_arns : "${arn}/*"]
  }

  # The server creates a workspace's bucket on first use and deletes it with
  # the workspace.
  statement {
    sid       = "WorkspaceBucketLifetime"
    actions   = ["s3:CreateBucket", "s3:PutLifecycleConfiguration", "s3:DeleteBucket"]
    resources = [local.workspace_bucket_arn]
    condition {
      test     = "StringEquals"
      variable = "s3:ResourceAccount"
      values   = [local.account_id]
    }
  }

  # The server publishes the connection template at start unless it is
  # already there. Listing lets a HEAD of a missing object answer 404
  # rather than 403.
  statement {
    sid       = "PublishConnectionTemplates"
    actions   = ["s3:GetObject", "s3:PutObject"]
    resources = ["${aws_s3_bucket.templates.arn}/connection/*"]
  }

  statement {
    sid       = "ListConnectionTemplates"
    actions   = ["s3:ListBucket"]
    resources = [aws_s3_bucket.templates.arn]
  }

  statement {
    sid       = "HostStorageGrants"
    actions   = ["sts:AssumeRole"]
    resources = [aws_iam_role.workspace_storage.arn]
  }

  # Customer connection roles, with their external id. Not narrowed by name:
  # an existing-role connection names any role, and validation proves the
  # customer's side enforces the external id.
  statement {
    sid       = "CustomerConnections"
    actions   = ["sts:AssumeRole"]
    resources = ["${local.arn_prefix}:iam::*:role/*"]
  }

  # The server's own login pins base images and checks what builds pushed.
  # Hosts never get it: their logins come from registry_hosts.
  statement {
    sid       = "RegistryLogin"
    actions   = ["ecr:GetAuthorizationToken"]
    resources = ["*"]
  }

  # The Python bases are read to pin and convert them.
  statement {
    sid       = "ReadWorkloadImages"
    actions   = ["ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"]
    resources = [local.workload_arn, local.core.release_repositories["python"]]
  }

  # The layer sweep deletes what a deleted image stored for its workspace
  # alone and the shared copy of an image nobody holds.
  statement {
    sid       = "DeleteWorkloadImages"
    actions   = ["ecr:BatchDeleteImage"]
    resources = [local.workload_arn]
  }

  # The layer sweep deletes a deleted workspace's repositories whole.
  statement {
    sid     = "DeleteWorkspaceRepositories"
    actions = ["ecr:DeleteRepository"]
    resources = [
      for path in ["cache", "filesystems", "workspace-images"] :
      "${local.arn_prefix}:ecr:${var.region}:${local.account_id}:repository/${local.core.workload_image_repository}/${path}/*"
    ]
  }

  # The server copies the images agents run on their own (the builder, the
  # mount image) into platform/ under the workload repositories, which ECR
  # creates on the first push from the workload images template.
  statement {
    sid = "CopyPlatformImages"
    actions = [
      "ecr:CreateRepository", "ecr:InitiateLayerUpload", "ecr:UploadLayerPart", "ecr:CompleteLayerUpload", "ecr:PutImage",
    ]
    resources = [local.platform_arn]
  }

  # Fleet hosts: RunInstances with the host id as client token. The
  # launcher tags the instance, its volumes and a reserve's persistent Spot
  # request at launch and may tag nothing else; only tagged instances can be
  # started, stopped or terminated, and only tagged requests cancelled.
  # RunInstances also creates the network interface and a serving host's
  # one-time Spot request, which carry no tag.
  statement {
    sid = "DescribeFleet"
    actions = [
      "ec2:DescribeInstances", "ec2:DescribeSubnets", "ec2:DescribeSpotInstanceRequests", "ec2:DescribeSpotPriceHistory",
      "ec2:DescribeInstanceTypeOfferings", "ec2:GetSpotPlacementScores", "ec2:DescribeImages", "ec2:DescribeAvailabilityZones",
      "ec2:DescribeVpcs", "ec2:DescribeInternetGateways", "ec2:DescribeRouteTables", "ec2:DescribeSecurityGroups",
      "ec2:DescribeVpcEndpoints",
    ]
    resources = ["*"]
  }

  statement {
    sid       = "LaunchTagged"
    actions   = ["ec2:RunInstances"]
    resources = ["${local.ec2_arn}:instance/*", "${local.ec2_arn}:volume/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  statement {
    sid       = "TagAtCreation"
    actions   = ["ec2:CreateTags"]
    resources = ["${local.ec2_arn}:*", "${local.arn_prefix}:ec2:*::snapshot/*"]
    condition {
      test     = "StringEquals"
      variable = "ec2:CreateAction"
      values   = concat(["RunInstances", "CreateVolume", "CreateSnapshot"], [for a in local.fleet_network_creates : trimprefix(a, "ec2:")])
    }
  }

  statement {
    sid       = "DescribeDatabaseVolumes"
    actions   = ["ec2:DescribeVolumes", "ec2:DescribeSnapshots"]
    resources = ["*"]
  }

  statement {
    sid       = "CreateTaggedVolumes"
    actions   = ["ec2:CreateVolume"]
    resources = ["${local.ec2_arn}:volume/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  statement {
    sid       = "CreateTaggedSnapshots"
    actions   = ["ec2:CreateSnapshot"]
    resources = ["${local.arn_prefix}:ec2:*::snapshot/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  statement {
    sid       = "UseTaggedVolumes"
    actions   = ["ec2:AttachVolume", "ec2:DetachVolume", "ec2:ModifyVolume", "ec2:DeleteVolume", "ec2:CreateSnapshot"]
    resources = ["${local.ec2_arn}:volume/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  statement {
    sid       = "AttachToTaggedInstances"
    actions   = ["ec2:AttachVolume", "ec2:DetachVolume"]
    resources = ["${local.ec2_arn}:instance/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  statement {
    sid       = "UseTaggedSnapshots"
    actions   = ["ec2:CreateVolume", "ec2:DeleteSnapshot"]
    resources = ["${local.arn_prefix}:ec2:*::snapshot/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  # Volumes and snapshots are encrypted with the account's default EBS key.
  # The AWS managed key needs no grant here; these cover a default that is a
  # customer managed key, which must carry the fleet tag, and only through
  # EC2.
  statement {
    sid       = "EncryptVolumes"
    actions   = ["kms:DescribeKey", "kms:GenerateDataKeyWithoutPlaintext", "kms:Decrypt", "kms:ReEncryptFrom", "kms:ReEncryptTo"]
    resources = ["${local.arn_prefix}:kms:*:${local.account_id}:key/*"]
    condition {
      test     = "StringLike"
      variable = "kms:ViaService"
      values   = ["ec2.*.amazonaws.com"]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  statement {
    sid       = "GrantVolumeKeysToEC2"
    actions   = ["kms:CreateGrant"]
    resources = ["${local.arn_prefix}:kms:*:${local.account_id}:key/*"]
    condition {
      test     = "StringLike"
      variable = "kms:ViaService"
      values   = ["ec2.*.amazonaws.com"]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
    condition {
      test     = "Bool"
      variable = "kms:GrantIsForAWSResource"
      values   = ["true"]
    }
  }

  # The scheduler makes each region's fleet network (compute.EnsureNetworks),
  # in any region the fleet may run in, as it does in a connected account.
  # It creates only resources tagged for the fleet and changes only those.
  statement {
    sid       = "CreateFleetNetworks"
    actions   = local.fleet_network_creates
    resources = ["${local.ec2_arn}:*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  statement {
    sid = "ManageFleetNetworks"
    actions = [
      "ec2:CreateSubnet", "ec2:CreateRouteTable", "ec2:CreateSecurityGroup", "ec2:CreateVpcEndpoint",
      "ec2:ModifyVpcAttribute", "ec2:ModifySubnetAttribute", "ec2:AttachInternetGateway", "ec2:DetachInternetGateway",
      "ec2:CreateRoute", "ec2:AssociateRouteTable", "ec2:AuthorizeSecurityGroupIngress",
      "ec2:DeleteVpc", "ec2:DeleteSubnet", "ec2:DeleteInternetGateway", "ec2:DeleteRouteTable", "ec2:DeleteSecurityGroup",
      "ec2:DeleteVpcEndpoints",
    ]
    resources = ["${local.ec2_arn}:*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  # Connected accounts launch the baked node images: before each launch the
  # launcher grants the account launch permission on the image it uses,
  # and a removed connection's account loses it on every image it was granted.
  # Image ARNs carry no account, so the node-image tag the bake sets
  # scopes this to the platform's own images.
  statement {
    sid       = "ShareNodeImages"
    actions   = ["ec2:ModifyImageAttribute"]
    resources = ["${local.arn_prefix}:ec2:*::image/*"]
    condition {
      test     = "Null"
      variable = "aws:ResourceTag/lazycloud:node-image"
      values   = ["false"]
    }
  }

  statement {
    sid     = "LaunchInFleetNetworks"
    actions = ["ec2:RunInstances"]
    resources = [
      "${local.ec2_arn}:network-interface/*", "${local.ec2_arn}:spot-instances-request/*", "${local.arn_prefix}:ec2:*::image/*",
    ]
  }

  # Hosts launch only into the fleet's own subnets and security groups.
  statement {
    sid       = "LaunchInFleetSubnets"
    actions   = ["ec2:RunInstances"]
    resources = ["${local.ec2_arn}:subnet/*", "${local.ec2_arn}:security-group/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  # Reserves stop, hibernate and start in place.
  statement {
    sid       = "ActOnTagged"
    actions   = ["ec2:TerminateInstances", "ec2:StartInstances", "ec2:StopInstances"]
    resources = ["${local.ec2_arn}:instance/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  # The fleet reads its EC2 vCPU quotas before buying.
  statement {
    sid       = "ReadEC2Quotas"
    actions   = ["servicequotas:GetServiceQuota"]
    resources = ["${local.arn_prefix}:servicequotas:*:${local.account_id}:ec2/*"]
  }

  # A Spot reserve's persistent request is cancelled before its instance
  # terminates, or EC2 launches a replacement.
  statement {
    sid       = "CancelTaggedSpotRequests"
    actions   = ["ec2:CancelSpotInstanceRequests"]
    resources = ["${local.ec2_arn}:spot-instances-request/*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/lazycloud:fleet"
      values   = [local.fleet_name]
    }
  }

  statement {
    sid       = "PassNodeRole"
    actions   = ["iam:PassRole"]
    resources = [aws_iam_role.fleet_node.arn]
    condition {
      test     = "StringEquals"
      variable = "iam:PassedToService"
      values   = ["ec2.amazonaws.com"]
    }
  }

  # The first Spot launch in an account creates Spot's service-linked role.
  statement {
    sid       = "SpotServiceRole"
    actions   = ["iam:CreateServiceLinkedRole"]
    resources = ["*"]
    condition {
      test     = "StringEquals"
      variable = "iam:AWSServiceName"
      values   = ["spot.amazonaws.com"]
    }
  }
}

# Hosts' registry logins (LAZYCLOUD_IMAGE_REGISTRY_HOST_ROLE_ARN). The
# server assumes this role for each host command with a session policy that
# names only that command's repositories: an image to pull, or a build's
# image and its workspace's cache, or a workspace's snapshots to push. This
# grant is the ceiling of those sessions. The control plane's
# CustomerConnections statement covers the AssumeRole.
resource "aws_iam_role" "registry_hosts" {
  name = "${var.deployment}-registry-hosts"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Principal = { AWS = aws_iam_role.control_plane.arn }, Action = "sts:AssumeRole" }]
  })
}

resource "aws_iam_role_policy" "registry_hosts" {
  name = "workload-images"
  role = aws_iam_role.registry_hosts.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = "ecr:GetAuthorizationToken", Resource = "*" },
      {
        # ECR creates each repository on its first push.
        Effect = "Allow"
        Action = [
          "ecr:CreateRepository", "ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer",
          "ecr:InitiateLayerUpload", "ecr:UploadLayerPart", "ecr:CompleteLayerUpload", "ecr:PutImage",
        ]
        Resource = local.workload_arn
      },
      {
        # Builds without a base of their own start from the Python bases.
        Effect   = "Allow"
        Action   = ["ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"]
        Resource = local.core.release_repositories["python"]
      },
    ]
  })
}

resource "aws_iam_role_policy" "control_plane" {
  name   = "control-plane"
  role   = aws_iam_role.control_plane.name
  policy = data.aws_iam_policy_document.control_plane.json
}

# Fleet instances run as this role. They prove their identity to the server
# with a presigned GetCallerIdentity, which needs no permission; SSM lets an
# operator open a session on a host.
resource "aws_iam_role" "fleet_node" {
  name = "${var.deployment}-fleet-node"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Principal = { Service = "ec2.amazonaws.com" }, Action = "sts:AssumeRole" }]
  })
}

resource "aws_iam_role_policy_attachment" "fleet_node_ssm" {
  role       = aws_iam_role.fleet_node.name
  policy_arn = "${local.arn_prefix}:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

resource "aws_iam_instance_profile" "fleet_node" {
  name = aws_iam_role.fleet_node.name
  role = aws_iam_role.fleet_node.name
}

# External Secrets' store for this namespace exchanges the secrets-reader
# service account's token (IRSA) for this role, which reads only this
# deployment's documents.
resource "aws_iam_role" "secrets_reader" {
  name = "${var.deployment}-secrets-reader"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Federated = local.core.oidc_provider_arn }
      Action    = "sts:AssumeRoleWithWebIdentity"
      Condition = { StringEquals = {
        "${local.core.oidc_issuer_host}:aud" = "sts.amazonaws.com"
        "${local.core.oidc_issuer_host}:sub" = "system:serviceaccount:${var.deployment}:${local.service_accounts.secretsReader}"
      } }
    }]
  })
}

resource "aws_iam_role_policy" "secrets_reader" {
  name = "read-deployment-secrets"
  role = aws_iam_role.secrets_reader.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["secretsmanager:GetSecretValue", "secretsmanager:DescribeSecret"]
      Resource = [aws_secretsmanager_secret.platform.arn, data.aws_secretsmanager_secret.operator.arn]
    }]
  })
}

# The Deploy workflow on main, in this deployment's GitHub environment. The
# github root sets the repository's subject template to name the workflow
# file. The account's GitHub OIDC provider exists outside these roots.
data "aws_iam_openid_connect_provider" "github" {
  url = "https://token.actions.githubusercontent.com"
}

resource "aws_iam_role" "deploy" {
  name = "${var.deployment}-deploy"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Federated = data.aws_iam_openid_connect_provider.github.arn }
      Action    = "sts:AssumeRoleWithWebIdentity"
      Condition = { StringEquals = {
        "token.actions.githubusercontent.com:aud" = "sts.amazonaws.com"
        "token.actions.githubusercontent.com:sub" = "repo:${var.github_repository}:environment:${var.github_environment}:job_workflow_ref:${var.github_repository}/.github/workflows/deploy.yml@refs/heads/main"
      } }
    }]
  })
}

# Deploy reads the chart values and checks the version's images exist.
resource "aws_iam_role_policy" "deploy" {
  name = "deploy"
  role = aws_iam_role.deploy.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = "s3:GetObject", Resource = "${aws_s3_bucket.storage["deploy"].arn}/${aws_s3_object.values.key}" },
      { Effect = "Allow", Action = "ecr:DescribeImages", Resource = values(local.core.release_repositories) },
    ]
  })
}
