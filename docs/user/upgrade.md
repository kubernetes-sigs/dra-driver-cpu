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

### Action required

#### Driver renamed

The driver name changes from `dra.cpu` to `cpu.kubernetes.io`, because the project does not own
the `dra.cpu` domain. No claim survives the upgrade, so delete the workloads that use CPU claims
before you upgrade, and create them again with the new names afterwards.

1. Delete the workloads that use CPU claims, with their `ResourceClaim` and
   `ResourceClaimTemplate` objects. Wait until the pods are gone.

1. Upgrade the chart:

   ```bash
   helm upgrade dra-driver-cpu oci://registry.k8s.io/dra-driver-cpu/charts/dra-driver-cpu --version 0.4.0 -n kube-system
   ```

   If you installed the rendered manifest instead, apply the new one, then run
   `kubectl delete deviceclass dra.cpu`. Then run `kubectl get resourceslices` and delete any
   `ResourceSlice` whose driver is still `dra.cpu`.

1. Create the claims and the workloads again with the new names:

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

If you skip step 1, the driver exits at startup on each node where 0.3.x left CDI spec files in
`/var/run/cdi`, and its log lists them. Roll back with `helm rollback dra-driver-cpu -n kube-system`,
delete the workloads, then upgrade again. Delete a listed file by hand only when no pod uses its
claim anymore; otherwise the driver starts and that pod loses its exclusive CPUs.

To roll back from 0.4.0 to 0.3.x, follow the same steps with the names reversed.

These names change too:

- `ResourceSlice` objects and device metadata show the driver's own attribute and capacity names
  without a domain, for example `socketID`.
- The NRI plugin registers as `00-cpu.kubernetes.io`.
- CDI devices are `cpu.kubernetes.io/cpu=<device>`, in `cpu.kubernetes.io-cpu_*.json` spec files.
- The kubelet registration socket is `<kubeletRootDir>/plugins_registry/cpu.kubernetes.io-reg.sock`,
  so a custom `kubeletRootDir` can be at most 63 bytes long instead of 73.

#### Removed command-line flags

`--cpu-device-mode`, `--group-by`, `--reserved-cpus`, `--hostname-override` and
`--sysfs-overlay` were removed. The driver now exits on startup when any of them is passed,
so manifests that set them directly will crashloop after the image upgrade.
Helm users are not affected as long as the chart and the image are upgraded together.

Move the values to the configuration file before upgrading:

- `--cpu-device-mode` → `cpuDeviceMode`
- `--group-by` → `groupBy`
- `--reserved-cpus` → `reservedCPUs`
- `--hostname-override` → the `NODE_NAME` environment variable
- `--sysfs-overlay` → `sysfsOverlay`

See [configuration](configuration.md#command-line-flags) for details.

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

### Early warning

Before the driver enters beta stage, a batch of **breaking** changes are planned.
The idea is to coalesce together all the known backward incompatible changes in release 0.4.0.
We advice users wishing to prepare early to track the linked issues.

Anticipated breaking or possibly breaking changes are:

- breaking: memory support (https://github.com/kubernetes-sigs/dra-driver-cpu/issues/36)
  reason: requires repo and artifact rename; requires configuration file changes.
- breaking: driver identity change (https://github.com/kubernetes-sigs/dra-driver-cpu/issues/327)
  done: see [Driver renamed](#driver-renamed).
- possibly breaking: configuration format change (https://github.com/kubernetes-sigs/dra-driver-cpu/issues/302)
  reason: configuration overhaul. Some combination of options may need fixing.
- possibly breaking: driver persistence (https://github.com/kubernetes-sigs/dra-driver-cpu/issues/258)
  reason: implementation dependent.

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
