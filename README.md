# Cluster CAPI Operator

The Cluster CAPI Operator manages the installation and lifecycle of the Cluster API Components on Openshift clusters.

```
Note: This operator only runs on TechPreview clusters.
```

# Managed resources

- Cluster API provider components - core Cluster API and infrastructure provider (AWS, GCP, Azure, etc.) manifests, read from the provider images listed in the `capi-installer-images` ConfigMap and applied by the [revision installer](docs/controllers/revision-installer.md). Images referenced by older revisions are also used while those revisions remain in `ClusterAPI` status, for example during an upgrade, even when the ConfigMap no longer lists them. Older revisions are removed from the status once the newest revision has been fully applied.
- [Cluster](https://cluster-api.sigs.k8s.io/developer/architecture/controllers/cluster.html) - CAPI Cluster CR that
represents current cluster, it is treated as management and workload cluster at the same time.
- [InfrastructureCluster](https://cluster-api.sigs.k8s.io/developer/providers/cluster-infrastructure.html) - CAPI Infrastructure Cluster CR that represents the infrastructure cluster.
- Worker userdata secret - a secret that contains ignition configuration to be used by the worker nodes.
- [Management kubeconfig Secret](docs/management-kubeconfig.md) - `<InfrastructureName>-kubeconfig` in `openshift-cluster-api`, consumed by CAPI components running in-cluster.

## Controllers

Controllers design can be found here:
- [ClusterOperator Controller](docs/controllers/clusteroperator.md)
- [Core cluster Controller](docs/controllers/core-cluster.md)
- [Infra cluster Controller](docs/controllers/infra-cluster.md)
- [Secret sync Controller](docs/controllers/secretsync.md)
- [CRD Compatibility Checker Operator](docs/controllers/crd-compatibility-checker-operator.md)
- [Revision installer](docs/controllers/revision-installer.md)
- [Upgradeable Controller](docs/controllers/upgradeable.md)

## New infrastructure provider onboarding

Steps for infrastructure provider onboarding are documented [here](docs/provideronboarding.md).

## Running operator locally

Downscale cluster version operator deployment;

```sh
kubectl scale deployment cluster-version-operator -nopenshift-cluster-version --replicas=0
```

Downscale capi-operator deployment:

```sh
kubectl scale deployment capi-operator -n openshift-cluster-api-operator --replicas=0
```

Downscale capi-controllers deployment:

```sh
kubectl scale deployment capi-controllers -n openshift-cluster-api --replicas=0
```

Compile and run operator:

```sh
make build && ./bin/capi-operator
```

Or run the controllers:

```sh
make build && ./bin/capi-controllers
```

## Unit tests

```sh
make unit
```

`make test` runs both the verification checks (`make verify`) and the unit tests (`make unit`).

### Enabling technical preview featureset

```sh
kubectl edit featuregate
```

Set the spec to the following

```yaml
spec:
  featureSet: TechPreviewNoUpgrade
```
