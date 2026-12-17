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

package framework

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/cluster-capi-operator/pkg/test"
	"github.com/openshift/cluster-capi-operator/pkg/util"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
)

// SortListByName sorts the Items of a Kubernetes list object in place by metadata name.
func SortListByName(list client.ObjectList) {
	GinkgoHelper()

	items, err := meta.ExtractList(list)
	Expect(err).NotTo(HaveOccurred(), "failed to extract items from list for sorting")

	sort.Slice(items, func(i, j int) bool {
		return items[i].(client.Object).GetName() < items[j].(client.Object).GetName()
	})

	Expect(meta.SetList(list, items)).To(Succeed(), "failed to set sorted items back into list")
}

func GetControlPlaneHostAndPort(ctx context.Context, cl client.Client) (string, int32, error) {
	var infraCluster configv1.Infrastructure

	namespacedName := client.ObjectKey{
		Namespace: CAPINamespace,
		Name:      "cluster",
	}

	if err := cl.Get(ctx, namespacedName, &infraCluster); err != nil {
		return "", 0, fmt.Errorf("failed to get the infrastructure object: %w", err)
	}

	apiUrl, err := url.Parse(infraCluster.Status.APIServerURL)
	if err != nil {
		return "", 0, fmt.Errorf("failed to parse the API server URL: %w", err)
	}

	port, err := strconv.ParseInt(apiUrl.Port(), 10, 32)
	if err != nil {
		return apiUrl.Hostname(), 0, fmt.Errorf("failed to parse port: %w", err)
	}

	return apiUrl.Hostname(), int32(port), nil
}

var (
	fetchFeatureGate sync.Once
	featureGate      featuregates.FeatureGate
)

// IsFeatureGateEnabled checks if the named feature gate is enabled for the
// current cluster version.
func IsFeatureGateEnabled(ctx context.Context, cl client.Client, name configv1.FeatureGateName) bool {
	fetchFeatureGate.Do(func() {
		featureGate = GetFeatureGate(ctx, cl)
	})
	return featureGate.Enabled(name)
}

// GetFeatureGate returns the set of feature gates enabled for the current
// version as a FeatureGate
func GetFeatureGate(ctx context.Context, cl client.Client) featuregates.FeatureGate {
	clusterVersion := &configv1.ClusterVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "version"},
	}
	Eventually(func() error { return cl.Get(ctx, client.ObjectKey{Name: "version"}, clusterVersion) }).
		WithContext(ctx).
		WithTimeout(10*time.Second).
		Should(Succeed(), "clusterVersion should be available")

	desiredVersion := clusterVersion.Status.Desired.Version
	if len(desiredVersion) == 0 && len(clusterVersion.Status.History) > 0 {
		desiredVersion = clusterVersion.Status.History[0].Version
	}

	featureGate := &configv1.FeatureGate{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
	}
	Eventually(func() error { return cl.Get(ctx, client.ObjectKey{Name: "cluster"}, featureGate) }).
		WithContext(ctx).
		WithTimeout(10*time.Second).
		Should(Succeed(), "featureGate should be available")

	for _, fg := range featureGate.Status.FeatureGates {
		if fg.Version != desiredVersion {
			continue
		}

		toFeatureGateName := func(attr configv1.FeatureGateAttributes) configv1.FeatureGateName { return attr.Name }
		enabled := util.SliceMap(fg.Enabled, toFeatureGateName)
		disabled := util.SliceMap(fg.Disabled, toFeatureGateName)

		return featuregates.NewFeatureGate(enabled, disabled)
	}

	Fail(fmt.Sprintf("No FeatureGates found for current version %q", desiredVersion))
	return nil
}

func AssertDeploymentAvailable(name, namespace string) {
	GinkgoHelper()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	Eventually(komega.Object(deployment)).WithTimeout(WaitMedium).WithPolling(RetryMedium).Should(
		HaveField("Status.Conditions", test.HaveCondition(appsv1.DeploymentAvailable).WithStatus(corev1.ConditionTrue)),
	)
}
