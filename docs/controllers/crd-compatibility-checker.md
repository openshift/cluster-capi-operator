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

When HyperShift activates hosted mode, the HCP runs the checker binary directly. Until that integration is available, the release payload still includes the guest checker. HyperShift must coordinate filtering the old guest manifests with starting the hosted checker so enabled clusters switch to the hosted backend. The guest API and namespace stay in the payload.

HyperShift owns the guest ServiceAccount and RBAC for hosted mode. It must apply them directly to the guest API, outside guest CVO. See the [hosted RBAC](../../cmd/crd-compatibility-checker/guest-rbac/hosted.yaml) for the permissions. It is not part of the release payload.

The hosted workload must set:

| Setting | Value |
| --- | --- |
| `CHECKER_MODE` | `hosted` |
| `GUEST_KUBECONFIG` | Path to a kubeconfig for the guest API and the hosted checker identity |
| `WEBHOOK_BASE_URL` | HTTPS origin for the private HCP Service, without a path |
| `WEBHOOK_CA_BUNDLE_FILE` | Path to the PEM bundle that trusts the serving certificate |

The Service must be reachable from hosted kube-apiserver and labelled `hypershift.openshift.io/allow-guest-webhooks: "true"`. Use a serving certificate that matches the Service hostname, and mount the certificate and key at `--webhook-cert-dir`. The hosting component supplies renewable guest credentials and keeps old and new trust in the bundle during a CA rotation. The checker periodically rereads the mounted bundle.

Every replica can serve once its guest requirement cache syncs. The hosted checker uses the same guest `crd-compatibility-checker-leader` Lease as the standalone checker. Only the leader updates the registrations. Hosted registrations use a Service URL and explicit CA bundle instead of guest Service references and service-CA injection.

### Upgrade handoff

1. HyperShift prepares the hosted checker and applies its guest RBAC directly. It stops guest CVO from restoring the legacy manifests and ensures the replacement CVO uses a filtered payload. It then removes the old operator and checker Deployments and ensures their Pods have stopped. The Lease alone does not stop an old checker from restarting. These steps cannot wait for a CRD write or for the new CVO Pod to be ready, since its bootstrap CRD writes may be blocked by the old webhook.
2. The hosted checker acquires the shared Lease and waits for its webhook server to start. It updates the static and per-requirement registrations in place. No requirements are recreated. Until the registrations move, admission can fail because the old checker has stopped. If the old leader cannot release the Lease on shutdown, takeover can wait for it to expire (137 seconds by default).
3. Once both legacy Deployments are gone and no webhook references the old Service, the hosted checker removes the legacy serving resources and dedicated RBAC and accounts. It removes only orphaned per-requirement registrations it can identify as checker-owned. Other legacy Service references are reported and block cleanup. The shared event role, guest API, namespace, and requirements stay in place. Cleanup can retry after a restart.

#### Hosted checker bootstrap and cleanup

This diagram shows what the checker does after HyperShift has stopped the old workloads. The HyperShift rollout sequence is shown below.

```mermaid
flowchart TD
    A[Start the hosted webhook server and sync the guest cache]
    B[Acquire the shared guest Lease]
    C[Apply both static webhook registrations with the hosted URL and CA bundle]
    D[Mark static registration ready]
    E[Update per-requirement webhook registrations]
    F{Are both old Deployments gone and all old Service references cleared?}
    G[Retry cleanup]
    H[Delete dedicated legacy resources]

    A --> B --> C --> D
    D --> E
    D --> F
    F -->|No| G --> F
    F -->|Yes| H
```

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

```mermaid
sequenceDiagram
    participant CPO as HyperShift CPO
    participant HCP as HCP workloads (management cluster)
    participant Guest as Guest cluster API
    participant Checker as Hosted CRD checker (management cluster)

    CPO->>CPO: Check guest payload, capability, and feature gate
    CPO->>CPO: Select checker image from the control-plane release
    opt Checker is staged with a stored image and guest payload can still be filtered
        CPO->>CPO: Use the stored image to finish takeover even if image selection changes
    end
    alt A hosted checker image is available
        alt Hosted Deployment is already scaled up and not being deleted
            CPO->>HCP: Reconcile CVO with the filtered payload first
            CPO->>Checker: Reconcile the hosted checker with the selected image
            Note over CPO,Checker: Guest API or checker preparation errors do not block the CVO reconcile attempt.
        else Takeover is needed
            CPO->>HCP: Prepare private Service, TLS, and guest kubeconfig
            CPO->>Guest: Apply hosted checker RBAC directly
            CPO->>HCP: Update guest CVO with filtered payload and Recreate
            HCP-->>CPO: Old CVO has stopped and the filtered replacement Pod exists
            Note over CPO,HCP: Do not wait for CVO readiness.<br/>Bootstrap can be blocked by the old webhook.

            CPO->>Guest: Apply admission policy and binding to deny creation of legacy Deployments and writer bindings
            Note over CPO,Guest: Wait for a later reconcile to see both objects unchanged before deleting the workloads.<br/>Keep the policy after takeover.

            opt Hosted checker Deployment has not yet been staged
                CPO->>HCP: Create the hosted checker Deployment at zero replicas with the selected image
            end
            HCP-->>CPO: Confirm the Deployment and its image are stored before deleting legacy workloads
            CPO->>Guest: Delete legacy checker operator Deployment
            Guest-->>CPO: Operator Pods have stopped
            CPO->>Guest: Delete legacy checker Deployment
            Guest-->>CPO: Checker Pods have stopped

            Note over Guest,Checker: CRD writes can fail until the webhook registrations switch.
            CPO->>Checker: Scale up the hosted checker
            Checker->>Guest: Acquire the shared guest Lease
            Note over Guest,Checker: If the old leader did not release the Lease,<br/>the checker waits for it to expire (137s by default).
            Checker->>Guest: Update existing webhook registrations to the HCP Service URL
            Checker->>Guest: Clean up remaining legacy resources once no webhook uses the old Service
        end
    else No image is available for takeover
        alt Takeover has not started
            CPO->>HCP: Keep unfiltered CVO and the legacy backend
        else CVO is filtered or the hosted checker is deployed
            alt Target guest payload can be safely filtered
                CPO->>HCP: Continue reconciling CVO with the filter
            else Target guest payload cannot be safely filtered
                CPO->>HCP: Block the CVO update
            end
            Note over CPO,Checker: Keep the current image if the hosted checker is already running.<br/>Otherwise leave the takeover paused without restoring legacy writers.
        end
    end
```
