# AGENTS.md

Instructions for AI Agents when working with the cluster-capi-operator project.

## Quick Reference

### Essential Commands
```bash
# Build and test
make build          # Build all binaries
make test           # Run verification and unit tests
make unit           # Run unit tests with coverage
make lint           # Run linting
make fmt            # Format code
```

## Project Overview

The Cluster CAPI Operator manages the installation and lifecycle of Cluster API components on OpenShift clusters. It serves as a bridge between OpenShift's Machine API (MAPI) and the upstream Cluster API (CAPI), providing forward compatibility and migration capabilities.

### Architecture

The operator consists of the following binaries:

1. **capi-operator** (`cmd/capi-operator/`) - Manages the capi-installer Deployment, reports ClusterOperator status, and assesses upgrade compatibility
2. **capi-installer** (`cmd/capi-installer/`) - Creates and tracks ClusterAPI revisions and installs Cluster API components and providers
3. **capi-controllers** (`cmd/capi-controllers/`) - Main controllers managing CAPI cluster resources and secret synchronization
4. **machine-api-migration** (`cmd/machine-api-migration/`) - Handles migration between Machine API and Cluster API resources
5. **crd-compatibility-checker** (`cmd/crd-compatibility-checker/`) - Reconciles CompatibilityRequirements and validates CRD compatibility
6. **crd-compatibility-checker-operator** (`cmd/crd-compatibility-checker-operator/`) - Manages the CRD Compatibility Checker deployment based on cluster topology
7. **upgradeable-payload-images-extractor** (`cmd/upgradeable-payload-images-extractor/`) - Extracts provider images from the target release payload for the upgradeable assessment
8. **upgradeable-compatibility-requirements** (`cmd/upgradeable-compatibility-requirements/`) - Converges CompatibilityRequirements on the CRDs in the target provider images for the upgradeable assessment

The repository also includes:

- **manifests-gen** (`manifests-gen/`) - Standalone tool that transforms upstream Cluster API provider manifests into OpenShift-compatible format, applying OpenShift-specific annotations and replacing cert-manager with service-ca. For each profile it writes YAML `manifests.yaml` and `metadata.yaml` files to `<manifests-path>/<profile>/`, the `capi-operator-manifests/` layout that the operator reads from provider images. With `--manifests-summary` it also writes a `manifests-summary.yaml` list of the generated resources to the same directory; the operator does not read this file

### Key Controllers

#### capi-operator Controllers
- **ClusterOperator Controller** (`pkg/controllers/clusteroperator/`) - Manages the operator's status in the cluster
- **Installer Deployment Controller** (`pkg/controllers/installerdeployment/`) - Reconciles the capi-installer Deployment
- **Upgradeable Controller** (`pkg/controllers/upgradeable/`) - Assesses compatibility with the next minor release and owns the `Upgradeable` condition

#### capi-installer Controllers
- **Revision Controller** (`pkg/controllers/revision/`) - Creates and tracks revisions of the ClusterAPI singleton
- **Installer Controller** (`pkg/controllers/installer/`) - Applies ClusterAPI revisions using boxcutter to install CAPI components and providers

#### capi-controllers Controllers
- **Core Cluster Controller** (`pkg/controllers/corecluster/`) - Manages CAPI Cluster resources representing the OpenShift cluster
- **Infra Cluster Controller** (`pkg/controllers/infracluster/`) - Manages infrastructure-specific cluster resources (AWS, Azure, GCP, etc.)
- **Secret Sync Controller** (`pkg/controllers/secretsync/`) - Synchronizes secrets between MAPI and CAPI namespaces

#### machine-api-migration Controllers
- **Machine Migration Controller** (`pkg/controllers/machinemigration/`) - Handles handover of AuthoritativeAPI and object pausing for machine migration
- **MachineSet Migration Controller** (`pkg/controllers/machinesetmigration/`) - Handles handover of AuthoritativeAPI and object pausing for machineset migration
- **Machine Sync Controller** (`pkg/controllers/machinesync/`) - Synchronizes individual machine related resources between APIs
- **MachineSet Sync Controller** (`pkg/controllers/machinesetsync/`) - Synchronizes machineset related objects resources between APIs

#### Conversion Framework
- **MAPI to CAPI Conversion** (`pkg/conversion/mapi2capi/`) - Library implementing Conversion of MAPI resources to CAPI
- **CAPI to MAPI Conversion** (`pkg/conversion/capi2mapi/`) - Library implementing conversion of CAPI resources to MAPI

### File Structure
- `manifests/` - Contains OpenShift manifests for operator deployment
- `manifests-gen/` - Tool for generating customized provider manifests
- `hack/` - Development and testing scripts
- `docs/controllers/` - Detailed controller documentation
- `e2e/` - End-to-end tests for each supported platform

## Development Rules
**- ALWAYS check for existing patterns, and use them if found**

### Coding Style
- Use early returns
- Descriptive names
- Helper functions over inline code
- Minimal comments (only for non-obvious decisions)
- Simple code over complex language features
- For user-facing text like logs and errors, use "Cluster API" and "Machine API". For code and internal identifiers, use "CAPI" and "MAPI".

## Testing

### Running Tests

**Do not use `go test` or `ginkgo` directly.** Tests use `envtest` which requires `KUBEBUILDER_ASSETS`
to point at downloaded API server and etcd binaries. The Makefile handles this: `make unit` depends on
the `.localtestenv` target (which runs `setup-envtest` to download binaries and writes their path to
`.localtestenv`), and `hack/test.sh` sources that file before invoking ginkgo. Running `go test`
directly will fail because the envtest `Environment` cannot locate the binaries.

```bash
make unit                                                # All unit tests
make unit TEST_DIRS="./pkg/controllers/installer/..."    # Specific package
make unit TEST_DIRS="./pkg/controllers/machinesync/..."  # Another specific package
```

**Important:** Ginkgo functional tests are slow and produce verbose output that will exceed
context limits. Always redirect output to a log file and use multi-pass processing:
```bash
make unit TEST_DIRS="./pkg/..." 2>&1 | tee /tmp/test-output.log
# Then check results:
tail -20 /tmp/test-output.log        # Summary
grep -E 'FAIL|PASSED' /tmp/test-output.log  # Pass/fail status
grep 'FAIL' /tmp/test-output.log     # Find failures
```
#### Default ginkgo arguments
- `GINKGO_ARGS="-r -v --randomize-all --randomize-suites --keep-going --race --trace --timeout=10m"`
Prefer using `GINKGO_EXTRA_ARGS` to pass additional arguments to ginkgo. Use `GINKGO_ARGS` when you need to override the default values entirely.

### Test Patterns

#### Ginkgo/Gomega Best Practices
Use **Ginkgo/Gomega** framework and prefer built-in features over custom implementations:
- Use `DescribeTable` with `Entry` for table-driven tests instead of manual loops
- Use `HaveField`, `HaveValue`, `HaveKey` for struct/map assertions instead of manual field checks
- Use `ConsistOf` for unordered slice matching instead of sorting + `Equal`
- Use `MatchError` for error checking instead of string contains
- Use `BeNumerically` for numeric comparisons instead of manual range checks

#### Async Assertions with Komega
Use **Komega** for Kubernetes object assertions:
```go
// Use komega.Object for async assertions
Eventually(k.Object(myResource)).Should(HaveField("ObjectMeta.ResourceVersion", Equal(expectedRV)))

// Update resources with komega helpers
Eventually(k.UpdateStatus(myResource, func() {
    myResource.Status.SomeField = "value"
})).Should(Succeed())
```

#### Test Organization
- **Nested Contexts**: Organize related test scenarios with nested `Context()` blocks
  ```go
  Context("when migrating from MachineAPI to ClusterAPI", func() {
      Context("when status is not paused", func() {
          // Test cases
      })
  })
  ```
- **Descriptive test names**: Use "should..." format: `It("should do nothing", func() {...})`
- **Use `By()` for test steps**: Document test phases with `By("Setting up namespaces for the test")`

#### Resource Management
- **Resource builders**: Use testutils resource builders for creating test objects
  ```go
  mapiMachine = mapiMachineBuilder.
      WithNamespace(namespace).
      WithName("foo").
      WithAuthoritativeAPI(machinev1beta1.MachineAuthorityMachineAPI).
      Build()
  ```
- **Standard cleanup**: Use `testutils.CleanupResources()` in AfterEach
  ```go
  testutils.CleanupResources(Default, ctx, cfg, k8sClient, namespace,
      &machinev1beta1.Machine{},
      &clusterv1.Machine{},
  )
  ```

#### Assertions
- **Complex assertions**: Combine matchers with `SatisfyAll`
  ```go
  Eventually(komega.Object(resource)).Should(SatisfyAll(
      HaveField("Status.AuthoritativeAPI", Equal(expected)),
      HaveField("Status.SynchronizedGeneration", BeZero()),
  ))
  ```
- **Checking absence**: Use `ShouldNot` with appropriate matchers
  ```go
  Eventually(komega.Object(resource)).ShouldNot(
      HaveField("ObjectMeta.Annotations", ContainElement(HaveKeyWithValue(key, value))))
  ```
- **Nested field checks**: Chain `HaveField` for nested assertions
  ```go
  HaveField("Status.Conditions", ContainElement(SatisfyAll(
      HaveField("Type", Equal("Paused")),
      HaveField("Status", Equal(corev1.ConditionTrue)),
  )))
  ```


### Focused Testing
```go
// Focus specific tests (REMOVE before committing!)
FIt("test name", func() { /* test */ })
FContext("context name", func() { /* tests */ })
```

### Test Environment
- Each controller has a `suite_test.go` that bootstraps an `envtest.Environment`
- See "Running Tests" above for why `make unit` is required

## OpenShift Tests Extension (OTE)

The `openshift-tests-extension/` directory contains a separate Go module that builds the OTE binary (`cluster-capi-operator-tests-ext`). This binary is embedded in the operator image and used by `openshift-tests` to discover and run e2e tests as part of the OpenShift test infrastructure.

See [`openshift-tests-extension/README.md`](openshift-tests-extension/README.md) for the full developer guide covering: how to add tests to OTE, suite/label routing, feature gate requirements, blocking vs informing lifecycle, per-test timeouts, local runs, and CI verification.
