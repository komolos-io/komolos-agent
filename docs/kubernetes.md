# Migrating a Kubernetes namespace

```sh
komolos-agent --plan k8s    --from eks-prod --to lagos -n shop   # what would move; writes nothing
komolos-agent --migrate k8s --from eks-prod --to lagos -n shop   # do it (asks for "yes")
```

`--from` and `--to` are kubectl contexts. komolos-agent runs your own `kubectl`
with your kubeconfig, so EKS, GKE and AKS sign-in plugins, RBAC and audit logs
all work unchanged, and every command is an ordinary kubectl command.

## What it promises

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

## What moves, and what does not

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

## Limits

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

## Permissions

Source: `get` and `list` on the kinds above and on pods, plus `create` on
`pods/exec` (Kubernetes models exec as create, even for the read-only `tar`
it runs). Destination: create and patch in the target namespace, and create
namespaces if it does not exist yet.

## Terminal output

On an interactive terminal it shows the KOMOLOS banner, the plan, and one row
per step: a live line (spinner, bytes and rate while a volume copies, replicas
ready while a workload starts) that settles into a ✓, ! or ✗. Anything longer
than a line goes to `report.json`. Piped or redirected output, CI logs,
`NO_COLOR=1` and `TERM=dumb` get the same rows as plain text;
`KOMOLOS_NO_BANNER=1` hides the logo.

## Output

A folder (`komolos-migration-<namespace>-<time>`, or `-o DIR`) with
`manifests.json`, the exact objects applied (re-applicable with
`kubectl apply -f`), and `report.json`: what was created, skipped and flagged,
bytes and files per volume, and whether each workload became ready. The folder
is owner-only because it contains the namespace's Secrets. The exit code is 0
on success, 3 if it finished but something needs attention, 4 if you did not
type `yes` so nothing was applied, 1 on error.

A complete laptop demo with two local clusters is in
[examples/kubernetes-migration](examples/kubernetes-migration/).
