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

package provisioning

import (
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"sigs.k8s.io/karpenter/pkg/metrics"
)

const (
	capacityBufferSubsystem = "capacitybuffers"

	// namespaceLabelName is the CapacityBuffer's namespace. It is co-located
	// here because the pod metric's namespace dimension describes a pod, not a buffer.
	namespaceLabelName = "namespace"
	// capacityBufferLabelName is the CapacityBuffer object's name. The published
	// metric contract uses this label name rather than a snake-cased form.
	capacityBufferLabelName = "capacitybuffer"
	// nodeNameLabelName matches the node metric dimension. That Label is
	// unexported in the node metrics package, so it is declared again here.
	nodeNameLabelName = "node_name"
)

var (
	namespaceLabel = opmetrics.Label{
		Name: namespaceLabelName,
		Help: "The namespace of the CapacityBuffer.",
	}
	capacityBufferLabel = opmetrics.Label{
		Name: capacityBufferLabelName,
		Help: "The name of the CapacityBuffer.",
	}
	nodeNameLabel = opmetrics.Label{
		Name: nodeNameLabelName,
		Help: "The name of the registered node the virtual pods were assigned to.",
	}
)

// CapacityBufferVirtualPods is the number of CapacityBuffer virtual pods the
// latest completed provisioning simulation assigned to a registered node.
// Each simulation replaces the whole snapshot, so series for nodes or buffers
// that no longer have virtual pods are dropped.
var CapacityBufferVirtualPods = opmetrics.NewPrometheusGauge(
	crmetrics.Registry,
	prometheus.GaugeOpts{
		Namespace: metrics.Namespace,
		Subsystem: capacityBufferSubsystem,
		Name:      "virtual_pods",
		Help:      "Number of CapacityBuffer virtual pods assigned to a registered node by the latest completed provisioning simulation. Series are replaced on each simulation, so nodes and buffers that no longer have virtual pods are dropped.",
	},
	[]opmetrics.Label{
		namespaceLabel,
		capacityBufferLabel,
		nodeNameLabel,
	},
	opmetrics.Alpha,
)
