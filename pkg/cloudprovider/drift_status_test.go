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

package cloudprovider_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"
)

var _ = Describe("DriftStatus", func() {
	DescribeTable("should normalize a valid status",
		func(in, out cloudprovider.DriftStatus, drifted bool) {
			normalized, err := in.Normalize()
			Expect(err).ToNot(HaveOccurred())
			Expect(normalized).To(Equal(out))
			Expect(normalized.Drifted()).To(Equal(drifted))
		},
		Entry("NoOp", cloudprovider.NotDrifted, cloudprovider.NotDrifted, false),
		Entry("NoOp with a reason", cloudprovider.DriftStatus{Action: cloudprovider.NoOp, Reason: "AMIDrift"}, cloudprovider.NotDrifted, false),
		Entry("ReplaceNode",
			cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: "AMIDrift"}, cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: "AMIDrift"}, true),
		Entry("RebootNode",
			cloudprovider.DriftStatus{Action: cloudprovider.RebootNode, Reason: "AMIDrift"}, cloudprovider.DriftStatus{Action: cloudprovider.RebootNode, Reason: "AMIDrift"}, true),
	)
	DescribeTable("should reject an invalid status",
		func(in cloudprovider.DriftStatus, errorSubstring string) {
			_, err := in.Normalize()
			Expect(err).To(MatchError(ContainSubstring(errorSubstring)))
		},
		Entry("the zero value", cloudprovider.DriftStatus{}, "has no action"),
		Entry("a reason without an action", cloudprovider.DriftStatus{Reason: "AMIDrift"}, "has no action"),
		Entry("RebootNode without a reason", cloudprovider.DriftStatus{Action: cloudprovider.RebootNode}, "has no reason"),
		Entry("ReplaceNode without a reason", cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode}, "has no reason"),
		Entry("an unknown action", cloudprovider.DriftStatus{Action: "Teleport", Reason: "AMIDrift"}, `unsupported drift action "Teleport"`),
		Entry("an unknown action without a reason", cloudprovider.DriftStatus{Action: "Teleport"}, `unsupported drift action "Teleport"`),
	)
})
