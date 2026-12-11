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
package upgradeable

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	assessment "github.com/openshift/cluster-capi-operator/pkg/controllers/upgradeable/pods"
	"github.com/openshift/cluster-capi-operator/pkg/operatorstatus"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/client-go/tools/record"
)

const (
	// clusterVersionName is the name of the cluster global ClusterVersion resource.
	clusterVersionName = "version"
	clusterAPIName     = "cluster"

	controllerName = "UpgradeableController"

	// ResultGenerator is the controller result generator for the UpgradeableController.
	ResultGenerator = operatorstatus.ControllerResultGenerator(controllerName)

	// assessmentPodFailedReason is the event reason reported when an assessment pod exits in failure.
	assessmentPodFailedReason = "AssessmentPodFailed"

	// reportedFailuresLimit bounds the recorded failure fingerprints. Events are not
	// durable, so forgetting the oldest fingerprint only risks re-reporting a failure
	// that has long since been superseded.
	reportedFailuresLimit = 32
)

// UpgradeableController assesses whether the cluster is compatible with the
// Cluster API components of the next minor release, and reports the result in
// the Upgradeable condition of the cluster-api ClusterOperator.
type UpgradeableController struct {
	client.Client
	ContainerImage string
	Recorder       record.EventRecorder

	reportedFailuresMu sync.Mutex
	reportedFailures   []string
}

// Reconcile reports the controller status on the cluster-api ClusterOperator.
func (r *UpgradeableController) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx).WithName(controllerName)
	log.Info("Reconciling upgradeability")

	reconcileResult := r.reconcile(ctx)

	// Publish every outcome, including waiting and errors, so a verdict from a
	// previous assessment cannot remain visible while the next one is incomplete.
	if err := reconcileResult.WriteClusterOperatorStatus(ctx, log, r.Client); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to write conditions: %w", err)
	}

	return reconcileResult.Result()
}

// reportPodFailure emits an event carrying the failure detail of an assessment pod,
// unless that failure has already been reported. Failed pods are recreated under the
// same fixed name with a new UID, which defeats the client-go event correlator's
// aggregation, so repeats are collapsed here instead.
func (r *UpgradeableController) reportPodFailure(pod *corev1.Pod, detail string) {
	if r.Recorder == nil {
		return
	}

	fingerprint := podFailureFingerprint(pod, detail)

	r.reportedFailuresMu.Lock()
	if slices.Contains(r.reportedFailures, fingerprint) {
		r.reportedFailuresMu.Unlock()

		return
	}

	if len(r.reportedFailures) >= reportedFailuresLimit {
		r.reportedFailures = r.reportedFailures[1:]
	}

	r.reportedFailures = append(r.reportedFailures, fingerprint)
	r.reportedFailuresMu.Unlock()

	r.Recorder.Event(pod, corev1.EventTypeWarning, assessmentPodFailedReason, detail)
}

// clearReportedFailures forgets reported failures so that a failure after the
// current assessment step succeeded is reported again.
func (r *UpgradeableController) clearReportedFailures() {
	r.reportedFailuresMu.Lock()
	defer r.reportedFailuresMu.Unlock()

	r.reportedFailures = nil
}

// podFailureFingerprint identifies a failure by the assessment which produced it, so
// that the same detail recurring in a later assessment is a new failure.
func podFailureFingerprint(pod *corev1.Pod, detail string) string {
	labels := pod.GetLabels()

	return strings.Join([]string{pod.Name, labels[assessment.CurrentVersionLabel], labels[assessment.TargetVersionLabel], detail}, "\x00")
}

// SetupWithManager sets up the controller with the Manager.
// The controller has no primary object and its Reconcile ignores the
// request, but all watches must map to the same target so that their events
// coalesce in the single workqueue.
func (r *UpgradeableController) SetupWithManager(mgr ctrl.Manager) error {
	r.Recorder = mgr.GetEventRecorderFor(controllerName)

	if err := ctrl.NewControllerManagedBy(mgr).
		Named(controllerName).
		// Notify on changes to the ClusterOperator state owned by this
		// controller: its health sub-conditions and the Upgradeable verdict.
		// This keeps a status write skipped against a stale informer
		// self-correcting.
		Watches(
			&configv1.ClusterOperator{},
			handler.EnqueueRequestsFromMapFunc(operatorstatus.ToClusterOperator),
			builder.WithPredicates(operatorstatus.ClusterOperatorOwnedStateChanged(
				ResultGenerator,
				operatorstatus.OwnedConditions(configv1.OperatorUpgradeable),
			)),
		).
		// Notify on changes to availableUpdates or conditionalUpdates
		Watches(
			&configv1.ClusterVersion{},
			handler.EnqueueRequestsFromMapFunc(operatorstatus.ToClusterOperator),
			builder.WithPredicates(clusterVersionUpdatesChanged()),
		).
		// Notify on changes to the ClusterAPI configuration.
		Watches(
			&operatorv1.ClusterAPI{},
			handler.EnqueueRequestsFromMapFunc(operatorstatus.ToClusterOperator),
			builder.WithPredicates(
				predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == clusterAPIName }),
				predicate.GenerationChangedPredicate{},
			),
		).
		// Ownership and recorded storage versions can affect upgradeability without
		// changing schemas or producing a new compatibility verdict.
		Watches(&apiextensionsv1.CustomResourceDefinition{}, handler.EnqueueRequestsFromMapFunc(operatorstatus.ToClusterOperator), builder.WithPredicates(crdUpgradeableStateChanged())).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(operatorstatus.ToClusterOperator), builder.WithPredicates(managedAssessment())).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(operatorstatus.ToClusterOperator), builder.WithPredicates(managedAssessment())).
		// CRD remediation changes verdicts without changing the target version, so
		// these events are not filtered to generation changes. Only conclusive
		// verdicts can change the published condition, and intermediate ones
		// cannot be acted on anyway.
		Watches(&openshiftapiextensionsv1.CompatibilityRequirement{}, handler.EnqueueRequestsFromMapFunc(operatorstatus.ToClusterOperator), builder.WithPredicates(managedAssessment(), conclusiveVerdictChanged())).
		Complete(r); err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}

	return nil
}

// clusterVersionUpdatesChanged returns a predicate that triggers on create
// events for the version ClusterVersion, and on update events when
// status.desired.version, status.availableUpdates or status.conditionalUpdates have changed.
func clusterVersionUpdatesChanged() predicate.Funcs {
	isClusterVersion := func(obj runtime.Object) bool {
		clusterVersion, ok := obj.(*configv1.ClusterVersion)
		return ok && clusterVersion.GetName() == clusterVersionName
	}

	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isClusterVersion(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !isClusterVersion(e.ObjectNew) {
				return false
			}

			oldCV, _ := e.ObjectOld.(*configv1.ClusterVersion)
			newCV, _ := e.ObjectNew.(*configv1.ClusterVersion)

			return oldCV.Status.Desired.Version != newCV.Status.Desired.Version ||
				!equality.Semantic.DeepEqual(oldCV.Status.AvailableUpdates, newCV.Status.AvailableUpdates) ||
				!equality.Semantic.DeepEqual(oldCV.Status.ConditionalUpdates, newCV.Status.ConditionalUpdates)
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return false },
		GenericFunc: func(e event.GenericEvent) bool { return false },
	}
}

func managedAssessment() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetLabels()[assessment.ManagedLabel] == assessment.ManagedLabelValue
	})
}

// crdUpgradeableStateChanged watches the two live CRD fields that can change an
// upgradeability verdict without a new target assessment: installer ownership and
// recorded storage versions.
func crdUpgradeableStateChanged() predicate.Predicate {
	return predicate.Or(predicate.LabelChangedPredicate{}, storedVersionsChanged())
}

// storedVersionsChanged detects status updates that do not change an object's
// generation or labels. This lets remediation, including a storage migrator
// removing an obsolete recorded version, promptly restore Upgradeable=True.
func storedVersionsChanged() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCRD, oldIsCRD := e.ObjectOld.(*apiextensionsv1.CustomResourceDefinition)

			newCRD, newIsCRD := e.ObjectNew.(*apiextensionsv1.CustomResourceDefinition)
			if !oldIsCRD || !newIsCRD {
				return false
			}

			return !slices.Equal(oldCRD.Status.StoredVersions, newCRD.Status.StoredVersions)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// conclusiveVerdictChanged passes creation and deletion through, and limits
// updates to requirements whose verdict could be published.
func conclusiveVerdictChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			requirement, ok := e.ObjectNew.(*openshiftapiextensionsv1.CompatibilityRequirement)

			return ok && conclusiveVerdict(requirement)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}
