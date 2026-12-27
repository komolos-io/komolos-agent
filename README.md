# komolos-agent

A touch-and-go tool for moving to a new environment. Start a move with:

```sh
komolos-agent init            # or just: komolos-agent
```

`init` opens the move's workspace, `komolos.yaml` in this folder (or
`komolos-agent init ./shop-move` for another), and starts **Choose source**,
the first stage of every move. It lists the cloud and Kubernetes logins
already on this machine (aws, az, gcloud, oci, doctl, hcloud and kubeconfig),
says which are active or expired, and opens the provider's own sign-in for an
expired one. You can also point it at **Linux servers** over SSH or at **a
database** by host or connection string. Then it asks how much moves (scope)
and where to (destination), runs read-only checks and shows the plan, saving
each stage in `komolos.yaml`. It stores no credentials. See
[Starting a move](#starting-a-move).

Each stage can also be run directly with a mode flag, for scripts and CI
(`--collect` stays for that). Each runs once and exits:

- **`--collect ssh`**: read-only inventory of Linux servers anywhere. It writes
  one JSON file describing what runs there (OS, packages, services, listening
  ports, which hosts talk to which, disks). You read the file and decide what
  to do with it.
- **`--migrate k8s`**: moves a Kubernetes namespace (configuration, secrets,
  services, workloads and the data on their volumes) to another cluster. It
  only reads the source and writes only to the destination you name. See
  [Migrating a Kubernetes namespace](#migrating-a-kubernetes-namespace).

It was built for migrations to onshore infrastructure with
[komolos](https://komolos.com), but it needs no komolos account, and nothing it
reads or writes is sent to komolos.

Despite the name, every mode runs once and exits. There is no daemon, service
or background process, and nothing stays behind except the file you asked for.

## What it does not do

Security teams usually ask these first. Everything below holds for every mode,
except that `--migrate` writes to the destination cluster you name, and
running a database plan from `init` writes to the two databases you name once
you type the source database's name; their exact promises are in
[Migrating a Kubernetes namespace](#migrating-a-kubernetes-namespace) and
[Running a PostgreSQL plan](#running-a-postgresql-plan).

- **Installs nothing persistent.** One static binary. No service, daemon,
  scheduled task, registry key or background process. Delete the binary
  and it is gone; the only thing it leaves is the output file you asked for.
- **Phones home to no one.** No telemetry, analytics, licence check or
  auto-update. Its only network traffic is to the SSH hosts, databases or
  Kubernetes clusters you name, and to cloud providers through their own CLIs
  in three cases: with `--check`, to those whose logins Choose source lists;
  with `--ready aws-lagos` or AWS Lagos as the destination, to AWS; and when
  you run a provider's sign-in.
- **Keeps no secrets.** A password in a database connection string is used for
  that run only: it goes to `psql` or `mysql` through their environment, never
  on a command line, and never into `komolos.yaml`, the screen or an error
  message. Tests check this.
- **`--collect` changes nothing.** It can only run the fixed keywords of a
  130-line shell script you install yourself and can read.
- **`--collect` reads no data.** No file contents, command lines, environment variables,
  database rows or application payloads. Free-text fields are scrubbed of
  secret-looking strings before the file is written.
- **Needs no inbound access.** You run it from inside your network. Nothing
  connects in.

Run `komolos-agent --reads ssh --targets hosts.txt` to see exactly what a run
would execute, without running it.

The design follows four rules:

1. **The customer starts it, from inside their network.** It runs on one
   machine they choose: a jump host, an admin laptop or a cloud shell. Nothing
   from komolos ever connects in, and no inbound firewall rule is needed.
2. **Read-only, and only metadata.** `--collect ssh` can only run the fixed
   keywords of a wrapper script the customer installs and can read. It reads no
   file contents, command lines, environment variables or application data.
3. **Nothing leaves.** Output files stay on the customer's machine.
4. **Unknown, not guessed.** Anything the collector could not read (a missing
   permission, a tool that is not installed) is listed under `gaps`.

## Install

```sh
# Linux, macOS, or Windows in Git Bash
curl -fsSL https://raw.githubusercontent.com/komolos-io/komolos-agent/main/install.sh | sh

# Windows, in PowerShell
irm https://raw.githubusercontent.com/komolos-io/komolos-agent/main/install.ps1 | iex

# With Go installed
go install github.com/komolos-io/komolos-agent@latest
```

The installer downloads the archive for your OS and CPU from the GitHub
Release, checks it against `checksums.txt`, and verifies that file's cosign
signature when `cosign` is installed. It installs nothing if a check fails.
Pin a version with `KOMOLOS_VERSION=v0.1.0`, or use a mirror with
`KOMOLOS_DOWNLOAD_BASE=https://...`. Read the script first if you prefer:
it is short.

Files fetched with curl do not get macOS's quarantine flag, so Gatekeeper does
not block them and no paid Apple signing is needed. Test this on a real Mac
before you promise it to customers.

## Starting a move

```sh
komolos-agent init [DIR]   # workspace in DIR/komolos.yaml (default: this folder)
komolos-agent              # the same as init in this folder
komolos-agent --check      # also confirm each session with its provider first
komolos-agent --json       # the sources as JSON, for scripts; asks nothing, writes nothing
komolos-agent --plain      # numbered lines and typed answers instead of the full screen
```

On a terminal at least 72 columns by 20 rows it opens full screen: the
komolos logo with a small animation (packets travelling from a cloud to an
onshore rack) while it reads the logins, then **Choose source**. Each source
you pick becomes a **job** with its own view, and the jobs run side by side:
while a database is being read you can go back, pick a second database or a
cluster, and come back to the first without losing its place.

| Key | What it does |
| --- | --- |
| `↑` `↓` (or `j` `k`) and `enter` | move and pick; the numbers still work |
| `tab` / `shift+tab` | the next or previous job |
| `esc` | back to Choose source; running jobs keep going |
| `c` | check the logins with their providers (read-only) as a job of its own |
| `r` | read the logins again |
| `q` or `ctrl+c` | quit; with jobs still running it asks you to press again |

The jobs panel on the left (in a window 96 columns or wider) shows every job
with a spinner while it works, an amber mark when it waits for you, and a tick
or a cross when it ends, plus the sources already saved in `komolos.yaml`.
Each job shows a stage tracker (source, scope, destination, checks, plan), a
live status line while it works, and its question in a box at the bottom. The
bottom line shows the move folder, the job you are on and its stage.
Passwords are hidden as you type them and in the answer shown afterwards.

The full-screen view is left out, and the numbered line-by-line screen is used
instead, with `--plain`, with `NO_COLOR` set (no colour either), with
`TERM=dumb` or `KOMOLOS_PLAIN=1`, in a smaller window, off a terminal, in a
pipe and with `--json`. The line screen shows the logo with the animation on a
terminal, without the scene in a narrow window, and without animating when
`CI` is set; `KOMOLOS_NO_BANNER=1` hides the logo. In the line screen a typed
password is not hidden by the terminal, so prefer a connection string without
one, or `PGPASSWORD`/`MYSQL_PWD`, there.

**Choose source** lists signed-in accounts first, then providers you are not
signed in to, then on-premises and bare metal:

- **A Kubernetes context** is the source cluster.
- **Servers** are Linux servers over SSH, read-only.
- **A database** is a database server you point at, read-only.
- **Cloud accounts** (AWS, Azure, Google Cloud, Oracle, DigitalOcean, Hetzner)
  are listed so you can see what this machine reaches, but cannot be picked:
  picking one comes with Build the move, in a later version.

Picking an expired Kubernetes context runs the provider's own sign-in
(`aws sso login`, `az login`, `gcloud auth login`, ...) with your terminal
handed over, then reads the logins again. Off a terminal, or with
`--no-input`, the screen is printed once and nothing else runs or is saved.

### One move, several sources

`komolos.yaml` is the move. Each source you pick is a **part** of it, saved
once you pick it and again after each stage: source, scope, destination,
checks, plan. A move can hold a cluster, two databases and a set of servers
at once. The file holds names, addresses, answers, check results and the
plan, never a password, token or key. Running `init` again in the same folder
adds to the move; it does not replace what is there.

Several jobs in one window, and `komolos-agent init` running in a second
terminal on the same folder, can save at the same time. Each save takes a
lock file, `komolos.yaml.lock` (it names the process and host holding it),
reads the file again, changes only its own part and replaces the file in one
step, so no save is lost and the file is never half written. A save waits up
to 10 seconds for the lock; a lock left behind by a process that died is
taken over after 30 seconds. Parts saved from another terminal show up in the
jobs panel within a couple of seconds.

Files written by earlier builds (`schema_version: "0.1"`, one source) are read
as a move with one part and saved in the new layout (`"0.2"`).

What happens next depends on the source:

| Source | Scope | Destination | Then |
| --- | --- | --- | --- |
| Kubernetes context | one namespace | another context | the [namespace move](#migrating-a-kubernetes-namespace): plan first, nothing written until you type `yes`; anything else prints the `--migrate k8s` command for later. In the full-screen view it asks first, then hands the terminal over to the copy and comes back when it ends |
| Servers | everything, one server, or one database on a server | servers (VMs) or a Kubernetes namespace | the read-only [SSH inventory](#ssh-mode-linux-servers-anywhere) into `inventory-ssh.json` next to `komolos.yaml`, then the plan. Build the move and the node agents are not in this build yet |
| A database | one database or the whole server | another database, a Kubernetes namespace or a server (VM) | read-only checks on both ends, then the plan. Running it is not in this build yet |

Nothing in this build moves data for servers or databases, and nothing ever
writes to a source.

### Pointing at a database

```text
Where is the database?  db1.internal:5432
                        postgresql://app@db1.internal:5432/shop?sslmode=require
                        mysql://app@10.0.0.7/shop
                        host=db1 port=5432 dbname=shop user=app
```

1. **What it is.** Without signing in, it asks the port what answers: a
   PostgreSQL SSL request, or the greeting MySQL and MariaDB send with their
   version. With no port it tries the usual ones. SQL Server, Oracle and
   MongoDB are recognised by port only.
2. **What it holds.** With `psql`, `mysql` or `mariadb` installed, it runs one
   read-only query (PostgreSQL: `default_transaction_read_only=on`; MySQL:
   `set session transaction read only`): version, size, databases, tables
   without a primary key, and replication readiness (PostgreSQL: `wal_level`,
   replication slots and senders, whether the user can replicate; MySQL:
   binary log, `binlog_format`, GTID, `server_id`). Without the client, or
   for other engines, only step 1 is known and the checks say so.
3. **Checks** on both ends: reachable, ready to stream changes, primary keys,
   same engine, destination version not older, destination empty. Each
   failing check names its fix; a fix on the source is marked as a change you
   make there.
4. **The plan.** The destination copies straight from the source with the
   engine's own replication (PostgreSQL: a publication on the source and a
   subscription on the destination; MySQL: clone, then replication), so no
   data passes through the machine running komolos-agent. Cutover waits for
   you to type `cutover` and the database name, and the source stays as the fallback. Whether the destination
   can reach the source is checked from the destination when the copy starts;
   where they can't reach each other, a node agent next to the destination
   relays it, never this machine.

A password typed into the prompt shows on screen as you type it, like any
pasted text. To keep it off the screen, leave it out of the address and set
`PGPASSWORD` or `MYSQL_PWD`, or use `~/.pgpass` or `~/.my.cnf`; the client
reads those itself.

When the source and the destination are both PostgreSQL, the scope is one
database and no check blocks, `init` goes on to run the plan: see
[Running a PostgreSQL plan](#running-a-postgresql-plan). A whole server at
once, a new destination on Kubernetes or a VM, and MySQL, MariaDB and Oracle
live sync are not run by this build; their plans are saved.

When you pick **One database** on servers you named, the same read-only
server inventory runs first and lists the databases it finds on that
server, with what each finding rests on (process, package, service, port or
container image). It signs in to none of them. Pick one and its address is
filled in for you; engines this version doesn't move (Oracle, SQL Server,
MongoDB) are listed but not offered. With **Everything** or **One server**,
the databases found appear as checks on the plan.

### Running a PostgreSQL plan

For a PostgreSQL database on a server, a VM or anywhere else PostgreSQL
listens (outside Kubernetes), moving to another PostgreSQL server:

```text
Copy
  Address the destination uses to reach the source?  Enter for db1.internal:5432
  ·  run                 351879a3 · timi@laptop pid 5418
  Nothing has changed yet. Starting the copy makes only these changes; komolos.yaml keeps the undo for each:
  ·  source       role komolos_repl (replicate, read tables; ...), publication komolos_pub, replication slot komolos_sub. All removed at the end.
  ·  source       at cutover only: shop set read-only and its other sessions ended. Kept as the fallback.
  ·  destination  database shop, empty, then the source's schema and subscription komolos_sub in ...
  Type the source database's name (shop) to start the copy › shop
  ✓  Source              wal_level logical · 562.5 MB of tables · no other run holds it
  ✓  Schema              3 tables
  ✓  Replication         streaming from db1.internal:5432
  ✓  Copying rows        562.5 MB in 6s · 201 changes made during the copy
  ✓  Catching up         in sync · behind by 25.0 KB
Cut over
  ✓  Pre-flight          22:48:36
  ✓  lag                 0 B behind (blocks over 67.1 MB)
  ✓  replication         streaming · 3 of 3 tables ready
  ·  source sessions     4 open · ended at cutover
  ✓  sequences           2 on both sides · values move at cutover
  ✓  destination write   test write accepted, rolled back
  !  tls                 replication off · to source on · to destination on
  ✓  versions            source 16.4 · destination 16.6
  ✓  run lease           publication held by run 351879a3
  Type cutover shop to cut over › yes
  !  "yes" is not "cutover shop" or abort. Nothing changed; the copy keeps running.
  ...pre-flight again...
  Type cutover shop to cut over › cutover shop
  ✓  Pause writes        shop is read-only · other sessions ended
  ✓  Drain               every change applied
  ✓  Sequences           2 sequences moved · replication stopped
  ✓  Writes paused       0.8 s
  ✓  Verify              3 tables · 1,525,805 rows match
```

- **The rows go straight from the source to the destination.** The
  destination subscribes to the source (PostgreSQL logical replication) at
  the address you give, so you are asked which address the destination uses
  to reach the source. Only the schema (`pg_dump --schema-only`, no rows) and
  the copy's own queries pass through the machine running komolos-agent.
  Where the destination cannot reach the source, the copy stops and says so;
  relaying it through a node agent is not in this build.
- **Every change is listed first.** Nothing is written until you type the
  source database's name. On the source: the role `komolos_repl` (replicate
  and read the tables only) with a password made for this run, which never
  leaves the process (the source gets only its SCRAM verifier, the
  destination gets it on standard input); the publication `komolos_pub`; the
  replication slot the subscription makes. On the destination: the database,
  if it does not exist yet, the schema and the subscription `komolos_sub`.
  The source accepts only those fixed statements from komolos-agent; every
  query it reads with runs read-only.
- **Cutover fails closed.** Before the question, a pre-flight runs and shows
  one line per check: replication lag, the subscription's tables, open
  sessions on the source, sequences present on both sides, a test write on
  the destination (rolled back), TLS on each link and the engine versions.
  While a check fails (lag over 64 MiB, a table not yet copied, a missing
  sequence, a destination that refuses writes, or another run holding the
  publication) the question is held back. Only the exact answer
  `cutover <database>` cuts over; Enter runs the checks again, `abort` or
  `Ctrl-C` stops the copy, and any other answer, `yes` included, is refused
  and changes nothing.
- **Writes pause only at the cutover.** Cutting over sets the source
  database read-only (`ALTER DATABASE … SET default_transaction_read_only =
  on`) and ends its other sessions, so the app reconnects read-only; it waits
  until the destination has every change, moves the sequences, stops the
  subscription, opens the destination and compares row counts table by table.
  The pause is measured and shown.
- **One run per database.** Each run gets an ID, shown with who started it
  (`user@host pid N`) and saved under `run:`. The same is written as a
  comment on the source's publication while the copy runs, so a second
  operator who starts a copy of the same database is stopped at the checks
  with the first run's ID and owner, instead of replacing its publication.
- **Hosts are masked on screen.** In the full-screen view, users and hosts in
  connection strings and addresses are shortened (`postgresql://po•••@db1.•••:5432/shop`)
  so screenshots and shared screens don't carry them; `ctrl+r` shows them in
  full and hides them again. A password is never shown either way.
- **The source is the fallback.** After the cutover it stays read-only with
  its data, and the command to undo that is printed and saved:
  `ALTER DATABASE "shop" RESET default_transaction_read_only;`. The role and
  the publication are removed; the slot goes with the subscription.
- **Stopping undoes it.** `abort`, `Ctrl-C`, closed input, a lost path or a
  failure before the destination opens removes the subscription,
  the publication and the role, and if writes were already paused, turns
  them back on at the source. The destination keeps what was copied, no
  longer in sync; empty it before running again.
- **What it needs.** `psql` and `pg_dump` on this machine, `pg_dump` at
  least the source's major version; a superuser on the source (publishing
  every table and creating a replication role need one); on the destination
  a superuser, or a user with `pg_create_subscription` and `CREATE` on the
  database (and `CREATEDB` if it creates the database); `wal_level =
  logical` on the source; and a `pg_hba.conf` line on the source letting
  `komolos_repl` in from the destination's address. The checks show each of
  these before anything runs.
- **Limits.** Tables without a primary key copy their rows, but updates and
  deletes on them fail during the sync (the checks warn first). A client that
  turns read-only off in its own session is not stopped by the pause; the
  row-count check then shows a mismatch. Large objects and DDL made during
  the copy are not carried; schema changes wait until after the move.

`komolos.yaml` records the run under `run:`: the address used, size, copy
time, changes during the copy, the pause, the row check, and what was left
on the source with its undo. Never a password.

### How it reads logins

It borrows the sessions already on the machine and stores nothing:

- **It reads the CLIs' own files and never writes to them.** It reads only the
  facts it shows: profile, subscription, configuration and context names,
  account IDs, regions, and expiry times. Where a file also holds a token or
  key, it notes only that one is there. No credential is printed, written to
  the JSON or kept in memory past the read; a test checks this.
- **By default it makes no network calls.** The only program it runs is
  `kubectl config view -o json`, which prints the kubeconfig with credentials
  redacted. Every session records its evidence: the file or command it came
  from, how it was read, and the file's age.
- **`--check` asks each provider.** It runs one read-only call per session
  through the provider's CLI (`aws sts get-caller-identity`,
  `az account get-access-token`, `gcloud auth print-access-token`,
  `oci session validate` or `oci os ns get`, `doctl account get`,
  `hcloud location list`, `kubectl version`). Where the only proof of a
  working login is a token, the token goes straight to the null device and is
  never read.

| Provider | What it reads | Expiry known without `--check` |
| --- | --- | --- |
| AWS | `~/.aws/config`, `~/.aws/credentials` (or `AWS_CONFIG_FILE`, `AWS_SHARED_CREDENTIALS_FILE`), the SSO token cache's expiry, `AWS_ACCESS_KEY_ID` | SSO profiles, temporary keys that record an expiry |
| Azure | `~/.azure/azureProfile.json` (or `AZURE_CONFIG_DIR`), the account list in `msal_token_cache.json` | Signed-out users |
| Google Cloud | gcloud configurations, the accounts under `legacy_credentials`, application default credentials | Signed-out accounts |
| Oracle Cloud | `~/.oci/config` (or `OCI_CLI_CONFIG_FILE`), the expiry claim of a session token | Session tokens |
| DigitalOcean | doctl's `config.yaml`, `DIGITALOCEAN_ACCESS_TOKEN` | Contexts with no token |
| Hetzner Cloud | hcloud's `cli.toml` (or `HCLOUD_CONFIG`), `HCLOUD_TOKEN` | Contexts with no token |
| Kubernetes | `kubectl config view -o json` | Contexts whose exec plugin signs in through an expired cloud login |

A session shows as active (confirmed, or holding an expiry still in the
future), not checked (configured; only the provider can say if it still
works), expired (sign in again) or could not check (`--check` could not reach
the provider or cluster).

## Checking an AWS account for Lagos

```sh
komolos-agent --ready aws-lagos               # says what is missing, and checks again after each fix
komolos-agent --ready aws-lagos --profile shop --no-input   # one check, for scripts (exit 3 when something is left)
```

AWS runs servers and disks in Lagos as a Local Zone of its Cape Town region.
Both are off in a new account. The check uses the `aws` command and the login
already on this machine, and looks at:

- whether Cape Town, then Lagos, is turned on. Turning them on is free. Only
  AWS support can turn Lagos off again;
- which server sizes the account can start there, and how many CPUs it may run;
- whether it has a network in Lagos, and whether that network reaches the
  internet or a private gateway.

For whatever is missing it gives the command to run, with the account's own
IDs filled in. It changes nothing itself: only `describe-` and `get-` commands
are run, and `komolos-aws-lagos.md` (or JSON with `-o FILE.json`) lists each
one. It does not prove that the login may start servers.

RDS, S3 and NAT gateways are not in Lagos, disks there are gp2, and disk
snapshots are kept in Cape Town.

## Checking a database before a move

```sh
komolos-agent --precheck postgres             # asks for each value, then checks
komolos-agent --precheck postgres "postgresql://postgres@db1:5432/shop?sslmode=require" \
  --to "postgresql://postgres@db2:5432/?sslmode=require" --no-input   # exit 3 when something must be fixed first
```

Lists what a live move would trip on or leave behind, in four groups:

- **Fix before the move:** tables with no key, row security, missing
  extensions, logins or tablespaces, an open transaction, server settings, an
  older or non-empty destination, another text encoding.
- **Do during the copy:** rows an extension makes on both sides (PostGIS),
  triggers that would run twice.
- **Won't move by itself:** logins, permissions, large objects, materialized
  views, unlogged tables, settings, scheduled jobs, other databases.
- **Worth knowing:** other readers of the database, remote tables, room for
  the change log.

The screen shows the blockers' fixes; the report,
`komolos-precheck-HOST-DATABASE.md` (or JSON with `-o FILE.json`), has every
name and every fix. It only reads: one read-only session over catalogs and
settings, no table's rows. Setting values, job commands and foreign server
logins are never selected. Free disk space cannot be read through PostgreSQL,
so the report says how much to look for and where. PostgreSQL 10 and later.

## Setting up a connection before a move

```sh
komolos-agent --connect postgres              # asks for each value, then tests
komolos-agent --connect postgres db1.shop.internal --database shop --user postgres \
  --encryption verify-full --ca /etc/ssl/certs/shop-ca.crt \
  --from-host root@db2 --no-input             # one test, for scripts (exit 3 if it fails)
```

A live copy runs straight from the source database to the destination, so
the destination has to reach the source. This fills in that connection
(address, port, database, user, password, encryption, CA certificate) and
tests it **from the machine that will use it**: the destination server over
SSH (`--from-host`), a pod in the destination cluster
(`--from-pod NAMESPACE/POD --context CTX`), or this machine. Values found in
PostgreSQL's own variables and password file are offered, marked with where
they came from.

The checks run in the order the connection is made and stop at the first
failure:

| Check | What it proves |
| --- | --- |
| Tested from | the place answers and has `psql` |
| Name, port | the name resolves there and the port opens; a closed port, a dropped packet, a missing route and a proxy with nothing behind it are told apart |
| Encryption | the server's certificate is signed by the CA given, in date and names this address, and the destination database's own user can read the CA file |
| Login | the user, password and database; shows the address the server sees, after NAT |
| Server settings | PostgreSQL 10 or later, a primary, `wal_level=logical`, a free slot and sender |
| Copy's own login | `pg_hba.conf` lets `komolos_repl` in from there, over a replication connection; finds connection poolers |
| Rights | the user can create the copy's login and publication |
| Large replies | 4 MB arrives whole, so full-size packets are not lost on a tunnel |
| Delay, speed | the round trip, and with `--speed` how fast made-up rows move on one connection and on four |

A failure says what was seen, what to change (the exact `pg_hba.conf` lines,
for example) and on which side. **Test again** repeats the test after a fix;
**Change a value** asks for one value and keeps the rest. Only a connection
that passed every check is offered for a move, as
`--db-endpoint HOST:PORT` for Kubernetes or as the source address for `init`.

- **It changes nothing on either side.** It reads settings and made-up rows,
  never a table. The login check signs in as `komolos_repl` with a random
  password on purpose, which leaves one failed login in the source's log.
- **The password** stays in memory and reaches `psql` through its environment,
  or through standard input on the destination: never a command line, the
  screen or the report (`komolos-connection-HOST-DATABASE.json`).
- **SSH** uses your own keys and `known_hosts`, asks for no password and
  accepts no new host key. It carries the test's commands and answers only.
- **Limits.** Nothing can be run on a managed destination, so test from a
  machine in its network. PostgreSQL only for now.

### Checking the source's certificate during a move

Off unless you ask for it. Without it a copy connects as before: encrypted
when the source offers it, with nobody checking who answers. With it, the
destination's database refuses any server that cannot prove it is yours.

- **Kubernetes:** `--db-encryption verify-full --db-ca FILE` with
  `--db-endpoint NAME:PORT`, where NAME is on the source's certificate. FILE is
  the CA certificate on this machine; only its certificates are read, and it
  is put in the destination database's data directory for the copy and removed
  after it. `verify-ca` skips the name, for the temporary NodePort's address;
  `require` only encrypts. `--db-ca system` uses the image's own authorities.
- **Servers:** give `init` the source with
  `?sslmode=verify-full&sslrootcert=FILE`. FILE is read on this machine; `init`
  then asks where the certificate is on the destination server.

Before anything is changed on the source, the destination's own database tries
the connection, as the copy's login with a made-up password and in a
transaction that is rolled back. A wrong authority, an expired certificate,
another name, a CA file the database cannot read or a missing `pg_hba.conf`
line stops the move there, with the fix. It leaves one failed login in the
source's log.

## SSH mode (Linux servers anywhere)

```sh
komolos-agent --collect ssh --targets hosts.txt              # one [user@]host[:port] per line
komolos-agent --collect ssh --host 10.0.1.5 --host ops@db1:2222 -J bastion.example.com
```

It runs the system OpenSSH client, so the customer's own `~/.ssh/config`,
`ProxyJump` bastions, SSH certificates, agent and `known_hosts` all apply.
Unknown host keys are refused unless `--accept-new-host-keys` is passed.

### Setting up each target server (done by the customer's admin)

1. Get the wrapper and read it:

   ```sh
   komolos-agent --print-wrapper > komolos-discover
   ```

   It is the same file as [`komolos-discover.sh`](komolos-discover.sh) in this
   repository and in every release archive (a test checks they are identical).

2. Install it where only root can write. The forced command below runs this
   file, so if the discovery account could edit it, whoever holds the key
   could change what runs:

   ```sh
   sudo install -o root -g root -m 0755 komolos-discover /usr/local/bin/komolos-discover
   ```

   `/usr/local/bin` is only the conventional place for software an admin
   installs by hand. Any root-owned path the discovery account cannot write
   works; it does not need to be on anyone's PATH. This path is on the target
   server and is unrelated to where the komolos source code is hosted.

3. Create a dedicated account with no sudo and no password:

   ```sh
   sudo useradd --create-home --shell /bin/sh komolos-discovery
   sudo passwd -l komolos-discovery
   ```

4. Pin the key to the wrapper in `~komolos-discovery/.ssh/authorized_keys`:

   ```
   restrict,command="/usr/local/bin/komolos-discover",from="<collector-ip>" ssh-ed25519 AAAA... komolos-discovery
   ```

   `restrict` turns off PTY allocation and port, agent and X11 forwarding.
   `command=` runs the wrapper whatever the client asks for; the requested
   keyword arrives as `SSH_ORIGINAL_COMMAND`, and anything outside the
   allow-list exits 126 without running. `from=` limits the key to the
   collector's address.

   Prefer short-lived SSH certificates over a long-lived key: an OpenSSH CA can
   sign the key with `-O force-command=/usr/local/bin/komolos-discover`,
   `-O source-address=<collector-ip>` and `-V +4h`, so access ends by itself.

5. Optional, for container discovery only: one sudoers line that allows
   exactly one command. Check how your distribution's sudo matches arguments
   before relying on it:

   ```
   komolos-discovery ALL=(root) NOPASSWD: /usr/bin/docker ps --format {{.ID}} {{.Image}} {{.Names}} {{.Ports}}
   ```

   Do not add the account to the `docker` group: that is equivalent to root.

6. Remove the authorized_keys line (or let the certificate expire) after the run.

### What the wrapper reads

| Keyword | Source | Notes |
|---|---|---|
| `os` | `/etc/os-release` (3 keys), `uname`, `nproc`, `/proc/meminfo` total, DMI vendor/product | |
| `packages` | `dpkg-query`, `rpm` or `apk` | names and versions |
| `listeners` | `ss -l -n -t -u -p` | owning process shown only for the account's own sockets; others are left unknown |
| `connections` | `ss -n -t state established` | grouped by remote endpoint; inbound clients grouped by local port |
| `processes` | `ps -e -o user=,comm=` | executable names only, never arguments |
| `services` | `systemctl list-units --type=service --state=running` | |
| `mounts`, `disks` | `df -P -T -B1`, `lsblk -d` | |
| `containers` | `sudo -n docker ps --format ...` | only with the sudoers line above |

### Databases it recognises

From the same output, with no extra keyword, no database login and no new
access, the collector lists the database engines on each server under
`hosts[].databases`, so the customer never has to say which engine they run:

| Engine | Recognised by |
|---|---|
| PostgreSQL | `postgres` process, `postgresql-NN` / `postgresqlNN-server` package, `postgresql*.service`, port 5432, `postgres` / `postgis` / `timescaledb` images |
| MySQL | `mysqld` process, `mysql-server` / `mysql-community-server` / Percona server package, `mysql(d).service`, port 3306, `mysql` / `percona` images |
| MariaDB | `mariadbd` process, `mariadb-server` package, `mariadb.service`, `mariadb` image; MySQL-named processes on a host with a MariaDB package count as MariaDB |
| Oracle | `ora_pmon_*` and `tnslsnr` processes (Oracle is usually installed without a package), `oracle-database-ee/se2/xe/free` package, port 1521, Oracle registry and `gvenzl/oracle-*` images |
| SQL Server | `sqlservr` process, `mssql-server` package and service, port 1433, `mssql/server` image |
| MongoDB | `mongod` process, `mongodb-org-server` package, `mongod.service`, port 27017, `mongo` image |

Each finding has a `status`: `running` (a process, running service or
container was seen), `installed` (a server package only) or `port_only`
(something listens on the engine's default port, but the discovery account
cannot see who owns it; reported, not guessed). It also lists its `evidence`,
the version from the package or image tag, its ports, and any mount point
dedicated to its data (for example `/var/lib/postgresql`), which sizes the
data to move. Client packages, exporters and poolers such as `pgbouncer` do
not count. A database in a container is reported once, as the container.

The collector also redacts secret-looking text (credentials in URLs, AWS keys,
tokens, `password=` pairs, private keys) from every free-text field before
writing the file.

Windows servers need a different mechanism (WinRM with a constrained
PowerShell endpoint) and are not supported in v1. The collector itself runs on
Windows; SSH mode there needs the Windows OpenSSH Client.

## Review the file

```text
$ komolos-agent --collect ssh --targets hosts.txt
...
Saved   inventory-ssh.json
Nothing was sent. The file stays on this machine.
```

Anything the collector could not read is listed under `gaps`, never guessed.

## Migrating a Kubernetes namespace

```sh
komolos-agent --plan k8s    --from eks-prod --to lagos -n shop   # what would move; writes nothing
komolos-agent --migrate k8s --from eks-prod --to lagos -n shop   # do it (asks for "yes")
```

`--from` and `--to` are kubectl contexts. komolos-agent runs your own `kubectl`
with your kubeconfig, so EKS, GKE and AKS sign-in plugins, RBAC and audit logs
all work unchanged, and every command is an ordinary kubectl command.

### What it promises

- **The source is only read, unless the plan says otherwise.** Every command
  sent to the source context passes a guard in the code that allows only
  `get`, `version`, `auth can-i`, `wait` and an `exec` of the read commands it
  builds: `tar cf - -C <mount> .` to stream a volume out, a file-count check,
  `psql` in a read-only session and `pg_dump --schema-only`. Anything else is
  refused before kubectl runs, and a test replays a whole migration to check
  that only reads reached the source. A namespace with no running PostgreSQL
  is never changed on the source, so rolling back means doing nothing. A live
  PostgreSQL copy makes the source changes listed in the plan under "Changes
  on the source", and only those (see below).
- **It writes only to the destination context, in one namespace.** It creates
  the namespace and its objects with server-side apply (field manager
  `komolos-agent`), plus one temporary pod per volume (`komolos-restore-*`,
  default image `busybox:1.36`) that receives the data and is deleted afterwards.
- **It does not overwrite.** If the destination already has objects with the
  same names, it stops and lists them, unless you pass `--overwrite`.
- **It shows the plan first.** `--plan k8s` reads both clusters and prints what
  will be created, what is deliberately left out and why, and what to check on
  the destination. `--migrate` prints the same plan and waits for `yes`
  (`--yes` skips the prompt).

### What moves, and what does not

Moved: ServiceAccounts, Roles, RoleBindings, ResourceQuotas, LimitRanges,
ConfigMaps, Secrets,
PersistentVolumeClaims and their data, Services, Deployments, StatefulSets,
DaemonSets, CronJobs, Ingresses, HorizontalPodAutoscalers,
PodDisruptionBudgets and NetworkPolicies, applied in that dependency order.
Volume data is copied after the claims exist and before the workloads start.

Left out, because the destination recreates them: Pods, ReplicaSets, Jobs,
Endpoints, events, the `default` ServiceAccount, `kube-root-ca.crt` and
service-account token Secrets. Fields that describe the source (UIDs, resource
versions, cluster IPs, node ports, bound volume names, status) are removed.

Changed on the way, so the copy is safe to run next to the source:

- **CronJobs are created suspended** (and annotated
  `komolos.io/suspended-for-cutover`), so a job never runs in both clusters.
  One already suspended on the source stays suspended and is not marked.
  Resume them at cutover (`kubectl patch cronjob <name> -p '{"spec":{"suspend":false}}'`),
  or pass `--keep-cronjobs-active`.
- **Ingress classes can be mapped**: `--ingress-class alb=nginx` rewrites
  `ingressClassName` (and the older `kubernetes.io/ingress.class` annotation).
- **Dual-stack fields and the load balancer class are dropped** from Services,
  so a single-stack or non-AWS destination accepts them; it picks its own.
- **Pod-security labels on the namespace are applied after the data copy**, so
  a `restricted` namespace does not reject the temporary restore pod. The pod
  also carries small resource requests and limits, so a ResourceQuota admits it.

Flagged for you to check: images in Amazon ECR (the destination needs pull
access), IAM roles for service accounts (IRSA), AWS load balancer and ALB
annotations (no effect elsewhere), storage classes that do not exist on the
destination (the default class is used unless you pass
`--storage-class gp3=<class>`), LoadBalancer and NodePort services (new
addresses, so update DNS at cutover) and pods pinned to source node names.

It refuses to start when a claim would rely on a default storage class the
destination does not have, because that claim would stay `Pending` forever;
the error names the claim and the flag to pass. Claims with no class (common
in StatefulSet templates) are mapped with `--storage-class default=<class>`.

If the destination namespace already exists and enforces `restricted` pod
security, the plan warns that the restore pod may be rejected: relax the label
for the copy, or use `--skip-data`.

### Limits

- **Volume data is copied live**, from a running pod that mounts it, so it is
  crash-consistent rather than transactionally consistent. The report compares
  file count and total size on both sides and says `changed-during-copy` if the
  app wrote during the copy.
- **Database volumes are not file-copied.** A running database rewrites its
  files in place, so a tar of them is not a usable database, and the file-count
  check cannot tell (sizes often stay the same).
  - **PostgreSQL is copied live.** The schema is copied with
    `pg_dump --schema-only`, then the destination subscribes to the source with
    PostgreSQL's own logical replication: rows are copied while the app keeps
    writing, and every change made meanwhile follows. The data goes from the
    source database to the destination database, not through this machine.
    At cutover (asked again, `yes` to go) the source's other workloads are
    scaled to zero, the last changes drain, sequences are moved, the
    destination's workloads start, and row counts are compared table by table
    in a snapshot. The pause is measured and reported. It needs
    `wal_level=logical` on the source; the plan stops before writing anything
    if it is not set, or if a table has row-level security on. Tables without
    a primary key are listed: updates and deletes to them do not replicate.
  - **The destination signs in as its own replication role**, `komolos_repl`,
    with LOGIN, REPLICATION and SELECT on the tables, nothing more. Its
    password is made for the run and sent to the source only as a SCRAM
    verifier; it reaches the destination on stdin, inside the subscription, and
    is never printed, put on a command line or saved. The database's
    administrator password is not read. The role is dropped when the run ends,
    and if that fails the run says so with the command to drop it.
  - **Changes on the source** are listed in the plan before you type `yes`,
    each with why and how it is undone: the replication role, a publication,
    the replication slot the destination's subscription creates, a temporary
    NodePort Service (not with `--db-endpoint host:port`), and scaling the
    source's writers to zero at cutover. The role, publication and Service are
    removed when the run ends; the report prints the `kubectl scale` commands
    that undo the cutover. Every other source command still goes through the
    read-only guard, and the statements that change the source database are
    limited to these.
  - **Other engines** (MySQL, MariaDB, Oracle, SQL Server, MongoDB images): the
    claim is created empty and reported, with the engine in `report.json`.
    Move the data with the database's own tools, or stop the database and pass
    `--copy-database-volumes`, which file-copies every database volume as is
    (PostgreSQL included) instead of copying it live.
- **The source container needs `tar`** (and `sh`, `find`, `wc` for the check).
  Most images have them; distroless images do not, and their volumes are
  reported as not copied.
- **A volume no running pod mounts is not copied**, because starting a helper
  pod would write to the source. It is created empty and reported.
- **Raw block volumes** (`volumeMode: Block`) are created but not copied; a
  file copy cannot reproduce them. They are reported.
- **Readiness** is checked by polling each workload until `--wait` (default
  5m). Not-ready workloads are reported, not rolled back, and the exit code is 3.
- **Custom resources** (CRDs and their objects) and cluster-scoped objects are
  not moved yet.

### Permissions

Source: `get` and `list` on the kinds above and on pods, plus `create` on
`pods/exec` (Kubernetes models exec as create, even for the read-only `tar`
it runs). Destination: create and patch in the target namespace, and create
namespaces if it does not exist yet.

### Terminal output

On an interactive terminal it shows the KOMOLOS banner, the plan, and one row
per step: a live line (spinner, bytes and rate while a volume copies, replicas
ready while a workload starts) that settles into a ✓, ! or ✗. Anything longer
than a line goes to `report.json`. Piped or redirected output, CI logs,
`NO_COLOR=1` and `TERM=dumb` get the same rows as plain text;
`KOMOLOS_NO_BANNER=1` hides the logo.

### Output

A folder (`komolos-migration-<namespace>-<time>`, or `-o DIR`) with
`manifests.json`, the exact objects applied (re-applicable with
`kubectl apply -f`), and `report.json`: what was created, skipped and flagged,
bytes and files per volume, and whether each workload became ready. The folder
is owner-only because it contains the namespace's Secrets. The exit code is 0
on success, 3 if it finished but something needs attention, 4 if you did not
type `yes` so nothing was applied, 1 on error.

A complete laptop demo with two local clusters is in
[examples/kubernetes-migration](examples/kubernetes-migration/).

## Verifying a download by hand

If your policy does not allow piping an installer to a shell:

```sh
V=v0.1.0; F=komolos-agent_linux_amd64.tar.gz
B=https://github.com/komolos-io/komolos-agent/releases/download/$V
curl -fsSLO $B/$F -fsSLO $B/checksums.txt -fsSLO $B/checksums.txt.sigstore.json
cosign verify-blob --bundle checksums.txt.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/komolos-io/komolos-agent/\.github/workflows/release\.yml@refs/tags/v' \
  checksums.txt
sha256sum --ignore-missing -c checksums.txt
tar -xzf $F komolos-agent && ./komolos-agent --version
```

Each release also carries an SBOM, and builds are reproducible (`-trimpath`,
fixed timestamps), so you can rebuild from the tagged source and compare.

## Building from source

```sh
go build .            # Go 1.24+; produces ./komolos-agent
go test -race ./...
```

## Releasing

Push a tag; the release workflow runs GoReleaser (`.goreleaser.yaml`):

```sh
git tag v0.1.0 && git push origin v0.1.0
```

It cross-compiles Linux, macOS and Windows for amd64 and arm64 with
`-trimpath`, writes `checksums.txt`, signs it with cosign (keyless, using the
workflow's GitHub OIDC identity), attaches SBOMs, and publishes the release
the installer reads from. Archive names carry no version, so
`releases/latest/download/komolos-agent_linux_amd64.tar.gz` always works.

A checksum from the same place as the binary only catches corruption. The
cosign signature, tied to this repository's release workflow, is what shows
the release was not replaced.

## What's next

v0.4 turns this into a guided migration: discovery across Azure, AWS, Google
Cloud and on-premises sources, a terminal UI, and node agents on the
destination servers that copy data directly from the source. Live PostgreSQL
copies run today inside Kubernetes and between PostgreSQL servers; a whole
server at once, starting a new destination database, and node agents for
databases that cannot reach each other come next. The AWS inventory
mode and `--upload` were removed in preparation; the AWS mode returns as part
of multi-cloud discovery.

## Security and licence

Report vulnerabilities as described in [SECURITY.md](SECURITY.md).
Licensed under the [Apache License 2.0](LICENSE).
