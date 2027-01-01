# Handling configuration

Configuration files are an API between the driver and processors, like humans
or agents, which need to produce working configuration of the driver or interpret it,
often to mutate it.

The configuration file is a public API. We expect and encourage external actors
to consume it. Therefore we must guarantee a contract on par to the kubernetes
ecosystem standard.

We borrow the model from the core kubernetes, with a much leaner machinery because
of the current much lesser needs of the project.
We have a versioned, public API which is what external users consume, and an internal
reference unversioned API which is what the driver itself consumes.
Each supported public API converts directly to the internal format.
For external output, the intended design is to convert back to the latest supported
public version.

The conversion process follows a hub-and-spoke-like model, also documented in the
[kubebuilder book](https://book.kubebuilder.io/multiversion-tutorial/conversion-concepts).
Note, again, that what matters here is the mental model, not the machinery.
We don't chain conversions through other public versions.
For example, if at a given time the driver supports `v1beta1`, `v1beta2` and its internal
version `internal`, the intended conversion flow would be

```
v1beta1 <=> internal
v1beta2 <=> internal
```

and **not**

```
v1beta1 <=> v1beta2 <=> internal
```

The internal version may only partially overlap with the versioned APIs' fields,
as we add and possibly remove or reorganize fields as the versioned APIs evolve.
IOW, we don't expect nor require the internal version to be a field-by-field superset
of all the supported versioned APIs. It must still represent the behavior of every
supported version. Conversions must not silently discard settings that affect that
behavior. Any future reverse conversion must preserve the configuration's meaning
in its target version or report that the configuration cannot be represented.

## Adding configuration tunables

The configurable behavior of the DRA CPU driver can be changed using two approaches:

- command line flags (minimal set, major behavior-mutating knobs)
- configuration files (preferred set, behavioral tuning)

The preferred way to add or extend the configurable behavior is through the
configuration file. The reasons why we prefer this approach are:

- user friendliness: adding options quickly makes the command line long and awkward
- auditable, reviewable artifact: the configuration file can be versioned, compared
  and verified more easily
- extensibility: it's usually easier to process configuration files with programs
  than command line options
- configuration files are easier to version and evolve compatibly than command
  line flags.

Configuration values are applied incrementally:

- the driver has compiled in defaults
- the defaults are overridden by the configuration file, resulting in a merged configuration
- the explicitly set command line flags override the merged configuration, resulting in the
  final configuration which will be used.

**NOTE**: only flags that are actually passed on the command line take precedence; the unset
flags inherit the prior value from the previous incremental layer (or the default).

The current configuration-file first approach has a pretty large consensus, and there is no
obvious reason to change again in the foreseeable future, but is not written in stone;
we may revisit this stance in the future should the circumstances change.

Adding command line options is however **NOT** prohibited, but should be approached
with a healthy dose of skepticism.

If you are trying to add configurable behavior to the driver, a few questions can
help your decision making process:

- does the behavior need to be configured at all? Can we just change the defaults?
- is the option more like a feature flag or feature gate or something users may genuinely
  decide to flip depending on their setup? Capabilities gated by a Kubernetes cluster feature
  gate belong in `api/driverconfig/<version>` and `driverConfig.featureGates`. Keep a gate's default
  `false` until the minimum supported Kubernetes version enables it by default.
- some tunables are needed because of the nature of the driver, which wants to run
  as containerized process as main delivery vehicle. If your option fits in this category,
  you may need no driver option at all, but a new helm chart value or a manifest change.
- is your option a tunable knob of the current operational mode? if so it belongs
  in the configuration file.
- is your option an operational-mode switch - a flag that changes what the driver does
  rather than tune the running driver? if so, a command line flag is likely warranted.

If we need to add operational modes, we express them as subcommands (e.g.
`dracpu introspect metrics` instead of `dracpu --show-metrics`), using a lightweight
stdlib-based dispatch internal package rather than a full CLI framework
(see [#234](https://github.com/kubernetes-sigs/dra-driver-cpu/issues/234),
[#131](https://github.com/kubernetes-sigs/dra-driver-cpu/pull/131)).
An internal lightweight package serves our current and foreseeable future needs well.
We don't have yet the need for a much heavier package like `cobra`.

As a concrete example: we briefly introduced the `--show-metrics` command line flag.
But this was quickly determined as operational-mode switch - it prints
metadata and exits instead of running the driver. Exposing it in the configuration file
led to a silent failure: the value was loaded and logged, but the print-and-exit handler
ran before the configuration file was read, so the setting was silently inert on the Helm path
(see [#234](https://github.com/kubernetes-sigs/dra-driver-cpu/issues/234)).

Please make sure to document your rationale (no need to write an essay: a few clear sentences
are perfectly fine) in your issue/PR so we can evaluate and converge towards the best shape.

## Handling multiple configuration versions

See the [backward compatibility policy](../user/upgrade.md#backward-compatibility-policy)
for the project-wide promise.

### Concepts

The main versioned configuration source are the configuration files.
The command line flags remain **unversioned**, and their backward compatibility
is best effort. We are (0.3.0 at time of writing) aggressively phasing out all the
command line tunables, which mitigates the compatibility concerns.

The runtime code consumes only the internal configuration and does not branch on
the input versions. Keep version-specific behavior in defaults and conversions.
Runtime types, enums, and conversions belong in `internal/driverconfig`. Public
types, enums, defaults, and validation belong in `api/driverconfig/<version>`.

**NOTE** it's likely and common to have types or enums in the internal API
which map 1:1 on the external API. It's expected. Keep the types independent
and uncoupled; a trivial mapping is a feature, not a bug.

Runtime packages use the internal enums; external consumers use the versioned enums.
Configuration validation must not depend on runtime implementation packages.
The internal configuration should never be exposed directly to external consumers,
because there is not any stability promise, not even across Z version.

### Loading configuration

We keep the model on which each configuration source is an overlay over the
previous settings.
This will make configlet support very easy to add later on and costs little
extra complexity. Configlet support will be added in a future version.

The basic load flow for _configuration_ files will look like this:

1. Identify the version and strictly decode its public schema. IOW, we will not try
   each decoder till one succeeds (compare to how kubelet state files are managed).
1. Validate the supplied versioned fields and convert them into the internal
   configuration, preserving earlier values for omitted fields.

Version-specific defaults and omission semantics belong to their schema version,
not to core runtime code. The backward compatibility promise extends also to the
_meaning_ of the settings and to supplied and omitted fields; accepting an old file
is insufficient if its behavior changes silently. When version-specific defaults
are needed, distinguish initialization from later overlays: applying a full set of
defaults to every overlay would reset earlier explicit settings.

The internal `Default()` helper initializes the runtime internal configuration.
It is legit, but not required nor a design constraint, to initialize from
the most recent supported versioned API.

From 10k meter, the complete load flow is:

1. Initialize defaults through the internal helper.
1. Apply configuration files as described above.
1. Apply explicitly supplied command line flags. Unset flags do not contribute values.
1. Finalize the resolved config, performing mechanical cleanups
1. Validate the finalized and resolved config.

`Finalize` is meant to do mechanical consistency fixes, and it does not validate the
effective configuration; this is delegated to the final internal `Validate`.

The current flow is provisional (and internal anyway). We will re-evaluate later
if to make sure each layer is validated, which is heavier but catches issues earlier,
and if we want to keep Finalize() or if we will merge in a layer's Apply().

Decoding must reject unknown fields, duplicate keys, and incorrect key casing.
Define omission, explicit zero or empty values, and `null` deliberately; use pointer
fields where presence affects semantics. Versionless files always mean legacy
`v1alpha1`, never the latest schema. New formats require an explicit `apiVersion`.
Note the assumption about missing schemas is only limited to `v1alpha1` and will
be dropped once `v1alpha1` support is phased out.

For `featureGates`, unknown or miscased gate names are rejected. A `null` gate value is read as
`false`, and a top-level `featureGates: null` is treated as omitted; the Helm schema rejects both.
Entries merge per key across overlays.

### Version skew

We support the current schema and **the preceding schema**, ordered by
introduction, independently of driver releases. For example, adding `v1alpha2`
retains `v1alpha1`; adding `v1alpha3` will cause `v1alpha1` to be retired.

Schemas are added on their own lifecycle on a per-need basis and these are *not*
tied to the release process: a new version may or may not introduce new schemas,
and in the long run we expect the schemas to stabilize and change less often,
if at all.

Unsupported versions fail startup with the supported versions and migration
guidance. The driver will **not** automatically convert, edit or mutate
configuration files;
we reserve the options to add conversion helpers in separate binaries.

While a schema is supported, the runtime must retain the behavior
necessary to honor it.

Helm validation must derive from the public schemas and accept every supported
version. Rendering and deprecated argument folding must respect the selected
schema, without silently changing its version. New examples and generated files
must carry an explicit version. Document migration steps and chart/image
compatibility, including rollback: an older binary generally cannot read a newer
schema, so retain a mutually supported format until deliberately migrating.

### Adding a public configuration API version

Short and non-exhaustive checklist about adding a new versioned configuration API:

1. Make sure there's consensus about why a new version is needed and document
   its compatibility contract and reasons for breaking changes. E.g. do we need to
   drop fields? Do we need to reorganize the existing fields using nested structs?
1. Create a new `api/driverconfig/<version>/`, using the prior most recent version
   as the starting point for public types, decoding, defaults, validation, and schema
   generation. Keep the preceding version's contract intact.
   Likewise, don't mutate the older version(s).
1. Add `internal/driverconfig/convert_<version>.go` to convert directly into
   `internal/driverconfig.Config`, preserving overlay semantics. Extend the internal
   model only where needed to represent supported behavior; do not add version
   switches to runtime packages.
1. Update default initialization for the new version without changing the behavior
   of omitted fields in older supported versions. Do not apply a full set of
   defaults to each overlay.
1. Add explicit version dispatch in `internal/driverconfig/cfgfile.go` and update
   unsupported-version errors.
1. Extend `tools/gen-driverconfig-schema` and Helm validation to cover every
   supported version. Update rendering and deprecated argument folding for the
   selected schema. Regenerate with `make helm-schema` and, if chart documentation
   changes, `make helm-docs`; do not edit generated files.
1. Tests suggestions: table-driven tests for decoding, conversion, defaults,
   and overlays across supported versions, including omitted, zero, empty, and
   `null` values. Again the prior most recent version should be a good starting point.
   Make sure to test version dispatch, unsupported versions, and Helm validation/rendering.
1. Update user configuration and upgrade docs, using most recent version for examples.
1. Rotate out the oldest supported version if the number of active versions exceeds
   the current policy (e.g. we don't keep an indefinite amount of versioned APIs live).
   See [Version skew](#version-skew) for details.

### Versioned multi-state fields

Like kubernetes' versioned configuration API, the public configuration
uses named string enums for multi-state settings. This is because the versioned
API is expected to be used mostly in text files.
For example, in `api/driverconfig/v1alpha1.Config`, `ForceImmediateSharedCPUReclaim`
is a pointer to `SharedCPUReclaimPolicy`, accepting `auto`, `enabled`, or `disabled`.
Omission and `null` preserve earlier overlay values; explicit `auto` resets an
earlier override to runtime detection.

### Unversioned multi-state fields

The unversioned internal API follows the same principles of the versioned APIs,
and uses enums for the multi-state settings. Note that unlike versioned APIs,
the enums may use the most appropriate type (e.g. int) and not always strings.
