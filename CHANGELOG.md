# Changelog

## Unreleased

### Added

- The start screen is the estate: every database your logins on this machine
  reach, read as soon as it opens, with nothing asked. Each one says where it
  was found (Kubernetes context › namespace › workload, AWS profile › region ›
  instance, or this machine) and how: the commands run and what they showed.
  It reads every Kubernetes context, every AWS account once across its
  regions (Aurora members under their cluster), Docker and the usual database
  ports here, and lists the servers in `~/.ssh/config` to read on a key. CPU,
  memory and storage come from `kubectl top` and CloudWatch, drawn as graphs.
  A place that needs a sign-in, or was refused, says so and what to run.
- **Connect** opens one form with everything a connection needs: the way in
  (`kubectl port-forward` or direct), host, port, database, user, the
  password (typed, read from the Kubernetes secret or Secrets Manager entry
  the database already uses, or `~/.pgpass`) and TLS. The session is
  read-only, and the **Live** tab shows the database's own numbers every two
  seconds: transactions, rows, connections, cache hits, the largest tables,
  replication, and what a move would need changed. A typed password is never
  drawn and is not kept.
- `--scan` prints the same as lines, and `--scan --json` for scripts.
  **Start a move by hand** (ctrl+k) still opens the old start screen.
- A PostgreSQL move between servers now checks its own work. The structure of
  the source is read before the copy, while it copies and at the cutover
  question, and compared with the destination's: tables, columns,
  constraints, indexes, views, routines, triggers, sequences and their owners,
  extensions, types and access rules. Anything missing, different or not being
  copied holds the cutover back. With writes paused, the rows, sequence values
  and stored files of both sides are compared before the destination opens; a
  difference undoes the cutover and the source takes writes again. Each check
  ends as PASS, WARNING, FAIL or NOT CHECKED, and what was not checked never
  counts as passed.
- `komolos-report-RUN.md`: every check, the rows compared in each table, the
  times and what is left to do, after each move and each one that stopped.
- The guided flow looks for what a move would trip on or leave behind before
  it starts, as `--precheck postgres` does, and **Check again** goes on after a
  fix without asking everything again. A table with no key that the app
  updates or deletes in now stops the move; it would have broken the app.
- Changing the source's tables while it copies stops the copy and says which.
- Saved (materialized) views are filled on the destination.
- [What works today](docs/support.md): what was tried, on what.
- `--ready aws-lagos` also checks the disk and address limits, and whether this
  login may run the commands. `--cpus` and `--disk-gb` compare the limits with
  the move, and a request AWS has not answered yet is not asked for twice.
- `--source-ip` and `--source-region` check the VPC peering to a source in AWS:
  overlapping addresses, acceptance, routes each way, security group and
  network ACLs. Each command comes with its undo in the report.
- `--roles DIR` writes an IAM policy for each job. Komolos makes no roles itself.
- **Sign in to AWS** is the first choice when the Lagos check finds no working
  login. It runs AWS's own sign-in (`aws login`, `aws sso login` or
  `aws configure`) in the terminal, then checks again. Komolos does not see
  what is typed.
- Picking AWS Lagos in `init` asks whether a source at a private address is in
  AWS too, works out the disk from the database's size, and asks for the CPUs,
  once. **Write the commands and roles** saves them for the account's admin.
- Profiles made by `aws login` are listed as logins.
- The Komolos cloud shows what the work is doing: rain while reading and
  checking, a downpour while data moves, a storm when a job fails or a move is
  put back. It keeps still with `KOMOLOS_REDUCE_MOTION=1`.
- `ctrl+k` (or `?`) lists what can be done from here, with its key.
- In a narrow window the keys give way one at a time; `q quit` stays.
- The Lagos check's result names what failed, and the checks left for after
  a fix are one line. Disk sizes are in GiB throughout, as AWS counts them.
- A path too long for the line is cut after a slash, not inside a name.

### Changed

- Much less on the screen. A stage that is done is one line, `ctrl+o` shows
  every step, and only what needs a decision is spelled out. The start screen
  lists what can be moved; `l` lists the cloud logins. The list of jobs shows
  when there is more than one.
- Options that only write a plan say so.
- The README is one page. The details are in `docs/`.
- The installers mark each step with a shape on a tinted cell: ● done,
  ○ not checked, ■ failed. The shapes read without colour, the tint is left
  out where the terminal says its background is light, and a terminal that is
  not UTF-8 gets `+`, `-` and `x`.

- The full-screen interface has a new look: more contrast, one accent colour,
  named stages, less clutter, and colours for light terminals too. What is
  being worked on is one line at the foot, with a bar when the share done was
  measured. `KOMOLOS_REDUCE_MOTION=1` keeps it still. `pgup` shows earlier
  lines, and an answer can be edited with the arrow keys.
- Komolos asks you to accept its terms of use and privacy notice the first
  time, before it reads anything, and whether you may move a system and have a
  backup before it changes one. `--terms` and `--privacy` print the texts.
- `komolos.yaml` is schema 0.3. It says when a run was confirmed and, from
  before the first change, what may be left on the source if the program is
  killed.

### Fixed

- Quitting during a move waits until the source takes writes again and the
  copy's login is removed. It used to wait three seconds, which could leave
  the source read-only. Closing the window asks for the same undo, as far as
  the system allows time for it.
- A fault in drawing the screen, or in one job, no longer ends the others.
- Changing the window's size no longer leaves parts of the old picture beside
  the new one.
- A flow that ended before anything was picked says "not started", not "done".
- What jobs report reaches the screen in the order it happened, and an older
  read of the logins no longer replaces a newer one.

## v0.3.1 (2026-12-29)

### Fixed

- The full-screen interface no longer crashes when it stays open. In v0.3.0 it
  stopped with "index out of range" after about two minutes, or about one
  minute while a job was running. Update before moving anything with v0.3.0,
  or run it with `--plain`.

## v0.3.0 (2026-12-28)

### Added

- `komolos-agent --connect postgres` fills in the source database's connection
  and tests it from the machine that will use it (a server over SSH, a pod, or
  this one) before any move: name, port, encryption and certificate, login,
  server settings, whether the copy's own login is let in, rights, large
  replies, delay and, if asked, speed. It stops at the first failure with what
  to change and on which side, and tests again after each fix. It changes
  nothing on either side, and no existing command changes.
- A live PostgreSQL copy can check the source's certificate, off unless asked:
  `--db-encryption` and `--db-ca` for `--migrate k8s`, and
  `sslmode=verify-full&sslrootcert=` in the source address for `init`. The
  destination's database tries the connection before anything is changed on
  the source, and the move stops there when it is refused.
- `komolos-agent --ready aws-lagos` looks at an AWS account and says whether it
  can run servers in Lagos: signed in, Cape Town and Lagos turned on, server
  sizes, the account's CPU limit, and a network there that reaches the
  outside. For whatever is missing it gives the exact command, naming the
  login that was checked. It runs only AWS commands that read. The guided flow
  offers AWS Lagos as a destination and runs the same check first.
- The Linux and macOS install line now also works in Git Bash on Windows. It
  used to stop and print a PowerShell command, which Git Bash cannot run.
- `komolos-agent --precheck postgres` reads a source database, and the
  destination server when there is one, and lists what would stop a live move,
  what to do during it, what it would leave behind and what is worth knowing.
  It only reads. Exit code 3 when something must be fixed first.
- The guided flow lists the apps on the source cluster, with their programs,
  databases and disk, and asks which one to move. Nobody has to know a
  namespace by heart. A login that may not list the cluster is still asked
  for the name.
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
  in the jobs panel. On Windows a save or read waits a moment when another
  window has the file open.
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

- `init` runs a PostgreSQL plan between two PostgreSQL servers outside
  Kubernetes (one database, no blocking check): after listing every change
  and asking you to type the source database's name, the destination creates
  the database if needed, loads the schema and subscribes to the source, which
  copies every row straight to it and keeps it in sync; on `cutover
  <database>` the source is set read-only and its other sessions ended, sequences move, the
  subscription stops and row counts are compared. The source stays read-only
  as the fallback, with its undo printed and saved under `run:` in
  `komolos.yaml`. Stopping, `Ctrl-C` or a failure before the destination opens
  removes what the copy made and turns writes back on.
- The PostgreSQL cutover fails closed: a pre-flight (lag, tables ready,
  source sessions, sequences, a destination test write, TLS, engine
  versions, run lease) runs before the question and holds it back while a
  check fails; only `cutover <database>` cuts over, `abort` or `Ctrl-C` stops
  and undoes, anything else is refused and changes nothing.
- Each server run has an ID and an owner (`user@host pid N`), shown on screen,
  saved under `run:` and written on the source's publication as a lease, so
  a second run against the same database stops at the checks instead of
  replacing the first run's publication.
- The full-screen view masks users and hosts in connection strings and
  addresses (`ctrl+r` shows them), never shows a password, shows one status
  per job, gives the point of no return its own colour and border, keeps
  workspace paths out of the header and status bar, and raises the contrast
  of grey text.
- The live PostgreSQL copy moved into `internal/pglive`, shared by
  `--migrate k8s` and the server run; the Kubernetes path behaves as before.
- New checks: the source user must be a superuser, the destination user must
  be able to subscribe, a destination database that does not exist yet is
  created, and a source and destination both on this machine pass the path
  check. Stages `sync` and `cut over` follow `plan` in the stage tracker.

### Not in this build

- Running a whole-server database plan, starting a new destination database
  on Kubernetes or a VM, node agents for servers and for databases that cannot
  reach each other, moving a whole cluster, and picking a cloud account.
- Private network paths (VPC peering, private link) and key management (KMS)
  checks for the copy, resuming a copy after `Ctrl-C`, pausing replication,
  a run log view and a schema diff view. Line mode (`--plain`) does not mask
  addresses.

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
