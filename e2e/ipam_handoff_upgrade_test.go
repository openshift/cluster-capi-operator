// Copyright 2026 Red Hat, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package e2e

import (
	"context"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/cluster-capi-operator/e2e/framework"
)

const (
	ipamHandoffUpgradeImageEnv = "IPAM_HANDOFF_UPGRADE_IMAGE"
	ipamHandoffPodDenial       = "IPAM handoff test is holding the core manager"
	ipamCoreDeployment         = "capi-controller-manager"
	ipamCoreConversionService  = "capi-webhook-service"
)

// This opt-in test upgrades the active cluster. Run it on a disposable
// Default cluster with standalone conversion and supply the target payload
// through IPAM_HANDOFF_UPGRADE_IMAGE. On disconnected clusters, set it to
// the mirrored release payload.
var _ = Describe("[sig-cluster-lifecycle][OCPFeatureGate:ClusterAPIOperator] Cluster API IPAM handoff upgrade", Serial, func() {
	It("should keep standalone conversion working until the core webhook is available", NodeTimeout(110*time.Minute), func(specCtx SpecContext) {
		targetImage := strings.TrimSpace(os.Getenv(ipamHandoffUpgradeImageEnv))
		if targetImage == "" {
			Skip("Set " + ipamHandoffUpgradeImageEnv + " to run this upgrade on a disposable cluster")
		}

		if IsMicroShift || infra.Status.ControlPlaneTopology == configv1.ExternalTopologyMode {
			Skip("This upgrade requires a self-managed OpenShift cluster")
		}

		versionKey := client.ObjectKey{Name: "version"}
		cv := &configv1.ClusterVersion{}
		Expect(cl.Get(specCtx, versionKey, cv)).To(Succeed(), "failed to read ClusterVersion/version on the source cluster")
		Expect(cv.Status.History).NotTo(BeEmpty(), "ClusterVersion/version must have update history before the handoff test")
		Expect(cv.Status.History[0].State).To(Equal(configv1.CompletedUpdate), "the source cluster must have completed its last update")
		sourceVersion := cv.Status.Desired.Version
		Expect(targetImage).NotTo(Equal(cv.Status.Desired.Image), "the target payload must differ from the current image")
		expectIPAMOperatorVersion(specCtx, Default, sourceVersion)

		fg := &configv1.FeatureGate{}
		Expect(cl.Get(specCtx, client.ObjectKey{Name: "cluster"}, fg)).To(Succeed(), "failed to read FeatureGate/cluster before seeding IPAM objects")
		Expect(fg.Spec.FeatureSet).To(Equal(configv1.Default), "the handoff requires the Default feature set")
		Expect(cv.Status.Capabilities.EnabledCapabilities).To(ContainElement(configv1.ClusterVersionCapabilityClusterAPI), "the ClusterAPI capability must be enabled before the upgrade")
		Expect(framework.IsFeatureGateEnabled(specCtx, cl, features.FeatureGateClusterAPIOperator)).To(BeTrue(), "the source cluster must run the Cluster API operator")
		Expect(framework.IsFeatureGateEnabled(specCtx, cl, features.FeatureGateClusterAPIMachineManagement)).To(BeFalse(), "the source cluster must use standalone IPAM conversion")

		By("Seeding an address and a claim while standalone conversion is active")
		framework.AssertDeploymentAvailable(ipamConversionWebhookName, framework.CAPINamespace)
		expectIPAMConversionEndpoint(specCtx, Default, ipamConversionWebhookName)

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "ipam-handoff-"}}
		framework.CreateAndCleanup(specCtx, cl, namespace)
		claim := newIPAMConversionObject("IPAddressClaim", namespace.Name)
		claim.SetName("claim")
		framework.CreateAndCleanup(specCtx, cl, claim)

		address := newIPAMConversionObject("IPAddress", namespace.Name)
		address.SetName("address")
		framework.CreateAndCleanup(specCtx, cl, address)
		Expect(unstructured.SetNestedField(claim.Object, address.GetName(), "status", "addressRef", "name")).To(Succeed(), "failed to set IPAddressClaim/claim status to reference IPAddress/address")
		Expect(cl.Status().Update(specCtx, claim)).To(Succeed(), "failed to persist IPAddressClaim/claim status before the upgrade")
		expectSeededIPAMConversion(specCtx, Default, address, claim)

		By("Blocking core manager pod creation and requesting the target release")

		binding := blockCoreManagerPods(specCtx)

		Expect(cl.Get(specCtx, versionKey, cv)).To(Succeed(), "failed to read ClusterVersion before requesting the target release")
		Expect(cv.Status.Desired.Version).To(Equal(sourceVersion), "the cluster version changed while seeding IPAM objects")

		beforeUpdate := cv.DeepCopy()
		cv.Spec.DesiredUpdate = &configv1.Update{Image: targetImage}
		Expect(cl.Patch(specCtx, cv, client.MergeFromWithOptions(beforeUpdate, client.MergeFromWithOptimisticLock{}))).To(Succeed(), "failed to request the target release")

		var targetVersion string

		Eventually(func(g Gomega) {
			g.Expect(cl.Get(specCtx, versionKey, cv)).To(Succeed(), "failed to read ClusterVersion/version while waiting for the target release")
			g.Expect(cv.Status.Desired.Image).To(Equal(targetImage),
				"ClusterVersion/version has not selected the requested payload. Current conditions\n%+v", cv.Status.Conditions)
			g.Expect(cv.Status.Desired.Version).NotTo(BeEmpty(), "ClusterVersion/version has not reported a version for the target payload")
			g.Expect(cv.Status.Desired.Version).NotTo(Equal(sourceVersion), "ClusterVersion/version still reports the source release as desired")
			targetVersion = cv.Status.Desired.Version

			manager := &appsv1.Deployment{}
			g.Expect(cl.Get(specCtx, client.ObjectKey{Namespace: framework.CAPINamespace, Name: ipamCoreDeployment}, manager)).To(Succeed(), "failed to read Deployment/%s while waiting for pod creation to be blocked", ipamCoreDeployment)
			g.Expect(manager.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", Equal(appsv1.DeploymentReplicaFailure)),
				HaveField("Status", Equal(corev1.ConditionTrue)),
				HaveField("Message", ContainSubstring(ipamHandoffPodDenial)),
			)), "the admission policy did not block core manager pod creation")
		}).WithContext(specCtx).WithTimeout(60*time.Minute).WithPolling(framework.RetryMedium).Should(Succeed(), "the upgrade did not reach the blocked core manager rollout")

		By("Checking that both CRDs still use standalone and the upgrade is waiting")
		Consistently(func(g Gomega) {
			expectIPAMConversionEndpoint(specCtx, g, ipamConversionWebhookName)
			expectSeededIPAMConversion(specCtx, g, address, claim)
			expectIPAMOperatorVersion(specCtx, g, sourceVersion)
			g.Expect(cl.Get(specCtx, versionKey, cv)).To(Succeed(), "failed to read ClusterVersion/version while the core manager was blocked")
			g.Expect(cv.Status.History).NotTo(BeEmpty(), "ClusterVersion/version must record update history during the blocked rollout")
			g.Expect(cv.Status.History[0]).To(SatisfyAll(
				HaveField("Version", Equal(targetVersion)),
				HaveField("State", Equal(configv1.PartialUpdate)),
			), "the target update must remain partial while the core manager is blocked")
		}).WithContext(specCtx).WithTimeout(45*time.Second).WithPolling(framework.RetryMedium).Should(Succeed(), "standalone conversion and the source operator version must be preserved during the blocked rollout")

		By("Allowing the core manager to start and waiting for the handoff")
		framework.DeleteAndWait(specCtx, cl, binding)
		Eventually(func(g Gomega) {
			expectIPAMConversionEndpoint(specCtx, g, ipamCoreConversionService)
			expectSeededIPAMConversion(specCtx, g, address, claim)
			expectIPAMOperatorVersion(specCtx, g, targetVersion)
			clusterAPI := &operatorv1.ClusterAPI{}
			g.Expect(cl.Get(specCtx, client.ObjectKey{Name: "cluster"}, clusterAPI)).To(Succeed(), "failed to read ClusterAPI/cluster after unblocking the core manager")
			g.Expect(clusterAPI.Status.DesiredRevision).NotTo(BeEmpty(), "ClusterAPI/cluster has not reported a desired revision after handoff")
			g.Expect(clusterAPI.Status.CurrentRevision).To(Equal(clusterAPI.Status.DesiredRevision), "ClusterAPI/cluster has not finished installing the desired revision")
		}).WithContext(specCtx).WithTimeout(framework.WaitLong).WithPolling(framework.RetryMedium).Should(Succeed(), "IPAM conversion and the installer did not converge after the core manager was unblocked")

		Eventually(func(g Gomega) {
			g.Expect(cl.Get(specCtx, versionKey, cv)).To(Succeed(), "failed to read ClusterVersion/version while waiting for upgrade completion")
			g.Expect(cv.Status.History).NotTo(BeEmpty(), "ClusterVersion/version must record update history after the IPAM handoff")
			g.Expect(cv.Status.History[0]).To(SatisfyAll(
				HaveField("Version", Equal(targetVersion)),
				HaveField("State", Equal(configv1.CompletedUpdate)),
			), "ClusterVersion/version has not recorded the target update as complete")
		}).WithContext(specCtx).WithTimeout(30*time.Minute).WithPolling(framework.RetryMedium).Should(Succeed(), "the upgrade did not complete after the IPAM handoff")
		Expect(framework.IsFeatureGateEnabled(specCtx, cl, features.FeatureGateClusterAPIMachineManagement)).To(BeTrue(), "machine management must be enabled after the upgrade")
		framework.AssertDeploymentAvailable(ipamConversionWebhookName, framework.CAPINamespace)
		Expect(cl.Get(specCtx, client.ObjectKey{Namespace: framework.CAPINamespace, Name: ipamConversionWebhookName}, &corev1.Service{})).To(Succeed(), "the standalone Service must remain deployed after the handoff")
	})
})

// blockCoreManagerPods prevents new core manager pods during the test. Deleting
// the returned binding allows the rollout to resume.
func blockCoreManagerPods(specCtx context.Context) *admissionv1.ValidatingAdmissionPolicyBinding {
	GinkgoHelper()

	policy := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "ipam-handoff-"},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionv1.Fail),
			MatchConstraints: &admissionv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": framework.CAPINamespace}},
				ObjectSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
					"cluster.x-k8s.io/provider": "cluster-api",
					"control-plane":             "controller-manager",
				}},
				ResourceRules: []admissionv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionv1.RuleWithOperations{
						Operations: []admissionv1.OperationType{admissionv1.Create},
						Rule:       admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
					},
				}},
			},
			Validations: []admissionv1.Validation{{Expression: "false", Message: ipamHandoffPodDenial}},
		},
	}
	framework.CreateAndCleanup(specCtx, cl, policy)

	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: policy.Name},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: policy.Name, ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	framework.CreateAndCleanup(specCtx, cl, binding)

	return binding
}

// expectIPAMConversionEndpoint checks that both IPAM CRDs point to the given
// conversion Service.
func expectIPAMConversionEndpoint(ctx context.Context, g Gomega, service string) {
	GinkgoHelper()

	for _, plural := range []string{"ipaddresses", "ipaddressclaims"} {
		name := plural + "." + ipamConversionGroup
		crd := &apiextensionsv1.CustomResourceDefinition{}
		g.Expect(cl.Get(ctx, client.ObjectKey{Name: name}, crd)).To(Succeed(), "failed to read the conversion configuration for %s", name)
		g.Expect(crd.Spec.Conversion).To(HaveValue(HaveField("Webhook.ClientConfig.Service.Name", Equal(service))), "expected %s to use %s for conversion", name, service)
	}
}

// expectSeededIPAMConversion reads each seeded object through all three IPAM API
// versions and checks its UID, spec, and any claim's address reference.
func expectSeededIPAMConversion(ctx context.Context, g Gomega, objects ...*unstructured.Unstructured) {
	GinkgoHelper()

	for _, original := range objects {
		for _, version := range []string{"v1alpha1", "v1beta1", "v1beta2"} {
			converted := &unstructured.Unstructured{}
			converted.SetAPIVersion(ipamConversionGroup + "/" + version)
			converted.SetKind(original.GetKind())
			g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(original), converted)).To(Succeed(), "failed to read %s through %s", original.GetKind(), version)
			g.Expect(converted.GetUID()).To(Equal(original.GetUID()), "conversion changed the UID of %s through %s", original.GetKind(), version)
			g.Expect(converted.Object["spec"]).To(Equal(original.Object["spec"]), "conversion changed the spec of %s through %s", original.GetKind(), version)

			if original.GetKind() == "IPAddressClaim" {
				g.Expect(converted.Object["status"]).To(HaveKeyWithValue("addressRef", HaveKeyWithValue("name", "address")), "claim conversion lost the address reference through %s", version)
			}
		}
	}
}

// expectIPAMOperatorVersion checks the operator version reported by ClusterOperator/cluster-api.
func expectIPAMOperatorVersion(ctx context.Context, g Gomega, version string) {
	GinkgoHelper()

	co := &configv1.ClusterOperator{}
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: "cluster-api"}, co)).To(Succeed(), "failed to read ClusterOperator/cluster-api while checking operator version %s", version)
	g.Expect(co.Status.Versions).To(ContainElement(configv1.OperandVersion{Name: "operator", Version: version}), "expected the Cluster API operator to report version %s", version)
}
