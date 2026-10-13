# How it Works

The driver is deployed as a DaemonSet. A single executable implements the DRA
and NRI interfaces, and it owns the node-local CPU allocation state.
Exactly one active driver instance is expected to manage each node.
The driver manages all the available CPUs except those configured as reserved.
The driver manages a single CPU pool, and partitioning that pool is currently
unsupported.
The singleton invariant is not currently enforced by the driver and must be
guaranteed by the deployment.

The lifecycle of a claim, from pod creation to a pinned container:

```mermaid
sequenceDiagram
    participant U as User
    participant S as kube-scheduler
    participant K as kubelet
    participant D as dra-driver-cpu
    participant R as container runtime

    Note over D: at startup: discover topology (sysfs),<br/>publish ResourceSlices
    U->>S: create Pod + ResourceClaim
    S->>S: allocate devices to claim<br/>(CEL selectors, capacity)
    S->>K: bind pod to node
    K->>D: NodePrepareResources(claim)
    D->>D: pick physical CPUs,<br/>write CDI spec (env DRA_CPUSET_*)
    K->>R: create container (with CDI device)
    R->>D: NRI: CreateContainer hook
    D->>R: pin cgroup cpuset to allocated CPUs
    D->>R: shrink shared pool of all other containers
```

The two components in detail:

- **DRA driver**: This component is the main control loop and handles the interaction with the Kubernetes API server for Dynamic Resource Allocation.

  - **Topology Discovery**: It discovers the node's CPU topology, including details like sockets, NUMA nodes, cores, SMT siblings, Last-Level Cache (LLC), and core types (e.g., Performance-cores, Efficiency-cores). This is done by reading sysfs files.
  - **ResourceSlice Publication**: Based on the `cpuDeviceMode` configuration field, it publishes `ResourceSlice` objects to the API server:
    - In `grouped` mode (default), devices represent larger CPU aggregates (like NUMA nodes or sockets). These devices support consumable capacity, indicating the number of available CPUs within that group.
    - In `individual` mode (deprecated), each allocatable CPU becomes a device in the `ResourceSlice`, with attributes detailing its topology.
      This mode is not recommended for new deployments. See [this document](opaque-cpuset-overrides.md#migrate-from-individual-mode) to migrate existing deployments.
  - **Claim Allocation**: When a `ResourceClaim` is assigned to the node, the DRA driver handles the allocation:
    - In `grouped` mode (default), the claim requests a *quantity* of CPUs from the group device. The driver then uses topology-aware allocation logic (imported from [Kubelet's CPU Manager](https://github.com/kubernetes/kubernetes/blob/v1.35.0/pkg/kubelet/cm/cpumanager/cpu_assignment.go)) to select the physical CPUs within the group. Strict compatibility with kubelet's cpumanager or CPU allocation is not a goal of this driver. This decision will be reviewed in the future releases.
    - In `individual` mode (deprecated), the scheduler has already selected specific CPU devices. The driver enforces this selection through CDI and NRI.
  - **CDI Spec Generation**: Upon successful allocation, the driver generates a CDI (Container Device Interface) specification.

- **CDI (Container Device Interface)**: The driver uses CDI to communicate the allocated CPU set to the container runtime.

  - A CDI JSON spec file is created or updated for the allocated claim, with one CDI device per request.
  - Each CDI device injects an environment variable (`DRA_CPUSET_<claimUID>_<request>=<cpuset>`) into containers that reference that request.
  - The `DRA_CPUSET_*` environment variable prefix is reserved for the driver. Containers with malformed `DRA_CPUSET_*` values are rejected during creation.
  - The driver includes mechanisms for thread-safe and atomic updates to the CDI spec files.

- **NRI Plugin**: This component integrates with the container runtime via the Node Resource Interface (NRI).

  - For containers with **guaranteed CPUs** (those with a DRA ResourceClaim), the plugin reads the environment variable injected via CDI and pins the container to its exclusive CPU set using the cgroup cpuset controller.
  - For all other containers, it confines them to a **shared pool** of CPUs, which consists of all allocatable CPUs not exclusively assigned to any guaranteed container, plus the CPUs set in [`sharedOnlyCPUs`](configuration.md#driver-configuration).
  - It dynamically updates the shared pool cpuset for all shared containers whenever guaranteed allocations change (containers are created or removed).
  - When a claim is unprepared, its CPUs return to the shared pool at once, but running shared containers keep the narrower cpuset until their next container creation or driver restart. When [`forceImmediateSharedCPUReclaim`](configuration.md#driver-configuration) is `enabled`, or `auto` on a runtime known to support it, the driver widens them immediately through an unsolicited NRI update. Setting it to `disabled` prevents this immediate update.
  - On restart, the NRI plugin can synchronize its state by inspecting existing containers and their environment variables to rebuild the current CPU allocations.

## Surviving node reboots, restarts and pod recreation

A restart of the node, of the kubelet or of the driver affects a running workload differently.

- **A node reboot brings the workload back on its own.** The pods come back without recreating the workload or the claim, with the same number of exclusive CPUs. The concrete CPUs are not guaranteed to be the same as before the reboot.

- **Restarting only the kubelet leaves the workload alone.** The driver is not asked to prepare the claim again, so the allocation does not change. The containers keep running and keep their CPUs; that part is kubelet behavior, which our e2e specs check on kind rather than a guarantee we make.

- **Restarting only the driver is transparent to the workloads.** A DaemonSet rollout neither recreates containers nor changes their CPUs. If the driver cannot recover its state at startup, it refuses to start instead of guessing which CPUs are in use.

- **Deleting and recreating a pod releases and re-acquires the claim.** Deleting the pod frees the CPUs, and creating a pod again against the same `ResourceClaim` allocates them again. The same CPUs are normally selected when the idle CPU pool is unchanged, but exact reuse is not guaranteed when that pool differs.
