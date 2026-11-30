# CRI-O E2E

This lane runs the E2E suite against kind nodes that use CRI-O instead of
containerd. It reuses `hack/ci/prow.sh`, `make ci-kind-setup`, and
`make test-e2e` end to end; only the parts that are CRI-O specific live in this
directory.

## What differs from the containerd lane

All of it is selected by `KIND_NODE_RUNTIME=crio`:

- **Node image**: `build-node.sh` layers CRI-O onto the official kind node image
  (`CRIO_BASE_NODE_IMAGE`, pinned by digest) and imports kind's preloaded images
  into CRI-O's containers/storage. Kubernetes and CRI-O are not compiled.
- **Cluster config**: `kind-patch.yaml` is appended to `hack/ci/kind-ci.yaml`, so
  only the CRI socket differs between the lanes.
- **Image loading**: `load-images.sh` uses Podman, because `kind load` populates
  containerd only.
- **Runtime config**: `crio.conf` pins the pause image kind preloads and selects
  kind's runc instead of the packaged crun. CDI and NRI use the CRI-O defaults.

When `KIND_NODE_RUNTIME=crio`, `hack/ci/prow.sh` refuses to run unless every
node reports `cri-o://` and exposes `/var/run/nri/nri.sock`, and dumps kind,
driver, and CRI-O journal logs into `ARTIFACTS` on exit when `ARTIFACTS` is set.

## Versions

Set once in the `Makefile`: `KIND_K8S_VERSION`, `CRIO_BASE_NODE_IMAGE`,
`CRIO_MINOR` (derived from `KIND_K8S_VERSION`), and `CRIO_PACKAGE_VERSION`.
Bump `KIND_K8S_VERSION`, the node image digest, and the CRI-O package version
together. This lane does not establish compatibility with the oldest CRI-O
version mentioned in the user documentation.

## Coverage

With `DRACPU_E2E_LABEL_FILTER=runtime-conformance`, it runs the NRI
reconciliation spec: CDI-injected CPUs, cgroup cpuset and affinity agree; a
shared pod is kept off the exclusive CPUs; and both survive a driver and NRI
restart.

## Running locally

Requirements: rootful Docker on a Linux host whose sysfs exposes NUMA topology,
Go, kind (compatible with `KIND_K8S_VERSION`), and kubectl.

```bash
KIND_NODE_RUNTIME=crio DRACPU_E2E_LABEL_FILTER=runtime-conformance hack/ci/prow.sh
```

The node image is reused when its tag already exists locally; set
`CRIO_NODE_FORCE_BUILD=true` after editing the Dockerfile or `crio.conf`.
