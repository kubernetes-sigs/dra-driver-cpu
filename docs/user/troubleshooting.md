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
