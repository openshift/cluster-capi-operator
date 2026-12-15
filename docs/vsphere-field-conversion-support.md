# vSphere unsupported-field validation

The vSphere admission policy targets CAPV `v1beta1` `VSphereMachine` and
`VSphereMachineTemplate` resources in `openshift-cluster-api`. MachineTemplate
validations apply to `spec.template.spec`; Machine validations apply to `spec`.

The following settings have no supported Machine API conversion and are rejected
both by the deny policy and by Cluster API to Machine API conversion:

| Field | Accepted value |
| --- | --- |
| `nestedHV` | Omitted (explicit `true` and `false` are rejected) |
| `ftEncryptionMode` | Omitted or empty |
| `migrateEncryption` | Omitted or empty |
| `cryptoKeyID` | Omitted or empty |
| `cryptoProfile` | Omitted or empty |
| `storagePolicyName` | Omitted or empty |
| `hardwareVersion` | Omitted or empty |
| `pciDevices` | Omitted or empty list |

These virtualization and encryption fields already exist in CAPV `v1beta1`.
Conversion must not silently drop configured settings, including requirements for
encrypted vMotion. Omitted settings retain provider defaults; they do not enable
or disable encryption through Machine API conversion.

`storagePolicyName`, `hardwareVersion`, and `pciDevices` previously produced only
admission warnings despite failing conversion. They now deny admission so an
unsupported request fails before synchronization. Existing objects with these
values also fail conversion; they must use supported settings before migration.
The warning-only behavior for `network.devices[*].macAddr` is unchanged.

## Clone mode and network defaults

CAPV Machines and MachineTemplates must explicitly set `cloneMode` to `fullClone`
or `linkedClone` for new objects and spec changes. Omitted or empty CAPV clone
mode is rejected by conversion: CAPV can select linked cloning based on available
snapshots, whereas Machine API omission means full cloning. The converter does
not query vCenter. Admission permits UPDATEs with an unchanged spec, allowing
metadata/finalizer cleanup of existing objects that omit clone mode or contain
other unsupported fields. This exception applies to the entire unsupported-field
deny policy; CREATEs and spec-changing UPDATEs remain subject to every validation.
The Machine cleanup exemption also tolerates the v1beta1 `powerOffMode: hard`
default when the v1beta2 stored spec omits that field; other spec differences
still trigger validation. Warning-only validation is unchanged.

Omitted Machine API datacenters convert to CAPV's `"*"` default to avoid mirror
recreation caused solely by webhook defaulting. Explicit datacenters are preserved.

Failure domains use the `machine.openshift.io/zone` label when label-compatible.
Other names are preserved losslessly in the Machine API
`machine.openshift.io/vsphere-failure-domain` annotation and restored to Cluster
API `spec.failureDomain`. MachineSets use the same representation in template metadata.
If an existing immutable MachineSet selector references the zone label, its
historical label is retained to keep the selector valid. The annotation then
carries the authoritative failure domain instead, including an explicit empty
value when the domain is cleared. Annotation presence takes precedence over the
zone label; absence retains the legacy label fallback.

Existing ambiguous objects remain unsupported for conversion. Choose the intended
explicit mode before migration. Where CAPV webhooks permit an in-place spec repair,
this policy allows setting a supported mode; it does not bypass webhook immutability.
For immutable templates, create a new template with explicit mode and use the
supported rollout procedure. Retire old resources through normal authoritative-root
deletion; no finalizer bypass is required by this deny policy. Machine API
omission remains supported and converts to explicit CAPV `fullClone`.

Machine API conversion returns CAPV `powerOffMode: hard`. IPv4 DHCP is derived
from the absence of static addresses and IPAM pools. Focused round-trip tests
assert these defaults separately from explicit clone-mode preservation.
CAPV DHCP4 combined with static addresses or IPAM pools is rejected because
Machine API cannot preserve that DHCP setting. A NIC with DHCP4 disabled (including
omitted `dhcp4`) and neither address source is also rejected: Machine API would
otherwise enable DHCP4 on reverse conversion. Conversion and admission require
1-10 network devices, matching Machine API. Missing or empty device lists are
rejected for new objects and spec changes; unchanged-spec cleanup remains allowed.
Explicit `dhcp6: false` and `skipIPAllocation: false` are accepted, like omission;
only enabled values are rejected. DHCP4-only and static-only
configurations remain supported. Admission enforces the same combinations.
An omitted Machine server falls back to the Cluster server; an explicit Machine
server is preserved. Data disk names must satisfy the Machine API contract:
1-80 alphanumeric characters, hyphens or underscores, with alphanumeric endpoints.
Conversion and admission reject invalid names rather than renaming disk identities.
Named `dataDisks` sizes must be between 1 and 16384 GiB, with at most 29 disks.
Nonempty legacy `additionalDisksGiB` is rejected by conversion and admission:
CAPV uses it to resize existing template disks, not create named data disks.
Translating it to `dataDisks` would change disk layout. Empty legacy lists remain
supported. DHCP4/DHCP6 overrides are also rejected by conversion, matching admission. Tag lists must contain at most 10 entries, each matching
Machine API's `urn:vmomi:InventoryServiceTag:<UUID>:<name>` format, with a nonempty
colon-free name. Conversion and admission reject malformed IDs without rewriting
them. Omitted and empty tag lists remain supported.

A configured Cluster API bootstrap provider requires a resolved, nonempty
`bootstrap.dataSecretName` before vSphere conversion. A ConfigRef-only Machine or
MachineSet is rejected rather than silently assigned default user data. Explicit
secret names and the existing default for objects without either bootstrap source
are unchanged. This field mapping does not verify destination Secret contents.

Supported OpenShift migration uses `worker-user-data`, which already exists in
the Machine API namespace and is synced to Cluster API with the required key
translation. Migration of arbitrary custom bootstrap Secrets is outside scope;
this conversion does not provide reverse Secret synchronization.

A nonempty folder must already have the Machine API-compatible prefix
`/<datacenter>/vm/`. Compatible absolute paths are preserved unchanged.
Relative paths and paths incompatible with the configured datacenter (including
wildcard datacenters) are rejected rather than guessed. An empty folder remains
supported.

A Machine API gateway maps to CAPV `gateway4` or `gateway6` according to its
address family. Either single gateway survives reverse conversion; simultaneous
IPv4 and IPv6 gateways are rejected because Machine API has only one gateway.
Nonempty `network.preferredAPIServerCidr` remains unsupported.

**Unresolved placement limitation:** CAPV can override the Machine and Cluster
server using a `VSphereDeploymentZone` and its `VSphereFailureDomain`. This
converter does not resolve those objects; the server fallback above does not
ensure faithful placement for deployment-zone-backed Machines. Do not migrate
such Machines without resolving and verifying effective placement. Correct
handling requires controller-level resource resolution or an explicit migration
gate; this safety-sensitive decision is not implemented by field conversion.

## IPAM references

Field conversion supports `ipam.cluster.x-k8s.io` pools of Kind
`InClusterIPPool` or `GlobalInClusterIPPool`. Their Machine API resource names are
`inclusterippools` and `globalinclusterippools`, respectively. Both conversion
directions reject unknown or empty groups and unknown kinds/resources instead
of guessing a mapping. Existing custom-pool users must use a supported mapping
before migration. Admission applies the same restriction to CAPV pool references.

**Unresolved migration limitation:** namespaced pool references resolve in the
destination Machine namespace, not the source namespace. Migration does not copy
pools or preserve their allocations across namespaces, and conversion does not
check for a compatible destination pool. Field mapping alone does not establish
working IPAM. Do not migrate namespaced-IPAM-backed Machines without verifying
destination pool availability and allocation continuity. Automatic validation
and allocation handover require separate controller-level work; blindly copying
pool definitions risks allocating the same addresses twice.

Other deny validations remain defined in
[`unsupported-vsphere-spec-fields.yaml`](../admission-policies/vsphere/unsupported-vsphere-spec-fields.yaml).

## Observed power-state preservation

Machine API to Cluster API conversion carries `poweredOn`, `poweredOff`, and
`suspended` observations in `machine.openshift.io/instance-state` on the core
and infrastructure Machines. Nonempty provider status takes precedence over a
conflicting source annotation; otherwise the source annotation is used. Reverse
conversion restores recognized power states from the core Machine annotation
into Machine API provider status and metadata.

This annotation is a last-observed snapshot, not live power telemetry. CAPV does
not refresh it, so it can become stale while Cluster API is authoritative. This
preservation does not establish safe authority handback.

Provisioning readiness is separate from power. Machine API to CAPV conversion
uses the same phase rule as the core Cluster API Machine: `Provisioned`, `Running`
and `Deleting` indicate infrastructure provisioned; other present phases do not.
Thus a provisioned, powered-off VM remains provisioned, while a powered-on VM in
`Provisioning` does not become ready merely from power or early creation success.
`Deleting` follows the existing core conversion convention, not a health claim.
Only when the phase is absent does the legacy synthetic `ready` state supply
readiness. Reverse conversion still emits synthetic `ready` when CAPV `Ready` is
true and no recognized power snapshot exists; this is a derived default, not an
observed power state. None of these mappings proves safe authority handback.

A non-ready CAPV Machine maps to `MachineCreation=Unknown` with reason
`MachineCreationPending` unless CAPV reports a terminal failure or an error/failure
condition. Information-level provisioning waits are not creation failures.

## Fuzz coverage boundaries

Each CAPI-to-MAPI fuzz entry owns an infrastructure snapshot. vSphere comparisons
use a separate expectation copy captured before conversion, not the returned
infrastructure object or a potentially mutated converter input. Assertions also
check that conversion leaves the infrastructure input unchanged. Parent-derived
provider IDs and independently checked generated template names are normalized.
Nonempty infrastructure child-template labels and annotations are rejected by
conversion and admission rather than silently dropped. Canonical supported fuzz
fixtures exclude DHCP overrides; these tests do not establish their preservation. Other providers
retain their existing infrastructure comparison contracts.
