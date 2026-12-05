//go:build !e2e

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
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func podInPhase(name string, phase corev1.PodPhase) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

// TestCheckNonTerminalPodsRunning covers the CRD Compatibility Checker Deployment health pod check:
// pods in the Succeeded or Failed phase are ignored, at least one other pod must remain, and every
// remaining pod must be Running.
func TestCheckNonTerminalPodsRunning(t *testing.T) {
	for _, tc := range []struct {
		name            string
		pods            []corev1.Pod
		expectedErr     error
		expectedMessage string
	}{
		{
			name: "two Running pods and a Succeeded pod pass",
			pods: []corev1.Pod{
				podInPhase("controllers-a", corev1.PodRunning),
				podInPhase("controllers-b", corev1.PodRunning),
				podInPhase("controllers-replaced", corev1.PodSucceeded),
			},
		},
		{
			name: "a Running pod and a Failed pod pass",
			pods: []corev1.Pod{
				podInPhase("controllers-a", corev1.PodRunning),
				podInPhase("controllers-replaced", corev1.PodFailed),
			},
		},
		{
			name:        "an empty pod list fails",
			pods:        []corev1.Pod{},
			expectedErr: errNoNonTerminalPods,
		},
		{
			name: "a pod list with only Succeeded and Failed pods fails",
			pods: []corev1.Pod{
				podInPhase("controllers-replaced-a", corev1.PodSucceeded),
				podInPhase("controllers-replaced-b", corev1.PodFailed),
			},
			expectedErr: errNoNonTerminalPods,
		},
		{
			name: "a Running pod and a Pending replacement fail",
			pods: []corev1.Pod{
				podInPhase("controllers-a", corev1.PodRunning),
				podInPhase("controllers-replacement", corev1.PodPending),
			},
			expectedErr:     errNonTerminalPodNotRunning,
			expectedMessage: "controllers-replacement (Pending)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)

			err := checkNonTerminalPodsRunning(tc.pods)

			if tc.expectedErr == nil {
				g.Expect(err).ToNot(gomega.HaveOccurred(),
					"Succeeded and Failed pods should be ignored when every remaining pod is Running")

				return
			}

			g.Expect(err).To(gomega.MatchError(tc.expectedErr),
				"the pod check should fail with %q for pods %v", tc.expectedErr, podPhases(tc.pods))

			if tc.expectedMessage != "" {
				g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(tc.expectedMessage)),
					"the error should name each non-terminal pod that is not Running")
			}
		})
	}
}

func podPhases(pods []corev1.Pod) map[string]corev1.PodPhase {
	phases := make(map[string]corev1.PodPhase, len(pods))
	for _, pod := range pods {
		phases[pod.Name] = pod.Status.Phase
	}

	return phases
}
