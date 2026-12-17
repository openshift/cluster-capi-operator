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

	. "github.com/onsi/ginkgo/v2"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	"github.com/openshift/cluster-capi-operator/e2e/framework"
)

var _ = Describe("[sig-cluster-lifecycle][OCPFeatureGate:MachineAPIMigrationAWS] Machine API Migration",
	platformLabel(configv1.AWSPlatformType), Label("skip-topology:External"),
	func() {
		BeforeEach(func(ctx context.Context) {
			if infra.Status.ControlPlaneTopology == configv1.ExternalTopologyMode {
				Skip("Machine API Migration tests are not supported on External topology clusters.")
			}

			if platform != configv1.AWSPlatformType {
				Skip("Platform is not AWS")
			}

			if !framework.IsFeatureGateEnabled(ctx, cl, features.FeatureGateMachineAPIMigrationAWS) {
				Skip("Feature gate MachineAPIMigrationAWS is not enabled.")
			}
		})

		Context("Controller deployments", func() {
			It("should have the machine-api-migration deployment available", func() {
				framework.AssertDeploymentAvailable("machine-api-migration", framework.CAPINamespace)
			})
		})
	})
