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

package validation

import (
	"time"

	corev1 "k8s.io/api/core/v1"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"
)

// ZeroExpireAfter warns that a NodePool's expireAfter is zero. Every NodeClaim it creates expires
// as soon as it is created, so the NodePool keeps replacing its nodes while pods still need capacity.
func ZeroExpireAfter(nodePool *v1.NodePool) events.Event {
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeWarning,
		Reason:         events.ZeroExpireAfter,
		Message:        "spec.template.spec.expireAfter is 0s, so every NodeClaim expires as soon as it is created and is replaced; set a positive duration or Never",
		DedupeValues:   []string{string(nodePool.UID)},
		DedupeTimeout:  time.Hour,
	}
}
