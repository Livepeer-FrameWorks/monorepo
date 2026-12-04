# Edge host configuration convergence during rolling updates

Status: design pending integration proof. No production or GitOps change is part of this RFC.

## Decision

Keep the release target in Quartermaster as the desired component version. Add a
separate, versioned host-configuration profile to the edge's desired state only
after a node can report its applied profile and Foghorn can gate a drain on
replacement capacity. A component release must not claim host convergence.
The edge initiates all work; a release or CLI does not connect to its host.

## What code establishes today

- Helmsman already owns the Mist protocol configuration and its own listeners.
  Its management listener defaults to loopback. Its public listener and Mist
  media listeners are configured independently. Mist protocol changes can be
  made through Helmsman's existing configuration manager, while a Helmsman
  listener address change takes effect when that process restarts.
- The Linux host source-port range and resolver policy are written by the
  `node_tuning` Ansible role. The resolver policy invokes a service restart;
  the range is applied through a host sysctl reload. Neither is part of a
  Helmsman component update. A containerized Helmsman does not have the host
  filesystem and service authority needed to do this. The Docker VM tuning
  helper runs only during container creation.
- The current rollouts drain and update components but do not deliver a
  versioned host profile or attest its application. The doctor therefore
  correctly finds drift on an older rendered edge after its components update.

## Proposed protocol

1. Quartermaster stores the desired host profile and revision for each edge
   cluster. Foghorn delivers it over the existing edge control stream. Helmsman
   reports the applied revision and a typed reason when it cannot apply one.
   During a mixed rollout, old Foghorns and Helmsmen ignore the new revision;
   no controller treats absence of an acknowledgement as success.
2. Helmsman applies settings it owns before acknowledging. For host settings,
   a small installed local helper accepts only a signed, versioned profile from
   the enrolled edge, writes the owned files atomically, and reports the
   applied revision. Native and container installations use the same contract.
   The helper is installed by an explicit, reviewed bootstrap step; an old
   node without it reports `unsupported` and stays on its current profile.
3. Foghorn marks the node unavailable for new placements before any change
   that restarts a media listener. It waits for active work to drain and for
   other nodes in the cluster to have enough measured capacity. Helmsman
   changes one node, verifies its listeners and Foghorn connection, then
   returns it to service. A failed verification keeps the node out of new
   placement and reports the old and desired revisions.

## Continuity by setting

- A host source-port range can be changed in place: existing sockets retain
  their allocated ports. A host-level test must prove that new outbound sockets
  use the new range and established media/control sockets remain connected.
- A resolver policy change needs a resolver restart. Established Foghorn
  connections do not depend on a new lookup, but reconnection during that
  interval does. Apply it only after drain and test both steady-state and
  forced reconnect. The helper must restore the previous policy if name
  resolution fails.
- Moving a live listener cannot preserve its existing sockets merely by
  changing its address. Use the existing drain and rolling restart for Mist
  listeners. Helmsman's own restart has a bounded Foghorn grace period, but
  the edge must prove re-registration before admitting new work.

## Capacity and rollout gate

An edge cluster with one active node cannot drain that node while promising
uninterrupted active media. Extra capacity must join **the same cluster**, pass
health and capacity checks, and receive placements before the old node drains.
An existing inexpensive VM is useful only if it can be enrolled into that
cluster with the required bandwidth, storage, and network reachability. This
needs an operator-approved enrollment and measured load test, not a release
step. If no spare is present, the profile remains pending and the old node
keeps serving.

## Proof required before enabling automatic host updates

- Unit tests for profile validation, monotonic revision/acknowledgement,
  mixed-version `unsupported`, and rollback after a failed apply.
- A host integration test for in-place source-port changes and resolver
  restart with long-lived media and control connections.
- Stack scenarios for one-node no-capacity refusal, two-node drain and
  restoration, interrupted helper apply, and mixed Foghorn/Helmsman versions.
- Molecule coverage for helper installation and idempotent native/container
  rendering. Only after these pass should the desired profile be published.

No automatic host-profile application is implemented yet: current Helmsman
cannot safely perform the host-level steps, and the capacity gate does not
attest the continuity required above.
