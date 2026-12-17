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
	"errors"
	"fmt"

	"k8s.io/client-go/tools/clientcmd"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	"github.com/openshift/cluster-capi-operator/e2e/framework"
	"github.com/openshift/cluster-capi-operator/pkg/test"
	"github.com/openshift/cluster-capi-operator/pkg/util"
)

var _ = Describe("[sig-cluster-lifecycle][OCPFeatureGate:ClusterAPIMachineManagement] Cluster API Machine Management", Label("skip-topology:External"), func() {
	BeforeEach(func() {
		if infra.Status.ControlPlaneTopology == configv1.ExternalTopologyMode {
			Skip("Cluster API Machine Management tests are not supported on External topology clusters.")
		}

		if !framework.IsFeatureGateEnabled(ctx, cl, features.FeatureGateClusterAPIMachineManagement) {
			Skip("Feature gate ClusterAPIMachineManagement is not enabled.")
		}
	})

	Context("Controller deployments", func() {
		It("should have the capi-controllers deployment available", func() {
			framework.AssertDeploymentAvailable("capi-controllers", framework.CAPINamespace)
		})
	})

	Context("CRD & API readiness", func() {
		// TODO: revisit once OCPCLOUD-3435 is done
		DescribeTable("should have core Cluster API CRDs installed and established",
			func(crdName string) {
				crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: crdName}}
				Eventually(komega.Object(crd)).WithTimeout(framework.WaitMedium).WithPolling(framework.RetryMedium).Should(
					HaveField("Status.Conditions", test.HaveCondition(apiextensionsv1.Established).WithStatus(apiextensionsv1.ConditionTrue)),
				)
			},
			Entry("clusters CRD", "clusters.cluster.x-k8s.io"),
			Entry("machines CRD", "machines.cluster.x-k8s.io"),
			Entry("machinesets CRD", "machinesets.cluster.x-k8s.io"),
		)
	})

	Context("Management cluster resources", func() {
		It("should have a projected-token management cluster kubeconfig Secret", func() {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-kubeconfig", clusterName),
				Namespace: framework.CAPINamespace,
			}}
			Eventually(komega.Object(secret)).WithTimeout(framework.WaitMedium).WithPolling(framework.RetryMedium).Should(SatisfyAll(
				HaveField("Type", Equal(corev1.SecretType("cluster.x-k8s.io/secret"))),
				HaveField("ObjectMeta.Labels", HaveKeyWithValue("cluster.x-k8s.io/cluster-name", clusterName)),
				HaveField("Data", HaveKey("value")),
			))

			By("validating the kubeconfig uses mounted token and CA files")
			value := secret.Data["value"]
			kubeconfig, err := clientcmd.Load(value)
			Expect(err).NotTo(HaveOccurred())
			cluster := kubeconfig.Clusters["management-cluster"]
			Expect(cluster).NotTo(BeNil())
			Expect(cluster.Server).To(Equal("https://kubernetes.default.svc:443"))
			Expect(cluster.CertificateAuthority).To(Equal("/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"))
			Expect(cluster.CertificateAuthorityData).To(BeEmpty())
			user := kubeconfig.AuthInfos["service-account"]
			Expect(user).NotTo(BeNil())
			Expect(user.TokenFile).To(Equal("/var/run/secrets/kubernetes.io/serviceaccount/token"))
			Expect(user.Token).To(BeEmpty())
			context := kubeconfig.Contexts["management-cluster"]
			Expect(context).NotTo(BeNil())
			Expect(context.Cluster).To(Equal("management-cluster"))
			Expect(context.AuthInfo).To(Equal("service-account"))
			Expect(kubeconfig.CurrentContext).To(Equal("management-cluster"))
		})
	})

	Context("Cluster API Webhook Validation", func() {
		It("should deny deletion of infrastructure cluster resources", Label("Lifecycle:informing"), func() {
			infraTypes, err := util.GetCAPITypesForInfrastructure(infra)
			if errors.Is(err, util.ErrUnsupportedPlatform) {
				Skip(fmt.Sprintf("Infra cluster deletion test not supported on %s", platform))
			}
			Expect(err).ToNot(HaveOccurred())

			infraCluster := infraTypes.Cluster()
			Expect(cl.Get(ctx, client.ObjectKey{Namespace: framework.CAPINamespace, Name: clusterName}, infraCluster)).To(Succeed())

			By(fmt.Sprintf("Attempting to delete %T/%s (dry-run)", infraCluster, clusterName))
			err = cl.Delete(ctx, infraCluster, client.DryRunAll)
			Expect(err).To(HaveOccurred(), "deletion should be denied")
			Expect(err.Error()).To(ContainSubstring("denied"), "error should mention denial")
		})

		It("should enforce webhook validations for Cluster API cluster resources", Label("Lifecycle:informing"), func() {
			switch platform {
			case configv1.AWSPlatformType, configv1.GCPPlatformType:
			default:
				Skip("Cluster API machine webhook tests only supported on AWS and GCP")
			}

			By("Getting the Cluster API cluster object")
			cluster := &clusterv1.Cluster{}
			Expect(cl.Get(ctx, client.ObjectKey{Namespace: framework.CAPINamespace, Name: clusterName}, cluster)).To(Succeed())

			By("Attempting to patch cluster with invalid infrastructureRef kind")
			patch := client.MergeFrom(cluster.DeepCopy())
			cluster.Spec.InfrastructureRef.Kind = "invalid"
			err := cl.Patch(ctx, cluster, patch)
			Expect(err).To(HaveOccurred(), "patching with invalid kind should be rejected")
			Expect(err.Error()).To(ContainSubstring("invalid"), "error should mention the invalid kind")

			By("Attempting to delete the cluster (dry-run)")
			freshCluster := &clusterv1.Cluster{}
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(cluster), freshCluster)).To(Succeed())
			err = cl.Delete(ctx, freshCluster, client.DryRunAll)
			Expect(err).To(HaveOccurred(), "cluster deletion should be denied")
			Expect(err.Error()).Should(MatchRegexp(`(?i)(denied|not allowed)`), "error should indicate deletion was denied")
		})
	})
})

func secretSyncTest() {
	secretKey := client.ObjectKey{
		Namespace: framework.CAPINamespace,
		Name:      "worker-user-data",
	}

	By("Verifying worker-user-data secret exists and capturing its UID")
	secret := &corev1.Secret{}
	Expect(cl.Get(ctx, secretKey, secret)).To(Succeed())
	originalUID := secret.UID

	By("Deleting worker-user-data secret")
	Expect(cl.Delete(ctx, secret)).To(Succeed())

	By("Waiting for secret to be re-created with a new UID")
	recreated := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretKey.Name, Namespace: secretKey.Namespace}}
	Eventually(komega.Object(recreated)).WithTimeout(framework.WaitMedium).WithPolling(framework.RetryMedium).Should(
		HaveField("UID", Not(Equal(originalUID))),
		"worker-user-data secret should be re-created from %s", framework.MAPINamespace)
}
