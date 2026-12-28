# B-023: OVN-scoped two-cache FRRConfiguration delivery

Status: offline prototype, default off. No cluster or common-series adoption
is authorized by this branch.

## Problem

Each frr-k8s daemon caches every `FRRConfiguration` in its namespace, lists
the whole cache on every reconcile, and only then selects configurations for
its node with `configsForNode`. At 100 CUDNs the modeled fan-out is 12,002
objects per daemon; at 1000 CUDNs it is 120,002.

OVN already writes per-node configurations with the
`k8s.ovn.org/route-advertisements-node` label, while aggregated and benchmark
configurations remain unlabeled. The label value is the node name, or
`node_` plus unpadded base32 SHA-256 for names over 63 characters, matching
`RouteAdvertisementsNodeLabel` in ovn-kubernetes.

## Design

The prototype is enabled with
`--enable-ovn-scoped-frr-config-cache` and defaults to off. When enabled:

- The manager cache for `FRRConfiguration` is restricted to the daemon
  namespace and to the encoded local node label (primary cache).
- A second namespace-restricted cache selects configurations where the OVN
  node label does not exist (fallback cache). Controller-runtime v0.25.1
  allows only one `ByObject` selector per GVK, so the fallback is a separate
  `cache.Cache` added to the manager and watched through `source.Kind`.
- The reconciler lists both caches, merges and deduplicates by
  namespace/name, and passes the union to `configsForNode`, which remains the
  semantic authority for selector matching and validation.
- Node, Secret, statuscleaner, and admission caches are unchanged. Secret
  listing continues to use the manager cache.

### Label authority contract

The split is only safe if a configuration carrying the OVN per-node label is
visible to exactly the node named by that label. The merge enforces:

1. A labeled configuration whose selector no longer matches the local node is
   skipped (hostname-change/stale-cache case).
2. A labeled configuration that matches the local node must pin
   `kubernetes.io/hostname` to the local hostname and must not use
   `matchExpressions`. A labeled multi-node configuration is rejected with an
   error and increments
   `frrk8s_k8s_client_frrconfiguration_label_contract_violations_total`.
3. Configurations labeled for another node are excluded from both sources.

### Transition behavior

Label changes move an object between the two apiserver selectors. The caches
observe the resulting delete/add events independently, so a reconcile can
briefly see the object in both caches or in neither. The merge deduplicates
the both-cache case by namespace/name, preferring the primary view for the
same UID and the newest creation timestamp for a recreated object. The
neither-cache window is bounded by watch delivery and the existing 3s
debounce; it is not claimed to be atomic. In-cluster transition tests must
verify config/RIB convergence across label add/remove, backfill, and
hostname changes.

### Hostname collision semantics

The two-cache split requires `kubernetes.io/hostname` values to be unique
across nodes. Duplicate hostname labels are unsupported user error, not a
supported configuration the prototype tries to detect or repair.

`configsForNode` selects every configuration whose nodeSelector matches the
node labels. With a namespace-wide cache, two nodes that erroneously share
`kubernetes.io/hostname` would each select both nodes' OVN-labeled per-node
configurations. The two-cache split cannot preserve that behavior without
watching every labeled configuration on every node, which would defeat the
fan-out reduction. It therefore documents the precondition and keeps
own-label-only delivery: the primary cache contains configurations labeled
for this node, the fallback contains only unlabeled configurations, and
configurations labeled for other nodes are never visible. With unique
hostnames that selection is identical to the legacy full list, which the
lifecycle equivalence test verifies against a namespace-wide baseline that
includes other nodes' configs. `TestHostnameCollisionOwnLabelOnly` pins the
consequence of violating the precondition.

## Metrics

All metrics use the scraped `frrk8s_` prefix:

- `frrconfiguration_cache_objects{source}`: objects observed per source in
  the last reconcile.
- `frrconfiguration_initial_list_objects{source}` and
  `frrconfiguration_initial_list_bytes{source}`: first observed list per
  source.
- `frrconfiguration_watch_events_total{source,event}`: watch events by
  source and type.
- `frrconfiguration_reconcile_duration_seconds`: reconcile latency histogram
  with buckets preserved for p95/p99.
- `frrconfiguration_label_contract_violations_total`: rejected labeled
  configurations.

### Label-contract alert

The fail-closed contract rejects the whole node configuration on any
label-authority violation. Pair the prototype with an alert so one bad
labeled configuration cannot silently stall FRR updates:

```yaml
groups:
- name: frr-k8s-ovn-scoped-cache
  rules:
  - alert: FRRConfigurationLabelContractViolation
    expr: increase(frrk8s_k8s_client_frrconfiguration_label_contract_violations_total[5m]) > 0
    labels:
      severity: warning
    annotations:
      summary: FRRConfiguration label-authority violation on {{ $labels.instance }}
      description: A labeled FRRConfiguration violated the OVN per-node label contract; the affected node is not applying FRR updates.
```

In-cluster negative test: apply a labeled multi-node FRRConfiguration, verify
the reconcile fails closed (no FRR config change), the metric increments, and
the alert fires; delete it and verify recovery.

## Offline evidence

`go test -short ./internal/controller ./cmd/frr-k8s-controller` covers:

- OVN label encoding, including over-63-character names and validity.
- Primary/fallback selector semantics.
- Lifecycle union equivalence against the legacy namespace-wide full-list
  baseline for 100 local CUDNs, two unlabeled configs, and 100 other-node
  labeled configs: create, update, delete, label backfill, label removal,
  and shuffled union ordering. The baseline is the single-cache
  `configsForNode` result over the full namespace list, including other
  nodes' labeled configs; with unique hostnames their selectors do not match
  this node, so the two-cache union must select the identical set.
  Other-node labeled configs are unreachable through the cache selectors;
  the merge also fails safe if a stale or misconfigured cache surfaces one.
- Labeled multi-node and matchExpressions negative tests.
- Hostname-uniqueness precondition and own-label-only collision
  consequence, plus hostname change behavior.
- Secret reads remaining on the manager cache.
- Cache source gauges.

## Per-VRF config/RIB equivalence plan (in-cluster gate)

The only authorized follow-up experiment is one same-image feature-off/on
B-011-100 A/B with identical OVN image, config, placement, runtime overrides,
and harness. The historical `7ca2edeb` run is a reference, not the paired
control.

For each real node, capture and compare:

1. `configSHA256` and the live `vtysh` configuration for the default VRF and
   every CUDN VRF.
2. IPv4 and IPv6 RIBs per VRF (`show ip route vrf all`,
   `show ipv6 route vrf all`), including route counts and prefix hashes.
3. RA acceptance, BGP convergence, 120/120 sessions, 12000/12000 paths,
   `workloadComplete`, connectivity, and cross-CUDN isolation.
4. Cache objects by source, initial-list objects/bytes, watch events, reconcile
   p95/p99, FRR CPU/RSS, and explicitly collected API/etcd CPU.
5. The label-contract negative test and alert described above.

Pass requires exit 0, 100 accepted/non-degraded RAs, identical per-real-node
config hashes/live configs/RIBs, successful conversion/reload, and no
persistent route loss. Initial success is at least 50x fan-out reduction with
lower reconcile and daemon-attributed API cost. Kill the prototype if
correctness cannot be preserved or if 250/500 confirmation shows less than
20% improvement in the pre-registered system-cost metric.
