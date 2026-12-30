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
	"context"
	"time"

	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/scheme"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/test"
)

var _ = Describe("Reboot Drain Blocking Internals", func() {
	newFakeClient := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string {
				return []string{o.(*corev1.Pod).Spec.NodeName}
			}).
			WithObjects(objs...).
			Build()
	}

	It("should exempt a bounded graceful reboot past its deadline even when pod TerminationGracePeriodSeconds is nil", func() {
		clk := clocktesting.NewFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		nc, node := test.NodeClaimAndNode(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "nc-1",
				Labels:      map[string]string{v1.NodePoolLabelKey: "default"},
				Annotations: map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "1m"},
			},
		})
		node.Labels[v1.NodeRegisteredLabelKey] = "true"
		node.Labels[v1.NodeInitializedLabelKey] = "true"
		nc.StatusConditions(status.WithClock(clk)).SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "reboot requested")

		pod := test.Pod(test.PodOptions{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "db"}},
			NodeName:   node.Name,
		})
		pod.Spec.TerminationGracePeriodSeconds = nil
		pdb := test.PodDisruptionBudget(test.PDBOptions{
			Labels:         map[string]string{"app": "db"},
			MaxUnavailable: new(intstr.FromInt32(1)),
			Status:         &policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, DisruptionsAllowed: 0},
		})
		p := &Provisioner{kubeClient: newFakeClient(pod, pdb), clock: clk}
		sn := &state.StateNode{Node: node, NodeClaim: nc}

		blocked, err := p.blockedRebootNodes(context.Background(), []*state.StateNode{sn})
		Expect(err).ToNot(HaveOccurred())
		Expect(blocked.UnsortedList()).To(ConsistOf(sn.Name()))

		// Past the 1m drain deadline, the node is no longer treated as gracefully blocked even with nil pod TGP.
		clk.Step(65 * time.Second)
		blocked, err = p.blockedRebootNodes(context.Background(), []*state.StateNode{sn})
		Expect(err).ToNot(HaveOccurred())
		Expect(blocked.Len()).To(BeZero())
	})

	It("should list pods by Node.Name even when the node is not yet registered and Node.Name differs from NodeClaim.Name", func() {
		clk := clocktesting.NewFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		nc, node := test.NodeClaimAndNode(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "nodeclaim-name",
				Labels: map[string]string{v1.NodePoolLabelKey: "default"},
			},
		})
		node.Name = "distinct-node-name"
		delete(node.Labels, v1.NodeRegisteredLabelKey)
		nc.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "reboot requested")

		pod := test.Pod(test.PodOptions{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "true"},
			},
			NodeName: node.Name,
		})
		p := &Provisioner{kubeClient: newFakeClient(pod), clock: clk}
		sn := &state.StateNode{Node: node, NodeClaim: nc}
		Expect(sn.Name()).To(Equal("nodeclaim-name"))

		blocked, err := p.blockedRebootNodes(context.Background(), []*state.StateNode{sn})
		Expect(err).ToNot(HaveOccurred())
		Expect(blocked.UnsortedList()).To(ConsistOf(sn.Name()))
	})

	It("should keep published ResourceSlices for a drain-blocked RebootRequested node", func() {
		nc, node := test.NodeClaimAndNode(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "nc-dra",
				Labels: map[string]string{v1.NodePoolLabelKey: "default"},
			},
		})
		node.Labels[v1.NodeRegisteredLabelKey] = "true"
		node.Labels[v1.NodeInitializedLabelKey] = "true"
		nc.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "reboot requested")
		slice := &resourcev1.ResourceSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "slice-dra",
				OwnerReferences: []metav1.OwnerReference{{Kind: "Node", Name: node.Name}},
			},
			Spec: resourcev1.ResourceSliceSpec{Driver: "gpu.example.com", NodeName: new(node.Name)},
		}
		p := &Provisioner{kubeClient: newFakeClient(slice)}
		sn := &state.StateNode{Node: node, NodeClaim: nc}

		// Unblocked returning node drops in-cluster slices in favor of template slices.
		got, err := p.gatherResourceSlices(context.Background(), []*state.StateNode{sn}, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(BeEmpty())

		// Drain-blocked RebootRequested node keeps its published slices.
		got, err = p.gatherResourceSlices(context.Background(), []*state.StateNode{sn}, sets.New(sn.Name()))
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(HaveLen(1))
	})
})
