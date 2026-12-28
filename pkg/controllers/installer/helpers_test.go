/*
Copyright 2026 Red Hat, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package installer

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/openshift/cluster-capi-operator/pkg/providerimages"
	"github.com/openshift/cluster-capi-operator/pkg/revisiongenerator"
	"github.com/openshift/cluster-capi-operator/pkg/test"
)

const (
	conditionTypeProgressing = "InstallerControllerProgressing"
	conditionTypeAvailable   = "InstallerControllerAvailable"
)

// Provider profile names used across tests.
const (
	providerCore           = "core"
	providerInfra          = "infra"
	providerAddon          = "addon"
	providerCoreV2         = "core-v2"
	providerDupObj         = "dup-obj"
	providerClusterScoped  = "cluster-scoped"
	providerClusterScoped2 = "cluster-scoped-2"
	providerCRD            = "crd-provider"
	providerNamespace      = "namespace-provider"
	providerDeployment     = "deployment-provider"
	providerVAP            = "vap-provider"
	providerIrregularCRD   = "irregular-resource-crd"
	providerAdoptExisting  = "adopt-existing"
	providerAdoptInvalid   = "adopt-invalid"
	// Proxy controller test providers.
	providerProxyAnnotated    = "proxy-annotated"
	providerProxyNotAnnotated = "proxy-not-annotated"

	coreCMName                = "test-cm-core"
	adoptCMName               = "test-cm-adopt"
	infraCMName               = "test-cm-infra"
	addonCMName               = "test-cm-addon"
	deploymentName            = "test-deployment"
	clusterRoleName           = "test-clusterrole"
	clusterRole2Name          = "test-clusterrole-2"
	testNamespaceName         = "test-related-ns"
	vapName                   = "test-vap"
	providerManyClusterScoped = "many-cluster-scoped"
	providerMixed             = "mixed"
	providerIPAM              = "ipam"
	mixedCMName               = "test-cm-mixed"
)

var (
	testCRDGVK = schema.GroupVersionKind{
		Group:   "test.example.com",
		Version: "v1",
		Kind:    "TestWidget",
	}
	mixedCRDGVK = schema.GroupVersionKind{
		Group:   "test.example.com",
		Version: "v1",
		Kind:    "TestGadget",
	}
	irregularCRDGVK = schema.GroupVersionKind{
		Group:   "security.example.com",
		Version: "v1",
		Kind:    "Policy",
	}
)

var (
	// allProviderProfiles is the common pool of provider profiles, populated in BeforeSuite.
	allProviderProfiles []providerimages.ProviderImageManifests

	// providersByName maps provider name to its profile for easy lookup.
	providersByName map[string]providerimages.ProviderImageManifests
)

const proxyTestDeploymentName = "test-proxy-deployment"

// proxyDeploymentYAML returns a Deployment YAML with a "manager" container and,
// optionally, the inject-proxy annotation on the pod template.
func proxyDeploymentYAML(withAnnotation bool) string {
	annotations := ""
	if withAnnotation {
		annotations = fmt.Sprintf(`
      annotations:
        %s: manager`, ProxyInjectAnnotation)
	}

	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: default
spec:
  replicas: 1
  selector:
    matchLabels:
      app: %s
  template:
    metadata:
      labels:
        app: %s%s
    spec:
      containers:
      - name: manager
        image: registry.example.com/test:latest
      - name: other
        image: registry.example.com/test:latest`,
		proxyTestDeploymentName, proxyTestDeploymentName, proxyTestDeploymentName, annotations)
}

// validatingAdmissionPolicyYAML generates a minimal ValidatingAdmissionPolicy YAML.
func validatingAdmissionPolicyYAML(name string) string {
	return fmt.Sprintf(`apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: %s
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: ["*"]
      apiVersions: ["*"]
      operations: ["*"]
      resources: ["*"]
  validations:
  - expression: "true"`, name)
}

// setupProviderProfiles creates manifest fixtures and populates allProviderProfiles.
func setupProviderProfiles() {
	GinkgoHelper()

	tb := GinkgoTB()

	// Provider "core": ConfigMap-A with data v1
	core := test.NewProviderImageManifests(tb, providerCore).
		WithManifests(test.ConfigMapYAML(coreCMName, map[string]string{"version": "v1"})).
		Build()

	// Provider "infra": ConfigMap-B with data v1
	infra := test.NewProviderImageManifests(tb, providerInfra).
		WithManifests(test.ConfigMapYAML(infraCMName, map[string]string{"version": "v1"})).
		Build()

	// Provider "addon": ConfigMap-C (no CRDs)
	addon := test.NewProviderImageManifests(tb, providerAddon).
		WithManifests(test.ConfigMapYAML(addonCMName, map[string]string{"addon": "true"})).
		Build()

	// Provider "core-v2": ConfigMap-A with updated data v2
	coreV2 := test.NewProviderImageManifests(tb, providerCoreV2).
		WithManifests(test.ConfigMapYAML(coreCMName, map[string]string{"version": "v2"})).
		Build()

	// Provider "dup-obj": ConfigMap-A (same object as core, for duplicate testing)
	dupObj := test.NewProviderImageManifests(tb, providerDupObj).
		WithManifests(test.ConfigMapYAML(coreCMName, map[string]string{"version": "v1"})).
		Build()

	// Provider "cluster-scoped": a ClusterRole (non-namespaced, produces relatedObjects)
	clusterScoped := test.NewProviderImageManifests(tb, providerClusterScoped).
		WithManifests(test.ClusterRoleYAML(clusterRoleName)).
		Build()

	// Provider "cluster-scoped-2": a second ClusterRole (for multi-object relatedObjects testing)
	clusterScoped2 := test.NewProviderImageManifests(tb, providerClusterScoped2).
		WithManifests(test.ClusterRoleYAML(clusterRole2Name)).
		Build()

	// Provider "crd-provider": a CRD (produces a relatedObjects entry for instance type)
	testCRD := test.GenerateSchemalessSpecStatusCRD(testCRDGVK)
	crdProvider := test.NewProviderImageManifests(tb, providerCRD).
		WithManifests(test.CRDToYAML(testCRD)).
		Build()

	// Provider "namespace-provider": a Namespace object (cluster-scoped)
	nsProvider := test.NewProviderImageManifests(tb, providerNamespace).
		WithManifests(test.NamespaceYAML(testNamespaceName)).
		Build()

	// Provider "deployment-provider": a Deployment (probed for Available condition)
	deploymentProvider := test.NewProviderImageManifests(tb, providerDeployment).
		WithManifests(test.DeploymentYAML(deploymentName)).
		WithInstallOrder(1).
		Build()

	// Provider "mixed": a CRD and a ConfigMap in the same component (exercises both CRD and objects phases)
	mixedCRD := test.GenerateSchemalessSpecStatusCRD(mixedCRDGVK)
	mixed := test.NewProviderImageManifests(tb, providerMixed).
		WithManifests(
			test.CRDToYAML(mixedCRD),
			test.ConfigMapYAML(mixedCMName, map[string]string{"source": "mixed"}),
		).
		Build()

	// Provider "many-cluster-scoped": 10 ClusterRoles for testing relatedObjects ordering
	manyClusterScoped := test.NewProviderImageManifests(tb, providerManyClusterScoped).
		WithManifests(
			test.ClusterRoleYAML("test-cr-1"),
			test.ClusterRoleYAML("test-cr-2"),
			test.ClusterRoleYAML("test-cr-3"),
			test.ClusterRoleYAML("test-cr-4"),
			test.ClusterRoleYAML("test-cr-5"),
			test.ClusterRoleYAML("test-cr-6"),
			test.ClusterRoleYAML("test-cr-7"),
			test.ClusterRoleYAML("test-cr-8"),
			test.ClusterRoleYAML("test-cr-9"),
			test.ClusterRoleYAML("test-cr-10"),
		).
		Build()

	// Provider "vap-provider": ValidatingAdmissionPolicy (demonstrates irregular plural)
	vapProvider := test.NewProviderImageManifests(tb, providerVAP).
		WithManifests(validatingAdmissionPolicyYAML(vapName)).
		Build()

	// Provider "irregular-resource-crd": CRD with irregular resource name
	irregularCRD := test.GenerateSchemalessSpecStatusCRD(irregularCRDGVK)
	irregularCRDProvider := test.NewProviderImageManifests(tb, providerIrregularCRD).
		WithManifests(test.CRDToYAML(irregularCRD)).
		Build()

	// Provider "adopt-existing": ConfigMap with adopt-existing annotation
	adoptExisting := test.NewProviderImageManifests(tb, providerAdoptExisting).
		WithManifests(test.ConfigMapWithAnnotationsYAML(adoptCMName,
			map[string]string{revisiongenerator.AdoptExistingAnnotation: revisiongenerator.AdoptExistingAlways},
			map[string]string{"version": "v1"},
		)).
		Build()

	// Provider "adopt-invalid": ConfigMap with invalid adopt-existing annotation value
	adoptInvalid := test.NewProviderImageManifests(tb, providerAdoptInvalid).
		WithManifests(test.ConfigMapWithAnnotationsYAML(adoptCMName,
			map[string]string{revisiongenerator.AdoptExistingAnnotation: "invalid"},
			map[string]string{"version": "v1"},
		)).
		Build()

	// Provider "proxy-annotated": Deployment with the inject-proxy annotation on its pod template.
	proxyAnnotated := test.NewProviderImageManifests(tb, providerProxyAnnotated).
		WithManifests(proxyDeploymentYAML(true)).
		Build()

	// Provider "proxy-not-annotated": Same Deployment without the inject-proxy annotation,
	// used to test that the proxy controller clears vars when the annotation is removed.
	proxyNotAnnotated := test.NewProviderImageManifests(tb, providerProxyNotAnnotated).
		WithManifests(proxyDeploymentYAML(false)).
		Build()

	address, claim := ipamCRD("IPAddress", coreService), ipamCRD("IPAddressClaim", coreService)
	conversionConfig(address).CABundle = nil
	conversionConfig(claim).CABundle = nil
	ipam := test.NewProviderImageManifests(tb, providerIPAM).
		WithManifests(test.CRDToYAML(address), test.CRDToYAML(claim)).
		Build()

	allProviderProfiles = []providerimages.ProviderImageManifests{
		core, infra, addon, coreV2, dupObj,
		clusterScoped, clusterScoped2, crdProvider, nsProvider,
		deploymentProvider, mixed, manyClusterScoped,
		vapProvider, irregularCRDProvider,
		adoptExisting, adoptInvalid,
		proxyAnnotated, proxyNotAnnotated, ipam,
	}

	providersByName = make(map[string]providerimages.ProviderImageManifests, len(allProviderProfiles))
	for _, p := range allProviderProfiles {
		providersByName[p.Name] = p
	}
}

func latestRevision(revisions []operatorv1.ClusterAPIInstallerRevision) operatorv1.ClusterAPIInstallerRevision {
	return slices.MaxFunc(revisions, func(a, b operatorv1.ClusterAPIInstallerRevision) int {
		return cmp.Compare(a.Revision, b.Revision)
	})
}

// addRevision appends a new revision to ClusterAPI.Status.Revisions.
func addRevision(ctx context.Context, providerNames ...string) operatorv1.ClusterAPIInstallerRevision {
	GinkgoHelper()
	return addRevisionWithUnmanagedCRDs(ctx, nil, providerNames...)
}

// addRevisionWithUnmanagedCRDs renders a revision to compute its content ID,
// then appends it to ClusterAPI.Status.Revisions.
func addRevisionWithUnmanagedCRDs(ctx context.Context, unmanagedCRDs []string, providerNames ...string) operatorv1.ClusterAPIInstallerRevision {
	GinkgoHelper()

	// Get current ClusterAPI to determine revision index.
	clusterAPI := &operatorv1.ClusterAPI{}
	Expect(cl.Get(ctx, client.ObjectKey{Name: clusterAPIName}, clusterAPI)).To(Succeed())

	var apiRev operatorv1.ClusterAPIInstallerRevision

	By("Rendering new revision", func() {
		profiles := lookupProfiles(providerNames...)

		// Render the revision to compute the correct content ID.
		rendered, err := revisiongenerator.NewRenderedRevision(profiles, revisiongenerator.WithUnmanagedCRDs(unmanagedCRDs))
		Expect(err).NotTo(HaveOccurred())

		var revisionIndex int64
		if len(clusterAPI.Status.Revisions) == 0 {
			revisionIndex = 1
		} else {
			revisionIndex = latestRevision(clusterAPI.Status.Revisions).Revision + 1
		}

		installerRev, err := rendered.ForInstall("4.18.0-test", revisionIndex)
		Expect(err).NotTo(HaveOccurred())

		apiRev, err = installerRev.ToAPIRevision()
		Expect(err).NotTo(HaveOccurred())
	})

	By("Adding revision to ClusterAPI status", func() {
		clusterAPI.Status.Revisions = append(clusterAPI.Status.Revisions, apiRev)
		clusterAPI.Status.DesiredRevision = apiRev.Name
		Expect(cl.Status().Update(ctx, clusterAPI)).To(Succeed())
	})

	return apiRev
}

func addRevisionAndWaitForSuccess(ctx context.Context, providerNames ...string) {
	GinkgoHelper()

	By("Adding a revision with providers: "+strings.Join(providerNames, ", "), func() {
		revision := addRevision(ctx, providerNames...)
		waitForRevision(ctx, revision.Name)
	})
}

// addEmptyRevision appends a revision with no components.
func addEmptyRevision(ctx context.Context) operatorv1.ClusterAPIInstallerRevision {
	GinkgoHelper()
	return addRevision(ctx)
}

// lookupProfiles maps provider names to their profiles.
func lookupProfiles(names ...string) []providerimages.ProviderImageManifests {
	GinkgoHelper()

	profiles := make([]providerimages.ProviderImageManifests, len(names))
	for i, name := range names {
		Expect(providersByName).To(HaveKey(name), "unknown provider profile: %s", name)
		profiles[i] = providersByName[name]
	}

	return profiles
}

// createFixtures creates ClusterAPI and ClusterOperator singletons.
func createFixtures(ctx context.Context) {
	GinkgoHelper()

	var cleanupObjs []client.Object //nolint:prealloc

	DeferCleanup(func(ctx context.Context) {
		deleteAndWait(ctx, cleanupObjs...)
	})

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift-cluster-api"}}
	Expect(cl.Create(ctx, ns)).To(Succeed())
	cleanupObjs = append(cleanupObjs, ns)

	clusterAPIObj := &operatorv1.ClusterAPI{
		ObjectMeta: metav1.ObjectMeta{Name: clusterAPIName},
		Spec:       &operatorv1.ClusterAPISpec{},
	}
	Expect(cl.Create(ctx, clusterAPIObj)).To(Succeed())
	cleanupObjs = append(cleanupObjs, clusterAPIObj)

	clusterOperatorObj := &configv1.ClusterOperator{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-api"},
	}
	Expect(cl.Create(ctx, clusterOperatorObj)).To(Succeed())
	cleanupObjs = append(cleanupObjs, clusterOperatorObj)
}

// createFixturesWithoutClusterAPI creates only the ClusterOperator (not ClusterAPI).
func createFixturesWithoutClusterAPI(ctx context.Context) {
	GinkgoHelper()

	clusterOperatorObj := &configv1.ClusterOperator{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-api"},
	}
	Expect(cl.Create(ctx, clusterOperatorObj)).To(Succeed())

	DeferCleanup(func(ctx context.Context) {
		deleteAndWait(ctx, clusterOperatorObj)
	})
}

// deleteAndWait deletes objects and waits for them to disappear.
// Tolerates conflicts and not-found errors since the controller
// may be concurrently modifying these objects.
func deleteAndWait(ctx context.Context, objs ...client.Object) {
	GinkgoHelper()

	By("Deleting test objects", func() {
		for _, obj := range objs {
			Expect(cl.Delete(ctx, obj)).To(WithTransform(client.IgnoreNotFound, Succeed()))
		}
	})

	By("Waiting for test objects to be not found", func() {
		for _, obj := range objs {
			Eventually(kWithCtx(ctx).Get(obj)).
				WithContext(ctx).
				WithTimeout(defaultEventuallyTimeout).
				Should(test.BeK8SNotFound())
		}
	})
}

// triggerReconcile sends an event on the channel source to trigger reconciliation.
func triggerReconcile() {
	reconcileCh <- event.TypedGenericEvent[client.Object]{
		Object: &operatorv1.ClusterAPI{
			ObjectMeta: metav1.ObjectMeta{Name: clusterAPIName},
		},
	}
}

// waitForConditions waits for the ClusterOperator to have conditions matching all matchers.
func waitForConditions(ctx context.Context, matchers ...types.GomegaMatcher) {
	GinkgoHelper()

	waitForConditionsWithTimeout(ctx, defaultEventuallyTimeout, matchers...)
}

func waitForConditionsWithTimeout(ctx context.Context, timeout time.Duration, matchers ...types.GomegaMatcher) {
	GinkgoHelper()

	co := &configv1.ClusterOperator{}
	co.SetName("cluster-api")
	Eventually(kWithCtx(ctx).Object(co)).
		WithContext(ctx).
		WithTimeout(timeout).
		Should(HaveField("Status.Conditions", SatisfyAll(matchers...)))
}

// waitForRelatedObjects waits for the ClusterOperator to have relatedObjects matching all matchers.
func waitForRelatedObjects(ctx context.Context, matchers ...types.GomegaMatcher) {
	GinkgoHelper()

	co := &configv1.ClusterOperator{}
	co.SetName("cluster-api")
	Eventually(kWithCtx(ctx).Object(co)).
		WithContext(ctx).
		WithTimeout(defaultEventuallyTimeout).
		Should(HaveField("Status.RelatedObjects", SatisfyAll(matchers...)))
}

// getRelatedObjects returns the current relatedObjects from the ClusterOperator status.
func getRelatedObjects(ctx context.Context) []configv1.ObjectReference {
	GinkgoHelper()

	co := &configv1.ClusterOperator{}
	co.SetName("cluster-api")
	Expect(cl.Get(ctx, client.ObjectKey{Name: "cluster-api"}, co)).To(Succeed())

	return co.Status.RelatedObjects
}

// waitForRevision waits for the given revision to be applied and the controller
// to report Progressing=False.
func waitForRevision(ctx context.Context, revision operatorv1.RevisionName) {
	GinkgoHelper()

	waitForRevisionWithTimeout(ctx, revision, defaultEventuallyTimeout)
}

func waitForRevisionWithTimeout(ctx context.Context, revision operatorv1.RevisionName, timeout time.Duration) {
	GinkgoHelper()

	clusterAPI := &operatorv1.ClusterAPI{
		ObjectMeta: metav1.ObjectMeta{Name: clusterAPIName},
	}

	By(fmt.Sprintf("Waiting up to %s for revision %s to be applied", timeout, revision), func() {
		Eventually(kWithCtx(ctx).Object(clusterAPI)).
			WithContext(ctx).
			WithTimeout(timeout).
			Should(HaveField("Status.CurrentRevision", Equal(revision)))
	})

	By(fmt.Sprintf("Waiting up to %s for Progressing=False after revision %s", timeout, revision), func() {
		waitForConditionsWithTimeout(ctx, timeout,
			test.HaveCondition(conditionTypeProgressing).WithStatus(configv1.ConditionFalse),
		)
	})
}

// setCompatibilityRequirementConditions sets the Admitted condition to True and the Compatible
// condition on a CompatibilityRequirement.
func setCompatibilityRequirementConditions(ctx context.Context, name string, compatible bool) {
	GinkgoHelper()

	toStatus := func(b bool) metav1.ConditionStatus {
		if b {
			return metav1.ConditionTrue
		}

		return metav1.ConditionFalse
	}

	cr := &openshiftapiextensionsv1.CompatibilityRequirement{}
	cr.SetName(name)

	Eventually(kWithCtx(ctx).UpdateStatus(cr, func() {
		cr.Status.Conditions = []metav1.Condition{
			{
				Type:               openshiftapiextensionsv1.CompatibilityRequirementAdmitted,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: cr.Generation,
				LastTransitionTime: metav1.Now(),
				Reason:             "Test",
			},
			{
				Type:               openshiftapiextensionsv1.CompatibilityRequirementCompatible,
				Status:             toStatus(compatible),
				ObservedGeneration: cr.Generation,
				LastTransitionTime: metav1.Now(),
				Reason:             "Test",
			},
		}
	})).
		WithContext(ctx).
		WithTimeout(defaultEventuallyTimeout).
		Should(Succeed())
}
