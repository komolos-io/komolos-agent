# Changelog

## Unreleased

### Added

- `komolos-agent init [DIR]` (also plain `komolos-agent`) starts a move: it
  opens the workspace `DIR/komolos.yaml`, shows Choose source, then asks the
  scope and the destination, runs read-only checks and shows the plan, saving
  after each stage. Running it again in the same folder adds to the move.
- Choose source lists the AWS, Azure, Google Cloud, Oracle Cloud,
  DigitalOcean, Hetzner Cloud and kubeconfig logins already on the machine,
  marks each active, not checked or expired, and runs the provider's own
  sign-in for an expired Kubernetes context. Cloud accounts are listed but not
  pickable yet. Reads the CLIs' files only, stores no credentials and makes no
  network calls unless `--check` is given. `--json` prints the sources.
- Two sources you point at: Linux servers over SSH (scope: everything, one
  server or one database on it) and a database by host or connection string.
  For a database it identifies PostgreSQL, MySQL and MariaDB without signing
  in, reads the catalog read-only with `psql` or `mysql`, checks replication
  readiness on both ends, and plans a direct source-to-destination copy.
  Passwords are used for the run only and never printed or saved.
- For servers, the read-only inventory now names the databases on each one
  with its evidence. **One database** lists them to pick from (engines this
  version doesn't move are shown, not offered); **Everything** and **One
  server** list them as checks, and the plan says PostgreSQL is copied live.
- A welcome screen with the logo and a short animation while logins are read,
  and a moving-packet line while a database is probed. Off a terminal, with
  `--json`, in CI or in a narrow window it is reduced or left out.
- A full-screen interface on terminals of 72x20 or more: arrow keys and enter
  (numbers still work), a live spinner and status line, a stage tracker, a
  question box at the bottom, and a jobs panel. Each source picked is a job
  that runs in the background; `tab` moves between jobs, `esc` goes back to
  Choose source to add another, and `c` checks the logins as a job of its
  own. Passwords are hidden while typed. `--plain`, `NO_COLOR`, `TERM=dumb`,
  `KOMOLOS_PLAIN=1`, small windows, pipes and `--json` keep the line screen.
- A move holds several sources (`komolos.yaml` schema 0.2, one part per
  source; 0.1 files are read as one part). Saves take `komolos.yaml.lock`
  and change only their own part, so jobs in one window and `init` in other
  terminals on the same folder can save at once; parts saved elsewhere show
  in the jobs panel.
- Exit status 4 when a Kubernetes copy was planned but not applied.
- `--collect ssh` lists the database engines on each server
  (`hosts[].databases`: PostgreSQL, MySQL, MariaDB, Oracle, SQL Server,
  MongoDB), with status, version, ports, data mount points and the evidence
  each finding rests on. It is derived from what the wrapper already reports:
  no new keyword, no database login, and installed wrappers need no update.
- `--migrate k8s` no longer tar-copies a volume mounted by a database
  container, because a file copy of a live database is not consistent and the
  file-count check cannot detect it. The claim is created empty and reported;
  `--copy-database-volumes` copies it when the database is stopped.
- `--migrate k8s` copies a running PostgreSQL live instead of file-copying
  it: schema with `pg_dump --schema-only`, rows through logical replication
  from the source database straight to the destination database while the app
  keeps writing, then a cutover (asked again) that pauses writes, drains,
  moves sequences, starts the destination workloads and compares row counts.
  The pause is measured. The destination signs in as a replication role
  made for the run (`komolos_repl`: LOGIN, REPLICATION, SELECT on the tables),
  whose password is never printed or saved and reaches the source only as a
  SCRAM verifier; the administrator password is not read. The plan lists every
  change it makes on the source (that role, publication, replication slot,
  temporary NodePort Service, writers scaled to zero at cutover) with why and
  how it is undone, before `yes`.
  `--db-endpoint host:port` uses an address you already have instead of the
  Service.
- The mode flags (`--collect`, `--reads`, `--plan`, `--migrate`) still run one
  stage directly, for scripts and CI.

- `--plan db` and `--migrate db`: a live move of one MySQL or MariaDB database
  between two servers, outside Kubernetes. It wraps `mysqldump` or
  `mariadb-dump` and the engine's own replication. The copy runs on the
  destination server, so no rows pass through the machine running
  komolos-agent. It lists its source changes first, cuts over only on a typed
  `cutover <database>`, measures the pause, and compares every table.

### Not in this build

- Running a database plan from `init`, Build the move and node agents for servers, moving
  a whole cluster, and picking a cloud account.

### Removed

- `--collect aws` and the AWS SDK dependency. Discovery across Azure, AWS and
  Google Cloud comes in v0.4.
- `--upload` and upload tokens. Inventories and move data stay on the
  customer's machines.
- `aws-iam-policy.json` from the repository and release assets.

### Changed

- `--plan ssh` is now `--reads ssh`. `--plan` now means the migration plan
  (`--plan k8s`).
- Inventory schema 0.4: the `aws` section is gone and each host lists its
  databases.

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
