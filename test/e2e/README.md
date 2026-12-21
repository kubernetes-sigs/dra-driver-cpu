# E2E test suite

The E2E tests want to manage the CPU allocation on the tested nodes.
The CPU allocation state is ultimately shared node state. Thus, the test should run serially
because it's simpler to ensure correctness and reliable runs (avoid flakes).

## extending the E2E test suite

While considering extending the testsuite, adding tests, cases or sub-suites, please consider the following:

- The E2E tests are the closest, often identical, representation of user flows. The E2E test do have a very important
  signal and value, but they also are the costliest of the tests. To run them, we need to setup a full cluster.
  In general, prefer adding unit or integration tests, because they are cheaper, so they can run faster and more often.
- Related to the previous point, is very unlikely that a "right number" of E2E tests even exists.
  The project need to evaluate on a case-by-case manner, and the "right number" of E2E test may change over time.
- The single most important characteristic of a E2E test is its signal. Good E2E test should
  1. represent a real user flow and
  1. do it so reliably.
     Flakes should be avoided and actively mitigated. The experience strongly suggests that is better to have a small
     set of representative, high value, highly reliably tests than a larger set of flakier tests.

### adding or enhancing e2e tests

When changing the e2e suite codebase, make sure to use a `Fixture` object the e2e utility packages provide.

```golang
import (
    //...
	"github.com/kubernetes-sigs/dra-driver-cpu/test/pkg/fixture"
    //...
)

var _ = ginkgo.Describe("Your suite", ..., func() {
	var (
		rootFxt *fixture.Fixture
	)

	ginkgo.BeforeEach(func(ctx context.Context) {
        //...
		rootFxt, err = fixture.New(ginkgo.GinkgoLogr)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "cannot create root fixture: %v", err)
        //...
    })

//...
```

The fixture object will transparently provide:

- a `logr.Logger` you can use for debug information; prefer `ginkgo.By` to document test steps
- a `kubernetes.Interface` client enhanced to address the testsuite needs (e.g. object labelling)
  you can use to manipulate kubernetes objects.

### helpers and packages

Some packages are only relevant for e2e tests. This is why they reside in `test/pkg`.
For example, some tests may need to do cluster operation (e.g. pods proxy or port forwarding,
create workload pods) the production code doesn't need.
Therefore, relevant packages are put in `test/`, to suggest their intended users and discourage
general usage.

The projects set a convention that `test/pkg/` is the most private hierarchy: only test code
should imports these packages. However, if relevant (rare!) test code can also import packages
in `internal/` or `pkg/`. The intended visibility chain is `test/pkg` -> `internal/` -> `pkg/`.

General test infrastructure should return errors and must not implicitly depend on Ginkgo
assertions or lifecycle management.
Explicit framework adapters and matchers are exceptions.

Test helpers are utilities we use only in tests, and are ginkgo aware.
Helpers are collected in `test/e2e/e2e_suite_test.go`. If the file grows too big, we will
re-evaluate options like add more holding files like `e2elib_test.go` (final name TBD), move
into `test/pkg`, extract matchers or else.

Test helpers can, and should, include expectations and declare themselves as `GinkgoHelper()`s.
They are essentially shared test code, not building blocks.

### writing specs

#### design the spec around a user flow

- Each spec should name and exercise one user-visible behavior. The name describes the outcome, not the internal helper it calls.
- Prefer adding a spec to an existing suite when it shares the setup and flow. Create a new `Describe` only for a distinct flow.
- Pin every workload the spec creates to the selected worker node, and check that the node supports the scenario before creating resources.
- When the outcome depends on the driver configuration (device mode, grouping, allocator, reserved or shared-only CPUs, node allocatable mapping), read the values from the deployed driver and use the effective values, including the defaults the driver applies to the fields the configuration file omits.
- Do not change the driver configuration inside a spec to make a scenario pass. Choose a deployment that supports the scenario or skip with the reason.

#### keep specs independent and clean up

- Every spec owns the resources it creates: take a fixture from `rootFxt.WithPrefix(...)`, call `Setup`, and register `Teardown` with `DeferCleanup`.
- Register `DeferCleanup` for anything shared, such as changes to the driver DaemonSet, so a failure still restores it.
- Do not rely on another spec having run first. `BeforeAll` is for shared discovery and suite-level infrastructure, not for state a single spec owns.
- Use unique names or `GenerateName` for objects so an interrupted run does not collide with the next one. The fixture labels its resources with `app.kubernetes.io/managed-by=dra-driver-cpu-e2e`.
- Assert exact CPU placement only when nothing else can change the idle CPU pool, and say in a comment why the pool is unchanged. The e2e suite is `Serial` because CPU allocation is shared node state; keep it that way.

#### wait for state with polling

- Give every `Eventually` and `Consistently` an explicit timeout and polling interval:
  `Eventually(...).WithTimeout(...).WithPolling(...).Should(...)`.
- Do not wait with `time.Sleep`. Poll the condition. For a negative check use `Consistently`, and make the window long enough for the unwanted state to show up.
- Read state inside a polling block with a helper that returns an error, and check that error with the `gomega.Gomega` instance the block receives:

  ```go
  gomega.Eventually(func(g gomega.Gomega) {
      got, err := readCurrentCPUSet(ctx, cs, pod, containerName)
      g.Expect(err).ToNot(gomega.HaveOccurred())
      g.Expect(got).To(cpusetmatchers.Equal(want))
  }).WithTimeout(timeout).WithPolling(interval).Should(gomega.Succeed(),
      "tester pod %s did not report CPUs %s", e2epod.Identify(pod), want.String())
  ```

  A transient read failure then fails only that attempt, not the spec. Fail-fast helpers like `getTesterCPUAllocation` belong outside polling blocks; use their error-returning counterparts, like `readTesterCPUAllocation` and `readCurrentCPUSet`, inside them. `currentCPUSetOf` wraps the latter for the pod's first container and can be passed directly to `Eventually` and `Consistently`.
- Use the suite timeout and polling constants. Pick a different value only when the scenario needs it, such as a longer window for a node reboot.

#### assert with matchers and clear messages

- Assert from the outside in: read the current value and pass it to a matcher, for example `g.Expect(alloc.CPUAssigned).To(cpusetmatchers.Equal(want))`. Use an existing matcher from `test/matchers`; when the same check repeats, add a custom matcher instead of copying inline comparison logic.
- Failure messages must identify the object and the state: use `e2epod.Identify(pod)`, the node name, and expected versus actual values. Do not report only that two values differ.
- When the driver restarts in a spec, its counters reset. Compare metric counters relative to a baseline taken after the restart, and wait for the driver and its metrics endpoint to be ready before making negative assertions.
- Check both the intended outcome and the absence of unintended effects, for example that no prepare or unprepare errors were recorded when the scenario expects none.

#### make fault injection explicit

- In a fault-injection spec, check that the fault happened before checking the outcome, for example that the kubelet invocation ID changed or that a container ID stayed the same as expected.
- Destructive specs are opt-in. Gate them behind an explicit environment variable, label them, and document the assumptions they rely on, such as `DRACPU_E2E_NODE_FAULT` requiring a docker-compatible CLI and node images with systemd. When the user opted in but the platform is unsupported, fail with an actionable message instead of skipping.
- Restore shared state in `DeferCleanup` even when the spec fails.

#### log and document steps

- Use `ginkgo.By` or `stepf` to mark phases so a failure says where it happened. Log setup and observed values with `fxt.Log` (node, pod, configuration, expected set).
- Keep logs useful on success as well as failure; do not dump large raw payloads unless an environment variable enables it.

## configure using environment variables

The following environment variable allow to change the behavior of the e2e tests.
However, some Makefile targets also behave differently depending on the value of some variables;
this applies to Makefile targets which are meant to simplify or implement testing/CI flows.
In general, it is safe to assume that makefile targets beginning with `ci-` or `test-e2e-`
honor these settings, where applicable.

- `DRACPU_E2E_VERBOSE`: (optional) if set (any nonempty value; if unsure, use `1`),
  *the Makefile* will emit extra debug messages while executing targets.
  Please use the go logging configuration for the e2e tests proper.
  There's no support for verbosity levels.

- `DRACPU_E2E_LABEL_FILTER`: (optional) a [Ginkgo label-filter expression](https://onsi.github.io/ginkgo/#spec-labels)
  used by the Makefile `test-e2e` target to select which specs to run. For example,
  set it to `metrics` to run only metrics specs, or `!negative` to exclude specs
  labeled `negative`.

- `DRACPU_E2E_TEST_IMAGE`: (mandatory) the full pullSpec of the test image the suite should
  use as container image to run test containers. The default CI configuration sets this
  value automatically.

- `DRACPU_E2E_TARGET_NODE`: (optional) the CPU-related tests don't need any specific node.
  If this variable is set, it should be the `hostname` of a valid worker node in
  the cluster against which the tests run.
  If it is not set, the suit will pick a random node among the workers.

- `DRACPU_E2E_RESERVED_CPUS`: (optional) if set, it is meant to mirror the driver `reservedCPUs`
  setting. The value must be a linux cpuset string. The tests will ensure no containers
  consume these CPUs.
  NOTE: the Makefile defaults to "0" if not set, because a nonempty value is needed internally.
  NOTE: at the moment is not easy to autodetect this setting from the driver configuration.
  Future version may autodetect it.

- `DRACPU_E2E_CPU_DEVICE_MODE`: (optional): If set, change the behavior of the tests to assume
  the driver is configured with the corresponding device mode. Is meant to mirror the driver
  `cpuDeviceMode` setting.
  NOTE: the Makefile defaults to "grouped" if not set, because a nonempty value is needed internally.
  NOTE: Likewise the e2e tests, the Makefile also behaves differently depending on this setting.
  It is recommended to set it before to run targets like `make ci-manifests`.

- `DRACPU_E2E_ALLOCATOR`: (optional): If set, change the behavior of the tests to assume
  the driver is configured with the corresponding allocator. Is meant to enable external allocator testing
  and/or machine mode testing.
  NOTE: the Makefile defaults to "cpumanager" if not set, because a nonempty value is needed internally.

- `DRACPU_E2E_SHARED_ONLY_CPUS`: (optional, default empty): *the Makefile* `ci-kind-setup`
  target deploys the driver with `driverConfig.sharedOnlyCPUs` set to this value. The tests
  read the value back from the driver configuration, so this variable only affects the deployment.

- `DRACPU_E2E_NODE_ALLOCATABLE_MAPPING`: (optional, default `false`): when `true`, *the Makefile*
  `ci-kind-setup` target deploys the driver with the
  `driverConfig.publishNodeAllocatableResourceMapping: true` option; any other value
  deploys without it. The cluster must have the `DRANodeAllocatableResources` feature
  gate; the stock kind configs enable it (they require a 1.37+ node image, which is the
  Makefile default).

- `DRACPU_E2E_FORCE_IMMEDIATE_SHARED_CPU_RECLAIM`: (optional, default `disabled`): when `enabled`, *the
  Makefile* `ci-kind-setup` target deploys the driver with the
  `driverConfig.forceImmediateSharedCPUReclaim: enabled` option. The tests read the option back from
  the driver ConfigMap and expect running shared pods to be widened when a claim is released
  instead of keeping their last cpuset. When the option is `auto`, the tests apply the
  driver's runtime allowlist to the node's reported container runtime. Only set `enabled` with a runtime that includes
  [containerd/nri#301](https://github.com/containerd/nri/pull/301); the stock
  `kindest/node:v1.37.0` image ships containerd v2.3.4, which does not.

- `DRACPU_E2E_DUMP_RAW_LOGS`: (optional): if set to any value which is true-ish (e.g. `1`, `true`...)
  makes the tests which verify the contextual logging integrity dump the full raw captured logs
  before to run any actual test. Useful for troubleshooting and test fixing/tuning.
  NOTE: setting this value will make the test output significantly larger.

- `DRACPU_E2E_DAEMONSET_NAMESPACE`: (optional, default `kube-system`): the namespace where the
  dra-driver-cpu DaemonSet and its pods are deployed. Override this when the driver is installed
  in a namespace other than `kube-system`.

- `DRACPU_E2E_FIXTURE_NAMESPACE`: (optional): if set, the test fixtures use this value as the
  namespace name instead of generating random names. If the namespace already exists it is
  reused and teardown will not delete the namespace itself, but will still clean up all
  resources inside it (pods, resource claims, resource claim templates) so that specs do
  not pollute each other; if it does not exist, the fixture creates it and teardown deletes
  it normally. This is useful in more complex CI systems where the test namespace must be
  known in advance or created externally before the tests run.
  Suite-created pods, resource claims, and resource claim templates are labeled
  `app.kubernetes.io/managed-by=dra-driver-cpu-e2e` so they can be identified as resources
  created during the test.

- `DRACPU_E2E_NODE_FAULT`: (optional, default unset): set it to a true value to opt in to
  the node fault injection specs. They reboot a worker node and restart its kubelet, so they
  skip themselves otherwise.

- `DRACPU_E2E_NODE_RUNTIME`: (optional, default `docker`): the docker-compatible container
  runtime CLI the node fault injection specs use to restart a node or its kubelet.

## node fault injection

> **Warning:** these specs reboot a worker node and restart its kubelet, so they are opt-in:
> they skip themselves unless `DRACPU_E2E_NODE_FAULT=true` is set. Run them only against a
> cluster you can throw away.

The specs labeled `node-fault` cover the reboot and reprepare behavior of the driver:

- a node reboot must make the driver prepare the claim again and bring the container back with
  the same number of CPUs, without recording prepare or unprepare errors;
- a kubelet-only restart must *not* trigger a second prepare, because the kubelet keeps the
  claim's devices and CDI IDs in its DRA manager state;
- a driver-only restart must leave the containers untouched and keep the same allocation
  without a second prepare;
- deleting and recreating a pod bound to the same claim must release and re-acquire the CPUs;
  when the idle CPU pool is unchanged, the same CPUs are normally selected again, while
  grouped mode does not generally guarantee exact CPU reuse.

The kubelet API does not expose these faults, so the specs inject them by acting on the
container which backs the node, using the container runtime CLI configured through
`DRACPU_E2E_NODE_RUNTIME`. This only supports the kind setup: a docker-compatible CLI on the
test host, and node images which run systemd, because the kubelet is restarted through
systemd. Every node is a container running on the same host as the test binary and named
after the node. When `DRACPU_E2E_NODE_FAULT` is set but the CLI is missing, is not
docker-compatible, no container is named after the node, or the node does not run systemd,
the specs fail instead of skipping: opting in asserts that the platform supports fault
injection.

A "reboot" here is a restart of that container, so the kernel boot ID the driver records in
its checkpoint does not change and the driver restores the state it checkpointed before the
fault. The specs therefore do not cover the previous-boot path described in the
[persistence design notes](../../docs/dev/persistence.md); exercising that one needs a real
host reboot.

Because a node reboot restarts the driver process, its counters start from zero again, so the
specs reason about the counters relatively rather than in absolute terms.

The driver behavior these specs pin down is described for users in
[how-it-works](../../docs/user/how-it-works.md#surviving-node-reboots-restarts-and-pod-recreation).

The suite waits on real cluster operations, so `make test-e2e` passes an explicit
`-timeout` (`DRACPU_E2E_TIMEOUT`, default `15m`). Running the suite with a direct `go test`
call needs the same, otherwise a stuck wait ends in the 10m default timeout panic instead of
a readable failure.

## how to run

The simplest way is from your terminal:

```bash
make test-e2e-kind
```

This creates a kind cluster from scratch, deploys the driver, and runs the full suite.
To run only specs labeled `metrics`, use:

```bash
DRACPU_E2E_LABEL_FILTER=metrics make test-e2e-kind
```

To run all specs except those labeled `negative` against an existing configured cluster:

```bash
DRACPU_E2E_LABEL_FILTER='!negative' make test-e2e
```

To run against an existing cluster with the driver already deployed:

```bash
make test-e2e
```

Note: `make test-e2e` does not build or load the test image; it only runs the Go e2e suite.
The `make test-e2e-kind` target builds and loads the image
automatically into a kind cluster, but for an arbitrary cluster the default `IMAGE_TEST` value
points at the local CI image name and will not be pullable. Either make sure the
test image is available to the cluster, or override the image explicitly:

```bash
DRACPU_E2E_TEST_IMAGE=<image> make test-e2e
```

### troubleshooting

- **Kubelet fails with `unknown service runtime.v1.RuntimeService`**

  The real error is in the containerd logs: `failed to create fsnotify watcher: too many open files`.
  The host's `fs.inotify.max_user_instances` (default 128) is exhausted.

  Fix: `sudo sysctl fs.inotify.max_user_instances=1024`, then recreate the cluster.

- **`kind load docker-image` fails with `no unpack platforms defined`**

  Happens with fuse-overlayfs storage driver and kind < v0.32.0
  ([kind#3945](https://github.com/kubernetes-sigs/kind/issues/3945).

  Fix: upgrade kind and rebuild the node image:

  ```bash
  go install sigs.k8s.io/kind@v0.32.0
  docker rmi kindest/node:<version>
  ```

- **Pods fail with `openat2 .../cpuset.cpus: no such file or directory`**

  When running kind with rootless Docker, the `cpuset` cgroup controller is not
  delegated to user sessions by default. The NRI hook sets `cpuset.cpus` on every
  container, so all pods (including CoreDNS) crash on startup.

  Verify by checking inside a kind node:

  ```bash
  docker exec <kind-node> cat /sys/fs/cgroup/cgroup.controllers
  # If "cpuset" is missing from the output, this is the issue.
  ```

  Fix:

  ```bash
  sudo mkdir -p /etc/systemd/system/user@.service.d
  sudo tee /etc/systemd/system/user@.service.d/delegate-cpuset.conf <<EOF
  [Service]
  Delegate=cpuset cpu io memory pids
  EOF
  sudo systemctl daemon-reload
  ```

  Then recreate the kind cluster.
