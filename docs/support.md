# What works today

Nothing is called working here because a screen or a command for it exists.
Each line says what was actually run, and on what.

| Level | Means |
| --- | --- |
| **Works** | Moves real data. Run by the test suite against real servers, including deliberate failures. |
| **Early** | Moves real data, but only tried on small test systems. Do a trial move first. |
| **Checks only** | Reads and reports. Moves nothing. |
| **Plan only** | Writes a plan into `komolos.yaml`. Moves nothing. |
| **Not yet** | Not in the download. |

No customer has run a production move with it yet.

## Moves

| What | Level | Tried on |
| --- | --- | --- |
| One PostgreSQL database to a running PostgreSQL server | **Works** | Real servers, and again on every change to the code. From 10, 11, 12, 13, 14, 15 and 16 to 16, and from 16 to 17 and 18. Up to a few hundred MB, on one machine and over a slow or broken test network |
| An app between two Kubernetes clusters, with its PostgreSQL | **Early** | Small test clusters. Row counts are compared; the full check below is not made yet |
| A whole PostgreSQL server at once | **Plan only** | |
| PostgreSQL to a new database on Kubernetes, a server or AWS Lagos | **Plan only** | You start the database there, Komolos moves into it |
| MySQL, MariaDB | **Plan only** | |
| Linux servers | **Checks only**, then a plan | |
| Oracle, SQL Server, MongoDB | Listed when found. **Not yet** | |

## Checks

| What | Level | Tried on |
| --- | --- | --- |
| Finding databases: Kubernetes, AWS RDS and Aurora, Docker and ports on this machine (the start screen, `--scan`) | **Checks only** | Stand-ins for `kubectl` and `aws`, and this machine. Never yet a real cluster or account |
| Live numbers from a PostgreSQL database (**Connect** on the start screen) | **Checks only**: a read-only session | A stand-in PostgreSQL server that signs in with SCRAM, as PostgreSQL does. Never yet a real server |
| Early check of a database (`--precheck postgres`) | **Checks only** | PostgreSQL 10 to 18 |
| Connection test from the destination (`--connect postgres`) | **Checks only** | Real servers, over SSH and from a pod |
| Is an AWS account ready for Lagos (`--ready aws-lagos`) | **Checks only** | A stand-in for AWS. Never yet a real account |
| Signing in to AWS from the screen, and the Lagos check inside `init` | **Checks only** | A stand-in for AWS and for `aws login`. Never yet a real account |
| VPC peering to a source in AWS, AWS limits, and IAM roles for each job (same command) | **Checks only**: it writes the commands and policies, an admin runs them | A stand-in for AWS. Never yet a real account |
| Both sides compared before and during cutover | part of the PostgreSQL move | PostgreSQL 10 to 18, with 18 kinds of deliberate change and wrong rows, sequences and files |

## Where a move runs

| Mode | Level |
| --- | --- |
| In the window you started it in | **Works**. Leave it open: closing it stops the move. If the program is killed, its login and change stream stay on the source and take up disk there until they are removed; the next run shows the commands |
| In the background on this machine | **Not yet** |
| On a worker in your network, with this machine off | **Not yet** |

## Which code is behind each screen

| Screen | Command it runs | Code | Tests |
| --- | --- | --- | --- |
| Start screen: the databases found, Connect, Live | `init`, `--scan` | `internal/estate`, `internal/pgwire`, `internal/tui` | `estate_test.go`, `live_test.go`, `pgwire_test.go`, `tui/estate_test.go` |
| Start a move by hand | `init` | `internal/sessions`, `internal/tui` | `sessions_test.go`, `tui_test.go` |
| Source, Scope, Destination | `init` | `init_cmd.go`, `internal/dbcheck` | `init_cmd_test.go`, `dbcheck_test.go` |
| Checks | `init`, `--precheck` | `internal/dbcheck`, `internal/precheck` | `precheck_integration_test.go` |
| Copy | `init` | `init_pgrun.go`, `internal/pglive` | `init_pgrun_integration_test.go` |
| Cut over, Done | `init` | `init_verify.go`, `internal/pgverify` | `verify_integration_test.go`, `init_pgrun_integration_test.go` |
| AWS Lagos | `--ready aws-lagos` | `lagos_cmd.go`, `internal/awslagos` | `awslagos` tests |
| Kubernetes copy | `--migrate k8s` | `internal/migrate/k8s` | `k8s` tests |

State is kept in `komolos.yaml`, written by `internal/workspace`.
