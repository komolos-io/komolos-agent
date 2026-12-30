# komolos-agent

Moves databases and apps to infrastructure you choose. It runs on your
machine, with the logins you already have, and nothing is sent to Komolos.

```sh
komolos-agent
```

Pick what to move, then where to. It asks one thing at a time, shows what it
found, and changes nothing until you type the name of what you are moving.

## What works today

| What | |
| --- | --- |
| One PostgreSQL database to a running PostgreSQL server, while it stays in use | **Works** |
| An app between two Kubernetes clusters | **Early**: tried on small test clusters |
| MySQL, MariaDB, a whole server, or a new database made for you | **Plan only** |

No customer has run a production move with it yet. What each word means, and
what was tried on what: [What works today](docs/support.md).

## Install

```sh
# Linux, macOS, or Windows in Git Bash
curl -fsSL https://raw.githubusercontent.com/komolos-io/komolos-agent/main/install.sh | sh

# Windows, in PowerShell
irm https://raw.githubusercontent.com/komolos-io/komolos-agent/main/install.ps1 | iex

# With Go installed
go install github.com/komolos-io/komolos-agent@latest
```

The installer checks the download against its signed checksums and installs
nothing if that fails. Pin a version with `KOMOLOS_VERSION=v0.3.0`.

## Before a move

These only read:

```sh
komolos-agent --precheck postgres      # what would stop it, and what it leaves behind
komolos-agent --connect postgres       # test the connection from the destination
komolos-agent --ready aws-lagos        # can your AWS account run servers in Lagos
```

## What it promises

- **Nothing changes without your yes.** Every change, with its undo, is in
  `komolos.yaml` first.
- **It checks its own work.** Both sides are compared before the switch. If
  they differ, or it cannot tell, it does not switch.
- **It keeps no secrets.** A password is used for the run only. It is never on
  a command line, in a file, on the screen or in an error.
- **It phones nobody.** No tracking, no licence check, no updates by itself.
- **It leaves nothing behind.** The move's own files and a note that you
  accepted the terms. No service, no background process.
- **Nothing connects in.** You run it from inside your network.

## Read more

- [Move a PostgreSQL database](docs/postgres.md): steps, what is compared,
  what it needs, stopping and going back
- [Move a Kubernetes app](docs/kubernetes.md)
- [Checks before a move](docs/checks.md)
- [List what runs on your servers](docs/servers.md)
- [The screen and the move's file](docs/move-file.md)
- [How it reads logins](docs/logins.md)
- [Verify a download, build, release](docs/release.md)

## Security and licence

Report vulnerabilities as described in [SECURITY.md](SECURITY.md).
Licensed under the [Apache License 2.0](LICENSE).
Please read the [terms of use](TERMS.md) and the [privacy notice](PRIVACY.md).
