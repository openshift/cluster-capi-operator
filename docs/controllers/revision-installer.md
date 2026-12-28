# Revision installer

The revision installer reconciles the resources rendered for an installed CAPI
revision. It applies the revision's managed resources, tracks their readiness,
and repairs or removes them as revisions change.

## Architecture requirements

The control plane must be homogeneous, and its architecture must be supported by
the target Cluster API infrastructure provider. Worker nodes may use other
architectures.

The generated `capi-installer` Deployment is restricted to control-plane nodes.
Image volumes resolve to the architecture of the node on which the pod runs.
Some provider images contain only a placeholder on unsupported architectures,
without Cluster API manifests. Running the installer on such a node could omit a
provider from the desired revision and cause removal or loss of management of
existing provider resources.

## IPAM webhook handoff

When either live IPAM CRD points to the standalone conversion Service in
`openshift-cluster-api`, the installer places any managed IPAM CRDs in a
separate installation phase immediately after the phase that deploys the core
Cluster API controller manager. It waits for the core manager rollout to
complete and for the Service to have a ready, non-terminating endpoint.
It then uses the service CA to verify TLS and tests round-trip conversion
of IPAddress and IPAddressClaim between v1beta2 and each older version
through `capi-webhook-service`.

After all installation phases complete, the installer checks the live
CRD configuration and served versions before marking a new revision
current. For both managed and unmanaged CRDs, the installer uses API-server
dry-run creates for every served non-storage version in
`openshift-cluster-api-operator`. This works on clusters without existing
addresses or claims and leaves no IPAM objects behind.

Failures appear in the `InstallerControllerProgressing` condition on
`ClusterOperator/cluster-api`. The installer retries failed checks and
uses live CRD references and revision status to resume interrupted
adoption. If a CRD is externally managed, its owner must move it away
from the standalone Service before the handoff can finish. Healthy
current revisions skip dry runs during ordinary reconciliation. For a
repair of an already-current revision, verification retries continue while
the installer is running. If it restarts after both references have
switched, there is no pending revision to verify.
