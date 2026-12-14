# Metrics

The driver exposes Prometheus metrics on the existing HTTP `/metrics` endpoint served by `--bind-address` (default `:8080`).

> [!NOTE]
> Driver custom metrics are ALPHA. They are useful for early observability, but metric names, labels, buckets, and semantics may change in future releases.

Custom driver metrics can also be listed programmatically without starting the driver:

```bash
dracpu introspect metrics
```

The command prints JSON metadata for custom `dra_cpu_*` metrics only. It does not include default Go runtime, process, or Prometheus client metrics.

| Metric                                          | Type      | Labels                          | Description                                                                                                                                                                                                                 |
| ----------------------------------------------- | --------- | ------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `dra_cpu_allocated_cpus`                        | Gauge     | none                            | CPUs currently allocated to prepared resource claims.                                                                                                                                                                       |
| `dra_cpu_available_cpus`                        | Gauge     | none                            | CPUs still available for allocation after reserved, shared-only and active claim CPUs are excluded.                                                                                                                         |
| `dra_cpu_reserved_cpus`                         | Gauge     | none                            | CPUs listed in `reservedCPUs`. CPUs listed only in `sharedOnlyCPUs` are not counted.                                                                                                                                        |
| `dra_cpu_resource_claims_active`                | Gauge     | none                            | Resource claims currently recorded as active by the allocation store.                                                                                                                                                       |
| `dra_cpu_prepare_claims_total`                  | Counter   | `result`                        | Per-claim `PrepareResourceClaims` results. `result` is `success`, `error`, or `unknown`.                                                                                                                                    |
| `dra_cpu_unprepare_claims_total`                | Counter   | `result`                        | Per-claim `UnprepareResourceClaims` results. `result` is `success`, `error`, or `unknown`.                                                                                                                                  |
| `dra_cpu_prepare_claim_duration_seconds`        | Histogram | none                            | Per-claim prepare latency in seconds.                                                                                                                                                                                       |
| `dra_cpu_unprepare_claim_duration_seconds`      | Histogram | none                            | Per-claim unprepare latency in seconds.                                                                                                                                                                                     |
| `dra_cpu_claim_allocated_cpus`                  | Histogram | none                            | CPUs allocated for each newly successful claim allocation.                                                                                                                                                                  |
| `dra_cpu_nri_synchronize_duration_seconds`      | Histogram | `result`                        | Duration of the NRI `Synchronize` callback in seconds. `result` is `success` or `error`.                                                                                                                                    |
| `dra_cpu_nri_create_container_duration_seconds` | Histogram | `result`, `cpu_allocation_mode` | Duration of the NRI `CreateContainer` callback in seconds. `result` is `success` or `error`; `cpu_allocation_mode` is `shared` or `exclusive`.                                                                              |
| `dra_cpu_nri_stop_container_duration_seconds`   | Histogram | `result`, `cpu_allocation_mode` | Duration of the NRI `StopContainer` callback in seconds. `result` is `success` or `error`; `cpu_allocation_mode` is `shared` or `exclusive`.                                                                                |
| `dra_cpu_nri_remove_container_duration_seconds` | Histogram | `result`, `cpu_allocation_mode` | Duration of the NRI `RemoveContainer` callback in seconds. `result` is `success` or `error`; `cpu_allocation_mode` is `shared` or `exclusive`.                                                                              |
| `dra_cpu_checkpoint_write_duration_seconds`     | Histogram | `result`                        | Duration of allocation state checkpoint writes in seconds, including the serialization and the file write; the wait for the manager mutex is excluded.                                                                      |
| `dra_cpu_checkpoint_serialize_duration_seconds` | Histogram | `result`                        | Duration of the allocation state checkpoint serialization in seconds, the encoding part of a checkpoint write.                                                                                                              |
| `dra_cpu_checkpoint_store_duration_seconds`     | Histogram | `result`                        | Duration of allocation state store operations in seconds, from the boot ID check to the completed checkpoint write.                                                                                                         |
| `dra_cpu_checkpoint_loads_total`                | Counter   | `result`                        | Allocation state checkpoint loads. `result` is `success`, `error`, or `unknown`. A missing checkpoint and a checkpoint from a previous boot are not counted; a present checkpoint that fails to read is counted as `error`. |
| `dra_cpu_checkpoint_load_duration_seconds`      | Gauge     | none                            | Duration of the last allocation state checkpoint load in seconds. The gauge keeps its default when no load is counted. The driver loads at most once per process, so a histogram would hold a single sample.                |

Note about `dra_cpu_nri_remove_container_duration_seconds`: due to how the driver is implemented and how it uses the NRI APIs, this metric reports
cases on which the hook recovered an internal faulty state. The cleanup action should be carried at the `StopContainer` stage and the real work
should be reflected in `dra_cpu_nri_stop_container_duration_seconds`.
Note this is a current implementation detail which leaks in the metrics, and it is subject to change in the next releases.

The custom metrics intentionally avoid labels for namespace, pod, claim, device, node, socket, NUMA node, group mode, and error reason. Those labels would either be
high-cardinality or need more API design before becoming part of the driver's metric surface. Node identity should come from scrape target labels.

The NRI callback histograms use bucket boundaries tailored to the NRI plugin request timeout.
This serves both performance and reliability concerns, because the runtime close the plugin connection if a callback does not return within the configured
request timeout (2 seconds by default).
