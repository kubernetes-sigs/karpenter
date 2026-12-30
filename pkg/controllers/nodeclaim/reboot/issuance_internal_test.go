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

package reboot

import (
	"context"
	"time"

	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clock "k8s.io/utils/clock/testing"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
)

var _ = Describe("Reboot Issuance Timer", func() {
	It("should not leak the in-memory issuance timer for a NodeClaim deleted mid-reboot", func() {
		clk := clock.NewFakeClock(time.Now())
		c := &Controller{clock: clk, cloudProvider: fake.NewCloudProvider(), issuanceStarted: map[types.UID]time.Time{}}
		nodeClaim := &v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "rebooting", UID: "uid-1", DeletionTimestamp: &metav1.Time{Time: clk.Now()}, Finalizers: []string{v1.TerminationFinalizer}}}
		nodeClaim.Spec.NodeClassRef = &v1.NodeClassReference{Group: "karpenter.test.sh", Kind: "TestNodeClass", Name: "default"}
		nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "rebooting")
		c.ensureIssuanceStarted(nodeClaim.UID)

		_, err := c.Reconcile(context.Background(), nodeClaim)
		Expect(err).ToNot(HaveOccurred())
		Expect(c.issuanceStarted).ToNot(HaveKey(nodeClaim.UID))
	})
})

var _ = Describe("DrainDeadline", func() {
	requestedAt := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	newNodeClaim := func(tgp string, withCondition bool) *v1.NodeClaim {
		nc := &v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "nc"}}
		if tgp != "" {
			nc.Annotations = map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: tgp}
		}
		if withCondition {
			nc.StatusConditions(status.WithClock(clock.NewFakeClock(requestedAt))).SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "reboot requested")
		}
		return nc
	}

	It("returns nil deadline and not forceful when TGP is absent", func() {
		deadline, forceful, err := DrainDeadline(newNodeClaim("", true))
		Expect(err).ToNot(HaveOccurred())
		Expect(forceful).To(BeFalse())
		Expect(deadline).To(BeNil())
	})

	It("returns requestedAt and forceful when TGP is 0s", func() {
		deadline, forceful, err := DrainDeadline(newNodeClaim("0s", true))
		Expect(err).ToNot(HaveOccurred())
		Expect(forceful).To(BeTrue())
		Expect(deadline).ToNot(BeNil())
		Expect(*deadline).To(Equal(requestedAt))
	})

	It("clamps positive TGP below minDrainTime to minDrainTime", func() {
		deadline, forceful, err := DrainDeadline(newNodeClaim("1s", true))
		Expect(err).ToNot(HaveOccurred())
		Expect(forceful).To(BeFalse())
		Expect(deadline).ToNot(BeNil())
		Expect(*deadline).To(Equal(requestedAt.Add(minDrainTime)))
	})

	It("adds TGP when it exceeds minDrainTime", func() {
		deadline, forceful, err := DrainDeadline(newNodeClaim("2m", true))
		Expect(err).ToNot(HaveOccurred())
		Expect(forceful).To(BeFalse())
		Expect(deadline).ToNot(BeNil())
		Expect(*deadline).To(Equal(requestedAt.Add(2 * time.Minute)))
	})

	It("returns an error for malformed or negative TGP", func() {
		_, _, err := DrainDeadline(newNodeClaim("5min", true))
		Expect(err).To(HaveOccurred())
		_, _, err = DrainDeadline(newNodeClaim("-1m", true))
		Expect(err).To(HaveOccurred())
	})

	It("returns nil deadline without panicking when Rebooting condition is missing", func() {
		deadline, forceful, err := DrainDeadline(newNodeClaim("2m", false))
		Expect(err).ToNot(HaveOccurred())
		Expect(forceful).To(BeFalse())
		Expect(deadline).To(BeNil())
	})
})
