# SSH mode (Linux servers anywhere)

```sh
komolos-agent --collect ssh --targets hosts.txt              # one [user@]host[:port] per line
komolos-agent --collect ssh --host 10.0.1.5 --host ops@db1:2222 -J bastion.example.com
```

It runs the system OpenSSH client, so the customer's own `~/.ssh/config`,
`ProxyJump` bastions, SSH certificates, agent and `known_hosts` all apply.
Unknown host keys are refused unless `--accept-new-host-keys` is passed.

## Setting up each target server (done by the customer's admin)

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

## What the wrapper reads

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

## Databases it recognises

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
