/*
Copyright The Kubernetes Authors.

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

// Package nodemetrics helps tests that build node metrics controllers. It is a package of its own, so that
// pkg/test/expectations doesn't import the disruption controller, which the node metrics controller imports.
package nodemetrics

import (
	metricsnode "sigs.k8s.io/karpenter/pkg/controllers/metrics/node"
)

// Reset removes every series that node metrics controllers wrote, since a new controller can't remove the series that
// an earlier one wrote. It skips the metrics that no controller has created yet.
func Reset() {
	for _, metric := range []interface{ Reset() }{metricsnode.Allocatable, metricsnode.TotalPodRequests, metricsnode.TotalPodLimits,
		metricsnode.TotalDaemonRequests, metricsnode.TotalDaemonLimits, metricsnode.SystemOverhead, metricsnode.Lifetime,
		metricsnode.ClusterUtilization, metricsnode.RepairPastDueTimeSeconds, metricsnode.RepairPastDueDurationSeconds} {
		if metric != nil {
			metric.Reset()
		}
	}
}
