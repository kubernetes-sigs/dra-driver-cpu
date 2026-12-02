# Driver state persistency

The driver persist the state it can't easily or conveniently recover on a file on the host filesystem.
The state file is meant to allow safe and fast recovery of the driver allocation state across _driver_ restart.
Recovering across _node_ restarts is not supported; to enforce this, the driver stores the kernel-provided
boot identifier (bootID) in its state file. The loader implementation ignores checkpoints from a different boot.

## persisted state

The data the driver persists is a stable, versioned, backward/forward compatible counterpart of its internal state.
In other words, the state file is intended to be a stable dump of the driver internal state, not a database or
a generic serialized format. Therefore, we use "checkpoint" as alias for the persisted state, because the persisted
state represents a "checkpoint" in time of the driver state.

What is stored in the checkpoint is what the driver needs to reconstruct its state; data which is not available from
the runtime or that is not stored in the DRA objects. When safe, the driver may prefer to store and retrieve state
in the state file instead of querying the API server.

The stored data objects do not are, in principle, a 1:1 mirror of the internal driver data structures, or even directly
the internal data structures. The reason for the decoupling is to enable support for at least 1 version skew.
How many versions forward and backward compatible should the state file be is left to policies specified elsewhere.

## state machine and state transitions

A key assumption is that the driver does record on durable storage, hence in the state file, all the mutations of
its internal data structures. Every lifecycle change of its internal objects is assumed to be reflected on a checkpoint
update. The recovery (state reload) mechanism holds this key assumptions and can only notice _some_ conflicts that
arise from violation of this assumption. Neither the persistence nor the recovery validate _all_ the state transition
were successfully checkpointed.

The state reload is attempted on driver startup, once. Therefore the driver internal state is assumed empty,
and the reload process, if successful, overwrites it completely. The atomic overwrite is also important to prevent
partial loading, which is not supported: the checkpoint is always either loaded completely or not at all.

The main reason for the reload process completely overwrite the internal state is simplicity; differently than
NRI synchronize, which may happen repeatedly while the driver process is running, there are currently no known events
(except bugs, see above) that can cause the internal state to "lose sync" with the durable state; therefore
a single reload on startup seem sufficient and adequately robust.

A checkpoint that fails to load makes the driver fail to start: the driver can't tell which CPUs are in use,
and guessing from the runtime state could hand exclusive CPUs to another claim.
When the checkpoint is restored, the first NRI synchronize treats it as the source of truth for prepared claims,
exactly like a later synchronize does: runtime containers referencing a claim missing from the checkpoint are not
allowed to re-prepare it, and prepared claims without a running container stay reserved until unprepare.
When there is no usable checkpoint (first start, upgrade from a version without checkpoints, or a checkpoint from
a previous boot), the first synchronize rebuilds the prepared claims from the container environment and CDI specs,
as before.

For the sake of completeness, it's worth mentioning that failing to checkpoint an internal state update is
currently only detectable with code inspection and code review.

## storage format

The checkpoint file follows the principle of simplicity first, everything else equal.
Each checkpoint starts with a 16-byte magic header: ASCII `DRACPU`, eight unspecified bytes, and the suffix `0x5a 0x5a`.
The writer can zero the middle unspecified values; the reader ignores their values.
The checkpoint manager adds the header on save and checks it before decoding on load.
Missing, truncated, or incorrect headers return a well known error; the file is left unchanged.
The header identifies the format, without forcing a payload decode.
Few noteworthy differences with the k/k checkpoint machinery: first, we don't use a checksum.
The checksum is meant to protect against accidental corruption (not intentional tampering),
and there's no evidence accidental corruption is a real risk in the intended use cases.
Another noteworthy difference is that k/k uses JSON to serialize the payload; the driver uses CBOR
to serialize, in order to discourage users to directly peek in the driver private data.
The kubelet checkpoint format and content has become over the time pretty much an unofficial API;
we would like to avoid to go that path, and CBOR offers a well known, lightweight binary serialization format.
Furthermore, `CBOR` was already an indirect dependency.
Note there's no current need of (de)serialization speed or space efficiency, so CBOR was not
selected over JSON for performance reasons.

## topology fingerprint

The cpu allocation state persisted in the checkpoint makes sense only in relationship against a given
the machine CPU topology. Therefore, the checkpoint stores a fingerprint of the CPU topology against
which the allocation state was computed.
The fingerprint is not meant to be cryptographically secure nor tamper-resistant, as it is meant
to detect accidental corruption caused by preconditions being violated.
The fingerprint is a fixed preamble (magic number + version + reserved space) and then the version-dependent
signature of the topology data.

The topology we use to compute the fingerprint should be the minimal viable subset of CPU
topology information we can use to distinguish topologies. Derived fields, or non-topology-altering
fields should be ignored.

The topology fingerprint match is checked once at startup on loading. When storing checkpoints,
since the driver does not support hotplug/hotunplug, the fingerprint can be pre-computed once at
startup and reused. Therefore the fingerprinting hash needs to be reasonably efficient but has not
strict performance requirements.

## implementation notes

This section describe the first implementation of the state persistence added in version 0.4.0.

### checkpoint machinery

For the first implementation, the familiarity and simplicity side carry significant weight, also
considering no driver-specific requirement emerged yet. Therefore, our checkpoint manager implementation
is a heavily customized codebase derived from the kubelet checkpoint manager
specifically the package `pkg/kubelet/checkpointmanager`.

Our checkpoint machinery handles a single checkpoint file per manager.
The machinery does NOT support:

- checksumming. The usefulness of checksum in the checkpoint is highly debated also in k/k.
- checkpoint freshness check. Each write is authoritative, the application layer must handle write ordering
- guard against multiple writers. Each manager assumes it's the only authoritative writer. The application
  must ensure this property

The checkpoint approach follows the general direction the kubelet resource manager
(notably cpumanager) use in their latest (1.37) implementation. A notable deviation is however
our usage of internal/external data types to decouple the checkpoint types from the internal
types, to improve the backward/forward compatibility and the data stability.

## restart scenarios

The checkpoint only covers a driver restart. What happens to the allocations depends on which component restarts:

- **driver restart**: the loader restores the checkpoint, so the in-memory state and the allocations match what the driver had before. A duplicate prepare for a claim already in the store reuses the recorded CPUs and rewrites the CDI spec, which is safe and idempotent.
- **kubelet restart**: the kubelet keeps the claim's devices and CDI device IDs in its DRA manager state, so it does not call `NodePrepareResources` again and does not recreate the containers.
- **node reboot**: the checkpoint from the previous boot is ignored. The CDI specs may not survive either: the directory the container runtime reads them from is commonly on a tmpfs, which is standard practice but not a requirement of the runtime or of CDI. The driver does not rely on the specs surviving: kubelet calls `NodePrepareResources` again ([kubernetes/kubernetes#141966](https://github.com/kubernetes/kubernetes/pull/141966)), and the driver rewrites them on the prepare path. A rebooted node has no running containers, so the first synchronize has nothing to rebuild the state from and the driver allocates the CPUs again: the workload gets the same number of exclusive CPUs, but not necessarily the same set.
