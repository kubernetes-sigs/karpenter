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

package scheduling

import (
	"context"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakecr "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type countingListClient struct {
	client.Client
	listCalls atomic.Int32
}

func (c *countingListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.listCalls.Add(1)
	return c.Client.List(ctx, list, opts...)
}

var _ = Describe("Namespace Cache and Hash", func() {
	It("should cache buildNamespaceList per selector and clone when extra namespaces are provided", func() {
		base := fakecr.NewClientBuilder().WithObjects(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns-a", Labels: map[string]string{"env": "prod"}}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns-b", Labels: map[string]string{"env": "prod"}}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns-c", Labels: map[string]string{"env": "dev"}}},
		).Build()
		counting := &countingListClient{Client: base}
		topo := &Topology{
			kubeClient:     counting,
			namespaceCache: map[string]sets.Set[string]{},
		}
		ctx := context.Background()

		// Match-all selector {} should hit kubeClient.List once across repeated calls.
		first, err := topo.buildNamespaceList(ctx, "ns-a", nil, &metav1.LabelSelector{})
		Expect(err).ToNot(HaveOccurred())
		Expect(first).To(Equal(sets.New("ns-a", "ns-b", "ns-c")))
		Expect(counting.listCalls.Load()).To(Equal(int32(1)))

		// Adding explicit namespaces must clone the cached set without mutating it.
		withExtra, err := topo.buildNamespaceList(ctx, "ns-a", []string{"ns-extra"}, &metav1.LabelSelector{})
		Expect(err).ToNot(HaveOccurred())
		Expect(withExtra).To(Equal(sets.New("ns-a", "ns-b", "ns-c", "ns-extra")))
		Expect(counting.listCalls.Load()).To(Equal(int32(1)))

		again, err := topo.buildNamespaceList(ctx, "ns-a", nil, &metav1.LabelSelector{})
		Expect(err).ToNot(HaveOccurred())
		Expect(again).To(Equal(sets.New("ns-a", "ns-b", "ns-c")))
		Expect(again.Has("ns-extra")).To(BeFalse())
		Expect(counting.listCalls.Load()).To(Equal(int32(1)))

		// Label selector caches under its canonical string and does not collide with {}.
		prodSel := &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}}
		prod, err := topo.buildNamespaceList(ctx, "ns-a", nil, prodSel)
		Expect(err).ToNot(HaveOccurred())
		Expect(prod).To(Equal(sets.New("ns-a", "ns-b")))
		Expect(counting.listCalls.Load()).To(Equal(int32(2)))

		prodAgain, err := topo.buildNamespaceList(ctx, "ns-a", nil, prodSel)
		Expect(err).ToNot(HaveOccurred())
		Expect(prodAgain).To(Equal(sets.New("ns-a", "ns-b")))
		Expect(counting.listCalls.Load()).To(Equal(int32(2)))

		// Invalid selector returns an error.
		invalid := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key:      "env",
			Operator: "InvalidOp",
		}}}
		_, err = topo.buildNamespaceList(ctx, "ns-a", nil, invalid)
		Expect(err).To(HaveOccurred())
	})

	It("should hash namespace sets order-independently and group identical resolved sets", func() {
		Expect(hashNamespaces(sets.New("a", "b", "c"))).To(Equal(hashNamespaces(sets.New("c", "a", "b"))))
		Expect(hashNamespaces(sets.New[string]())).To(Equal(hashNamespaces(nil)))
		Expect(hashNamespaces(sets.New[string]())).ToNot(Equal(hashNamespaces(sets.New("a"))))
		Expect(hashNamespaces(sets.New("a", "b"))).ToNot(Equal(hashNamespaces(sets.New("a", "c"))))

		// Two TopologyGroups with the same resolved namespace set share the same Hash().
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a"}}
		sel := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}
		g1 := NewTopologyGroup(TopologyTypePodAntiAffinity, corev1.LabelTopologyZone, pod, sets.New("ns-a", "ns-b"), sel, 1, nil, nil, nil, nil)
		g2 := NewTopologyGroup(TopologyTypePodAntiAffinity, corev1.LabelTopologyZone, pod, sets.New("ns-b", "ns-a"), sel, 1, nil, nil, nil, nil)
		g3 := NewTopologyGroup(TopologyTypePodAntiAffinity, corev1.LabelTopologyZone, pod, sets.New("ns-a", "ns-c"), sel, 1, nil, nil, nil, nil)
		Expect(g1.Hash()).To(Equal(g2.Hash()))
		Expect(g1.Hash()).ToNot(Equal(g3.Hash()))
	})
})
