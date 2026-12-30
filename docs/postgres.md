# Moving a PostgreSQL database

One database, to a PostgreSQL server that is already running. The app keeps
using the source while it copies. Writes pause once, at the end.

```sh
komolos-agent
```

Pick **A database**, give both addresses, read what the checks found, type the
database's name to start, and type `cutover` and its name to switch.

## What happens

1. **Checks.** Both sides are read. What would stop the move has to be fixed
   first, and **Check again** goes on from there. What it will not bring is
   listed by name.
2. **Copy.** The destination subscribes to the source with PostgreSQL's own
   logical replication, so rows go straight from one to the other. Only the
   schema and Komolos's own queries pass through your machine.
3. **Ready?** The two structures are compared. Anything missing, different or
   not being copied holds the cutover back.
4. **Cut over.** The source turns read-only, the last changes arrive,
   sequences move, and the rows of both sides are compared. If they differ,
   the source takes writes again and nothing has moved.
5. **Report.** `komolos-report-RUN.md` has every check, the rows compared in
   each table, the times, and what is left to do.

Every statement run on either side, with its undo, is in `komolos.yaml` before
you start.

## What is compared

| When | What |
| --- | --- |
| Before the copy | The source's structure is read and gets a fingerprint |
| Every 20 seconds while it copies | The source's structure again. A changed table stops the copy |
| At the cutover question | Schemas, tables, columns, constraints, indexes, views, routines, triggers, sequences and their owners, extensions, types, access rules and replica identity, on both sides. That every table is being copied. Stored files, saved views, logins |
| With writes paused | Every row of every table, every sequence's value, every stored file |
| After | The number of rows, once more |

Each check ends as one of four:

| Result | Means |
| --- | --- |
| PASS | It is the same |
| WARNING | You can go on, and there is something to look at |
| FAIL | The cutover is held back, or undone |
| NOT CHECKED | It could not be told. Never counted as passed |

Tables are read whole, smallest first, up to 4 GB. A larger table is compared
by its first and last 10,000 rows when its key is a number, a date or a UUID,
and only counted when it is not. The screen says which before you cut over,
and a move with a table that was only counted ends as *not fully checked*.

Not compared: comments, planner statistics, and settings made with
`ALTER DATABASE` or `ALTER ROLE`.

## Don't change tables during the move

Rows can change. Tables cannot: PostgreSQL does not carry a new table or
column over by itself. If one changes while it copies, the copy stops and says
which. If one changes after that, the cutover is held back until both sides
match or you start again.

## What it does not bring

- **Logins and their access.** The checks name them; `--precheck postgres`
  gives the command that copies them.
- **Stored files** (large objects). The cutover waits until you copied them,
  with the command it shows, and compares them.
- **Rows of unlogged tables**, settings, and scheduled jobs.

Saved (materialized) views are filled for you on the destination.

## What it needs, and why

| Where | What | Why |
| --- | --- | --- |
| Your machine | `psql` and `pg_dump`, not older than the source | reads both sides, copies the schema |
| Source | PostgreSQL 10 or later, `wal_level = logical` | streams changes |
| Source | a superuser | PostgreSQL asks for one to publish every table and to make a login that can replicate. Doing it without one is being worked on |
| Source | a `pg_hba.conf` line for `komolos_repl` from the destination | the destination signs in to copy |
| Source | a key on every table the app updates or deletes in | PostgreSQL refuses those changes otherwise, and your app would see it |
| Destination | a superuser, or `pg_create_subscription` and `CREATE` on the database | makes the tables and the subscription |

While it runs, the source has one extra login, `komolos_repl`: it can
replicate and read the tables, nothing else. Its password is made for the run
and never shown or saved; the source gets only a verifier of it. It is removed
when the move ends, stops or fails. If that does not work, the command to
remove it is shown.

Use `sslmode=verify-full&sslrootcert=...` in the source's address to have the
destination check the source's certificate. See
[Checks before a move](checks.md).

## Stopping and going back

These are three different things.

| | When | What happens |
| --- | --- | --- |
| **Abort** | Before the cutover: `abort`, Ctrl-C, a lost connection, a failed check | What was made on the source is removed and it keeps taking writes. The destination keeps what was copied; empty it before the next try |
| **Undo the cutover** | During it, until the rows match | Automatic. The source takes writes again |
| **Go back** | After it | The source is there, read-only, as it was at cutover. Going back loses nothing until the app writes to the destination. After that, those writes are only there, and Komolos does not carry them back |

To let the source take writes again:
`ALTER DATABASE "shop" RESET default_transaction_read_only;`

## Limits

- It runs in the window you started it in. Stop it with `abort` or Ctrl-C. If
  the program is killed instead, its login and change stream stay on the
  source, and the source keeps every change for it, which takes up disk. The
  next run finds them and shows the commands that remove them.
- One database at a time.
- A program that turns read-only off in its own session can still write to
  the source after the cutover. The second count catches it if it is quick.
- The destination has to reach the source over the network. If it cannot, the
  move stops and says so.
- Row security on a table stops the move: the copy's login cannot see every
  row.
