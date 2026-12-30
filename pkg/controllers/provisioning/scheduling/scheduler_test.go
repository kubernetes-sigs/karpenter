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
	"errors"
	"fmt"
	"time"

	"github.com/awslabs/operatorpkg/serrors"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/multierr"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeClient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/test"
)

var _ = DescribeTable("CSI driver registration on existing nodes",
	func(optIn *bool, initialized bool, listError func(context.Context) error, expectedNode int) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		sc := test.StorageClass(test.StorageClassOptions{Provisioner: new("test.csi.example")})
		pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{StorageClassName: new(sc.Name)})
		pods := []*corev1.Pod{
			test.UnschedulablePod(test.PodOptions{PersistentVolumeClaims: []string{pvc.Name}}),
			test.UnschedulablePod(test.PodOptions{PersistentVolumeClaims: []string{pvc.Name}}),
		}
		// Older API servers drop the opt-in field. Use the fake client so every supported version exercises it.
		unrelated := &storagev1.CSIDriver{
			ObjectMeta: metav1.ObjectMeta{Name: "other.csi.example"},
			Spec:       storagev1.CSIDriverSpec{PreventPodSchedulingIfMissing: new(true)},
		}
		builder := fakeClient.NewClientBuilder().WithObjects(sc, pvc, unrelated)
		if optIn != nil {
			builder.WithObjects(&storagev1.CSIDriver{
				ObjectMeta: metav1.ObjectMeta{Name: sc.Provisioner},
				Spec:       storagev1.CSIDriverSpec{PreventPodSchedulingIfMissing: optIn},
			})
		}
		listCalls := 0
		builder.WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*storagev1.CSIDriverList); ok {
					listCalls++
					if listError != nil {
						return listError(ctx)
					}
				}
				return c.List(ctx, list, opts...)
			},
		})
		s := &Scheduler{
			kubeClient:              builder.Build(),
			cachedPodData:           map[types.UID]*PodData{pods[0].UID: {}, pods[1].UID: {}},
			numConcurrentReconciles: 2,
		}
		for range 2 {
			node := state.NewNode()
			node.Node = test.Node()
			if !initialized {
				node.NodeClaim = test.NodeClaim()
			}
			s.existingNodes = append(s.existingNodes, NewExistingNode(node, &Topology{}, nil, nil, nil, false))
		}
		// Only the second node published the driver, without an attachment limit.
		s.existingNodes[0].VolumeUsage().AddFallbackLimit(sc.Provisioner, 10)
		s.existingNodes[1].VolumeUsage().AddUnbounded(sc.Provisioner)

		for _, pod := range pods {
			Expect(s.add(ctx, pod)).To(Succeed())
		}
		Expect(s.existingNodes[expectedNode].Pods).To(ConsistOf(pods))
		if initialized {
			Expect(listCalls).To(Equal(1))
		} else {
			Expect(listCalls).To(BeZero())
		}
		if expectedNode == 1 {
			_, _, err := s.existingNodes[0].CanAdd(ctx, pods[0], s.cachedPodData[pods[0].UID], nil, nil)
			Expect(err).To(MatchError(ContainSubstring(sc.Provisioner)))
		}
	},
	Entry("requires registration when the driver opts in", new(true), true, nil, 1),
	Entry("keeps the first node eligible when the driver opts out", new(false), true, nil, 0),
	Entry("keeps the first node eligible without a CSIDriver", (*bool)(nil), true, nil, 0),
	Entry("keeps the first node eligible when listing CSIDrivers is forbidden", new(true), true, func(context.Context) error {
		return apierrors.NewForbidden(storagev1.Resource("csidrivers"), "", errors.New("access denied"))
	}, 0),
	Entry("keeps the first node eligible when listing CSIDrivers fails", new(true), true, func(context.Context) error {
		return errors.New("list failed")
	}, 0),
	Entry("keeps the first node eligible when the CSIDriver cache never syncs", new(true), true, func(ctx context.Context) error {
		<-ctx.Done()
		return apierrors.NewTimeoutError("waiting for CSIDriver cache sync", 0)
	}, 0),
	Entry("skips listing CSIDrivers when all nodes are uninitialized", new(true), false, nil, 0),
)

var _ = It("preserves parent cancellation while listing CSI drivers", func() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node := state.NewNode()
	node.Node = test.Node()
	s := &Scheduler{
		existingNodes: []*ExistingNode{{StateNode: node}},
		kubeClient: fakeClient.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			List: func(listCtx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
				cancel()
				return listCtx.Err()
			},
		}).Build(),
	}
	_, err := s.requiredDriversForPod(ctx, scheduling.Volumes{"test.csi.example": nil})
	Expect(err).To(MatchError(context.Canceled))
})

var _ = Describe("Scheduling error priorities", func() {
	DescribeTable("should rank typed scheduling failures",
		func(err error, rank int) {
			Expect(schedulingErrorRank(err)).To(Equal(rank))
			if err == nil {
				return
			}
			for _, nodePoolName := range []string{"default", "spot-offering", "exceeds-limits", "exhausted", "host-port-volume"} {
				wrapped := serrors.Wrap(err, "NodePool", klog.KRef("", nodePoolName))
				Expect(schedulingErrorRank(wrapped)).To(Equal(rank), "NodePool=%s", nodePoolName)
				wrapped = serrors.Wrap(wrapped, "NodeClaim", klog.KRef("", "exceeds-limits"))
				Expect(schedulingErrorRank(wrapped)).To(Equal(rank), "NodePool=%s with nested metadata", nodePoolName)
				Expect(schedulingErrorRank(fmt.Errorf("scheduling failed, %w", wrapped))).To(Equal(rank))
			}
		},
		Entry("NodePool resource limits exceeded", NewNodePoolLimitError(fmt.Errorf("all available instance types exceed limits for nodepool")), 0),
		Entry("NodePool node limits exhausted", NewNodePoolLimitError(fmt.Errorf("node limits have been exhausted for nodepool")), 0),
		Entry("incompatible requirements", NewIncompatibleRequirementsError(fmt.Errorf("incompatible requirements")), 10),
		Entry("offering error", NewOfferingError(fmt.Errorf("no matching offering")), 20),
		Entry("reserved offering error", NewOfferingError(NewReservedOfferingError(fmt.Errorf("compatible reserved offerings could not be reserved"))), 20),
		Entry("volume attachment limit", NewVolumeConstraintError(volumeAttachmentLimitError(nil, nil)), 30),
		Entry("volume topology", NewVolumeConstraintError(fmt.Errorf("incompatible volume requirements")), 30),
		Entry("taint error", NewTaintTolerationError(fmt.Errorf("did not tolerate taint")), 40),
		Entry("multiple taints with metadata", NewTaintTolerationError(multierr.Combine(
			serrors.Wrap(fmt.Errorf("did not tolerate taint"), "taint", "spot-offering:NoSchedule"),
			serrors.Wrap(fmt.Errorf("did not tolerate taint"), "taint", "exceeds-limits:NoSchedule"),
		)), 40),
		Entry("unknown error", fmt.Errorf("something unexpected"), 50),
		Entry("unknown error containing scheduling keywords", fmt.Errorf("exceeds limits, incompatible requirements, offering, hostport, volume, did not tolerate taint"), 50),
		Entry("instance type filter resources", InstanceTypeFilterError{hasOffering: true}, 0),
		Entry("instance type filter requirements", InstanceTypeFilterError{fits: true, hasOffering: true}, 10),
		Entry("instance type filter offerings", InstanceTypeFilterError{fits: true, requirementsMet: true}, 20),
		Entry("instance type filter requirements and offerings", InstanceTypeFilterError{fits: true}, 10),
		Entry("instance type filter resources, requirements and offerings", InstanceTypeFilterError{}, 0),
		Entry("instance type filter combined constraints", InstanceTypeFilterError{fits: true, requirementsMet: true, hasOffering: true}, 30),
		Entry("instance type filter min values", InstanceTypeFilterError{fits: true, requirementsMet: true, hasOffering: true, minValuesIncompatibleErr: fmt.Errorf("minValues requirement is not met")}, 10),
		Entry("requirements context around metadata", NewIncompatibleRequirementsError(fmt.Errorf("incompatible requirements, %w", serrors.Wrap(fmt.Errorf("unexpected"), "NodePool", klog.KRef("", "default")))), 10),
		Entry("nil error", nil, 100),
	)

	It("should order errors by priority", func() {
		limits := NewNodePoolLimitError(fmt.Errorf("limits exceeded"))
		requirements := NewIncompatibleRequirementsError(fmt.Errorf("incompatible requirements"))
		offering := NewOfferingError(fmt.Errorf("no matching offering"))
		volume := NewVolumeConstraintError(fmt.Errorf("volume limit exceeded"))
		taint := NewTaintTolerationError(fmt.Errorf("did not tolerate taint"))
		unknown := fmt.Errorf("something unexpected")
		errs := []error{nil, unknown, taint, volume, offering, limits, requirements}
		sortSchedulingErrors(errs)
		Expect(errs).To(Equal([]error{limits, requirements, offering, volume, taint, unknown, nil}))
	})

	It("should preserve metadata and the original order of equal-priority errors", func() {
		taint := NewTaintTolerationError(fmt.Errorf("did not tolerate taint"))
		firstTaint := serrors.Wrap(taint, "NodePool", klog.KRef("", "spot-offering"))
		secondTaint := serrors.Wrap(taint, "NodePool", klog.KRef("", "exceeds-limits"))
		limits := serrors.Wrap(NewNodePoolLimitError(fmt.Errorf("limits exceeded")), "NodePool", klog.KRef("", "default"))
		errs := []error{firstTaint, secondTaint, limits}
		sortSchedulingErrors(errs)
		Expect(errs).To(Equal([]error{limits, firstTaint, secondTaint}))
		Expect(errs[1]).To(BeIdenticalTo(firstTaint))
		Expect(errs[2]).To(BeIdenticalTo(secondTaint))
	})

	It("should preserve reserved offering detection and the underlying error", func() {
		original := fmt.Errorf("compatible reserved offerings could not be reserved")
		err := serrors.Wrap(NewOfferingError(NewReservedOfferingError(original)), "NodePool", klog.KRef("", "default"))
		Expect(IsReservedOfferingError(err)).To(BeTrue())
		Expect(errors.Is(err, original)).To(BeTrue())
	})

	It("should use the highest priority in combined errors with metadata", func() {
		err := multierr.Combine(
			serrors.Wrap(NewTaintTolerationError(fmt.Errorf("did not tolerate taint")), "NodePool", klog.KRef("", "exceeds-limits")),
			serrors.Wrap(NewNodePoolLimitError(fmt.Errorf("limits exceeded")), "NodePool", klog.KRef("", "spot-offering")),
		)
		Expect(schedulingErrorRank(err)).To(Equal(0))
		Expect(schedulingErrorRank(serrors.Wrap(err, "NodeClaim", klog.KRef("", "default")))).To(Equal(0))
	})

	It("should report a host-port conflict only when it blocks every eligible instance type", func() {
		pod := test.Pod(test.PodOptions{HostPorts: []int32{8080}})
		daemon := test.Pod(test.PodOptions{HostPorts: []int32{8080}})
		busy := fake.NewInstanceType("busy")
		free := fake.NewInstanceType("free")
		usage := scheduling.NewHostPortUsage()
		usage.Add(daemon, scheduling.GetHostPorts(daemon))
		groups := []DaemonOverheadGroup{
			{InstanceTypes: cloudprovider.InstanceTypes{busy}, HostPortUsage: usage},
			{InstanceTypes: cloudprovider.InstanceTypes{free}, HostPortUsage: scheduling.NewHostPortUsage()},
		}

		_, _, err := filterInstanceTypesByRequirements(cloudprovider.InstanceTypes{busy}, scheduling.NewRequirements(), pod, nil, groups, nil, false)
		Expect(err).To(MatchError(ContainSubstring("pod-hostport-port=8080")))
		Expect(schedulingErrorRank(err)).To(Equal(30))

		instances, _, err := filterInstanceTypesByRequirements(cloudprovider.InstanceTypes{busy, free}, scheduling.NewRequirements(), pod, nil, groups, nil, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(instances).To(ConsistOf(free))

		requests := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000")}
		_, _, err = filterInstanceTypesByRequirements(cloudprovider.InstanceTypes{busy, free}, scheduling.NewRequirements(), pod, requests, groups, requests, false)
		Expect(err).To(MatchError(ContainSubstring("enough resources")))
		Expect(schedulingErrorRank(err)).To(Equal(0))
	})

	It("should rank unavailable offerings separately from resource shortages", func() {
		instanceType := fake.NewInstanceType("test")
		for _, offering := range instanceType.Offerings {
			offering.Available = false
		}
		_, hasOffering, resourceFits := fits(instanceType, nil, scheduling.NewRequirements())
		err := InstanceTypeFilterError{fits: resourceFits, hasOffering: hasOffering, requirementsMet: true}
		Expect(schedulingErrorRank(err)).To(Equal(20))
	})

	It("should prioritize resource shortages when offerings are available", func() {
		_, hasOffering, resourceFits := fits(fake.NewInstanceType("test"), corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000")}, scheduling.NewRequirements())
		err := InstanceTypeFilterError{fits: resourceFits, hasOffering: hasOffering, requirementsMet: true}
		Expect(schedulingErrorRank(err)).To(Equal(0))
	})

	It("should rank multiple untolerated taints independently of their metadata", func() {
		nodeClaim := &NodeClaim{}
		nodeClaim.Spec.Taints = []corev1.Taint{
			{Key: "spot-offering", Effect: corev1.TaintEffectNoSchedule},
			{Key: "exceeds-limits", Effect: corev1.TaintEffectNoSchedule},
		}
		_, _, _, _, err := nodeClaim.CanAdd(context.Background(), &corev1.Pod{}, nil, nil, false, nil)
		Expect(err).To(HaveOccurred())
		Expect(schedulingErrorRank(err)).To(Equal(40))
	})
})
