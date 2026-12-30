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

package resources_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/version"

	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

func TestResources(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Resources")
}

var _ = Describe("Resources", func() {
	Context("Resource Calculations", func() {
		It("should calculate resource requests based off of the sum of containers and sidecarContainers", func() {
			pod := test.Pod(test.PodOptions{
				ResourceRequirements: v1.ResourceRequirements{
					Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
				},
				InitContainers: []v1.Container{
					{
						RestartPolicy: new(v1.ContainerRestartPolicyAlways),
						Resources: v1.ResourceRequirements{
							Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("2Gi")},
							Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("2Gi")},
						},
					},
				},
			})
			podResources := resources.Ceiling(pod)
			ExpectResources(podResources.Requests, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("3"),
				v1.ResourceMemory: resource.MustParse("3Gi"),
			})
			ExpectResources(podResources.Limits, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("3"),
				v1.ResourceMemory: resource.MustParse("3Gi"),
			})
		})
		It("should calculate resource requests based off of containers, sidecarContainers, initContainers, and overhead", func() {
			pod := test.Pod(test.PodOptions{
				Overhead: v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("5"),
					v1.ResourceMemory: resource.MustParse("1Gi"),
				},
				ResourceRequirements: v1.ResourceRequirements{
					Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
				},
				InitContainers: []v1.Container{
					{
						Resources: v1.ResourceRequirements{
							Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
							Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
						},
					},
					{
						RestartPolicy: new(v1.ContainerRestartPolicyAlways),
						Resources: v1.ResourceRequirements{
							Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
							Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
						},
					},
				},
			})
			podResources := resources.Ceiling(pod)
			ExpectResources(podResources.Requests, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("10"),
				v1.ResourceMemory: resource.MustParse("5Gi"),
			})
			ExpectResources(podResources.Limits, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("10"),
				v1.ResourceMemory: resource.MustParse("5Gi"),
			})
		})
		It("should calculate resource requests when there is an initContainer after a sidecarContainer that exceeds container resource requests", func() {
			pod := test.Pod(test.PodOptions{
				ResourceRequirements: v1.ResourceRequirements{
					Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
				},
				InitContainers: []v1.Container{
					{
						RestartPolicy: new(v1.ContainerRestartPolicyAlways),
						Resources: v1.ResourceRequirements{
							Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
							Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
						},
					},
					{
						Resources: v1.ResourceRequirements{
							Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("10"), v1.ResourceMemory: resource.MustParse("2Gi")},
							Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("10"), v1.ResourceMemory: resource.MustParse("2Gi")},
						},
					},
				},
			})
			podResources := resources.Ceiling(pod)
			ExpectResources(podResources.Requests, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("14"),
				v1.ResourceMemory: resource.MustParse("4Gi"),
			})
			ExpectResources(podResources.Limits, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("14"),
				v1.ResourceMemory: resource.MustParse("4Gi"),
			})
		})
		It("should calculate resource requests when there is an initContainer after a sidecarContainer that doesn't exceed container resource requests", func() {
			pod := test.Pod(test.PodOptions{
				ResourceRequirements: v1.ResourceRequirements{
					Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
				},

				InitContainers: []v1.Container{
					{
						RestartPolicy: new(v1.ContainerRestartPolicyAlways),
						Resources: v1.ResourceRequirements{
							Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
							Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
						},
					},
					{
						Resources: v1.ResourceRequirements{
							Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
						},
					},
				},
			})
			podResources := resources.Ceiling(pod)
			ExpectResources(podResources.Requests, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("6"),
				v1.ResourceMemory: resource.MustParse("4Gi"),
			})
			ExpectResources(podResources.Limits, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("6"),
				v1.ResourceMemory: resource.MustParse("4Gi"),
			})
		})
		Context("Multiple SidecarContainers", func() {
			It("should calculate resource requests when there is an initContainer after multiple sidecarContainers that exceeds container resource requests", func() {
				pod := test.Pod(test.PodOptions{
					ResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
					},
					InitContainers: []v1.Container{
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("20"), v1.ResourceMemory: resource.MustParse("20Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("20"), v1.ResourceMemory: resource.MustParse("20Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("31"),
					v1.ResourceMemory: resource.MustParse("31Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("31"),
					v1.ResourceMemory: resource.MustParse("31Gi"),
				})
			})
			It("should calculate resource requests when there is an initContainer after multiple sidecarContainers that doesn't exceed container resource requests", func() {
				pod := test.Pod(test.PodOptions{
					ResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
					},
					InitContainers: []v1.Container{
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("14"),
					v1.ResourceMemory: resource.MustParse("14Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("14"),
					v1.ResourceMemory: resource.MustParse("14Gi"),
				})
			})
			It("should calculate resource requests with multiple sidecarContainers when the first initContainer exceeds the sum of all sidecarContainers and container resource requests", func() {
				pod := test.Pod(test.PodOptions{
					ResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
					},
					InitContainers: []v1.Container{
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("25"), v1.ResourceMemory: resource.MustParse("25Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("25"), v1.ResourceMemory: resource.MustParse("25Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("25"),
					v1.ResourceMemory: resource.MustParse("25Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("25"),
					v1.ResourceMemory: resource.MustParse("25Gi"),
				})
			})
			It("should calculate resource requests with multiple interspersed sidecarContainers and initContainers", func() {
				pod := test.Pod(test.PodOptions{
					ResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
					},

					InitContainers: []v1.Container{
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
							},
						},

						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("10"),
					v1.ResourceMemory: resource.MustParse("10Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("10"),
					v1.ResourceMemory: resource.MustParse("10Gi"),
				})
			})

		})
		Context("Unequal Resource Requests", func() {
			It("should calculate resource requests when the first initContainer exceeds cpu for sidecarContainers and containers but not memory", func() {
				pod := test.Pod(test.PodOptions{
					ResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
					},
					InitContainers: []v1.Container{
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("25"), v1.ResourceMemory: resource.MustParse("4Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("25"), v1.ResourceMemory: resource.MustParse("4Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("25"),
					v1.ResourceMemory: resource.MustParse("9Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("25"),
					v1.ResourceMemory: resource.MustParse("9Gi"),
				})
			})
			It("should calculate resource requests when the first initContainer exceeds memory for sidecarContainers and containers but not cpu", func() {
				pod := test.Pod(test.PodOptions{
					ResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
					},
					InitContainers: []v1.Container{
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("25Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("25Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("5"), v1.ResourceMemory: resource.MustParse("5Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("9"),
					v1.ResourceMemory: resource.MustParse("25Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("9"),
					v1.ResourceMemory: resource.MustParse("25Gi"),
				})
			})
			It("should calculate resource requests when there is an initContainer after a sidecarContainer that exceeds cpu for containers but not memory", func() {
				pod := test.Pod(test.PodOptions{
					ResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("4Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("4Gi")},
					},
					InitContainers: []v1.Container{
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("10"), v1.ResourceMemory: resource.MustParse("2Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("10"), v1.ResourceMemory: resource.MustParse("2Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("14"),
					v1.ResourceMemory: resource.MustParse("6Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("14"),
					v1.ResourceMemory: resource.MustParse("6Gi"),
				})
			})
			It("should calculate resource requests when there is an initContainer after a sidecarContainer that exceeds memory for containers but not cpu", func() {
				pod := test.Pod(test.PodOptions{
					ResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("10"), v1.ResourceMemory: resource.MustParse("2Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("10"), v1.ResourceMemory: resource.MustParse("2Gi")},
					},
					InitContainers: []v1.Container{
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
							},
						},
						{
							Resources: v1.ResourceRequirements{
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("4Gi")},
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("4Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("14"),
					v1.ResourceMemory: resource.MustParse("6Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("14"),
					v1.ResourceMemory: resource.MustParse("6Gi"),
				})
			})
		})
		Context("Pod Level Resources", func() {
			It("should calculate resource requests when the pod level resources is specified", func() {
				pod := test.Pod(test.PodOptions{
					PodResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("4Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
					},
					ResourceRequirements: v1.ResourceRequirements{
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("3Gi")},
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("2"),
					v1.ResourceMemory: resource.MustParse("2Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("4"),
					v1.ResourceMemory: resource.MustParse("4Gi"),
				})
			})
			It("should calculate resource requests when only the pod level resources request is specified", func() {
				pod := test.Pod(test.PodOptions{
					PodResourceRequirements: v1.ResourceRequirements{
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2Gi")},
					},
					ResourceRequirements: v1.ResourceRequirements{
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					},
					InitContainers: []v1.Container{
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("2"),
					v1.ResourceMemory: resource.MustParse("2Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("2"),
					v1.ResourceMemory: resource.MustParse("2Gi"),
				})
			})
			It("should calculate resource requests when the pod level resources requests is defaulted from limits", func() {
				pod := test.Pod(test.PodOptions{
					PodResourceRequirements: v1.ResourceRequirements{
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("10"), v1.ResourceMemory: resource.MustParse("10Gi")}, // simulate the API server’s defaulting from limits
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("10"), v1.ResourceMemory: resource.MustParse("10Gi")},
					},
					ResourceRequirements: v1.ResourceRequirements{
						Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
						Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					},
					InitContainers: []v1.Container{
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources: v1.ResourceRequirements{
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
								Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
							},
						},
					},
				})
				podResources := resources.Ceiling(pod)
				ExpectResources(podResources.Requests, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("10"),
					v1.ResourceMemory: resource.MustParse("10Gi"),
				})
				ExpectResources(podResources.Limits, v1.ResourceList{
					v1.ResourceCPU:    resource.MustParse("10"),
					v1.ResourceMemory: resource.MustParse("10Gi"),
				})
			})
		})
	})
	Context("MaxResources", func() {
		It("should return empty list for no inputs", func() {
			result := resources.MaxResources()
			Expect(result).To(BeEmpty())
		})
		It("should return the same list for a single input", func() {
			result := resources.MaxResources(v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("2"),
				v1.ResourceMemory: resource.MustParse("4Gi"),
			})
			Expect(result[v1.ResourceCPU]).To(Equal(resource.MustParse("2")))
			Expect(result[v1.ResourceMemory]).To(Equal(resource.MustParse("4Gi")))
		})
		It("should return the maximum of each resource across multiple lists", func() {
			result := resources.MaxResources(
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("4Gi")},
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("2Gi")},
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("8Gi")},
			)
			Expect(result[v1.ResourceCPU]).To(Equal(resource.MustParse("3")))
			Expect(result[v1.ResourceMemory]).To(Equal(resource.MustParse("8Gi")))
		})
		It("should include resources that only appear in some lists", func() {
			result := resources.MaxResources(
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
				v1.ResourceList{v1.ResourceMemory: resource.MustParse("2Gi")},
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("3")},
			)
			Expect(result[v1.ResourceCPU]).To(Equal(resource.MustParse("3")))
			Expect(result[v1.ResourceMemory]).To(Equal(resource.MustParse("2Gi")))
		})
	})
	Context("MinResources", func() {
		It("should return empty list for no inputs", func() {
			result := resources.MinResources()
			Expect(result).To(BeEmpty())
		})
		It("should return the same list for a single input", func() {
			result := resources.MinResources(v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("2"),
				v1.ResourceMemory: resource.MustParse("4Gi"),
			})
			Expect(result[v1.ResourceCPU]).To(Equal(resource.MustParse("2")))
			Expect(result[v1.ResourceMemory]).To(Equal(resource.MustParse("4Gi")))
		})
		It("should return the minimum of each resource across multiple lists", func() {
			result := resources.MinResources(
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("8Gi")},
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("6Gi")},
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("3"), v1.ResourceMemory: resource.MustParse("1Gi")},
			)
			Expect(result[v1.ResourceCPU]).To(Equal(resource.MustParse("2")))
			Expect(result[v1.ResourceMemory]).To(Equal(resource.MustParse("1Gi")))
		})
		It("should only include resources present in all lists", func() {
			result := resources.MinResources(
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("4Gi")},
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("3")},
				v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
			)
			Expect(result[v1.ResourceCPU]).To(Equal(resource.MustParse("1")))
			Expect(result).ToNot(HaveKey(v1.ResourceMemory))
		})
	})
	Context("UseStatusResources", func() {
		It("should use allocatedResources when higher than spec requests (resize-down in progress)", func() {
			pod := test.Pod(test.PodOptions{
				ResourceRequirements: v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("512Mi")},
				},
			})
			pod.Status.ContainerStatuses = []v1.ContainerStatus{{
				Name:               pod.Spec.Containers[0].Name,
				AllocatedResources: v1.ResourceList{v1.ResourceCPU: resource.MustParse("6"), v1.ResourceMemory: resource.MustParse("2Gi")},
				Resources: &v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("512Mi")},
				},
			}}
			podResources := resources.Ceiling(pod)
			ExpectResources(podResources.Requests, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("6"),
				v1.ResourceMemory: resource.MustParse("2Gi"),
			})
		})
		It("should use spec requests when higher than allocatedResources (resize-up in progress)", func() {
			pod := test.Pod(test.PodOptions{
				ResourceRequirements: v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("8"), v1.ResourceMemory: resource.MustParse("4Gi")},
				},
			})
			pod.Status.ContainerStatuses = []v1.ContainerStatus{{
				Name:               pod.Spec.Containers[0].Name,
				AllocatedResources: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("1Gi")},
				Resources: &v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("8"), v1.ResourceMemory: resource.MustParse("4Gi")},
				},
			}}
			podResources := resources.Ceiling(pod)
			ExpectResources(podResources.Requests, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("8"),
				v1.ResourceMemory: resource.MustParse("4Gi"),
			})
		})
		It("should use pod-level status.resources.requests when higher than spec requests and the pod has no pod-level spec.resources", func() {
			// Regression test for kubernetes-sigs/karpenter#3792: the kubelet reported
			// 2537m in the pod-level status for a pod requesting 100m, the scheduler
			// counted 2537m, and Karpenter counted 100m, so pending pods stayed
			// Pending on a node the scheduler considered full.
			pod := test.Pod(test.PodOptions{
				ResourceRequirements: v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("100m")},
				},
			})
			pod.Status.AllocatedResources = v1.ResourceList{v1.ResourceCPU: resource.MustParse("100m")}
			pod.Status.Resources = &v1.ResourceRequirements{
				Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2537m")},
			}
			pod.Status.ContainerStatuses = []v1.ContainerStatus{{
				Name:               pod.Spec.Containers[0].Name,
				AllocatedResources: v1.ResourceList{v1.ResourceCPU: resource.MustParse("100m")},
				Resources: &v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("100m")},
				},
			}}
			podResources := resources.Ceiling(pod)
			ExpectResources(podResources.Requests, v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("2537m"),
			})
		})
		It("should not count overhead more than the accounting mode requires when pod-level status is present", func() {
			// The kubelet includes spec.overhead in the pod-level status lists:
			// 1 CPU of container requests + 250m overhead is reported as 1250m.
			// Standard must count 1250m (overhead once), DoubleCount 1500m (twice),
			// never 1750m (three times).
			defer resources.SetPodOverheadAccounting(resources.PodOverheadAccountingStandard)
			pod := test.Pod(test.PodOptions{
				ResourceRequirements: v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
				},
				Overhead: v1.ResourceList{v1.ResourceCPU: resource.MustParse("250m")},
			})
			pod.Status.AllocatedResources = v1.ResourceList{v1.ResourceCPU: resource.MustParse("1250m")}
			pod.Status.Resources = &v1.ResourceRequirements{
				Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1250m")},
			}
			resources.SetPodOverheadAccounting(resources.PodOverheadAccountingStandard)
			ExpectResources(resources.Ceiling(pod).Requests, v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("1250m"),
			})
			resources.SetPodOverheadAccounting(resources.PodOverheadAccountingDoubleCount)
			ExpectResources(resources.Ceiling(pod).Requests, v1.ResourceList{
				v1.ResourceCPU: resource.MustParse("1500m"),
			})
		})
		It("should use spec requests when allocatedResources is not set (no resize)", func() {
			pod := test.Pod(test.PodOptions{
				ResourceRequirements: v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("4"), v1.ResourceMemory: resource.MustParse("2Gi")},
				},
			})
			podResources := resources.Ceiling(pod)
			ExpectResources(podResources.Requests, v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("4"),
				v1.ResourceMemory: resource.MustParse("2Gi"),
			})
		})
	})

	// TEMPORARY: remove with overhead_compat.go and the PodOverheadDoubleCounting feature gate (kubernetes/kubernetes#143257).
	Context("PodOverheadAccounting", func() {
		const extendedResource = v1.ResourceName("example.com/sandbox")
		const hugepages = v1.ResourceName(v1.ResourceHugePagesPrefix + "2Mi")
		type podShape struct {
			containerRequests v1.ResourceList
			podRequests       v1.ResourceList
			overhead          v1.ResourceList
			initContainers    []v1.Container
		}
		// expectation maps each mode to the expected pod requests (excluding the pods count)
		type expectation map[resources.PodOverheadAccounting]v1.ResourceList

		containerLimits := v1.ResourceList{v1.ResourceCPU: resource.MustParse("8"), v1.ResourceMemory: resource.MustParse("8Gi")}
		podFor := func(shape podShape) *v1.Pod {
			return test.Pod(test.PodOptions{
				ResourceRequirements:    v1.ResourceRequirements{Requests: shape.containerRequests, Limits: containerLimits},
				PodResourceRequirements: v1.ResourceRequirements{Requests: shape.podRequests},
				Overhead:                shape.overhead,
				InitContainers:          shape.initContainers,
			})
		}
		expectExactly := func(actual, expected v1.ResourceList) {
			GinkgoHelper()
			Expect(actual).To(HaveLen(len(expected)), "actual: %v, expected: %v", actual, expected)
			for name, quantity := range expected {
				Expect(actual).To(HaveKey(name))
				got := actual[name]
				Expect(got.Cmp(quantity)).To(Equal(0), "resource %s: actual %s, expected %s", name, got.String(), quantity.String())
			}
		}
		withPods := func(list v1.ResourceList, count int64) v1.ResourceList {
			out := list.DeepCopy()
			out[v1.ResourcePods] = *resource.NewQuantity(count, resource.DecimalExponent)
			return out
		}

		AfterEach(func() {
			resources.SetPodOverheadAccounting(resources.PodOverheadAccountingStandard)
		})

		It("should default to Standard", func() {
			Expect(resources.GetPodOverheadAccounting()).To(Equal(resources.PodOverheadAccountingStandard))
			resources.SetPodOverheadAccounting(resources.PodOverheadAccountingDoubleCount)
			Expect(resources.GetPodOverheadAccounting()).To(Equal(resources.PodOverheadAccountingDoubleCount))
			var zero resources.PodOverheadAccounting
			resources.SetPodOverheadAccounting(zero)
			Expect(resources.GetPodOverheadAccounting()).To(Equal(resources.PodOverheadAccountingStandard))
		})
		// TEMPORARY: remove with overhead_compat.go and the PodOverheadDoubleCounting feature gate (kubernetes/kubernetes#143257).
		DescribeTable("should pick the mode from the feature gate and the Kubernetes version",
			func(gateEnabled bool, serverVersion *version.Info, expected resources.PodOverheadAccounting, expectErr bool) {
				mode, err := resources.PodOverheadAccountingFor(gateEnabled, serverVersion)
				if expectErr {
					Expect(err).To(HaveOccurred())
				} else {
					Expect(err).ToNot(HaveOccurred())
				}
				Expect(mode).To(Equal(expected))
			},
			Entry("gate disabled, 1.35", false, &version.Info{Major: "1", Minor: "35"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate disabled, 1.36", false, &version.Info{Major: "1", Minor: "36"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate disabled, 1.37", false, &version.Info{Major: "1", Minor: "37"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate disabled, 1.38", false, &version.Info{Major: "1", Minor: "38"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate disabled, unknown version", false, nil, resources.PodOverheadAccountingStandard, false),
			Entry("gate disabled, unparsable version", false, &version.Info{Major: "1", Minor: "garbage"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate enabled, 1.35", true, &version.Info{Major: "1", Minor: "35"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate enabled, 1.36", true, &version.Info{Major: "1", Minor: "36"}, resources.PodOverheadAccountingDoubleCountPodLevel, false),
			Entry("gate enabled, 1.37", true, &version.Info{Major: "1", Minor: "37"}, resources.PodOverheadAccountingDoubleCount, false),
			Entry("gate enabled, 1.38", true, &version.Info{Major: "1", Minor: "38"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate enabled, 1.36 with a suffixed minor version", true, &version.Info{Major: "1", Minor: "36+"}, resources.PodOverheadAccountingDoubleCountPodLevel, false),
			Entry("gate enabled, 1.37 with a suffixed minor version", true, &version.Info{Major: "1", Minor: "37+"}, resources.PodOverheadAccountingDoubleCount, false),
			Entry("gate enabled, 2.37", true, &version.Info{Major: "2", Minor: "37"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate enabled, minor version 1", true, &version.Info{Major: "1", Minor: "1"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate enabled, major version only", true, &version.Info{Major: "1"}, resources.PodOverheadAccountingStandard, true),
			Entry("gate enabled, garbage minor version", true, &version.Info{Major: "1", Minor: "garbage"}, resources.PodOverheadAccountingStandard, true),
			Entry("gate enabled, garbage major version", true, &version.Info{Major: "v", Minor: "37"}, resources.PodOverheadAccountingStandard, true),
			Entry("gate enabled, unknown version", true, nil, resources.PodOverheadAccountingStandard, true),
			Entry("gate enabled, 1.36 from GitVersion", true, &version.Info{GitVersion: "v1.36.2"}, resources.PodOverheadAccountingDoubleCountPodLevel, false),
			Entry("gate enabled, 1.37 from GitVersion", true, &version.Info{GitVersion: "v1.37.1-xyz"}, resources.PodOverheadAccountingDoubleCount, false),
			Entry("gate enabled, 1.38 from GitVersion", true, &version.Info{GitVersion: "v1.38.0"}, resources.PodOverheadAccountingStandard, false),
			Entry("gate enabled, Major and Minor take precedence over GitVersion", true, &version.Info{Major: "1", Minor: "37", GitVersion: "v1.36.2"}, resources.PodOverheadAccountingDoubleCount, false),
			Entry("gate enabled, major version only falls back to GitVersion", true, &version.Info{Major: "1", GitVersion: "v1.37.1"}, resources.PodOverheadAccountingDoubleCount, false),
			Entry("gate enabled, garbage GitVersion", true, &version.Info{GitVersion: "garbage"}, resources.PodOverheadAccountingStandard, true),
		)

		standard := resources.PodOverheadAccountingStandard
		podLevel := resources.PodOverheadAccountingDoubleCountPodLevel
		double := resources.PodOverheadAccountingDoubleCount

		entries := []TableEntry{
			Entry("no overhead",
				podShape{containerRequests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")}},
				expectation{
					standard: {v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					podLevel: {v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					double:   {v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
				}),
			Entry("overhead with container-level requests only",
				podShape{
					containerRequests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("2500Mi")},
					overhead:          v1.ResourceList{v1.ResourceCPU: resource.MustParse("250m"), v1.ResourceMemory: resource.MustParse("256Mi")},
				},
				expectation{
					standard: {v1.ResourceCPU: resource.MustParse("1250m"), v1.ResourceMemory: resource.MustParse("2756Mi")},
					podLevel: {v1.ResourceCPU: resource.MustParse("1250m"), v1.ResourceMemory: resource.MustParse("2756Mi")},
					double:   {v1.ResourceCPU: resource.MustParse("1500m"), v1.ResourceMemory: resource.MustParse("3012Mi")},
				}),
			Entry("overhead with pod-level memory requests only",
				podShape{
					containerRequests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					podRequests:       v1.ResourceList{v1.ResourceMemory: resource.MustParse("2500Mi")},
					overhead:          v1.ResourceList{v1.ResourceCPU: resource.MustParse("250m"), v1.ResourceMemory: resource.MustParse("256Mi")},
				},
				expectation{
					standard: {v1.ResourceCPU: resource.MustParse("1250m"), v1.ResourceMemory: resource.MustParse("2756Mi")},
					// only memory is a pod-level request, so only memory overhead is duplicated
					podLevel: {v1.ResourceCPU: resource.MustParse("1250m"), v1.ResourceMemory: resource.MustParse("3012Mi")},
					double:   {v1.ResourceCPU: resource.MustParse("1500m"), v1.ResourceMemory: resource.MustParse("3012Mi")},
				}),
			Entry("overhead with pod-level cpu and memory requests",
				podShape{
					containerRequests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					podRequests:       v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("2500Mi")},
					overhead:          v1.ResourceList{v1.ResourceCPU: resource.MustParse("250m"), v1.ResourceMemory: resource.MustParse("256Mi")},
				},
				expectation{
					standard: {v1.ResourceCPU: resource.MustParse("2250m"), v1.ResourceMemory: resource.MustParse("2756Mi")},
					podLevel: {v1.ResourceCPU: resource.MustParse("2500m"), v1.ResourceMemory: resource.MustParse("3012Mi")},
					double:   {v1.ResourceCPU: resource.MustParse("2500m"), v1.ResourceMemory: resource.MustParse("3012Mi")},
				}),
			Entry("extended-resource overhead",
				podShape{
					containerRequests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					podRequests:       v1.ResourceList{v1.ResourceMemory: resource.MustParse("2500Mi")},
					overhead:          v1.ResourceList{v1.ResourceMemory: resource.MustParse("256Mi"), extendedResource: resource.MustParse("1")},
				},
				expectation{
					standard: {v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("2756Mi"), extendedResource: resource.MustParse("1")},
					// extended resources aren't supported pod-level resources, so 1.36 doesn't duplicate them
					podLevel: {v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("3012Mi"), extendedResource: resource.MustParse("1")},
					double:   {v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("3012Mi"), extendedResource: resource.MustParse("2")},
				}),
			// Extended resources can't be pod-level requests (API validation only allows supported pod-level
			// resources), so there's no case for an extended resource that is both a pod-level request and overhead.
			Entry("hugepages overhead with pod-level hugepages requests",
				podShape{
					containerRequests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					podRequests:       v1.ResourceList{v1.ResourceMemory: resource.MustParse("2500Mi"), hugepages: resource.MustParse("100Mi")},
					overhead:          v1.ResourceList{v1.ResourceMemory: resource.MustParse("256Mi"), hugepages: resource.MustParse("10Mi")},
				},
				expectation{
					standard: {v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("2756Mi"), hugepages: resource.MustParse("110Mi")},
					podLevel: {v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("3012Mi"), hugepages: resource.MustParse("120Mi")},
					double:   {v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("3012Mi"), hugepages: resource.MustParse("120Mi")},
				}),
			// The sidecar runs alongside the main container (1500m, 1280Mi) and the regular init container runs after
			// the sidecar started (2500m, 768Mi), so the pod requests max(...) = 2500m, 1280Mi before overhead. Overhead
			// is added once per pod (twice in DoubleCount), not per container.
			Entry("overhead with init containers and a sidecar",
				podShape{
					containerRequests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
					overhead:          v1.ResourceList{v1.ResourceCPU: resource.MustParse("250m"), v1.ResourceMemory: resource.MustParse("256Mi")},
					initContainers: []v1.Container{
						{
							RestartPolicy: new(v1.ContainerRestartPolicyAlways),
							Resources:     v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("500m"), v1.ResourceMemory: resource.MustParse("256Mi")}},
						},
						{
							Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2"), v1.ResourceMemory: resource.MustParse("512Mi")}},
						},
					},
				},
				expectation{
					standard: {v1.ResourceCPU: resource.MustParse("2750m"), v1.ResourceMemory: resource.MustParse("1536Mi")},
					podLevel: {v1.ResourceCPU: resource.MustParse("2750m"), v1.ResourceMemory: resource.MustParse("1536Mi")},
					double:   {v1.ResourceCPU: resource.MustParse("3000m"), v1.ResourceMemory: resource.MustParse("1792Mi")},
				}),
		}

		for _, mode := range []resources.PodOverheadAccounting{standard, podLevel, double} {
			DescribeTable(mode.String(),
				func(shape podShape, expected expectation) {
					pod := podFor(shape)
					overheadBefore := pod.Spec.Overhead.DeepCopy()
					standardLimits := resources.Ceiling(pod).Limits
					standardLimitsForPods := resources.LimitsForPods(pod)

					resources.SetPodOverheadAccounting(mode)
					ceiling := resources.Ceiling(pod)
					expectExactly(ceiling.Requests, expected[mode])
					// limits are never affected by overhead accounting
					expectExactly(ceiling.Limits, standardLimits)
					expectExactly(resources.LimitsForPods(pod), standardLimitsForPods)

					expectExactly(resources.RequestsForSpec(&pod.Spec), expected[mode])
					expectExactly(resources.RequestsForPods(pod), withPods(expected[mode], 1))
					expectExactly(resources.RequestsForPods(pod, podFor(shape)), withPods(resources.Merge(expected[mode], expected[mode]), 2))

					// the pod's spec.overhead must not be mutated
					expectExactly(pod.Spec.Overhead, overheadBefore)
				},
				entries,
			)
		}
	})
})
