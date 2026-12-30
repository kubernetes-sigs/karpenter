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

package nodeoverlay

import (
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/apis/v1alpha1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
)

// BenchmarkValidateAndUpdateInstanceTypeOverrides benchmarks one reconcile worth of overlay evaluation,
// with many capacity overlays each selecting a couple of instance types by name.
func BenchmarkValidateAndUpdateInstanceTypeOverrides(b *testing.B) {
	const numInstanceTypes, numNodePools, numOverlays = 700, 3, 225

	instanceTypes := make([]*cloudprovider.InstanceType, 0, numInstanceTypes)
	for i := range numInstanceTypes {
		instanceTypes = append(instanceTypes, fake.NewInstanceType(fmt.Sprintf("m5.%dxlarge", i)))
	}
	nodePools := make([]v1.NodePool, 0, numNodePools)
	for i := range numNodePools {
		nodePool := v1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("nodepool-%d", i)}}
		nodePool.Spec.Template.Labels = map[string]string{"team": "test"}
		nodePools = append(nodePools, nodePool)
	}
	overlays := make([]v1alpha1.NodeOverlay, 0, numOverlays)
	for i := range numOverlays {
		overlays = append(overlays, v1alpha1.NodeOverlay{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("overlay-%d", i)},
			Spec: v1alpha1.NodeOverlaySpec{
				Requirements: []v1alpha1.NodeSelectorRequirement{{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{instanceTypes[2*i].Name, instanceTypes[2*i+1].Name},
				}},
				Capacity: corev1.ResourceList{"example.com/resource": resource.MustParse(fmt.Sprint(i))},
			},
		})
	}
	controller := &Controller{}

	b.ReportAllocs()
	for b.Loop() {
		store := newInternalInstanceTypeStore()
		nodePoolToInstanceTypes := map[string][]nodePoolInstanceType{}
		for _, nodePool := range nodePools {
			nodePoolToInstanceTypes[nodePool.Name] = newNodePoolInstanceTypes(nodePool, instanceTypes)
		}
		for _, overlay := range overlays {
			if !controller.validateAndUpdateInstanceTypeOverrides(store, nodePools, nodePoolToInstanceTypes, overlay) {
				b.Fatalf("unexpected conflict for overlay %s", overlay.Name)
			}
		}
	}
}
