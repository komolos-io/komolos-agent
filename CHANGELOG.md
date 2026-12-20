# Changelog

## Unreleased

### Added

- Running `komolos-agent` with no mode flag starts the guided flow. Its first
  stage, Choose source, lists the AWS, Azure, Google Cloud, Oracle Cloud,
  DigitalOcean, Hetzner Cloud and kubeconfig logins already on the machine,
  marks each active, not checked or expired, and runs the provider's own
  sign-in for an expired one. Reads the CLIs' files only, stores no
  credentials and makes no network calls unless `--check` is given. The source
  picked feeds the next stage: a Kubernetes context goes on to a namespace move
  (plan first, nothing written without `yes`), Linux servers go on to the SSH
  inventory. `--json` prints the sources for scripts and asks nothing.
- The mode flags (`--collect`, `--reads`, `--plan`, `--migrate`) still run one
  stage directly, for scripts.

### Removed

- `--collect aws` and the AWS SDK dependency. Discovery across Azure, AWS and
  Google Cloud comes in v0.4.
- `--upload` and upload tokens. Inventories and move data stay on the
  customer's machines.
- `aws-iam-policy.json` from the repository and release assets.

### Changed

- `--plan ssh` is now `--reads ssh`. `--plan` now means the migration plan
  (`--plan k8s`).
- Inventory schema 0.3: the `aws` section is gone.

## v0.2.0 (2026-11-19)

- `--migrate k8s` moves a Kubernetes namespace (configuration, secrets,
  services, workloads and volume data) to another cluster through the user's
  own kubectl. The source is only read, enforced by a guard and a test.
  `--plan k8s` shows what would move without writing anything.
- Hardened for real clusters: ResourceQuotas and LimitRanges move; CronJobs
  arrive suspended (`--keep-cronjobs-active` to opt out); `--ingress-class`
  maps ingress classes; dual-stack fields and load balancer classes are
  dropped from Services, with warnings for AWS load balancer and ALB
  annotations; pod-security labels are applied after the data copy and the
  restore pod has resource requests, so restricted or quota'd namespaces work;
  raw block volumes are reported instead of failing; a missing default storage
  class is refused up front; readiness is polled per workload instead of
  `kubectl rollout status`, handling scaled-to-0, StatefulSets with OnDelete
  and DaemonSets with no matching nodes.
- `examples/kubernetes-migration`: a laptop demo with two local clusters.
- Redesigned terminal output: KOMOLOS banner, a short header, ruled sections
  and one aligned row per step, with a live line (spinner, bytes and rate,
  replicas ready) that settles into a status mark. Detail goes to the report.
  Pipes, CI logs, `NO_COLOR` and `TERM=dumb` get plain text;
  `KOMOLOS_NO_BANNER=1` hides the logo.
- Installers: matching banner and step output; `install.ps1` now verifies the
  cosign signature when cosign is installed, like `install.sh`; both run
  `komolos-agent --version` correctly after installing.

- First public version. `komolos-agent --collect` replaces the earlier
  `komolos-collect` command, which was never released.
