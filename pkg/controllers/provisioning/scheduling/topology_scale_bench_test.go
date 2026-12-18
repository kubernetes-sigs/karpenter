//go:build test_performance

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

package scheduling_test

import (
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakecr "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/test"
)

// topologyScaleCases vary existing nodes and hostname topology groups independently,
// complementing BenchmarkNewTopology (which varies NodePools with zero existing nodes).
var topologyScaleCases = []struct{ nodes, groups int }{
	{100, 200}, {500, 200}, {2000, 200},
	{500, 50}, {500, 500},
}

type topologyScaleConstraint string

const (
	constraintAntiAffinity   topologyScaleConstraint = "antiAffinity"
	constraintHostnameSpread topologyScaleConstraint = "hostnameSpread"
	constraintZoneSpread     topologyScaleConstraint = "zoneSpread"
)

var topologyScaleConstraints = []topologyScaleConstraint{
	constraintAntiAffinity,
	constraintHostnameSpread,
	constraintZoneSpread,
}

// BenchmarkNewTopologyExistingNodes measures NewTopology with existing nodes and
// distinct topology groups (3 pending pods per group) across three constraint shapes:
//   - antiAffinity: required hostname pod anti-affinity (forward + inverse groups, empty node filter)
//   - hostnameSpread: hostname topology spread (default nodeAffinityPolicy: Honor)
//   - zoneSpread: zonal topology spread (non-hostname key, default nodeAffinityPolicy: Honor)
//
// The cluster has no existing pods so countDomains cost isolates the per-node loop.
func BenchmarkNewTopologyExistingNodes(b *testing.B) {
	for _, kind := range topologyScaleConstraints {
		for _, tc := range topologyScaleCases {
			b.Run(fmt.Sprintf("%s/nodes=%d/groups=%d", kind, tc.nodes, tc.groups), func(b *testing.B) {
				env := newTopologyScaleEnv(tc.nodes, tc.groups, kind)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					env.newTopology(b)
				}
			})
		}
	}
}

// BenchmarkTopologyRegisterExistingNodes measures Topology.Register for every
// existing node, as the scheduler does when building its ExistingNodes.
func BenchmarkTopologyRegisterExistingNodes(b *testing.B) {
	for _, kind := range topologyScaleConstraints {
		for _, tc := range topologyScaleCases {
			b.Run(fmt.Sprintf("%s/nodes=%d/groups=%d", kind, tc.nodes, tc.groups), func(b *testing.B) {
				env := newTopologyScaleEnv(tc.nodes, tc.groups, kind)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					topology := env.newTopology(b)
					b.StartTimer()
					for _, n := range env.stateNodes {
						topology.Register(corev1.LabelHostname, n.Node.Labels[corev1.LabelHostname])
					}
				}
			})
		}
	}
}

type topologyScaleEnv struct {
	cluster    *state.Cluster
	stateNodes []*state.StateNode
	nodePools  []*v1.NodePool
	its        map[string][]*cloudprovider.InstanceType
	pods       []*corev1.Pod
	kube       client.Client
}

func newTopologyScaleEnv(nodes, groups int, kind topologyScaleConstraint) *topologyScaleEnv {
	cp := fake.NewCloudProvider()
	instanceTypes := fake.InstanceTypes(50)
	cp.InstanceTypes = instanceTypes
	kubeClient := fakecr.NewFakeClient()
	nodePools := benchNodePools(1)

	stateNodes := make([]*state.StateNode, 0, nodes)
	for i := range nodes {
		sn := state.NewNode()
		sn.Node = test.Node(test.NodeOptions{ObjectMeta: metav1.ObjectMeta{
			Name:   fmt.Sprintf("node-%05d", i),
			Labels: scaleNodeLabels(i, nodePools[0].Name, instanceTypes[i%len(instanceTypes)].Name),
		}})
		stateNodes = append(stateNodes, sn)
	}

	const podsPerGroup = 3
	pods := make([]*corev1.Pod, 0, groups*podsPerGroup)
	for i := range groups {
		labels := map[string]string{"app": fmt.Sprintf("app-%04d", i)}
		for range podsPerGroup {
			opts := test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, UID: uuid.NewUUID()},
			}
			switch kind {
			case constraintAntiAffinity:
				opts.PodAntiRequirements = []corev1.PodAffinityTerm{{
					LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
					TopologyKey:   corev1.LabelHostname,
				}}
			case constraintHostnameSpread:
				opts.NodeSelector = map[string]string{v1.NodePoolLabelKey: nodePools[0].Name}
				opts.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
					MaxSkew:           1,
					TopologyKey:       corev1.LabelHostname,
					WhenUnsatisfiable: corev1.DoNotSchedule,
					LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
				}}
			case constraintZoneSpread:
				opts.NodeSelector = map[string]string{v1.NodePoolLabelKey: nodePools[0].Name}
				opts.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
					MaxSkew:           1,
					TopologyKey:       corev1.LabelTopologyZone,
					WhenUnsatisfiable: corev1.DoNotSchedule,
					LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
				}}
			}
			pods = append(pods, test.Pod(opts))
		}
	}

	return &topologyScaleEnv{
		cluster:    state.NewCluster(&clock.RealClock{}, kubeClient, cp),
		stateNodes: stateNodes,
		nodePools:  nodePools,
		its:        map[string][]*cloudprovider.InstanceType{nodePools[0].Name: instanceTypes},
		pods:       pods,
		kube:       kubeClient,
	}
}

func (e *topologyScaleEnv) newTopology(b *testing.B) *scheduling.Topology {
	topology, err := scheduling.NewTopology(benchCtx(), e.kube, e.cluster, e.stateNodes, e.nodePools, e.its, e.pods)
	if err != nil {
		b.Fatalf("creating topology: %s", err)
	}
	return topology
}

// scaleNodeLabels returns a label set comparable to a real cloud node (~20 labels).
func scaleNodeLabels(i int, nodePool, instanceType string) map[string]string {
	labels := map[string]string{
		corev1.LabelHostname:           fmt.Sprintf("node-%05d", i),
		corev1.LabelTopologyZone:       fmt.Sprintf("test-zone-%d", i%3+1),
		corev1.LabelTopologyRegion:     "test-region",
		corev1.LabelInstanceTypeStable: instanceType,
		corev1.LabelArchStable:         "amd64",
		corev1.LabelOSStable:           "linux",
		v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
		v1.NodePoolLabelKey:            nodePool,
		v1.NodeInitializedLabelKey:     "true",
		v1.NodeRegisteredLabelKey:      "true",
	}
	for k := range 10 {
		labels[fmt.Sprintf("bench.example.com/label-%d", k)] = fmt.Sprintf("value-%d", i%(k+2))
	}
	return labels
}
