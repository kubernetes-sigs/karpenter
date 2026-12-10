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
	fakecr "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	karpentersched "sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/test"
)

func BenchmarkNewTopology(b *testing.B) {
	for _, np := range []int{1, 5, 20, 50} {
		b.Run(fmt.Sprintf("vector=nodepools/np=%d", np), func(b *testing.B) {
			ctx := benchCtx()
			pods := makeDiversePods(1000)

			cp := fake.NewCloudProvider()
			instanceTypes := fake.InstanceTypes(400)
			cp.InstanceTypes = instanceTypes

			client := fakecr.NewFakeClient()
			clk := &clock.RealClock{}
			cl := state.NewCluster(clk, client, cp)

			nodePools := benchNodePools(np)
			itsByNP := map[string][]*cloudprovider.InstanceType{}
			for _, pool := range nodePools {
				itsByNP[pool.Name] = instanceTypes
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := scheduling.NewTopology(ctx, client, cl, nil, nodePools, itsByNP, pods); err != nil {
					b.Fatalf("creating topology: %s", err)
				}
			}
		})
	}
}

func BenchmarkForEachDomain(b *testing.B) {
	cases := []struct {
		domains     int
		taintGroups int
	}{
		{100, 1}, {400, 1}, {1000, 1}, {400, 5}, {1000, 5},
	}
	// reject maens that pod tolerates no taint; tolerate means that pod tolerates every taint
	for _, mode := range []struct {
		name      string
		tolerates bool
	}{{"reject", false}, {"tolerate", true}} {
		for _, tc := range cases {
			b.Run(fmt.Sprintf("%s/vector=domains/d=%d/t=%d", mode.name, tc.domains, tc.taintGroups), func(b *testing.B) {
				benchmarkForEachDomain(b, tc.domains, tc.taintGroups, mode.tolerates)
			})
		}
	}
}

func benchmarkForEachDomain(b *testing.B, domains, taintGroupsPerDomain int, tolerates bool) {
	dg := scheduling.NewTopologyDomainGroup()
	for d := range domains {
		domain := fmt.Sprintf("test-zone-%d", d)
		for t := range taintGroupsPerDomain {
			dg.Insert(domain, corev1.Taint{
				Key:    fmt.Sprintf("bench.example.com/taint-%d", t),
				Value:  "true",
				Effect: corev1.TaintEffectNoSchedule,
			})
		}
	}
	pod := test.Pod()
	if tolerates {
		for t := range taintGroupsPerDomain {
			pod.Spec.Tolerations = append(pod.Spec.Tolerations, corev1.Toleration{
				Key:      fmt.Sprintf("bench.example.com/taint-%d", t),
				Operator: corev1.TolerationOpExists,
			})
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		count := 0
		dg.ForEachDomain(pod, corev1.NodeInclusionPolicyHonor, func(domain string) {
			count++
		})
		_ = count
	}
}

func BenchmarkTopologyOwnerLookups(b *testing.B) {
	for _, numApps := range []int{50, 200, 500} {
		b.Run(fmt.Sprintf("vector=apps/apps=%d", numApps), func(b *testing.B) {
			ctx := benchCtx()
			pods := make([]*corev1.Pod, 0, numApps*2)
			for i := range numApps {
				appLabel := map[string]string{"app": fmt.Sprintf("app-%d", i)}
				for range 2 {
					pods = append(pods, test.Pod(test.PodOptions{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: "default",
							Labels:    appLabel,
							UID:       uuid.NewUUID(),
						},
						TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
							MaxSkew:           1,
							TopologyKey:       corev1.LabelTopologyZone,
							WhenUnsatisfiable: corev1.DoNotSchedule,
							LabelSelector:     &metav1.LabelSelector{MatchLabels: appLabel},
						}},
						PodAntiRequirements: []corev1.PodAffinityTerm{{
							LabelSelector: &metav1.LabelSelector{MatchLabels: appLabel},
							TopologyKey:   corev1.LabelHostname,
						}},
					}))
				}
			}

			cp := fake.NewCloudProvider()
			instanceTypes := fake.InstanceTypes(20)
			cp.InstanceTypes = instanceTypes
			client := fakecr.NewFakeClient()
			cl := state.NewCluster(&clock.RealClock{}, client, cp)
			nodePools := benchNodePools(1)
			itsByNP := map[string][]*cloudprovider.InstanceType{nodePools[0].Name: instanceTypes}

			topo, err := scheduling.NewTopology(ctx, client, cl, nil, nodePools, itsByNP, pods)
			if err != nil {
				b.Fatalf("creating topology: %s", err)
			}
			podReqs := karpentersched.NewRequirements()
			nodeReqs := karpentersched.NewRequirements(
				karpentersched.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, "test-zone-1"),
				karpentersched.NewRequirement(corev1.LabelHostname, corev1.NodeSelectorOpIn, "node-1"),
			)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				p := pods[i%len(pods)]
				if _, err := topo.AddRequirements(p, nil, podReqs, nodeReqs); err != nil {
					b.Fatalf("adding requirements: %s", err)
				}
				topo.GetTopologyZoneConstraints(p, podReqs)
				if err := topo.Update(ctx, p); err != nil {
					b.Fatalf("updating topology: %s", err)
				}
			}
		})
	}
}
