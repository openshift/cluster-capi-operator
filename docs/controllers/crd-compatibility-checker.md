# CRD Compatibility Checker

The CRD Compatibility Checker validates changes to CustomResourceDefinitions (CRDs) against `CompatibilityRequirement` objects. The requirements and webhook registrations stay in the cluster API in both deployment modes.

In standalone mode, the [CRD Compatibility Checker Operator](../../pkg/controllers/crdcompatibilityoperator/controller.go) manages the checker Deployment and PodDisruptionBudget. Hosted mode lets HyperShift run the checker in the hosted control plane (HCP), without guest workers. Both modes require the `CompatibilityRequirements` capability and the `CRDCompatibilityRequirementOperator` feature gate.

## Standalone deployment

```mermaid
stateDiagram-v2
    [*] --> ReadInfrastructure
    ReadInfrastructure --> DetermineTopology
    state DetermineTopology <<choice>>
    DetermineTopology --> ConfigureSNO: SingleReplica
    DetermineTopology --> ConfigureHA: HighlyAvailable/Other

    ConfigureSNO --> CreateOrPatchDeployment1Replica
    CreateOrPatchDeployment1Replica --> DeletePDB
    DeletePDB --> [*]

    ConfigureHA --> CreateOrPatchDeployment2Replicas
    CreateOrPatchDeployment2Replicas --> CreateOrPatchPDB
    CreateOrPatchPDB --> [*]
```

### Topology detection

The controller watches the `Infrastructure` CR (name: `cluster`) and reads `status.controlPlaneTopology`:

- **SingleReplica** → Deployment replicas: 1, PDB: deleted
- **HighlyAvailable** (default) → Deployment replicas: 2, PDB: minAvailable=1
- **Other topologies** (DualReplica, HighlyAvailableArbiter, External) → Deployment replicas: 2, PDB: minAvailable=1

The standalone operator and operand use preferred management workload placement without requiring control-plane node labels.

## Hosted mode

When HyperShift activates hosted mode, the HCP runs the checker binary directly. Until that integration is available, the release payload still includes the guest checker. HyperShift must coordinate filtering the old guest manifests with starting the hosted checker so enabled clusters always have a backend. The guest API and namespace stay in the payload.

HyperShift owns the guest ServiceAccount and RBAC for hosted mode. It must apply them directly to the guest API, outside guest CVO. See the [hosted RBAC](../../cmd/crd-compatibility-checker/guest-rbac/hosted.yaml) and [temporary legacy reader RBAC](../../cmd/crd-compatibility-checker/guest-rbac/legacy-reader.yaml) for the permissions. These manifests are not part of the release payload.

The hosted workload must set:

| Setting | Value |
| --- | --- |
| `CHECKER_MODE` | `hosted` |
| `GUEST_KUBECONFIG` | Path to a kubeconfig for the guest API and the hosted checker identity |
| `WEBHOOK_BASE_URL` | HTTPS origin for the private HCP Service, without a path |
| `WEBHOOK_CA_BUNDLE_FILE` | Path to the PEM bundle that trusts the serving certificate |

The Service must be reachable from hosted kube-apiserver and labelled `hypershift.openshift.io/allow-guest-webhooks: "true"`. Use a serving certificate that matches the Service hostname, and mount the certificate and key at `--webhook-cert-dir`. The hosting component supplies renewable guest credentials and keeps old and new trust in the bundle during a CA rotation. The checker periodically rereads the mounted bundle.

Every replica can serve once its guest requirement cache syncs. The holder of the guest `crd-compatibility-checker-hosted-leader` Lease registers the `CompatibilityRequirement` webhook first. It then sends a dry-run request to the guest API and expects the checker's denial before registering the CRD webhook or any per-requirement webhooks. Hosted registrations use the Service URL and an explicit CA bundle instead of guest Service references and service-CA injection.

### Upgrade handoff

The guest checker runs on guest workers, so its webhook Service has no backend when there are no workers. Moving the checker to the HCP removes that dependency. Upgrades must redirect existing webhook registrations and explicitly remove the old guest Deployments. Omitting them from the payload does not delete them.

Before starting the hosted checker, HyperShift must stop guest CVO from applying the legacy manifests and ensure it cannot resume with an unfiltered payload. HyperShift must make the hosted RBAC and the legacy read-only grant available without waiting for CRD writes. The new CVO Pod can be blocked applying CRDs in its bootstrap init container, before CVO starts. Do not gate the handoff on the new CVO Pod being ready or the guest upgrade completing. This ordering must also hold when the control plane and guest use different releases.

The holder of the hosted Lease starts the handoff automatically if it finds a legacy Deployment, Service, writer binding, webhook registration, or a probe left by an interrupted handoff. If none are present, it installs the hosted registrations directly.

1. **Verify the hosted route.** The checker creates a temporary webhook registration that matches only a named dry-run ConfigMap create. The guest API server must return the hosted probe's expected denial. This checks routing and TLS before the checker changes any existing webhook registrations. It does not depend on a working guest CRD webhook or store a ConfigMap.
2. **Stop legacy writes.** The checker removes the operator's writer binding and uses subject access reviews to verify that the operator cannot recreate or change the operand Deployment or its PDB. It deletes the operator Deployment without waiting for its Pods to terminate. If the operand still exists, the checker requires the replacement read-only binding before deleting the operand's writer binding. Subject access reviews verify that the old operand can still read requirements but cannot write requirements or webhook registrations. The checks include permissions granted only for individual resource names. The operand can continue serving while the registrations move.
3. **Switch registrations.** The static installer points the `CompatibilityRequirement` webhook at the hosted endpoint and verifies it with a dry-run request that must receive a hosted-specific denial. It then updates the CRD webhook. Once static registration is ready, the requirement reconciler can retarget the per-requirement validating and mutating webhooks.
4. **Verify and clean up.** The checker waits until no validating or mutating webhook configuration references the legacy Service. It deletes a per-requirement registration only when it can identify it as checker-owned and its original requirement no longer exists. Other references are logged with the configuration kind, name, and webhook name so an admin can investigate. The checker repeats the requirement probe and sends a dry-run CRD update that must return a warning from the hosted validator. It then deletes the old operand Deployment. After the Deployment is gone, it removes the PDB, serving resources, and dedicated legacy accounts and RBAC. It leaves the shared events role, guest namespace, API, and requirements in place.

The checker retries expected waits at a fixed interval and removes the temporary probe registration last. On restart, it uses the remaining resources to detect unfinished work. HyperShift can remove the temporary read grant after handoff completes. The hosted checker reports a writer binding that returns after handoff. This is a sign of incorrect rollout ordering, not a substitute for preventing CVO from recreating it. The handoff does not require guest workers or a healthy legacy listener.

## Standalone watched resources

- `Infrastructure` (cluster-scoped, name="cluster")
- `Deployment` (compatibility-requirements-controllers in openshift-compatibility-requirements-operator namespace)
- `PodDisruptionBudget` (compatibility-requirements-controllers-pdb in openshift-compatibility-requirements-operator namespace)

## Standalone drift correction

The controller continuously reconciles the Deployment and PDB to match the desired state based on current topology:

- If topology changes from HA to SNO → replicas scaled down to 1, PDB deleted
- If topology changes from SNO to HA → replicas scaled up to 2, PDB created
- If Deployment replicas are manually modified → corrected back to topology-appropriate value
- If PDB is manually deleted in HA mode → recreated

## Related Components

- **CRD Compatibility Checker** (operand): The actual checker binary that validates CRD compatibility
- **Manifests**: Static resources (namespace, RBAC, services) are managed by CVO
- **Operator Deployment**: The operator itself runs as a single-replica Deployment managed by CVO
