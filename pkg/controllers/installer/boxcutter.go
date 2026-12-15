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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"pkg.package-operator.run/boxcutter"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cluster-capi-operator/pkg/revisiongenerator"
	"github.com/openshift/cluster-capi-operator/pkg/util"
)

// toBoxcutterRevision converts an InstallerRevision to a boxcutter.Revision.
// Each component in an InstallerRevision contains a parsed collection of
// objects with no further ordering. toBoxcutterRevision creates a Revision
// containing the following phases for each of these components:
// - a phase for the component's CRDs, if any
// - a phase for the component's remaining objects, if any
//
// Although this is not yet the case, toBoxcutterRevision is intended to capture
// all processing required only at installation time. Ideally InstallerRevision
// will contain only parsed versions of exactly what was in provider manifests
// without any further processing. That processing should be done here.
func toBoxcutterRevision(
	installerRevision revisiongenerator.InstallerRevision,
	proxyEnvVars []corev1.EnvVar,
	collectObjects func(obj *unstructured.Unstructured),
) (boxcutter.Revision, error) {
	probeOpts := []boxcutter.PhaseReconcileOption{
		boxcutter.WithProbe(boxcutter.ProgressProbeType, progressProbe()),
	}

	var phases []boxcutter.Phase

	addPhase := func(name string, objects []*unstructured.Unstructured) {
		if len(objects) == 0 {
			return
		}

		objects, adoptOpts := processAdoptExistingAnnotations(objects)
		bcPhase := boxcutter.NewPhase(name, util.SliceMap(objects, toClientObject)).
			WithReconcileOptions(append(probeOpts, adoptOpts...)...)

		phases = append(phases, bcPhase)
	}

	unmanagedSet := sets.New(installerRevision.UnmanagedCRDs()...)

	var compatObjects []*unstructured.Unstructured

	for _, component := range installerRevision.Components() {
		transformed, compat, err := transformProviderObjects(component, proxyEnvVars, unmanagedSet, installerRevision.RevisionIndex(), collectObjects)
		if err != nil {
			return nil, err
		}

		compatObjects = append(compatObjects, compat...)

		// Step 2: Split transformed objects into CRDs and non-CRDs, build phases.
		var crds, objects []*unstructured.Unstructured

		for _, obj := range transformed {
			if isCRD(obj) {
				crds = append(crds, obj)
			} else {
				objects = append(objects, obj)
			}
		}

		addPhase(component.Name()+"-crds", crds)
		addPhase(component.Name(), objects)
	}

	// Prepend compatibility phase before all component phases.
	if len(compatObjects) > 0 {
		compatPhase := boxcutter.NewPhase("compatibility-requirements", util.SliceMap(compatObjects, toClientObject)).
			WithReconcileOptions(probeOpts...)
		phases = append([]boxcutter.Phase{compatPhase}, phases...)
	}

	return boxcutter.NewRevision(
		string(installerRevision.RevisionName()),
		installerRevision.RevisionIndex(),
		phases,
	), nil
}

// ValidateRevision validates the installation-time transformations applied by
// toBoxcutterRevision before the revision controller records a new revision.
func ValidateRevision(revision revisiongenerator.RenderedRevision) error {
	installerRevision, err := revision.ForInstall("", 0)
	if err != nil {
		return fmt.Errorf("creating installer revision: %w", err)
	}

	_, err = toBoxcutterRevision(installerRevision, nil, func(*unstructured.Unstructured) {})

	return err
}

func transformProviderObjects(
	component revisiongenerator.RenderedComponent,
	proxyEnvVars []corev1.EnvVar,
	unmanagedSet sets.Set[string],
	revisionIndex int64,
	collectObjects func(*unstructured.Unstructured),
) ([]*unstructured.Unstructured, []*unstructured.Unstructured, error) {
	proxyTransformed, err := injectProxyEnvVars(component.Objects(), proxyEnvVars)
	if err != nil {
		return nil, nil, fmt.Errorf("injecting proxy env vars into component %q: %w", component.Name(), err)
	}

	return transformComponentObjects(proxyTransformed, unmanagedSet, revisionIndex, collectObjects)
}

// transformComponentObjects applies installation-time transformations to a
// single component's objects. CRDs named in unmanagedSet are replaced by a
// CompatibilityRequirement: the CRD is dropped from the objects to install and
// the requirement is returned separately for the compatibility phase.
func transformComponentObjects(
	objects []*unstructured.Unstructured,
	unmanagedSet sets.Set[string],
	revisionIndex int64,
	collectObjects func(obj *unstructured.Unstructured),
) ([]*unstructured.Unstructured, []*unstructured.Unstructured, error) {
	var transformed, compatObjects []*unstructured.Unstructured

	for _, obj := range objects {
		// WARNING: this is deliberately called for every object, including
		// unmanaged CRDs which are dropped below and never installed.
		// Collecting a CRD is what registers its instances in relatedObjects,
		// and must-gather should fetch those instances whether or not we manage
		// the CRD.
		//
		// Do not narrow this to only the objects we emit without first teaching
		// the relatedObjects collector to handle CompatibilityRequirements like
		// CRDs. Deferred to a follow-up PR.
		// See https://github.com/openshift/cluster-capi-operator/pull/648#discussion_r3863095108
		collectObjects(obj)

		if !isCRD(obj) || !unmanagedSet.Has(obj.GetName()) {
			transformed = append(transformed, obj)

			continue
		}

		cr, err := buildCompatibilityRequirement(obj, revisionIndex)
		if err != nil {
			return nil, nil, fmt.Errorf("building CompatibilityRequirement for CRD %s: %w", obj.GetName(), err)
		}

		labels := cr.GetLabels()
		if labels == nil {
			labels = make(map[string]string)
		}

		labels[revisiongenerator.ManagedLabelKey] = "compatibility-requirements"
		cr.SetLabels(labels)

		collectObjects(cr)

		compatObjects = append(compatObjects, cr)
	}

	return transformed, compatObjects, nil
}

func isCRD(obj *unstructured.Unstructured) bool {
	return obj.GetObjectKind().GroupVersionKind().GroupKind() == crdGroupKind()
}

// processAdoptExistingAnnotations processes the adopt-existing annotation on
// each object. Objects with the annotation are deep copied and the annotation
// is stripped from the copy, and the per-object reconcile options for the
// annotation value are returned alongside the objects. Objects without the
// annotation are returned unchanged.
//
// This function assumes that annotation values have already been validated
// during revision creation.
func processAdoptExistingAnnotations(objects []*unstructured.Unstructured) ([]*unstructured.Unstructured, []boxcutter.PhaseReconcileOption) {
	var reconcileOpts []boxcutter.PhaseReconcileOption

	return util.SliceMap(objects, func(obj *unstructured.Unstructured) *unstructured.Unstructured {
		annotations := obj.GetAnnotations()
		value, hasAnnotation := annotations[revisiongenerator.AdoptExistingAnnotation]

		if hasAnnotation {
			// Disable collision protection if the annotation is set to "always"
			if value == revisiongenerator.AdoptExistingAlways {
				reconcileOpts = append(
					reconcileOpts,
					boxcutter.WithObjectReconcileOptions(
						obj,
						boxcutter.WithCollisionProtection(boxcutter.CollisionProtectionNone),
					),
				)
			}

			// Strip the annotation from the object before returning it
			obj = obj.DeepCopy()
			annotationsCopy := obj.GetAnnotations()
			delete(annotationsCopy, revisiongenerator.AdoptExistingAnnotation)
			obj.SetAnnotations(annotationsCopy)
		}

		return obj
	}), reconcileOpts
}

func toClientObject(obj *unstructured.Unstructured) client.Object {
	return obj
}
