# Troubleshooting & Diagnostics

The repository includes a diagnostic tool available as `dracpu gatherinfo` to collect node-local CPU topology and driver configuration information. The legacy `dracpu-gatherinfo` alias remains supported in versions 0.2.z and 0.3.z. This is helpful for debugging CPU allocation issues or validating that the host topology is discovered correctly.

## `dracpu gatherinfo` Overview

`dracpu gatherinfo` is a node-local diagnostic tool for collecting CPU information from the host where it runs. The command entrypoint is thin; the collection logic lives in `internal/gatherinfo` and writes a YAML report with a top-level `layoutVersion`.

This first iteration intentionally keeps the scope small:

- `cpuDetails`
- `driverConfig`
- `warnings`, when `--best-effort` permits incomplete collection or a fallback

It does not collect Kubernetes control-plane objects and it does not emit the experimental hierarchical topology view.

## Usage

```bash
./dracpu gatherinfo
```

By default collection requires a complete report. The tool writes a temporary
YAML file, prints the final path, and exits. Missing driver configuration or an
unusable configured overlay causes an error without a report.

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

To preserve host CPU diagnostics when the driver is unavailable or its configuration
cannot be reconstructed, opt into partial collection:

```bash
./dracpu gatherinfo --best-effort --stdout > node-a.yaml
```

`--best-effort` defaults to `false` and can also be used with file output.
CPU-collection and report-write failures remain fatal in either mode.

## Output Format

**NOTE** The v1 report can gain fields without changing `layoutVersion`; consumers should
allow unknown fields.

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
  forceImmediateSharedCPUReclaim: auto
```

The report records:

- which binary produced the data
- which report layout the consumer should expect through the top-level `layoutVersion`
- the flat CPU inventory from `pkg/cpuinfo`
- reconstructed driver-side settings for the same node, when available

`driverConfig` is reconstructed from defaults, the running driver's current
configuration file, and its explicit command-line flags, in that order. It is not
a snapshot of the driver's in-memory state. Collection ignores gatherinfo and
introspect processes when looking for the driver.

Without `--best-effort`, unavailable driver configuration or an unusable configured
overlay fails collection without writing a report. A successful report contains
`driverConfig` and uses the configured overlay, if any.

With `--best-effort`, unavailable driver configuration does not prevent host CPU
collection. The report omits `driverConfig` rather than substituting built-in
defaults. The public Go field remains a value; decoding a report without that
section leaves it at its zero value.

Best-effort collection uses plain host sysfs when configuration or overlay loading
is unavailable. The YAML `warnings` list records the failure and identifies this
fallback; warnings are also logged to stderr. This CPU view may differ from the
view of a driver using an overlay.

With `--best-effort`, a successful exit means CPU collection and report writing
succeeded, not that every section is available. Consumers requiring driver
configuration must check that `driverConfig` is present and inspect `warnings`.
CPU-collection or output failures still produce a nonzero exit in either mode.

## Integration With Bug Reports

1. Run `dracpu gatherinfo` on the affected node.
1. Attach the generated `.yaml` file.
1. Include relevant driver logs from the same node.

## Driver Startup Fails With No CPUs Discovered

If the driver exits at startup with an error such as `no CPUs discovered in the topology, but sysfs reports online CPUs`, the kernel reports online CPUs, but the driver skipped every one of them because their topology data in sysfs is incomplete. The driver stops before registering, instead of running with no devices to publish.

The driver logs `skipping CPU due to incomplete topology` with the reason for each skipped CPU. The known causes, for a CPU under `/sys/devices/system/cpu/cpu<N>/`, are:

- `topology/physical_package_id` or `topology/core_id` is missing, unreadable, or not a non-negative integer. For example, `-1` is rejected; an empty file or text such as `unknown` cannot be parsed. `0` is a valid ID.
- There is no `node<M>` entry, so the CPU has no NUMA node. This happens when the container-visible sysfs does not expose NUMA topology, e.g. Docker Desktop for macOS.
- The `cache/` directory is missing or unreadable, or an L3 cache entry has no readable `shared_cpu_list`.

This error depends on the topology exposed to the driver, not the CPU architecture alone:

- **Docker Desktop for macOS (including Apple Silicon):** the driver runs inside a Linux VM. Its container-visible sysfs may lack the NUMA entries needed for discovery, so this is an environment where the error can occur. The [sysfs overlay example](../../hack/examples/sysfs-overlay/README.md) supplies a synthetic topology for local testing; it does not describe the Mac's physical topology.
- **Bare-metal Linux on x86_64:** this error is not expected when sysfs exposes readable, non-negative socket and core IDs, NUMA node entries, and the cache data required by discovery. If it occurs, inspect the per-CPU skip reasons and the sysfs view inside the driver container.
- **Linux on ARM/ARM64:** ARM alone does not imply this error. The same topology requirements apply, so incomplete kernel or VM topology can trigger it, while a complete sysfs view should not. A missing L3 cache `id` file alone does not cause this error: discovery falls back to the lowest shared CPU ID (or the CPU's own ID if the shared set is empty).

The startup check only reports this error when sysfs lists online CPUs and discovery finds none. If sysfs also reports no online CPUs, this check does not reject startup.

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
