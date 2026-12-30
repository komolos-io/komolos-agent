# Checks before a move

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
