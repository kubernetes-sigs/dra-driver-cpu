# Upgrading

This document detail the upgrade actions that are specific to releases of
the CPU DRA driver. It complements the general [installation](installation.md)
and [configuration](configuration.md) documentation.

Upgrades must preserve the [singleton ownership
invariant](how-it-works.md#how-it-works).
An upgrade may temporarily leave a node without an active driver, but it must
not create overlapping active owners.

## Backward compatibility policy

The backward compatibility promise must be considered

- best-effort (we try hard not to break, but may happen) for all alpha-level APIs (v1alpha1, v1alpha2...)
- tentative (we will break only in exceptional circumstances) for all beta-level APIs (v1beta1, v1beta2...)
- effective (no backward incompatible changes) for all the GA APIs (v1, v2...)

The driver exposes configuration APIs in `api/`. The project strives to support
these APIs adhering to the kubernetes best practices and standards, including
backward compatibility, under the maturity graduation process described above.
The backward compatibility promise covers the Go API types and the API
YAML/JSON serialization format and semantics, subject to the import path exception below.

The backward compatibility promise does not cover command line flags.
While the project strives to cause minimal disruptions to the users, it reserves
the option to remove deprecated options after only a single release. In other words,
flags deprecated in 0.3.0 may be removed already in 0.4.0.
In some non-default cases, flags may have a longer promised lifetime; in that case,
the versions on which they will be removed will be clearly documented.

The backward compatibility promise does not cover the output of the `dracpu introspect`
command unless noted otherwise. When introspecting the driver data, the output format
may change any time even between patch releases. The output is meant for live consumption,
not for stable storage.

The golang package import paths may change as part of API package reorganizations the
project may do across releases. While such changes do break golang source compatibility
and require consumers to update imports, they do not, by themselves, change the
serialized API version or its compatibility guarantees.
The package relocations will be documented with migration instructions.
The package relocations will never be done in patch releases.
Example:

```
# before
opaqueapi "github.com/kubernetes-sigs/dra-driver-cpu/api/v1alpha1"
# after
allocationapi "github.com/kubernetes-sigs/dra-driver-cpu/api/allocation/v1alpha1"
```

The backward compatibility promise does not cover golang packages outside the api packages.
The project strives, but can't guarantee, backward compatible changes in the golang
packages. Package relocations, likewise golang api packages, can always happen except
in patch releases.
Public packages (not these in internal/...) must be considered to have best-effort
backward compatibility promise until documented otherwise.

## Upgrade from 0.3.0 to 0.4.0

### Breaking changes in 0.4.0

0.4.0 is the first beta release. It collects the known breaking changes:

- The driver name changes from `dra.cpu` to `cpu.kubernetes.io`: see [Driver renamed](#driver-renamed).
- Deprecated command-line flags are removed: see
  [Removed command-line flags](#removed-command-line-flags).
- The chart refuses `hostnameOverride`: see
  [Deprecated `hostnameOverride`](#deprecated-hostnameoverride).
- Cluster-gated options move to `driverConfig.featureGates`: see
  [Feature gates in `driverConfig`](#feature-gates-in-driverconfig).

Potential breaking changes, planned for 0.4.0 but not merged yet:

- Individual mode is removed (https://github.com/kubernetes-sigs/dra-driver-cpu/issues/399). See
  [Migrating from individual mode](opaque-cpuset-overrides.md#migrate-from-individual-mode).

### Action required

#### Driver renamed

The driver name changes from `dra.cpu` to `cpu.kubernetes.io`, because the project does not own
the `dra.cpu` domain. No claim survives the upgrade, so delete the workloads that use CPU claims
before you upgrade, and create them again with the new names afterwards.

- Delete the workloads that use CPU claims, with their `ResourceClaim` and
  `ResourceClaimTemplate` objects. Wait until the pods are gone. This command lists the claims
  that hold CPUs, with their pods:

  ```bash
  kubectl get resourceclaims -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid,DRIVER:.status.allocation.devices.results[*].driver,PODS:.status.reservedFor[*].name' | grep -w 'dra\.cpu'
  ```

- Upgrade the chart. If the cluster runs several releases of the chart, upgrade all of them:

  ```bash
  helm upgrade dra-driver-cpu oci://registry.k8s.io/dra-driver-cpu/charts/dra-driver-cpu --version 0.4.0 -n kube-system
  ```

  If you installed the rendered manifest instead, apply the new one, then run
  `kubectl delete deviceclass dra.cpu`.

  The kubelet removes the `ResourceSlice` objects of `dra.cpu` within about a minute. If some
  remain, delete them with `kubectl delete resourceslices --field-selector spec.driver=dra.cpu`.

- Create the claims and the workloads again with the new names:

  | 0.3.x                                               | 0.4.0                                                  |
  | --------------------------------------------------- | ------------------------------------------------------ |
  | `deviceClassName: dra.cpu`                          | `deviceClassName: cpu.kubernetes.io`                   |
  | `device.attributes["dra.cpu"].socketID`             | `device.attributes["cpu.kubernetes.io"].socketID`      |
  | `matchAttribute: dra.cpu/socketID`                  | `matchAttribute: cpu.kubernetes.io/socketID`           |
  | capacity request `dra.cpu/cpu: "4"`                 | `cpu: "4"`                                             |
  | opaque configuration `driver: dra.cpu`              | `driver: cpu.kubernetes.io`                            |
  | `device.attributes["dra.cpu"].numaNodeID`           | `device.attributes["resource.kubernetes.io"].numaNode` |
  | `matchAttribute: dra.cpu/numaNodeID`                | `matchAttribute: resource.kubernetes.io/numaNode`      |
  | `DeviceClass` selector `device.driver == "dra.cpu"` | `device.driver == "cpu.kubernetes.io"`                 |

If you do not delete the workloads first, the driver exits at startup on each node where 0.3.x left
CDI spec files in `/var/run/cdi`, and its log lists them. `helm upgrade` still reports success, so
check the driver pods. Roll back with `helm rollback dra-driver-cpu -n kube-system`, delete the
workloads, then upgrade again. Each file name contains the UID of its claim. Delete a file by hand
only when the command above no longer lists that UID; otherwise the driver starts and the pod that
holds the claim loses its exclusive CPUs.

To roll back from 0.4.0 to 0.3.x, follow the same steps with the names reversed. 0.3.x has no
startup check, so delete the workloads first.

These names change too:

- `ResourceSlice` objects and device metadata show the driver's own attribute and capacity names
  without a domain, for example `socketID`.
- The NRI plugin registers as `00-cpu.kubernetes.io`.
- CDI devices are `cpu.kubernetes.io/cpu=<device>`, in `cpu.kubernetes.io-cpu_*.json` spec files.
- The device metadata file in a container is `cpu.kubernetes.io-metadata.json` instead of
  `dra.cpu-metadata.json`.
- A `ResourceQuota` on the `DeviceClass` must use
  `cpu.kubernetes.io.deviceclass.resource.k8s.io/devices`.
- The kubelet registration socket is `<kubeletRootDir>/plugins_registry/cpu.kubernetes.io-reg.sock`,
  so a custom `kubeletRootDir` can be at most 63 bytes long instead of 73.

#### Removed command-line flags

`--cpu-device-mode`, `--group-by`, `--reserved-cpus`, `--hostname-override`, `--sysfs-overlay`,
and `--expose-pcie-roots` were removed. The driver now exits on startup when any of them is
passed, so manifests that set them directly will crashloop after the image upgrade.
Helm users are not affected as long as the chart and the image are upgraded together, except for
`args.exposePCIeRoots: true` (see [Feature gates in `driverConfig`](#feature-gates-in-driverconfig)
below).

Move the values to the configuration file before upgrading:

- `--cpu-device-mode` → `cpuDeviceMode`
- `--group-by` → `groupBy`
- `--reserved-cpus` → `reservedCPUs`
- `--hostname-override` → the `NODE_NAME` environment variable
- `--sysfs-overlay` → `sysfsOverlay`

See [configuration](configuration.md#command-line-flags) for details.

#### Feature gates in `driverConfig`

`publishNodeAllocatableResourceMapping` and `--expose-pcie-roots` (`args.exposePCIeRoots`) are
replaced by `driverConfig.featureGates` (https://github.com/kubernetes-sigs/dra-driver-cpu/issues/302):

- `driverConfig.publishNodeAllocatableResourceMapping: true` → `driverConfig.featureGates.DRANodeAllocatableResources: true`
- `args.exposePCIeRoots: true` / `--expose-pcie-roots=true` → `driverConfig.featureGates.DRAListTypeAttributes: true`

The driver rejects `publishNodeAllocatableResourceMapping` and `--expose-pcie-roots` at startup.
The Helm chart refuses `args.exposePCIeRoots: true`. Legacy `args.exposePCIeRoots: false` stays
accepted so `helm upgrade --reuse-values` keeps working when PCIe root exposure was off.

With `--reuse-values`, Helm keeps `driverConfig.publishNodeAllocatableResourceMapping` (any value)
or `args.exposePCIeRoots: true` from the existing release even after you remove them from the values
file. Validation or rendering then fails, and the running release stays unchanged. Upgrade with
`--reset-values` and the full set of values you want. See
[configuration](configuration.md#helm-values-validation-and-compatibility) for details.

A 0.3.x driver rejects `featureGates`. If you roll back a hand-written config file, restore the old
keys first.

#### Deprecated `hostnameOverride`

Remove `args.hostnameOverride` and `driverConfig.hostnameOverride` before upgrading;
the chart now refuses them.

With `--reuse-values`, Helm keeps these keys from the existing release even after
you remove them from the values file, and the chart refuses the upgrade. The running
release stays unchanged. Upgrade with `--reset-values` and the full set of values you
want. See [configuration](configuration.md) for details.

#### API packages reorganization

Go consumers of the opaque allocation configuration API must update their imports:

- Schema types: `api/v1alpha1` moves to `api/allocation/v1alpha1`.
- `ParseOpaqueConfig`: `api` moves to `api/allocation`.

The serialized `v1alpha1` schema and parsing behavior are unchanged.

### Potential future breaking changes

- Memory support, after 1.0.0 (https://github.com/kubernetes-sigs/dra-driver-cpu/issues/36):
  the project and its artifacts may be renamed. The DRA objects for CPUs do not change.

## Upgrade from 0.2.0 to 0.3.0

### Action required

#### Helm

Upgrade the existing Helm release in place. Do not uninstall the release
first: uninstalling removes the driver DaemonSet and stops CPU allocation and
shared-pool reconciliation on every node.

Example command:

```bash
helm upgrade dra-driver-cpu oci://registry.k8s.io/dra-driver-cpu/charts/dra-driver-cpu -n kube-system
```

#### Configuration: grouped mode

If you use grouped mode with `groupBy: machine`, set the allocator explicitly
to `external` as part of the upgrade:

```yaml
driverConfig:
  cpuDeviceMode: grouped
  groupBy: machine
  allocator: external
```

This requirement was implicit prior to 0.3.0 and it is now explicit.
Failing to set the `external` allocator will cause the driver to fail to startup.

If you use grouped mode with `groupBy: machine`, make sure all the claims use
exact or fistAvailable device request count to 1. Different request counts will
cause the driver to fail at claim preparation stage.
This constraint was previously implicit prior to 0.3.0 and it is now explicit.

#### Configuration: individual mode

Individual mode is deprecated. For scheduler-controlled selection of exact CPUs, follow
[Migrating from individual mode](opaque-cpuset-overrides.md#migrate-from-individual-mode).

### Action recommended

#### Previous installations using `install.yaml`

`install.yaml` was the manifest used to install the driver in the `0.1.0` release and is now
obsolete. It has since been replaced by the rendered manifest above and, preferably, the Helm
chart. If you still have a cluster running the `install.yaml`-based installation, use the steps
below to migrate to the Helm chart.

Because the DaemonSet label selectors differ between `install.yaml` (`app: dracpu`) and the Helm chart
(`app.kubernetes.io/name`, `app.kubernetes.io/instance`), and DaemonSet selectors are immutable, an
in-place migration is not possible. The only practical migration path is a delete and reinstall:

```bash
# Step 1: remove the legacy manifest-managed resources
# (use the same manifest file that was originally applied)
kubectl delete -f <legacy-manifest>.yaml

# Step 2: install the Helm-managed release
helm install dra-driver-cpu oci://registry.k8s.io/dra-driver-cpu/charts/dra-driver-cpu -n kube-system
```

**Disruption:** Deleting the DaemonSet terminates the driver pods on all nodes simultaneously. During
the migration window, no new CPU allocations can be made and the shared-pool cpuset updates stop.
Existing workloads are not evicted and their CPUs should remain. Once the new DaemonSet is scheduled
and the driver pods are running, the driver should recover its state.
