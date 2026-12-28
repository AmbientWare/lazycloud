# Deployment

- deploy/README.md describes the production deployment, where each setting
  comes from and the bring-up runbook. Update it with changes here.
- Terraform owns infrastructure and the chart's infrastructure values; the
  chart owns runtime settings and secret bindings. CI never runs Terraform or
  Helm against a cluster.
- Bind each secret only to the processes that read it.
- Pin providers and charts to exact versions and images to digests, and change
  a pin with its lock file.
- Grant IAM only for calls the binaries make, scoped to tagged or named
  resources.
- Applies, syncs, bakes and workflow runs against real accounts need the
  user's go-ahead.
