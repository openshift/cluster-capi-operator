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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

var _ = Describe("CRD upgradeable state changes", func() {
	newCRD := func(labels map[string]string, annotations map[string]string, storedVersions []string) *apiextensionsv1.CustomResourceDefinition {
		return &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations},
			Status:     apiextensionsv1.CustomResourceDefinitionStatus{StoredVersions: storedVersions},
		}
	}

	update := func(oldObject, newObject client.Object) bool {
		return crdUpgradeableStateChanged().Update(event.UpdateEvent{
			ObjectOld: oldObject,
			ObjectNew: newObject,
		})
	}

	It("should trigger on status.storedVersions changes", func() {
		oldCRD := newCRD(nil, nil, []string{"v1beta1"})
		newCRD := newCRD(nil, nil, []string{"v1beta1", "v1alpha9"})

		Expect(update(oldCRD, newCRD)).To(BeTrue())
	})

	It("should trigger on label changes", func() {
		oldCRD := newCRD(nil, nil, []string{"v1beta1"})
		newCRD := newCRD(map[string]string{"managed-by": "installer"}, nil, []string{"v1beta1"})

		Expect(update(oldCRD, newCRD)).To(BeTrue())
	})

	It("should ignore unrelated changes", func() {
		oldCRD := newCRD(map[string]string{"stable": "label"}, map[string]string{"before": "value"}, []string{"v1beta1"})
		newCRD := newCRD(map[string]string{"stable": "label"}, map[string]string{"after": "value"}, []string{"v1beta1"})

		Expect(update(oldCRD, newCRD)).To(BeFalse())
	})

	It("should ignore updates to objects that are not CRDs", func() {
		oldPod := &corev1.Pod{}
		newPod := &corev1.Pod{}

		Expect(update(oldPod, newPod)).To(BeFalse())
	})
})
