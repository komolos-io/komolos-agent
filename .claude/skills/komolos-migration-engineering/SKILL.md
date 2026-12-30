---
name: komolos-migration-engineering
description: Use when building, changing, testing or reviewing anything in Komolos that connects to, checks, copies, cuts over, recovers or reports on a customer's systems, including network, security and provider code.
---

# Komolos: migration engineering

What must hold for any change here that touches a customer's systems. What works today is in `docs/support.md`.

## 1. Rules that never bend

1. **Unknown is never passed.** A check ends as PASS, WARNING, FAIL or NOT CHECKED. A failed or unknown check that matters holds the cutover, and a move with one is not called successful.
2. **The check is independent of the copy.** It reads both sides itself. It never trusts what the copy reported.
3. **Don't break the move that works.** `internal/pglive` is the copy. Add around it. Change it only for a fault in it, alone, with live moves before and after.
4. **Nothing changes without a yes**, and every change is listed first with its undo.
5. **Data goes straight from source to destination.** Never through SSH, the operator's machine or Komolos.
6. **An option that does not run says so.** No screen may offer something that quietly only writes a plan.
7. **Secrets** never reach a file, a log, an error, a command line, the screen or a report. Tests check it.

## 2. The life of a run

`DRAFT → ASSESSED → VALIDATED → APPROVED → PREPARING → TRANSFERRING → VERIFYING → CUTOVER_READY → CUTOVER → COMPLETED`

Off the path: `BLOCKED`, `FAILED`, `SUSPENDED`, `RECOVERY_REQUIRED`, `ROLLBACK_IN_PROGRESS`, `ROLLED_BACK`, `PARTIALLY_COMPLETED`.

Every step has what must be true before it and leaves an event. Save: run ID, plan and its hash, both sides without secrets, who ran it, state, checkpoints, progress, lag, last thing that worked, errors, approvals, checks, cutover result, recovery. One run per database: a second finds the first and stops. SQLite first; writes are transactions.

Three modes, always named on screen: **in this window**, **in the background on this machine** (not after it shuts down), **on a worker in the customer's network**.

## 3. A PostgreSQL move

**Before:** versions that go together, access, extensions, stored files (large objects), tables with no key, sequences and owners, objects that are not carried, TLS and certificate, room on both sides, an empty destination, the network path as the destination sees it.

**Structure:** fingerprint the source before the copy, again while it copies, again at the cutover question. A changed table stops the copy. Any other change holds the cutover until both sides match. Say plainly: rows may change, tables may not.

**Compare:** schemas, tables, columns, constraints, indexes, views, routines, triggers, sequences and owners, extensions, types, access rules, replica identity, and that every table is being received. PostgreSQL rewrites some definitions when they are loaded again, and older versions word them differently: compare what they mean, and prove it on every version listed as supported.

**Rows:** compared with writes paused and before the destination opens, so a difference is real and the cutover can still be undone. Read whole up to a limit, then sampled by key, then only counted, and say which before the cutover.

**Access:** ask for the least that works, and say what each right is for. The copy's own login can replicate and read, nothing else, and is removed on every way out. Where PostgreSQL truly needs a superuser, say so and give a way for the customer's admin to do that part.

## 4. Three words that are not the same

| Word | When | Promise |
| --- | --- | --- |
| Abort | before the cutover | the source is as it was |
| Rollback | during it, or after it while the destination took no writes from the app | the source takes writes again, nothing is lost |
| Failback | after the app wrote to the destination | only with those writes carried back, designed and tested. Until then: not offered |

Name the point after which going back loses writes. Ask for an explicit yes at any step that cannot be undone.

## 5. Break it on purpose

A feature is done when these were tried and the outcome is written down. Pick the ones it touches:

terminal closed · process killed · laptop asleep or offline · worker restarted · source restarted · destination restarted · login expired or removed · replication stopped · disk full · slow or lossy network · endpoint gone · structure changed · a row, sequence, file, table or index that differs · a check that fails · cutover that fails half way · a second run at the same time.

After each: is the source taking writes? What was left behind? Does the screen say it, and what to do?

## 6. Network checks

Test from the machine that will use the path, with the protocol it will use. Never use ping as proof.

Name → route → port → TLS and certificate → PostgreSQL → sign in → replication → large replies → delay and speed.

Each result says: what was tested, from where, to where, protocol and port, when, the outcome, what was seen, the likely cause, the fix and on which side, and whether it blocks the move.

## 7. Security

- Separate access for: looking, assessing, preparing the destination, copying, cutting over, destroying. Destroying needs its own yes.
- Prefer the customer's own sign-in and short-lived credentials. Nothing of theirs goes to Komolos.
- Record who, when, what, on which resource, which plan and the outcome. No secrets, no rows. It can be exported.
- Releases stay signed, with checksums and a list of what is inside. Every outbound call is documented.

## 8. Another engine or provider

After PostgreSQL is proven. Each engine has its own checks, method, comparison, cutover, recovery, tests and list of versions. Don't reuse PostgreSQL's assumptions.

Each provider declares what it can do, per operation: native API, customer-side connector, configuration only, by hand, or unsupported. Mark every fact as observed, declared by the customer, derived, inferred or unknown, and never show an inferred one as verified. No clicking through provider websites with scripts.

One engine and one API under every screen and command. OpenTofu and others are parts, not the product: the order of steps, the checks and the recovery are ours.

## 9. Before main

- [ ] `gofmt`, `go vet`, `go test -race ./...`, and the live tests (`-tags pgintegration`) on two real servers
- [ ] The `postgres` workflow is green for every version pair, and Windows and Mac too
- [ ] A mismatch made on purpose is caught by a test that fails without the change
- [ ] `docs/support.md`, `docs/postgres.md` and `CHANGELOG.md` say what is true now
- [ ] Nothing about a customer in this repository
