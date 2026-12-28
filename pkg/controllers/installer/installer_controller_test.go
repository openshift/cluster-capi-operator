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
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openshift/cluster-capi-operator/pkg/operatorstatus"
	"github.com/openshift/cluster-capi-operator/pkg/revisiongenerator"
	"github.com/openshift/cluster-capi-operator/pkg/test"
)

func getConfigMap(ctx context.Context, name string) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	cm.SetName(name)
	cm.SetNamespace("default")

	if err := cl.Get(ctx, client.ObjectKey{Name: name, Namespace: "default"}, cm); err != nil {
		return nil, err
	}

	return cm, nil
}

func checkConfigMap(ctx context.Context, name string) error {
	_, err := getConfigMap(ctx, name)
	return err
}

var _ = Describe("InstallerController", Serial, func() {
	BeforeEach(func(ctx context.Context) {
		createFixtures(ctx)
	}, defaultNodeTimeout)

	AfterEach(func(ctx context.Context) {
		// Ensure all managed objects are deleted between tests by reconciling
		// an empty revision.
		emptyRevision := addEmptyRevision(ctx)
		waitForRevisionWithTimeout(ctx, emptyRevision.Name, cleanupWaitTimeout)
	}, cleanupNodeTimeout)

	// Part 1: Core Installation Lifecycle

	Context("Core Installation Lifecycle", func() {
		It("installs objects from a single revision", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCore)

			cm, err := getConfigMap(ctx, coreCMName)
			Expect(err).NotTo(HaveOccurred())
			Expect(cm.Data).To(HaveKeyWithValue("version", "v1"))
		}, defaultNodeTimeout)

		It("installs a component with both CRDs and non-CRD objects", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerMixed)

			cm, err := getConfigMap(ctx, mixedCMName)
			Expect(err).NotTo(HaveOccurred())
			Expect(cm.Data).To(HaveKeyWithValue("source", "mixed"))
		}, defaultNodeTimeout)

		It("updates objects when a new revision has updated content", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCore)
			addRevisionAndWaitForSuccess(ctx, providerCoreV2)

			cm, err := getConfigMap(ctx, coreCMName)
			Expect(err).NotTo(HaveOccurred())
			Expect(cm.Data).To(HaveKeyWithValue("version", "v2"))
		}, defaultNodeTimeout)

		It("creates new objects when a new revision adds components", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCore)
			addRevisionAndWaitForSuccess(ctx, providerCore, providerInfra)

			cmA, err := getConfigMap(ctx, coreCMName)
			Expect(err).NotTo(HaveOccurred())
			Expect(cmA.Data).To(HaveKeyWithValue("version", "v1"))

			cmB, err := getConfigMap(ctx, infraCMName)
			Expect(err).NotTo(HaveOccurred())
			Expect(cmB.Data).To(HaveKeyWithValue("version", "v1"))
		}, defaultNodeTimeout)

		It("should hold the current revision and retain older resources while IPAM verification is pending", func(ctx context.Context) {
			previous := addRevision(ctx, providerCore)
			waitForRevision(ctx, previous.Name)
			addRevision(ctx, providerIPAM, providerInfra)

			waitForConditions(ctx, test.HaveCondition(conditionTypeProgressing).
				WithStatus(configv1.ConditionTrue).
				WithMessage(ContainSubstring("injected CA bundle")))

			clusterAPI := &operatorv1.ClusterAPI{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: clusterAPIName}, clusterAPI)).To(Succeed())
			Expect(clusterAPI.Status.CurrentRevision).To(Equal(previous.Name))
			Expect(checkConfigMap(ctx, coreCMName)).To(Succeed())
			Expect(checkConfigMap(ctx, infraCMName)).To(Succeed())
		}, defaultNodeTimeout)

		It("deletes objects when a new revision removes components", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCore, providerInfra)

			// Verify both exist initially.
			Expect(checkConfigMap(ctx, coreCMName)).To(Succeed())
			Expect(checkConfigMap(ctx, infraCMName)).To(Succeed())

			addRevisionAndWaitForSuccess(ctx, providerCore)

			// Core ConfigMap should still exist.
			Expect(checkConfigMap(ctx, coreCMName)).To(Succeed())

			// Infra ConfigMap should be deleted via teardown of revision 1.
			Expect(checkConfigMap(ctx, infraCMName)).To(test.BeK8SNotFound())
		}, defaultNodeTimeout)

		It("tears down all objects when an empty revision is added", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCore, providerInfra)

			// Verify objects exist.
			Expect(checkConfigMap(ctx, coreCMName)).To(Succeed())
			Expect(checkConfigMap(ctx, infraCMName)).To(Succeed())

			// Add an empty revision.
			emptyRevision := addEmptyRevision(ctx)
			waitForRevision(ctx, emptyRevision.Name)

			// Both should be deleted.
			Expect(checkConfigMap(ctx, coreCMName)).To(test.BeK8SNotFound())
			Expect(checkConfigMap(ctx, infraCMName)).To(test.BeK8SNotFound())
		}, defaultNodeTimeout)
	})

	Context("Object Management", func() {
		It("restores a modified managed object", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCore)

			// Modify the managed ConfigMap.
			cm, err := getConfigMap(ctx, coreCMName)
			Expect(err).NotTo(HaveOccurred())

			Eventually(kWithCtx(ctx).Update(cm, func() {
				cm.Data["version"] = "modified"
			})).
				WithContext(ctx).
				WithTimeout(defaultEventuallyTimeout).
				Should(Succeed())

			// The controller should restore the original value.
			restored := &corev1.ConfigMap{}
			restored.SetName(coreCMName)
			restored.SetNamespace("default")

			Eventually(kWithCtx(ctx).Object(restored)).
				WithTimeout(defaultEventuallyTimeout).
				WithContext(ctx).
				Should(HaveField("Data", HaveKeyWithValue("version", "v1")))
		}, defaultNodeTimeout)

		It("re-creates a deleted managed object", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCore)

			// Verify the ConfigMap exists.
			cm, err := getConfigMap(ctx, coreCMName)
			Expect(err).NotTo(HaveOccurred())

			// Delete the ConfigMap and wait for it to be not found
			Expect(cl.Delete(ctx, cm)).To(Succeed())

			// The controller should re-create it.
			// We will know it has been recreated because it will exist with a
			// new UID
			recreated := &corev1.ConfigMap{}
			recreated.SetName(coreCMName)
			recreated.SetNamespace("default")

			Eventually(kWithCtx(ctx).Object(recreated)).
				WithTimeout(defaultEventuallyTimeout).
				WithContext(ctx).
				Should(SatisfyAll(
					HaveField("UID", Not(Equal(cm.UID))),
					HaveField("Data", HaveKeyWithValue("version", "v1")),
				))
		}, defaultNodeTimeout)
	})

	Context("Waiting States", func() {
		It("reports WaitingOnExternal when ClusterAPI has no revisions", func(ctx context.Context) {
			// ClusterAPI exists but has no revisions (created by createFixtures).
			// Trigger reconcile to ensure the controller processes it.
			triggerReconcile()

			waitForConditions(ctx,
				test.HaveCondition(conditionTypeProgressing).
					WithStatus(configv1.ConditionTrue).
					WithReason(operatorstatus.ReasonWaitingOnExternal),
			)
		}, defaultNodeTimeout)
	})

	Context("Error Handling", func() {
		It("reports NonRetryableError when a provider profile is missing", func(ctx context.Context) {
			// Write a revision referencing a provider not in our pool.
			clusterAPI := &operatorv1.ClusterAPI{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: clusterAPIName}, clusterAPI)).To(Succeed())

			clusterAPI.Status.Revisions = []operatorv1.ClusterAPIInstallerRevision{
				{
					Name:      "4.18.0-00000000-1",
					Revision:  1,
					ContentID: "0000000000000000000000000000000000000000000000000000000000000000",
					Components: []operatorv1.ClusterAPIInstallerComponent{
						{
							Name: "invalid-provider",
							Source: operatorv1.ClusterAPIInstallerComponentSource{
								Type: operatorv1.InstallerComponentTypeImage,
								Image: operatorv1.ClusterAPIInstallerComponentImage{
									Ref:     "registry.example.com/nonexistent@sha256:0000000000000000000000000000000000000000000000000000000000000000",
									Profile: "default",
								},
							},
						},
					},
				},
			}
			clusterAPI.Status.DesiredRevision = "4.18.0-00000000-1"
			Expect(cl.Status().Update(ctx, clusterAPI)).To(Succeed())

			waitForConditions(ctx,
				test.HaveCondition(conditionTypeProgressing).
					WithStatus(configv1.ConditionFalse).
					WithReason(operatorstatus.ReasonNonRetryableError),
				test.HaveCondition(conditionTypeAvailable).
					WithStatus(configv1.ConditionFalse).
					WithReason(operatorstatus.ReasonNonRetryableError),
			)
		}, defaultNodeTimeout)

		It("reports an error when duplicate objects exist across phases", func(ctx context.Context) {
			// providerCore and providerDupObj both define coreCMName.
			// Including both in a revision should produce a validation error
			// (duplicate object in different phases).
			addRevision(ctx, providerCore, providerDupObj)

			waitForConditions(ctx, SatisfyAll(
				test.HaveCondition(conditionTypeProgressing).
					WithStatus(configv1.ConditionFalse).
					WithReason(operatorstatus.ReasonNonRetryableError).
					WithMessage(ContainSubstring("duplicate object found in phases")),
				test.HaveCondition(conditionTypeAvailable).
					WithStatus(configv1.ConditionFalse),
			))
		}, defaultNodeTimeout)

		It("adopts a pre-existing object when the adopt-existing annotation is set to always", func(ctx context.Context) {
			// Pre-create the ConfigMap that providerAdoptExisting will try to manage.
			cm := &corev1.ConfigMap{}
			cm.SetName(adoptCMName)
			cm.SetNamespace("default")
			cm.Data = map[string]string{"pre-existing": "true"}
			Expect(cl.Create(ctx, cm)).To(Succeed())

			DeferCleanup(func(ctx context.Context) {
				deleteAndWait(ctx, cm)
			})

			// With adopt-existing: always, the controller should adopt the
			// pre-existing object instead of reporting a collision.
			addRevisionAndWaitForSuccess(ctx, providerAdoptExisting)

			// Verify the object was adopted and updated to match the manifest.
			// Note: SSA only manages fields it declares; pre-existing fields
			// owned by other field managers are not removed.
			adopted, err := getConfigMap(ctx, adoptCMName)
			Expect(err).NotTo(HaveOccurred())
			Expect(adopted.Data).To(HaveKeyWithValue("version", "v1"))

			// Verify the adopt-existing annotation was stripped from the cluster object.
			Expect(adopted.GetAnnotations()).NotTo(HaveKey(revisiongenerator.AdoptExistingAnnotation))
		}, defaultNodeTimeout)

		It("reports NonRetryableError when adopt-existing annotation has an invalid value", func(ctx context.Context) {
			// The revision generator won't allow us to create a revision with
			// an invalid adopt-existing annotation, so we have to create it
			// manually. This ensures that the controller can recover from
			// shenanigans.
			profile := providersByName[providerAdoptInvalid]
			clusterAPI := &operatorv1.ClusterAPI{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: clusterAPIName}, clusterAPI)).To(Succeed())
			apiRev := operatorv1.ClusterAPIInstallerRevision{
				Name:      "4.18.0-00000000-1",
				Revision:  int64(len(clusterAPI.Status.Revisions) + 1),
				ContentID: "0000000000000000000000000000000000000000000000000000000000000000",
				Components: []operatorv1.ClusterAPIInstallerComponent{{
					Name: "invalid-provider",
					Source: operatorv1.ClusterAPIInstallerComponentSource{
						Type: operatorv1.InstallerComponentTypeImage,
						Image: operatorv1.ClusterAPIInstallerComponentImage{
							Ref:     operatorv1.ImageDigestFormat(profile.ImageRef),
							Profile: profile.Profile,
						},
					},
				}},
			}
			clusterAPI.Status.Revisions = append(clusterAPI.Status.Revisions, apiRev)
			clusterAPI.Status.DesiredRevision = apiRev.Name
			Expect(cl.Status().Update(ctx, clusterAPI)).To(Succeed())

			waitForConditions(ctx,
				test.HaveCondition(conditionTypeProgressing).
					WithStatus(configv1.ConditionFalse).
					WithReason(operatorstatus.ReasonNonRetryableError),
				test.HaveCondition(conditionTypeAvailable).
					WithStatus(configv1.ConditionFalse).
					WithReason(operatorstatus.ReasonNonRetryableError).
					WithMessage(ContainSubstring("invalid")),
			)
		}, defaultNodeTimeout)

		It("reports NonRetryableError when a collision occurs with an existing object", func(ctx context.Context) {
			// Pre-create the ConfigMap that providerCore will try to manage.
			// With the default CollisionProtectionPrevent, any pre-existing
			// object not already owned by boxcutter triggers a Collision.
			cm := &corev1.ConfigMap{}
			cm.SetName(coreCMName)
			cm.SetNamespace("default")
			cm.Data = map[string]string{"pre-existing": "true"}
			Expect(cl.Create(ctx, cm)).To(Succeed())

			DeferCleanup(func(ctx context.Context) {
				deleteAndWait(ctx, cm)
			})

			addRevision(ctx, providerCore)

			waitForConditions(ctx,
				test.HaveCondition(conditionTypeProgressing).
					WithStatus(configv1.ConditionFalse).
					WithReason(operatorstatus.ReasonNonRetryableError),
				test.HaveCondition(conditionTypeAvailable).
					WithStatus(configv1.ConditionFalse).
					WithReason(operatorstatus.ReasonNonRetryableError).
					WithMessage(ContainSubstring("collision")),
			)
		}, defaultNodeTimeout)

		It("continues reconciling a valid older revision when a newer revision is invalid", func(ctx context.Context) {
			// Install a valid revision first.
			addRevisionAndWaitForSuccess(ctx, providerCore)

			// Add a second revision referencing a non-existent provider.
			// reconcileRevision wraps the error as TerminalError; the older
			// valid revision is still reconciled via the tail handler.
			clusterAPI := &operatorv1.ClusterAPI{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: clusterAPIName}, clusterAPI)).To(Succeed())

			clusterAPI.Status.Revisions = append(clusterAPI.Status.Revisions,
				operatorv1.ClusterAPIInstallerRevision{
					Name:      "4.18.0-00000000-2",
					Revision:  int64(len(clusterAPI.Status.Revisions) + 1),
					ContentID: "0000000000000000000000000000000000000000000000000000000000000000",
					Components: []operatorv1.ClusterAPIInstallerComponent{
						{
							Name: "invalid-provider",
							Source: operatorv1.ClusterAPIInstallerComponentSource{
								Type: operatorv1.InstallerComponentTypeImage,
								Image: operatorv1.ClusterAPIInstallerComponentImage{
									Ref:     "registry.example.com/nonexistent@sha256:0000000000000000000000000000000000000000000000000000000000000000",
									Profile: "default",
								},
							},
						},
					},
				})
			clusterAPI.Status.DesiredRevision = "4.18.0-00000000-2"
			Expect(cl.Status().Update(ctx, clusterAPI)).To(Succeed())

			// The head revision is invalid so isComplete=false with a terminal error.
			// The controller reports NonRetryableError: Progressing=False, Available=False.
			waitForConditions(ctx,
				test.HaveCondition(conditionTypeProgressing).
					WithStatus(configv1.ConditionFalse).
					WithReason(operatorstatus.ReasonNonRetryableError),
				test.HaveCondition(conditionTypeAvailable).
					WithStatus(configv1.ConditionFalse).
					WithReason(operatorstatus.ReasonNonRetryableError),
			)

			// Despite the degraded state, the valid revision's objects should exist.
			cm, err := getConfigMap(ctx, coreCMName)
			Expect(err).NotTo(HaveOccurred())
			Expect(cm.Data).To(HaveKeyWithValue("version", "v1"))

			// Modify the managed ConfigMap to verify drift correction still works.
			// The tracking cache watches are still active, so modifying a managed
			// object triggers re-reconciliation.
			Eventually(kWithCtx(ctx).Update(cm, func() {
				cm.Data["version"] = "modified"
			})).
				WithContext(ctx).
				WithTimeout(defaultEventuallyTimeout).
				Should(Succeed())

			// The controller should restore the original value.
			restored := &corev1.ConfigMap{}
			restored.SetName(coreCMName)
			restored.SetNamespace("default")

			Eventually(kWithCtx(ctx).Object(restored)).
				WithTimeout(defaultEventuallyTimeout).
				WithContext(ctx).
				Should(HaveField("Data", HaveKeyWithValue("version", "v1")))
		}, defaultNodeTimeout)
	})

	Context("Deployment Probes", func() {
		It("waits for Deployment to become Available before proceeding", func(ctx context.Context) {
			var revision operatorv1.ClusterAPIInstallerRevision

			// providerDeployment has InstallOrder=1, providerCore has InstallOrder=10,
			// so the Deployment phase comes first. The controller should wait for
			// the Deployment to become Available before creating the ConfigMap.
			By("adding a revision with a Deployment and a ConfigMap in separate phases", func() {
				revision = addRevision(ctx, providerDeployment, providerCore)

				// The Deployment should be created but the controller should report
				// Progressing=True while the Deployment is not yet Available.
				waitForConditions(ctx,
					test.HaveCondition(conditionTypeProgressing).
						WithStatus(configv1.ConditionTrue).
						WithReason(operatorstatus.ReasonProgressing).
						WithMessage(ContainSubstring("waiting on phase "+providerDeployment)),
				)
			})

			// The Deployment exists but the later-phase ConfigMap should NOT exist yet.
			deploy := &appsv1.Deployment{}
			deploy.SetName(deploymentName)
			deploy.SetNamespace("default")
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(deploy), deploy)).To(Succeed())
			Expect(checkConfigMap(ctx, coreCMName)).To(test.BeK8SNotFound())

			// Simulate the Deployment becoming Available by updating its status.
			By("simulating the Deployment becoming Available", func() {
				Eventually(kWithCtx(ctx).UpdateStatus(deploy, func() {
					deploy.Status.Conditions = []appsv1.DeploymentCondition{
						{
							Type:   appsv1.DeploymentAvailable,
							Status: corev1.ConditionTrue,
							Reason: "MinimumReplicasAvailable",
						},
					}
				})).
					WithContext(ctx).
					WithTimeout(defaultEventuallyTimeout).
					Should(Succeed())
			})

			// Now the controller should complete: later-phase objects created,
			// revision marked as current, Progressing=False.
			waitForRevision(ctx, revision.Name)

			cm, err := getConfigMap(ctx, coreCMName)
			Expect(err).NotTo(HaveOccurred())
			Expect(cm.Data).To(HaveKeyWithValue("version", "v1"))
		}, defaultNodeTimeout)
	})

	Context("RelatedObjects", func() {
		It("does not produce relatedObjects for namespaced-only objects", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCore)
			waitForRelatedObjects(ctx, Equal(staticRelatedObjects()))
		}, defaultNodeTimeout)

		It("produces relatedObjects for non-namespaced objects", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerClusterScoped)
			waitForRelatedObjects(ctx, ContainElement(configv1.ObjectReference{
				Group:    "rbac.authorization.k8s.io",
				Resource: "clusterroles",
				Name:     clusterRoleName,
			}))
		}, defaultNodeTimeout)

		It("produces relatedObjects for namespace objects", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerNamespace)
			waitForRelatedObjects(ctx, ContainElement(configv1.ObjectReference{
				Group:    "",
				Resource: "namespaces",
				Name:     testNamespaceName,
			}))
		}, defaultNodeTimeout)

		It("produces relatedObjects entry for CRD instances", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCRD)

			waitForRelatedObjects(ctx,
				ContainElement(configv1.ObjectReference{
					Group:    testCRDGVK.Group,
					Resource: "testwidgets",
				}),
			)
		}, defaultNodeTimeout)

		It("updates relatedObjects when components change", func(ctx context.Context) {
			numStatic := len(staticRelatedObjects())

			addRevisionAndWaitForSuccess(ctx, providerClusterScoped)
			waitForRelatedObjects(ctx, HaveLen(numStatic+1))

			addRevisionAndWaitForSuccess(ctx, providerClusterScoped, providerClusterScoped2)

			waitForRelatedObjects(ctx,
				HaveLen(numStatic+2),
				ContainElement(configv1.ObjectReference{
					Group:    "rbac.authorization.k8s.io",
					Resource: "clusterroles",
					Name:     clusterRoleName,
				}),
				ContainElement(configv1.ObjectReference{
					Group:    "rbac.authorization.k8s.io",
					Resource: "clusterroles",
					Name:     clusterRole2Name,
				}),
			)
		}, defaultNodeTimeout)

		It("retains relatedObjects while teardown revisions remain", func(ctx context.Context) {
			By("adding a revision with a single ClusterRole", func() {
				addRevisionAndWaitForSuccess(ctx, providerClusterScoped)
				waitForRelatedObjects(ctx, Not(BeEmpty()))
			})

			initial := getRelatedObjects(ctx)

			// Add an empty revision. The old revision remains in the
			// revision list being torn down, so its objects should still
			// appear in relatedObjects for must-gather.
			var emptyRevision operatorv1.ClusterAPIInstallerRevision

			By("adding an empty revision", func() {
				emptyRevision = addEmptyRevision(ctx)
				waitForRevision(ctx, emptyRevision.Name)
			})

			Expect(getRelatedObjects(ctx)).To(Equal(initial))

			// Simulate the revision controller trimming old revisions
			// after currentRevision == desiredRevision. Only the latest
			// (empty) revision remains.
			By("trimming old revisions", func() {
				clusterAPI := &operatorv1.ClusterAPI{}
				Expect(cl.Get(ctx, client.ObjectKey{Name: clusterAPIName}, clusterAPI)).To(Succeed())

				clusterAPI.Status.Revisions = []operatorv1.ClusterAPIInstallerRevision{emptyRevision}
				clusterAPI.Status.DesiredRevision = emptyRevision.Name
				clusterAPI.Status.CurrentRevision = emptyRevision.Name
				Expect(cl.Status().Update(ctx, clusterAPI)).To(Succeed())
			})

			// After trimming, relatedObjects should contain only the
			// static entries because there are no remaining revisions.
			waitForRelatedObjects(ctx, Equal(staticRelatedObjects()))
		}, defaultNodeTimeout)

		It("only includes non-namespaced objects in relatedObjects when mixed with namespaced", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerCore, providerClusterScoped, providerNamespace)
			waitForRelatedObjects(ctx,
				HaveLen(len(staticRelatedObjects())+2),
				ContainElement(configv1.ObjectReference{
					Group:    "rbac.authorization.k8s.io",
					Resource: "clusterroles",
					Name:     clusterRoleName,
				}),
				// Verify Namespace is collected with correct resource name
				ContainElement(configv1.ObjectReference{
					Group:    "",
					Resource: "namespaces",
					Name:     testNamespaceName,
				}),
			)
		}, defaultNodeTimeout)

		It("maintains stable relatedObjects order across reconciles", func(ctx context.Context) {
			addRevisionAndWaitForSuccess(ctx, providerManyClusterScoped)
			waitForRelatedObjects(ctx, Not(BeEmpty()))

			initial := getRelatedObjects(ctx)
			Expect(initial).To(HaveLen(10 + len(staticRelatedObjects())))

			// Perturb a managed object multiple times to trigger re-reconciliation.
			// Each time, verify relatedObjects has not changed.
			// We modify the rules field, which is managed by boxcutter via SSA,
			// so the controller will restore it.
			for i := range 3 {
				cr := &rbacv1.ClusterRole{}
				Expect(cl.Get(ctx, client.ObjectKey{Name: "test-cr-1"}, cr)).To(Succeed())

				Eventually(kWithCtx(ctx).Update(cr, func() {
					cr.Rules = []rbacv1.PolicyRule{
						{Verbs: []string{fmt.Sprintf("perturbation-%d", i)}, APIGroups: []string{""}, Resources: []string{"pods"}},
					}
				})).
					WithContext(ctx).
					WithTimeout(defaultEventuallyTimeout).
					Should(Succeed())

				// Wait for the controller to restore the object.
				restored := &rbacv1.ClusterRole{}
				restored.SetName("test-cr-1")
				Eventually(kWithCtx(ctx).Object(restored)).
					WithTimeout(defaultEventuallyTimeout).
					WithContext(ctx).
					Should(HaveField("Rules", BeEmpty()))

				Expect(getRelatedObjects(ctx)).To(Equal(initial))
			}
		}, defaultNodeTimeout)

		It("resolves resource names correctly via RESTMapper", func(ctx context.Context) {
			numStatic := len(staticRelatedObjects())

			addRevisionAndWaitForSuccess(ctx, providerVAP)

			// Verify ValidatingAdmissionPolicy is collected with correct resource name.
			waitForRelatedObjects(ctx,
				HaveLen(numStatic+1),
				ContainElement(configv1.ObjectReference{
					Group:    "admissionregistration.k8s.io",
					Resource: "validatingadmissionpolicies",
					Name:     vapName,
				}),
			)
		}, defaultNodeTimeout)

		It("uses CRD spec resource name for custom resources, not naive concatenation", func(ctx context.Context) {
			numStatic := len(staticRelatedObjects())

			addRevisionAndWaitForSuccess(ctx, providerIrregularCRD)

			// Verify relatedObjects contains the CRD instance type with correct resource name
			// extracted from the CRD spec.names.plural field (not RESTMapper)
			waitForRelatedObjects(ctx,
				HaveLen(numStatic+1),
				ContainElement(configv1.ObjectReference{
					Group:    "security.example.com",
					Resource: "policies",
				}),
			)
		}, defaultNodeTimeout)
	})
})

var _ = Describe("InstallerController CompatibilityRequirements", Serial, func() {
	testWidgetCRDName := fmt.Sprintf("testwidgets.%s", testCRDGVK.Group)
	testGadgetCRDName := fmt.Sprintf("testgadgets.%s", mixedCRDGVK.Group)
	testWidgetCRName := "ccapio-" + testWidgetCRDName + "-1"
	testGadgetCRName := "ccapio-" + testGadgetCRDName + "-1"

	BeforeEach(func() {
		DeferCleanup(func(ctx context.Context) {
			widgetRequirement := &openshiftapiextensionsv1.CompatibilityRequirement{}
			widgetRequirement.SetName(testWidgetCRName)

			widgetRequirementV2 := &openshiftapiextensionsv1.CompatibilityRequirement{}
			widgetRequirementV2.SetName("ccapio-" + testWidgetCRDName + "-2")

			gadgetRequirement := &openshiftapiextensionsv1.CompatibilityRequirement{}
			gadgetRequirement.SetName(testGadgetCRName)

			coreConfigMap := &corev1.ConfigMap{}
			coreConfigMap.SetName(coreCMName)
			coreConfigMap.SetNamespace("default")
			deleteAndWait(ctx, widgetRequirement, widgetRequirementV2, gadgetRequirement, coreConfigMap)
		})
	})

	AfterEach(func(ctx context.Context) {
		// Tear down managed objects before fixture cleanup removes ClusterAPI.
		emptyRevision := addEmptyRevision(ctx)
		waitForRevision(ctx, emptyRevision.Name)
	}, defaultNodeTimeout)

	It("should gate on Admitted and Compatible conditions", func(ctx context.Context) {
		createFixtures(ctx)
		addRevisionWithUnmanagedCRDs(ctx, []string{testWidgetCRDName}, providerCRD)

		By("verifying the controller is waiting on the compatibility phase")
		waitForConditions(ctx,
			test.HaveCondition(conditionTypeProgressing).
				WithStatus(configv1.ConditionTrue).
				WithReason(operatorstatus.ReasonProgressing).
				WithMessage(ContainSubstring("waiting on phase compatibility-requirements")),
		)

		By("verifying the CompatibilityRequirement was created")

		cr := &openshiftapiextensionsv1.CompatibilityRequirement{}
		cr.SetName(testWidgetCRName)
		Eventually(kWithCtx(ctx).Get(cr)).
			WithContext(ctx).
			WithTimeout(defaultEventuallyTimeout).
			Should(Succeed())

		By("setting Admitted and Compatible to True")
		setCompatibilityRequirementConditions(ctx, testWidgetCRName, true)

		By("verifying the revision completes")

		clusterAPI := &operatorv1.ClusterAPI{}
		Expect(cl.Get(ctx, client.ObjectKey{Name: clusterAPIName}, clusterAPI)).To(Succeed())
		latest := latestRevision(clusterAPI.Status.Revisions)
		waitForRevision(ctx, latest.Name)
	}, defaultNodeTimeout)

	It("should stay progressing when conditions are not set", func(ctx context.Context) {
		createFixtures(ctx)
		addRevisionWithUnmanagedCRDs(ctx, []string{testWidgetCRDName}, providerCRD)

		waitForConditions(ctx,
			test.HaveCondition(conditionTypeProgressing).
				WithStatus(configv1.ConditionTrue).
				WithReason(operatorstatus.ReasonProgressing).
				WithMessage(ContainSubstring("waiting on phase compatibility-requirements")),
		)

		co := &configv1.ClusterOperator{}
		co.SetName("cluster-api")

		Consistently(kWithCtx(ctx).Object(co)).
			WithContext(ctx).
			WithTimeout(2 * time.Second).
			Should(HaveField("Status.Conditions",
				test.HaveCondition(conditionTypeProgressing).WithStatus(configv1.ConditionTrue)))
	}, defaultNodeTimeout)

	It("should block when one of multiple unmanaged CRDs is incompatible", func(ctx context.Context) {
		createFixtures(ctx)
		addRevisionWithUnmanagedCRDs(ctx, []string{testWidgetCRDName, testGadgetCRDName}, providerCRD, providerMixed)

		waitForConditions(ctx,
			test.HaveCondition(conditionTypeProgressing).
				WithStatus(configv1.ConditionTrue).
				WithMessage(ContainSubstring("compatibility-requirements")),
		)

		By("setting one Compatible=True and one Compatible=False")
		setCompatibilityRequirementConditions(ctx, testWidgetCRName, true)
		setCompatibilityRequirementConditions(ctx, testGadgetCRName, false)

		co := &configv1.ClusterOperator{}
		co.SetName("cluster-api")

		Consistently(kWithCtx(ctx).Object(co)).
			WithContext(ctx).
			WithTimeout(2 * time.Second).
			Should(HaveField("Status.Conditions",
				test.HaveCondition(conditionTypeProgressing).WithStatus(configv1.ConditionTrue)))
	}, defaultNodeTimeout)

	It("should repair the previous revision while its CRD is incompatible with a newer revision", func(ctx context.Context) {
		createFixtures(ctx)

		By("installing rev1 with a compatible unmanaged CRD")

		previousRevision := addRevisionWithUnmanagedCRDs(ctx, []string{testWidgetCRDName}, providerCRD, providerCore)
		setCompatibilityRequirementConditions(ctx, testWidgetCRName, true)
		waitForRevision(ctx, previousRevision.Name)

		By("adding rev2 with an incompatible requirement for the same CRD")

		nextRevision := addRevisionWithUnmanagedCRDs(ctx, []string{testWidgetCRDName}, providerCRD, providerCoreV2)
		nextRequirementName := fmt.Sprintf("ccapio-%s-%d", testWidgetCRDName, nextRevision.Revision)
		setCompatibilityRequirementConditions(ctx, nextRequirementName, false)
		waitForConditions(ctx,
			test.HaveCondition(conditionTypeProgressing).
				WithStatus(configv1.ConditionTrue).
				WithMessage(ContainSubstring("compatibility-requirements")),
		)

		By("verifying rev1 still repairs its objects")

		cm, err := getConfigMap(ctx, coreCMName)
		Expect(err).NotTo(HaveOccurred())
		Eventually(kWithCtx(ctx).Update(cm, func() {
			cm.Data["version"] = "drift"
		})).WithContext(ctx).Should(Succeed())
		Eventually(kWithCtx(ctx).Object(cm)).WithContext(ctx).Should(
			HaveField("Data", HaveKeyWithValue("version", "v1")),
			"the current revision should repair drift while rev2 is blocked",
		)

		By("verifying the current revision has not advanced")

		clusterAPI := &operatorv1.ClusterAPI{}
		clusterAPI.SetName(clusterAPIName)
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(clusterAPI), clusterAPI)).To(Succeed())
		Expect(clusterAPI).To(SatisfyAll(
			HaveField("Status.CurrentRevision", Equal(previousRevision.Name)),
			HaveField("Status.DesiredRevision", Equal(nextRevision.Name)),
		))

		By("completing rev2 and retiring rev1's requirement")
		setCompatibilityRequirementConditions(ctx, nextRequirementName, true)
		waitForRevision(ctx, nextRevision.Name)

		previousRequirement := &openshiftapiextensionsv1.CompatibilityRequirement{}
		previousRequirement.SetName(testWidgetCRName)
		Eventually(kWithCtx(ctx).Get(previousRequirement)).WithContext(ctx).Should(test.BeK8SNotFound(),
			"the old requirement should be removed only after the new revision succeeds")
	}, defaultNodeTimeout)

	It("should leave previous revision running while blocked", func(ctx context.Context) {
		createFixtures(ctx)

		By("installing rev1 normally")
		addRevisionAndWaitForSuccess(ctx, providerCore)
		Expect(checkConfigMap(ctx, coreCMName)).To(Succeed())

		By("adding rev2 with an unmanaged CRD")
		addRevisionWithUnmanagedCRDs(ctx, []string{testWidgetCRDName}, providerCore, providerCRD)

		waitForConditions(ctx,
			test.HaveCondition(conditionTypeProgressing).
				WithStatus(configv1.ConditionTrue).
				WithMessage(ContainSubstring("compatibility-requirements")),
		)

		By("verifying rev1 objects still exist")

		cm, err := getConfigMap(ctx, coreCMName)
		Expect(err).NotTo(HaveOccurred())
		Expect(cm.Data).To(HaveKeyWithValue("version", "v1"))
	}, defaultNodeTimeout)

	It("should preserve a CRD when handing it off as unmanaged", func(ctx context.Context) {
		createFixtures(ctx)

		By("installing rev1 with a managed CRD")
		addRevisionAndWaitForSuccess(ctx, providerCRD)

		managedCRD := &apiextensionsv1.CustomResourceDefinition{}
		managedCRD.SetName(testWidgetCRDName)
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(managedCRD), managedCRD)).To(Succeed(),
			"managed CRD should exist after rev1 completes")

		By("adding rev2 with the CRD unmanaged")

		revision := addRevisionWithUnmanagedCRDs(ctx, []string{testWidgetCRDName}, providerCRD)
		requirement := &openshiftapiextensionsv1.CompatibilityRequirement{}
		requirement.SetName(fmt.Sprintf("ccapio-%s-%d", testWidgetCRDName, revision.Revision))
		Eventually(kWithCtx(ctx).Get(requirement)).WithContext(ctx).Should(Succeed(),
			"rev2 should create a CompatibilityRequirement for the unmanaged CRD")
		setCompatibilityRequirementConditions(ctx, requirement.Name, true)

		By("waiting for rev2 to complete")
		waitForRevision(ctx, revision.Name)

		By("verifying teardown orphaned the CRD")
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(managedCRD), managedCRD)).To(Succeed(),
			"old-revision teardown should orphan rather than delete the unmanaged CRD")
	}, defaultNodeTimeout)
})

var _ = Describe("InstallerController without ClusterAPI", Serial, func() {
	It("reports WaitingOnExternal when ClusterAPI does not exist", func(ctx context.Context) {
		createFixturesWithoutClusterAPI(ctx)

		// Trigger reconciliation via the channel source since no ClusterAPI
		// object exists for the For() watch.
		triggerReconcile()

		waitForConditions(ctx,
			test.HaveCondition(conditionTypeProgressing).
				WithStatus(configv1.ConditionTrue).
				WithReason(operatorstatus.ReasonWaitingOnExternal),
		)
	}, defaultNodeTimeout)
})

func TestInstallerControllerError(t *testing.T) {
	c := &InstallerController{}

	t.Run("only terminal errors returns non-retryable error", func(t *testing.T) {
		g := NewWithT(t)

		termErr := reconcile.TerminalError(fmt.Errorf("provider not found"))
		result := c.error([]error{termErr})

		g.Expect(errors.Is(result.Error(), reconcile.TerminalError(nil))).To(BeTrue())
		g.Expect(result.Error()).To(MatchError(ContainSubstring("provider not found")))
	})

	t.Run("only non-terminal errors returns retryable error", func(t *testing.T) {
		g := NewWithT(t)

		transientErr := fmt.Errorf("connection refused")
		result := c.error([]error{transientErr})

		g.Expect(errors.Is(result.Error(), reconcile.TerminalError(nil))).To(BeFalse())
		g.Expect(result.Error()).To(MatchError(ContainSubstring("connection refused")))
	})

	t.Run("a pending IPAM handoff makes older terminal errors retryable", func(t *testing.T) {
		g := NewWithT(t)

		termErr := reconcile.TerminalError(fmt.Errorf("provider not found"))
		result := c.incomplete([]string{"waiting for conversion"}, []error{termErr}, true)

		g.Expect(errors.Is(result.Error(), reconcile.TerminalError(nil))).To(BeFalse())
		g.Expect(errors.Is(result.Error(), errIPAMHandoff)).To(BeTrue())
		g.Expect(result.Error()).To(MatchError(ContainSubstring("provider not found")))
		g.Expect(result.Error()).To(MatchError(ContainSubstring("waiting for conversion")))
	})

	t.Run("mixed terminal and non-terminal errors returns retryable error", func(t *testing.T) {
		g := NewWithT(t)

		termErr := reconcile.TerminalError(fmt.Errorf("provider not found"))
		transientErr := fmt.Errorf("connection refused")
		result := c.error([]error{termErr, transientErr})

		g.Expect(errors.Is(result.Error(), reconcile.TerminalError(nil))).To(BeFalse())
		g.Expect(result.Error()).To(MatchError(ContainSubstring("provider not found")))
		g.Expect(result.Error()).To(MatchError(ContainSubstring("connection refused")))
	})
}
