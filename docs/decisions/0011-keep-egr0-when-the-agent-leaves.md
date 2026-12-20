# ADR-0011: the agent keeps egr0 when it leaves a node

**Status:** accepted, 2026-12-20

## Context

Until v0.2.10, an agent shutting down gracefully deleted `egr0`. An upgrade that recreates the agents on
other nodes then leaves the Cilium agent of every node they left `Degraded`:

```
agent.datapath.sysctl job-reconcile Degraded 1 error(s): could not open the sysctl file
/host/proc/sys/net/ipv4/conf/egr0/rp_filter: open /host/proc/sys/net/ipv4/conf/egr0/rp_filter:
no such file or directory
```

The error keeps retrying until that Cilium agent restarts. Egress is not affected, because the gateway
has moved. But a Cilium module stuck `Degraded` hides the next real problem behind the same alert.

The cause is in Cilium, read against v1.20.6 and `main`, which agree. `relaxRPFilter` has been there
since cilium/cilium@43d65ed933 (2024-05, first released in 1.16):

- On a node that is an egress gateway, `relaxRPFilter` (`pkg/egressgateway/manager.go`) adds
  `net.ipv4.conf.<egress interface>.rp_filter=2` to the agent's sysctl table, through `ApplySettings`.
  In `egressIP` mode the egress interface is `egr0`, the one holding the egress IP
  ([ADR-0009](0009-cilium-egressip-not-interface.md)).
- Nothing removes the entry when the node stops being a gateway. The `Sysctl` interface has no delete,
  the reconciler is registered `WithoutPruning()`, and its `Delete` and `Prune` operations are no-ops
  ("sysctl settings will never be deleted, just ignored").
- The reconciler is registered `WithRefreshing(10m)`, so it rewrites every entry in the table every 10
  minutes for as long as the agent runs. Once `egr0` is gone, each rewrite fails on the missing
  `/proc/sys` path. Separately, a pending write that races the deletion fails at once and logs
  `Error relaxing rp_filter` as the agent moves.

Reproduced on kind with Cilium 1.20.6 and no controller: make a node a gateway, take it out of the
policy, delete `egr0`, and its Cilium agent goes `Degraded` 10 minutes after the setting was written.
With `egr0` kept, without the address and down, the refresh succeeds and the agent stays healthy; the
node is no longer a gateway (`Gateway IP: Not Found` in the egress map), and putting the address back on
the link makes it one again.

## Decision

On graceful shutdown the agent removes **its floating IP** from `egr0` and sets the link **down** once no
global address is left on it, but **never deletes it**. The `/proc/sys` path Cilium keeps rewriting
stays valid, so its refresh succeeds harmlessly. The agent that later lands on the node reuses the link
(`ensureInterface` already did): it sets it up and puts its own address on it.

The link may be shared. Two gateways with the same `spec.egressInterface` that land on one node each
hold their own address on it, so the agent removes only its own, and the link stays up while another
gateway's address is on it.

The upstream bug is to be reported to Cilium. Once Cilium removes the entry when a node stops being a
gateway, this can go back to deleting the link.

## Consequences

- Every node that has ever hosted an agent keeps a down `egr0` without an address until it reboots.
  Nothing selects it:
  - the cilium backend finds a gateway's interface by its egress IP, which is no longer there;
  - the node has lost its gateway labels, so no policy selects it either;
  - the host-routing SNAT rule names the uplink, not `egr0`.
- The link's `rp_filter` stays at the `2` Cilium wrote, which is irrelevant on a link with no address
  ([ADR-0004](0004-never-raise-conf-all-rp-filter.md)).
- Ungraceful loss is unchanged: an agent killed without `SIGTERM` leaves `egr0` up with its address, as
  before, and the controller's label GC takes the node out of the policy.
- A node already `Degraded` from an earlier agent version, which deleted the link, recovers only when its
  Cilium agent restarts (see the [runbook](../runbook.md)).
- The upgrade to the release that brings this triggers the bug one last time: the agents that shut down
  during that rollout run the previous version, which deletes the link, so every node an agent leaves
  in it goes `Degraded` once and needs its Cilium agent restarted. From then on, agents leave the link.
- The netlink code that implements this is tested for real, in a network namespace of its own
  (`internal/agent/link_test.go`, `make test-netlink`, a sudo step in CI). Until now nothing tested it,
  [ADR-0010](0010-cilium-datapath-e2e-matrix.md) included.
