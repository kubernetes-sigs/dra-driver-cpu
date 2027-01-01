# Troubleshooting & Diagnostics

The repository includes a diagnostic tool available as `dracpu gatherinfo` to collect node-local CPU topology and driver configuration information. The legacy `dracpu-gatherinfo` alias remains supported in versions 0.2.z and 0.3.z. This is helpful for debugging CPU allocation issues or validating that the host topology is discovered correctly.

## `dracpu gatherinfo` Overview

`dracpu gatherinfo` is a node-local diagnostic tool for collecting CPU information from the host where it runs. The command entrypoint is thin; the collection logic lives in `internal/gatherinfo` and writes a YAML report with a top-level `layoutVersion`.

This first iteration intentionally keeps the scope small:

- `cpuDetails`
- `driverConfig`

It does not collect Kubernetes control-plane objects and it does not emit the experimental hierarchical topology view.

## Usage

```bash
./dracpu gatherinfo
```

By default the tool writes a temporary YAML file, prints the final path, and exits.

To place the output under a specific directory:

```bash
./dracpu gatherinfo --output-dir=/var/log/dracpu-debug
```

In that case the tool writes one file per invocation under `/var/log/dracpu-debug`.

To stream the YAML report to standard output instead of creating a file:

```bash
./dracpu gatherinfo --stdout > node-a.yaml
```

`--stdout` is intended for remote collection flows such as `kubectl exec`. It cannot be combined with `--output-dir`.

## Output Format

Example file:

```yaml
---
toolVersion:
  goVersion: go1.26.0
  vcsRevision: abcdef1234567890
  vcsTime: "2026-05-29T03:00:00Z"
layoutVersion: v1
cpuDetails:
  topology:
    numCPUs: 16
    numCores: 8
    numUncoreCache: 1
    numSockets: 1
    numNUMANodes: 1
    smtEnabled: true
  cpus:
    - cpuID: 0
      coreID: 0
      socketID: 0
      clusterID: -1
      numaNodeID: 0
      numaNodeCPUSet: 0-15
      sibling: 8
      coreType: standard
      uncoreCacheID: 0
driverConfig:
  cpuDeviceMode: grouped
  groupBy: numanode
  bindAddress: :8080
  reservedCPUs: 0-3
```

The report records:

- which binary produced the data
- which report layout the consumer should expect through the top-level `layoutVersion`
- the flat CPU inventory from `pkg/cpuinfo`
- the effective driver-side settings for the same node

When the driver process is running in the same container, `driverConfig` is derived from the driver's actual command line and falls back to defaults only when that information is unavailable.

## Integration With Bug Reports

1. Run `dracpu gatherinfo` on the affected node.
1. Attach the generated `.yaml` file.
1. Include relevant driver logs from the same node.

## Driver Startup Fails With No CPUs Discovered

If the driver exits at startup with an error such as `no CPUs discovered in the topology, but sysfs reports online CPUs`, the kernel reports online CPUs, but the driver skipped every one of them because their topology data in sysfs is missing or invalid. The driver stops before registering, instead of running with no devices to publish.

### When To Expect This Error

This error is not expected in the deployments the driver targets:

- bare-metal Linux nodes, on amd64 or arm64
- amd64 or arm64 virtual machines whose virtual hardware closely mirrors real hardware, often with CPU passthrough

On these nodes sysfs exposes the complete CPU topology and discovery finds every online CPU. If the driver fails this way on such a node, treat it as a bug and [report it](#integration-with-bug-reports) with the driver logs.

The error is limited to a few specific environments where the sysfs view available to the driver is missing part of the topology:

- **Container runtimes inside a vendor-managed Linux VM**, such as Docker Desktop for macOS (including Apple Silicon). The container-visible sysfs may lack the NUMA node entries needed for discovery.
- **Virtual machines or kernels that expose a reduced or synthetic CPU topology**, for example without valid socket and core IDs or without cache information.
- **An incomplete sysfs overlay**, when `driverConfig.sysfsOverlay` is in use but does not supply every entry listed below.

The CPU architecture alone does not decide this; only the topology exposed through sysfs does.

The startup check only reports this error when sysfs lists online CPUs and discovery finds none. If sysfs also reports no online CPUs, this check does not reject startup.

### Known Causes

The driver logs `skipping CPU due to incomplete topology` with the reason for each skipped CPU. The known causes, for a CPU under `/sys/devices/system/cpu/cpu<N>/`, are:

- `topology/physical_package_id` or `topology/core_id` is missing, unreadable, or not a non-negative integer. For example, `-1` is rejected; an empty file or text such as `unknown` cannot be parsed. `0` is a valid ID.
- There is no `node<M>` entry, so the CPU has no NUMA node.
- The `cache/` directory is missing or unreadable, an L3 cache entry has no readable or parsable `shared_cpu_list`, or an existing L3 cache `id` file does not contain an integer.

A missing L3 cache `id` file alone does not cause this error: discovery falls back to the lowest shared CPU ID (or the CPU's own ID if the shared set is empty).

### What To Check

Inspect the host topology:

```bash
cat /sys/devices/system/cpu/online
ls /sys/devices/system/cpu/
ls /sys/devices/system/cpu/cpu0/ /sys/devices/system/cpu/cpu0/topology/
./dracpu gatherinfo --stdout
```

If a sysfs overlay is already in use, check that it supplies the missing entries. When the kernel or VM configuration cannot be changed, supply the missing topology data with `driverConfig.sysfsOverlay`; see the [sysfs overlay example](../../hack/examples/sysfs-overlay/README.md) for the file format and mounts.

## Collecting From a Cluster

The tool is node-local by design. To collect data from every node in a cluster, run it once per driver pod and save each YAML stream using the pod's node name.

Example:

```bash
namespace=kube-system  # the namespace the driver was installed into
selector='app.kubernetes.io/name=dra-driver-cpu'
outdir=./dracpu-gatherinfo

mkdir -p "${outdir}"

for pod in $(kubectl get pods -n "${namespace}" -l "${selector}" -o name); do
  node=$(kubectl get -n "${namespace}" "${pod}" -o jsonpath='{.spec.nodeName}')
  kubectl exec -n "${namespace}" "${pod}" -- /dracpu gatherinfo --stdout > "${outdir}/${node}.yaml"
done
```

If you want to keep multiple node reports in a single stream, concatenate them as YAML documents:

```bash
for pod in $(kubectl get pods -n "${namespace}" -l "${selector}" -o name); do
  kubectl exec -n "${namespace}" "${pod}" -- /dracpu gatherinfo --stdout >> all-nodes.yaml
done
```

Each invocation starts with `---`, so the combined file remains a valid multi-document YAML stream.
