# Deployment

`deploy/` owns how LazyCloud reaches production and the local stack.

- deploy/README.md describes the production deployment, where each setting
  comes from and the bring-up runbook. Update it with changes here.
- Terraform owns infrastructure and the chart's infrastructure values. The
  chart owns runtime settings and secret bindings. Ship builds, Deploy
  records, Argo CD installs. CI never runs Terraform or Helm against a
  cluster.
- Every setting the chart gives a process is one its binary reads;
  `deploy/check.sh` enforces it. Bind each secret only to the processes
  that read it.
- Pin versions exactly: providers, charts, images by digest, actions by
  commit. Change pins and lock files together.
- Grant IAM for calls the binaries make, scoped to tagged or named
  resources. A wildcard that stays has a comment saying why.
- Applies, syncs, bakes and workflow runs against real accounts need the
  user's go-ahead.
