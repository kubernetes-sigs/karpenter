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

package capacitybuffer

import (
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/awslabs/operatorpkg/status"
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
	"sigs.k8s.io/karpenter/pkg/metrics"
)

const subsystem = "capacitybuffers"

var (
	bufferLabels = []opmetrics.Label{status.Name, status.Namespace}
	Replicas     = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "replicas",
			Help:      "Desired number of buffer chunks (status.replicas). Labeled by CapacityBuffer name and namespace.",
		},
		bufferLabels,
		opmetrics.Alpha,
	)
	ReadyReplicas = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "ready_replicas",
			Help:      "Number of buffer chunks the last scheduling simulation placed on initialized, not rebooting, existing nodes (status.readyReplicas). Labeled by CapacityBuffer name and namespace.",
		},
		bufferLabels,
		opmetrics.Alpha,
	)
)

// buildMetrics reports each set status field, keeping explicit zeros.
func buildMetrics(cb *autoscalingv1beta1.CapacityBuffer) []*metrics.StoreMetric {
	labels := prometheus.Labels{status.Name.Name: cb.Name, status.Namespace.Name: cb.Namespace}
	var res []*metrics.StoreMetric
	if v := cb.Status.Replicas; v != nil {
		res = append(res, &metrics.StoreMetric{GaugeMetric: Replicas, Value: float64(*v), Labels: labels})
	}
	if v := cb.Status.ReadyReplicas; v != nil {
		res = append(res, &metrics.StoreMetric{GaugeMetric: ReadyReplicas, Value: float64(*v), Labels: labels})
	}
	return res
}
