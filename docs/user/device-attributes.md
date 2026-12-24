# Device Attributes and Selectors

Every CPU device the driver publishes carries topology attributes that claims can select on
with [CEL expressions](https://kubernetes.io/docs/reference/using-api/cel/).
This page is the attribute reference, with worked selector examples and sample
`ResourceSlice` objects for each device mode.

> [!NOTE]
> Attribute names and semantics are not yet a stable API: they may still change between
> driver minor releases while the project is pre-1.0.

## Attribute reference

Which attributes a device carries depends on the driver's device mode
(`cpuDeviceMode` in [Configuration](configuration.md)): `grouped` exposes one device per
CPU group. `individual` exposes one device per CPU, but is **deprecated**; see
[Migrating from individual mode](opaque-cpuset-overrides.md#migrate-from-individual-mode).

The driver publishes its own attributes and its `cpu` capacity without a domain, so
`ResourceSlice` objects and device metadata show short names such as `socketID`. Claims qualify
attributes with the driver name: `device.attributes["cpu.kubernetes.io"].socketID` in CEL and
`cpu.kubernetes.io/socketID` in `matchAttribute`. Request capacity as `cpu`, without the domain:
Kubernetes 1.37 and older do not match `cpu.kubernetes.io/cpu`.

> [!IMPORTANT]
> The driver supports only cores with one or two logical CPUs. It refuses to start when
> a managed CPU belongs to a core with three or more logical CPUs.

### Grouped mode (default)

#### Supported attributes

| Attribute                         | Type    | Description                                                                                                                         |
| --------------------------------- | ------- | ----------------------------------------------------------------------------------------------------------------------------------- |
| `resource.kubernetes.io/numaNode` | int     | Standard NUMA node of the group; published only when grouping by NUMA node                                                          |
| `resource.kubernetes.io/pcieRoot` | strings | PCIe roots local to the group's CPUs; needs `featureGates.DRAListTypeAttributes: true` and the cluster `DRAListTypeAttributes` gate |
| `cpu.kubernetes.io/socketID`      | int     | CPU socket of the group; published when grouping by socket or NUMA node                                                             |
| `cpu.kubernetes.io/numCPUs`       | int     | Number of allocatable CPUs in the group                                                                                             |
| `cpu.kubernetes.io/smtEnabled`    | bool    | Whether SMT/hyper-threading is enabled on the node                                                                                  |

#### External allocator attributes

With the external allocator in grouped mode, the driver also publishes these attributes for NUMA-node, socket, and machine groups.

| Attribute                     | Type   | Description                                                                                                   |
| ----------------------------- | ------ | ------------------------------------------------------------------------------------------------------------- |
| `cpu.kubernetes.io/cpuIDs`    | string | Linux cpuset representation of the allocatable logical CPUs in the group                                      |
| `cpu.kubernetes.io/smtLayout` | string | Node-wide logical-CPU sibling layout; intersect it with `cpu.kubernetes.io/cpuIDs` for the group’s SMT layout |

See [SMT layout encoding](../dev/smt-layout.md) for the `cpu.kubernetes.io/smtLayout` format.

For example, an external allocator might receive the following additional attributes for a
group containing CPUs 0 through 7, whose sibling offset is 4:

```yaml
cpuIDs:
  string: 0-7
smtLayout:
  string: 0-7>4
```

#### Compatibility / legacy attributes

These attributes are retained for compatibility with existing consumers and potential
cross-driver alignment. New consumers should use the supported attributes above instead.
These attributes will be removed in a future release.

| Attribute          | Type | Replaced by                       | Description                                                                                   |
| ------------------ | ---- | --------------------------------- | --------------------------------------------------------------------------------------------- |
| `dra.net/numaNode` | int  | `resource.kubernetes.io/numaNode` | Experimental cross-driver NUMA-alignment attribute; published only when grouping by NUMA node |

### Individual mode (deprecated)

This is retained as a reference for existing deployments. For the supported replacement, see
[Migrating from individual mode](opaque-cpuset-overrides.md#migrate-from-individual-mode).

#### Supported attributes

| Attribute                         | Type    | Description                                                                                                                |
| --------------------------------- | ------- | -------------------------------------------------------------------------------------------------------------------------- |
| `resource.kubernetes.io/numaNode` | int     | Standard NUMA node                                                                                                         |
| `resource.kubernetes.io/pcieRoot` | strings | PCIe roots local to the CPU; needs `featureGates.DRAListTypeAttributes: true` and the cluster `DRAListTypeAttributes` gate |
| `cpu.kubernetes.io/cpuID`         | int     | Logical CPU ID                                                                                                             |
| `cpu.kubernetes.io/coreID`        | int     | Physical core ID, shared by SMT siblings                                                                                   |
| `cpu.kubernetes.io/coreType`      | string  | `standard`, `p-core`, or `e-core`                                                                                          |
| `cpu.kubernetes.io/cacheL3ID`     | int     | L3 (last-level/uncore) cache group                                                                                         |
| `cpu.kubernetes.io/socketID`      | int     | CPU socket                                                                                                                 |
| `cpu.kubernetes.io/smtEnabled`    | bool    | Whether SMT/hyper-threading is enabled on the node                                                                         |

#### Compatibility / legacy attributes

These attributes are retained for compatibility. New consumers should use the supported
attributes above instead. They may be removed in a future release.

| Attribute          | Type | Replaced by                       | Description                                                                                   |
| ------------------ | ---- | --------------------------------- | --------------------------------------------------------------------------------------------- |
| `dra.net/numaNode` | int  | `resource.kubernetes.io/numaNode` | Experimental cross-driver NUMA-alignment attribute; published only when grouping by NUMA node |

### Prepared-device metadata

When a grouped device is prepared, the driver copies its published attributes into the device
metadata exposed to the container. It also adds the following metadata-only attribute when the
claim consumes `cpu` capacity:

| Attribute          | Type | Description                                                    |
| ------------------ | ---- | -------------------------------------------------------------- |
| `allocatedNumCPUs` | int  | Number of CPUs allocated to this claim from the grouped device |

This attribute is not published in a `ResourceSlice` and cannot be used to select a device.

## Versioned attributes

Some attributes contain a compact, driver-defined encoding instead of a Kubernetes-standard
value. We cannot promise that a encoding introduced by this driver is correct and complete on its
first release, or that it will not need a bug fix or extension.
We therefore reserve the option to version those attribute names should update to their format be needed,
giving consumers a basis for a smooth upgrade instead of forcing every consumer to change at once.
For the sake of practicality, `V1` is implicit and never set explicitly.
In particular, `cpu.kubernetes.io/smtLayout` is the first version of the SMT sibling-map encoding; should
a new iteration be needed, it will be published as `cpu.kubernetes.io/smtLayoutV2`.

The suffix is a compact semantic version. Trailing `.0` components are omitted, should we
need minor or even micro versions:

| Attribute-name suffix | Semantic version |
| --------------------- | ---------------- |
| (omitted)             | `v1.0.0`         |
| `V2_1`                | `v2.1.0`         |
| `V3_1_2`              | `v3.1.2`         |

The DRA attribute identifier permits letters, digits, and `_`, but not `.` or `-`. Therefore the
periods in the conceptual versions `V2.1` and `V3.1.2` are represented by underscores in the
actual attribute names: `cpu.kubernetes.io/smtMapV2_1` and `cpu.kubernetes.io/smtMapV3_1_2`.

When introducing an incompatible encoding, the driver can publish both the old and new attributes
(for example, `cpu.kubernetes.io/smtLayout` and `cpu.kubernetes.io/smtLayoutV2`) for a migration period.
Consumers should select the highest version that they understand and ignore newer versions.
Once published, the meaning of a versioned attribute is immutable.

## Example ResourceSlices

Here's how the `ResourceSlice` objects might look for each mode.

### Grouped mode (default; grouping by NUMA node)

CPUs are grouped, and the device entry shows consumable capacity.

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceSlice
metadata:
  name: 00000-cpu.kubernetes.io-dra-driver-cpu-worker-tp869
  # ... other metadata
spec:
  driver: cpu.kubernetes.io
  nodeName: dra-driver-cpu-worker
  pool:
    generation: 1
    name: dra-driver-cpu-worker
    resourceSliceCount: 1
  devices:
  - allowMultipleAllocations: true
    attributes:
      smtEnabled:
        bool: true
      numCPUs:
        int: 64
      resource.kubernetes.io/numaNode:
        int: 0
      socketID:
        int: 0
      dra.net/numaNode:
        int: 0
      # Only populated if driverConfig.featureGates.DRAListTypeAttributes is true
      resource.kubernetes.io/pcieRoot:
        strings:
        - pci0000:00
        - pci0000:10
    capacity:
      cpu:
        value: "64"
    name: cpudevnuma000
  - allowMultipleAllocations: true
    attributes:
      smtEnabled:
        bool: true
      numCPUs:
        int: 64
      resource.kubernetes.io/numaNode:
        int: 1
      socketID:
        int: 0
      dra.net/numaNode:
        int: 1
      # Only populated if driverConfig.featureGates.DRAListTypeAttributes is true
      resource.kubernetes.io/pcieRoot:
        strings:
        - pci0000:40
        - pci0000:50
    capacity:
      cpu:
        value: "64"
    name: cpudevnuma001
```

### Individual mode (deprecated)

In this [mode](opaque-cpuset-overrides.md#migrate-from-individual-mode),
each CPU is listed as a separate device with detailed attributes.

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceSlice
metadata:
  name: 00000-cpu.kubernetes.io-dra-driver-cpu-worker-qskwf
  # ... other metadata
spec:
  driver: cpu.kubernetes.io
  nodeName: dra-driver-cpu-worker
  pool:
    generation: 1
    name: dra-driver-cpu-worker
    resourceSliceCount: 1
  devices:
  - attributes:
      cacheL3ID:
        int: 0
      coreID:
        int: 1
      coreType:
        string: standard
      cpuID:
        int: 1
      resource.kubernetes.io/numaNode:
        int: 0
      smtEnabled:
        bool: true
      socketID:
        int: 0
      dra.net/numaNode:
        int: 0
      # Only populated if driverConfig.featureGates.DRAListTypeAttributes is true
      resource.kubernetes.io/pcieRoot:
        strings:
        - pci0000:00
    name: cpudev000
  - attributes:
      cacheL3ID:
        int: 0
      coreID:
        int: 1
      coreType:
        string: standard
      cpuID:
        int: 33
      resource.kubernetes.io/numaNode:
        int: 0
      smtEnabled:
        bool: true
      socketID:
        int: 0
      dra.net/numaNode:
        int: 0
      # Only populated if driverConfig.featureGates.DRAListTypeAttributes is true
      resource.kubernetes.io/pcieRoot:
        strings:
        - pci0000:00
    name: cpudev001
  # ... other CPU devices
```

### With node allocatable mapping

When the driver runs with `featureGates.DRANodeAllocatableResources: true` (requires the
`DRANodeAllocatableResources` feature gate, alpha in 1.37+), every device additionally
carries a `nodeAllocatableResources` entry translating its DRA allocation into node
allocatable `cpu`.

Grouped mode maps the consumed `cpu` capacity 1:1:

```yaml
  devices:
  - allowMultipleAllocations: true
    capacity:
      cpu:
        value: "64"
    name: cpudevnuma000
    nodeAllocatableResources:
      cpu:
        mapping:
          capacityKey: cpu
          capacityMultiplier: "1"
```

For reference and completeness, the [`individual`](opaque-cpuset-overrides.md#migrate-from-individual-mode)
mode maps each device to one CPU.

```yaml
  devices:
  - name: cpudev000
    nodeAllocatableResources:
      cpu:
        mapping:
          deviceMultiplier: "1"
```

## Selecting CPUs based on properties with CEL

A selector is a [CEL](https://kubernetes.io/docs/reference/using-api/cel/) expression over
the attributes above; the scheduler only allocates devices for which every selector is true.

In the default `grouped` mode, CPUs are requested as `cpu` capacity from a group
device, and selectors pick the group. A complete claim for 8 CPUs from NUMA node 0:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: cpus-on-numa0
spec:
  devices:
    requests:
    - name: cpus
      exactly:
        deviceClassName: cpu.kubernetes.io
        capacity:
          requests:
            cpu: "8"
        selectors:
        - cel:
            expression: device.attributes["resource.kubernetes.io"].numaNode == 0
```

In the [`individual`](opaque-cpuset-overrides.md#migrate-from-individual-mode)
mode, each CPU is its own device, so claims request a `count` of
devices and selectors pick individual CPUs.
A complete legacy claim for 4 performance cores:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: performance-cores
spec:
  devices:
    requests:
    - name: cpus
      exactly:
        deviceClassName: cpu.kubernetes.io
        count: 4
        selectors:
        - cel:
            expression: device.attributes["cpu.kubernetes.io"].coreType == "p-core"
```

Any supported attribute works the same way — for example, use
`device.attributes["cpu.kubernetes.io"].smtEnabled == false` to avoid nodes with SMT/hyper-threading enabled
(for example, for side-channel isolation).

Selectors filter each request independently; to make *multiple* requests land on matching
topology, add a
[`matchAttribute`](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/)
constraint. A complete claim requesting two CPU sets that must share a socket:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: same-socket-cpus
spec:
  devices:
    requests:
    - name: cpus-a
      exactly:
        deviceClassName: cpu.kubernetes.io
        capacity:
          requests:
            cpu: "4"
    - name: cpus-b
      exactly:
        deviceClassName: cpu.kubernetes.io
        capacity:
          requests:
            cpu: "4"
    constraints:
    - requests: ["cpus-a", "cpus-b"]
      matchAttribute: cpu.kubernetes.io/socketID
```

The inverse is `distinctAttribute`: every request must get a *different* value. A complete
claim spreading two CPU sets across two different NUMA nodes — without hardcoding which
nodes, so the same claim works on any machine:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: numa-spread-cpus
spec:
  devices:
    requests:
    - name: cpus-a
      exactly:
        deviceClassName: cpu.kubernetes.io
        capacity:
          requests:
            cpu: "8"
    - name: cpus-b
      exactly:
        deviceClassName: cpu.kubernetes.io
        capacity:
          requests:
            cpu: "8"
    constraints:
    - requests: ["cpus-a", "cpus-b"]
      distinctAttribute: resource.kubernetes.io/numaNode
```

`distinctAttribute` is gated by `DRAConsumableCapacity` — the same feature gate the default
`grouped` mode uses, enabled by default from Kubernetes 1.36.

Similarly, for equal-sized slices you can use a single request with `count` > 1.
This repeats the same per-result capacity request multiple times. By itself,
`count` does not guarantee spreading, but combined with `distinctAttribute` it
can force the scheduler to place those results on different devices:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: numa-spread-cpus
spec:
  devices:
    requests:
    - name: cpus-multi
      exactly:
        deviceClassName: cpu.kubernetes.io
        count: 2
        capacity:
          requests:
            cpu: "8"
    constraints:
    - requests: ["cpus-multi"]
      distinctAttribute: resource.kubernetes.io/numaNode
```

For a longer discussion of the trade-offs of using `count` +
`distinctAttribute` for NUMA spreading, see
[Feature Support](feature-support.md#distributing-cpus-across-numa-nodes).

**NOTE**: An important point to stress is the role of the `distinctAttribute` constraint.
In grouped mode, all the exposed devices support multiple allocations. Therefore,
without the constraint, the scheduler can pick the same device multiple times
to fulfil the allocation request, if that device has enough remaining capacity.
In turn, the driver supports this request shape and will honor the request,
because it is valid and legal.
