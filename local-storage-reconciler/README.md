# local-storage-reconciler

A one-shot job, run by a CronJob, that inspects one StatefulSet. When the node
behind one of its `local-path` claims has been deleted or rebuilt, it replaces
that claim: it deletes the PVC, then the pod, so the StatefulSet and the
provisioner recreate both on a schedulable node. The design and its rationale
are in [docs/local-storage-reconciler.md](../docs/local-storage-reconciler.md).

**Replacing a claim discards the data on it.** Use this only for claims
whose data is explicitly disposable. Dry-run is the default. An API failure,
an unknown shape or ambiguous ownership is never treated as evidence of a
lost node: the job refuses and exits 1.

It does not recover data, provision disks, drain nodes, touch finalizers,
delete PVs or Nodes, or run as a controller. Garage, databases, network
storage and multi-claim workloads are out of scope.

## Configuration

The environment is read once. Every problem is reported together, before any
API request.

| Variable | Default | Contract |
| --- | --- | --- |
| `NAMESPACE` | required | Namespace of the StatefulSet; supply it from the downward API `metadata.namespace` |
| `STATEFULSET_NAME` | required | One exact StatefulSet name (DNS label) |
| `CLAIM_TEMPLATES` | required | Exactly `data` |
| `DRY_RUN` | `true` | `true` or `false`, nothing else. `true` sends no write requests at all |
| `ALLOW_SINGLE_REPLICA` | `false` | `true` acknowledges that a one-replica set may lose all of its data. It does not override `DRY_RUN` |

An explicitly empty or malformed boolean is an error, not the default. Only the
`local-path` storage class is supported. The API connection comes from the
in-cluster service account and nothing else.

```yaml
env:
  - name: NAMESPACE
    valueFrom:
      fieldRef:
        fieldPath: metadata.namespace
  - name: STATEFULSET_NAME
    value: prometheus-prometheus
  - name: CLAIM_TEMPLATES
    value: data
  - name: DRY_RUN
    value: "true"
  - name: ALLOW_SINGLE_REPLICA
    value: "false"
```

## One pass

1. **Observe.** GET the StatefulSet. Then, for each desired ordinal `i`, GET the
   pod `<set>-<i>`, the claim `data-<set>-<i>`, its PV and the node named by
   the PV's `kubernetes.io/hostname` affinity. Reads are by name only; the
   job never lists anything.
2. **Decide**, without side effects:
   - Check every ownership and binding invariant before looking for node
     loss.
   - A missing node (`node_missing`) or a node created after the PV
     (`node_recreated`) makes the ordinal a candidate.
   - A candidate is replaced only if no gate blocks it. The gates are:
     - the pod is absent, terminating or Ready;
     - there is more than one candidate;
     - another ordinal lacks a Ready pod on a healthy claim;
     - the set has one replica and `ALLOW_SINGLE_REPLICA=true` is not set.
3. **Execute** (live mode only, one ordinal at most):
   1. Re-read everything and require an identical plan.
   2. DELETE the PVC with UID and resourceVersion preconditions.
   3. If that is accepted, re-read the pod. If it is still the same pod with
      the same owner and claim, DELETE it with UID and resourceVersion
      preconditions and normal graceful termination.
   - Nothing is retried. A failure ends the pass, and the next scheduled run
     observes again.

Each API call is bounded to 10 s and the pass to 240 s. SIGTERM cancels the
pass, and a delete that was not yet sent is then not sent.

## Decisions

Every ordinal gets one `decision` line. The set gets one when it is not a
target. Each pass ends with one `summary` line.

| `action` | Meaning | Exit |
| --- | --- | --- |
| `kept` | Healthy, bootstrapping (`statefulset_absent`, `statefulset_zero_replicas`, `claim_absent`, `claim_unbound`) or a terminating set: nothing to do | 0 |
| `would_replace` | Dry-run: every gate allows replacing this ordinal | 0 |
| `blocked` | The node was lost, but `gates` stop the replacement, or the live re-check or the PVC delete failed | 0 in dry-run, 1 live |
| `delete_requested` | The PVC delete was accepted; `result` says what happened to the pod | 0 or 1, see below |
| `pending_deletion` | The claim is already terminating (`claim_terminating`); the job does not finish someone else's deletion | 1 |
| `refused` | An invariant failed; `reason` names it and `detail` gives the values | 1 |

`reason` on `refused` is one of:

- **Set and template shape:** `statefulset_replicas_unset`,
  `statefulset_replicas_invalid`, `statefulset_ordinals_not_zero_based`,
  `claim_templates_unsupported`, `claim_template_storage_class`,
  `claim_template_access_modes`.
- **Claim:** `claim_storage_class`, `claim_access_modes`,
  `claim_owner_conflict`, `claim_lost`, `claim_binding_inconsistent`.
- **Volume:** `pv_missing`, `pv_terminating`, `pv_not_bound`,
  `pv_storage_class`, `pv_reclaim_policy`, `pv_not_local`,
  `pv_claim_ref_mismatch`, `pv_creation_timestamp_missing`,
  `pv_node_affinity_unsupported`.
- **Pod and node:** `pod_ownership_mismatch`, `pod_node_mismatch`,
  `node_hostname_label_mismatch`, `node_creation_timestamp_missing`,
  `observation_incomplete`.

Live `delete_requested` results:

- **Exit 0:** `pvc_and_pod_delete_accepted`, `pod_already_gone`,
  `pod_already_terminating`.
- **Exit 1:** `pod_replaced_not_deleted`, `pod_changed_not_deleted`,
  `pod_delete_failed`, `pod_lookup_failed`.

For a live `blocked` ordinal, `reason` is `recheck_failed` or
`recheck_changed`, with result `aborted`. When the PVC delete itself failed,
`reason` is `pvc_delete_failed`. Its result is `rejected` when the server
refused the delete, or `uncertain` when it may have been applied (timeout or
5xx).

Failed API requests log an `api_failure` line. Its `class` is one of
`forbidden`, `unauthorized`, `throttled`, `timeout`, `server_error`,
`conflict`, `not_found`, `transport`, `malformed_response`,
`unexpected_response`, `canceled` or `http_<code>`.

An accepted delete is not a restore. The replacement claim starts empty.

## Exit codes and operator response

| Exit | Meaning | Response |
| --- | --- | --- |
| 0 | No-op, dry-run report or accepted replacement | Review `would_replace` lines before enabling writes. After `delete_requested`, watch the new claim bind and the pod become Ready; the next passes report it as `kept` |
| 2 | `config_error`: invalid environment, no API request made | Fix the variables named in `error` in the CronJob |
| 1 | `client_error`: no in-cluster configuration | The job is not running in a pod with a service account token; check `automountServiceAccountToken` |
| 1 | `api_failure` | `class` and `verb resource/name` identify the request. `forbidden` means fix RBAC. `throttled`, `timeout`, `server_error` or `transport` usually clear by the next run. Look into anything that persists. No deletion was initiated after the failure |
| 1 | `refused` | Inspect the named objects. The job cannot tell healthy from lost here, so a person must decide. Fix the invariant, or recover by hand |
| 1 | `blocked` (live) | `gates` say why. Replace the claim by hand after review (for example with `ALLOW_SINGLE_REPLICA` for one replica, or after the unhealthy peer recovers), or wait. `pvc_delete_failed` with result `uncertain`: check whether the claim is now terminating |
| 1 | `pending_deletion` | A claim deletion was requested and has not completed, typically because PVC protection waits for the old pod. Check that the claim and PV still describe the old binding, then delete the old pod by hand if it is still the one that used the claim. Other ordinals stay untouched until this is resolved |
| 1 | `delete_requested` with `pod_*` result | The claim is terminating but its old pod was not deleted. Treat it like `pending_deletion`. Never delete a replacement pod |

Examples, from a two-replica set whose `node-1` was rebuilt. A dry run reports
the plan and exits 0:

```json
{"time":"2026-03-04T12:00:00.01Z","level":"WARN","msg":"decision","event":"decision","namespace":"monitoring","statefulset":"prometheus-prometheus","dry_run":true,"action":"would_replace","reason":"node_recreated","result":"dry_run","ordinal":1,"pod":"prometheus-prometheus-1","pod_uid":"pending-pod-uid-1","pvc":"data-prometheus-prometheus-1","pvc_uid":"claim-uid-1","pv":"pv-1","pv_uid":"uid-pv-1","node":"node-1","node_uid":"new-node-uid-1","pv_created":"2026-03-01T12:00:00Z","node_created":"2026-03-01T13:00:00Z","detail":"node \"node-1\" was registered after the volume was created","elapsed_ms":4}
{"time":"2026-03-04T12:00:00.01Z","level":"INFO","msg":"summary","event":"summary","namespace":"monitoring","statefulset":"prometheus-prometheus","dry_run":true,"allow_single_replica":false,"replicas":2,"actions":{"kept":1,"would_replace":1},"result":"ok","exit_code":0,"elapsed_ms":4,"git_commit":"…"}
```

The live run sends both conditional deletes:

```json
{"time":"2026-03-04T12:02:00.02Z","level":"WARN","msg":"delete request","event":"request","verb":"delete","namespace":"monitoring","resource":"persistentvolumeclaims","name":"data-prometheus-prometheus-1","precondition_uid":"claim-uid-1","precondition_resource_version":"11","result":"accepted"}
{"time":"2026-03-04T12:02:00.03Z","level":"WARN","msg":"delete request","event":"request","verb":"delete","namespace":"monitoring","resource":"pods","name":"prometheus-prometheus-1","precondition_uid":"pending-pod-uid-1","precondition_resource_version":"17","result":"accepted"}
{"time":"2026-03-04T12:02:00.03Z","level":"WARN","msg":"decision","event":"decision","namespace":"monitoring","statefulset":"prometheus-prometheus","dry_run":false,"action":"delete_requested","reason":"node_recreated","result":"pvc_and_pod_delete_accepted","ordinal":1,…,"detail":"PVC delete accepted; this does not restore data","elapsed_ms":30}
```

A pass that runs before the old claim is gone reports it and exits 1:

```json
{"time":"2026-03-04T12:04:00.01Z","level":"ERROR","msg":"decision","event":"decision","namespace":"monitoring","statefulset":"prometheus-prometheus","dry_run":false,"action":"pending_deletion","reason":"claim_terminating","result":"needs_operator","ordinal":1,…,"detail":"claim deletion was requested at 2026-03-04T12:02:00Z and has not completed; verify the old binding and finish recovery by hand","elapsed_ms":3}
```

On a single replica without the acknowledgement, a live run is blocked:

```json
{"time":"2026-03-04T12:00:00.01Z","level":"ERROR","msg":"decision","event":"decision","namespace":"wazuh","statefulset":"wazuh","dry_run":false,"action":"blocked","reason":"node_missing","result":"blocked","ordinal":0,…,"gates":["single_replica_not_acknowledged"],"detail":"node \"node-0\" no longer exists","elapsed_ms":3}
```

The log never contains the client configuration, the token or a full API
object.

## Access

The job needs only these permissions. Grant `delete` only where live mode is
enabled.

```yaml
# Role, in the StatefulSet's namespace
rules:
  - apiGroups: ["apps"]
    resources: ["statefulsets"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["persistentvolumeclaims", "pods"]
    verbs: ["get", "delete"]
---
# ClusterRole
rules:
  - apiGroups: [""]
    resources: ["persistentvolumes", "nodes"]
    verbs: ["get"]
```

It needs no list, watch, patch, update or secret access, and exposes no port.
The design assumes each node's `kubernetes.io/hostname` label equals its Node
name. Confirm this per cluster before enabling writes; the job refuses
(`node_hostname_label_mismatch`) where it does not hold.

## Image

- **Contents:** a static binary on `scratch`, run as `65534:65534` with the
  binary as the exec-form entrypoint. Nothing else: no shell, CA bundle or
  `/tmp`. It runs with a read-only root and all capabilities dropped.
- **Build:** the Go tests run in the Dockerfile's `verify` stage, on every
  build and architecture. The published binary is copied from that stage, so
  no image is produced if a test fails. Tests run with `-race` wherever the
  race detector can start. Under qemu arm64 emulation it cannot, so the full
  suite runs there without `-race`; native CI runners always use `-race`.
- **CronJob settings:** keep the existing 10m CPU / 32 Mi requests and
  128 Mi limit, `*/2 * * * *`, `concurrencyPolicy: Forbid`,
  `backoffLimit: 0`, `restartPolicy: Never` and the 300 s
  `activeDeadlineSeconds`.

## Local commands

From this directory. With a local Go matching the Dockerfile's builder:

```bash
go vet ./...
go test -race ./...
```

Or in the pinned builder image:

```bash
docker run --rm -v "$PWD:/src" -w /src golang:1.27.5-trixie sh -c 'go vet ./... && go test -race ./...'
```

Non-publishing image builds for both architectures (arm64 needs a native host
or qemu: `docker run --privileged --rm tonistiigi/binfmt --install arm64`),
then the container smoke test (needs `jq` and `openssl`):

```bash
docker buildx build --platform linux/amd64 --build-arg GIT_COMMIT=$(git rev-parse HEAD) --load -t local-storage-reconciler:validate .
docker buildx build --platform linux/arm64 --build-arg GIT_COMMIT=$(git rev-parse HEAD) .
./test-image.sh local-storage-reconciler:validate
```

The smoke test runs the image under the CronJob's hardening, with no network.
It checks:

- the entrypoint and user;
- that the image holds only the binary;
- exit 2 for invalid configuration;
- exit 1 without an in-cluster client;
- exit 1 with `api_failure`, no write and no token in the logs, against a
  synthetic service account whose API server is unreachable.

CI runs the same build and smoke test on native amd64 and arm64 runners, in
`.github/workflows/build-local-storage-reconciler.yml` and `validate-build.yml`.
Releases follow [image versioning](../docs/image-versioning.md). Renovate
moves the Go builder image and the Go modules together, in the single grouped
dependency branch.

## Rollout

Moving the existing `k8s-infra` CronJobs to this image is a separate GitOps
change. Follow [the hand-off](../docs/local-storage-reconciler.md#gitops-hand-off-and-rollback-separate-change):

1. Change one consumer at a time.
2. Suspend the old job, and never run the old and new live jobs together.
3. Start with `DRY_RUN=true`.
4. Enable writes only by a reviewed, cluster-specific change.
5. Roll back to the previous job in dry-run mode.
