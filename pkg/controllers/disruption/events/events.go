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

package events

import (
	"fmt"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	corev1 "k8s.io/api/core/v1"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"
)

// NodeRepairBlocked warns that node repair is being withheld because too much of the NodePool is unhealthy.
func NodeRepairBlocked(node *corev1.Node, nodeClaim *v1.NodeClaim, nodePool *v1.NodePool, msg string) []events.Event {
	return []events.Event{
		{
			InvolvedObject: node,
			Type:           corev1.EventTypeWarning,
			Reason:         events.NodeRepairBlocked,
			Message:        msg,
			DedupeValues:   []string{string(node.UID)},
			DedupeTimeout:  15 * time.Minute,
		},
		{
			InvolvedObject: nodeClaim,
			Type:           corev1.EventTypeWarning,
			Reason:         events.NodeRepairBlocked,
			Message:        msg,
			DedupeValues:   []string{string(nodeClaim.UID)},
			DedupeTimeout:  15 * time.Minute,
		},
		{
			InvolvedObject: nodePool,
			Type:           corev1.EventTypeWarning,
			Reason:         events.NodeRepairBlocked,
			Message:        msg,
			DedupeValues:   []string{string(nodePool.UID)},
			DedupeTimeout:  15 * time.Minute,
		},
	}
}

func Launching(nodeClaim *v1.NodeClaim, reason string) events.Event {
	return events.Event{
		InvolvedObject: nodeClaim,
		Type:           corev1.EventTypeNormal,
		Reason:         events.DisruptionLaunching,
		Message:        fmt.Sprintf("Launching NodeClaim: %s", cases.Title(language.Und, cases.NoLower).String(reason)),
		DedupeValues:   []string{string(nodeClaim.UID), reason},
	}
}

func WaitingOnReadiness(nodeClaim *v1.NodeClaim) events.Event {
	return events.Event{
		InvolvedObject: nodeClaim,
		Type:           corev1.EventTypeNormal,
		Reason:         events.DisruptionWaitingReadiness,
		Message:        "Waiting on readiness to continue disruption",
		DedupeValues:   []string{string(nodeClaim.UID)},
	}
}

// Terminating says why a node is disrupted and, when terminateFirstExplanation is set, why it goes before its replacement.
func Terminating(node *corev1.Node, nodeClaim *v1.NodeClaim, reason, terminateFirstExplanation string) []events.Event {
	detail := cases.Title(language.Und, cases.NoLower).String(reason)
	if terminateFirstExplanation != "" {
		detail += ", terminating it before its replacement because " + terminateFirstExplanation
	}
	return []events.Event{
		{
			InvolvedObject: node,
			Type:           corev1.EventTypeNormal,
			Reason:         events.DisruptionTerminating,
			Message:        fmt.Sprintf("Disrupting Node: %s", detail),
			DedupeValues:   []string{string(node.UID), reason, terminateFirstExplanation},
		},
		{
			InvolvedObject: nodeClaim,
			Type:           corev1.EventTypeNormal,
			Reason:         events.DisruptionTerminating,
			Message:        fmt.Sprintf("Disrupting NodeClaim: %s", detail),
			DedupeValues:   []string{string(nodeClaim.UID), reason, terminateFirstExplanation},
		},
	}
}

// Unconsolidatable is an event that informs the user that a NodeClaim/Node combination cannot be consolidated
// due to the state of the NodeClaim/Node or due to some state of the pods that are scheduled to the NodeClaim/Node
func Unconsolidatable(node *corev1.Node, nodeClaim *v1.NodeClaim, msg string) []events.Event {
	return []events.Event{
		{
			InvolvedObject: node,
			Type:           corev1.EventTypeNormal,
			Reason:         events.Unconsolidatable,
			Message:        msg,
			DedupeValues:   []string{string(node.UID)},
			DedupeTimeout:  time.Minute * 15,
		},
		{
			InvolvedObject: nodeClaim,
			Type:           corev1.EventTypeNormal,
			Reason:         events.Unconsolidatable,
			Message:        msg,
			DedupeValues:   []string{string(nodeClaim.UID)},
			DedupeTimeout:  time.Minute * 15,
		},
	}
}

// Blocked is an event that informs the user that a NodeClaim/Node combination is blocked on deprovisioning
// due to the state of the NodeClaim/Node or due to some state of the pods that are scheduled to the NodeClaim/Node
func Blocked(node *corev1.Node, nodeClaim *v1.NodeClaim, msg string) (evs []events.Event) {
	if node != nil {
		evs = append(evs, events.Event{
			InvolvedObject: node,
			Type:           corev1.EventTypeNormal,
			Reason:         events.DisruptionBlocked,
			Message:        msg,
			DedupeValues:   []string{string(node.UID)},
		})
	}
	if nodeClaim != nil {
		evs = append(evs, events.Event{
			InvolvedObject: nodeClaim,
			Type:           corev1.EventTypeNormal,
			Reason:         events.DisruptionBlocked,
			Message:        msg,
			DedupeValues:   []string{string(nodeClaim.UID)},
		})
	}
	return evs
}

func NodePoolBlockedForDisruptionReason(nodePool *v1.NodePool, reason v1.DisruptionReason) events.Event {
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeNormal,
		Reason:         events.DisruptionBlocked,
		Message:        fmt.Sprintf("No allowed disruptions for disruption reason %s due to blocking budget", reason),
		DedupeValues:   []string{string(nodePool.UID), string(reason)},
		DedupeTimeout:  1 * time.Minute,
	}
}

// NodePoolDriftBackoff informs the user that a NodePool's drift candidates are being skipped
// because the NodePool is in drift replacement back-off after repeated unrecoverable failures.
func NodePoolDriftBackoff(nodePool *v1.NodePool, until time.Time, level int) events.Event {
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeNormal,
		Reason:         events.DisruptionBackoff,
		Message:        fmt.Sprintf("Drift disruption backing off until %s (level %d) after repeated replacement failures", until.Format(time.RFC3339), level),
		DedupeValues:   []string{string(nodePool.UID)},
		// A pool's back-off window is at least 30s; rate-limit the event so rapid selection passes
		// don't spam identical events.
		DedupeTimeout: 1 * time.Minute,
	}
}

func DriftReplacementDrifted(nc *v1.NodeClaim) events.Event {
	return events.Event{
		InvolvedObject: nc,
		Type:           corev1.EventTypeWarning,
		Reason:         events.DriftReplacementDrifted,
		Message:        "Backing off NodePool drift disruption because all same-pool replacements for a drift command were marked drifted",
		DedupeValues:   []string{string(nc.UID)},
	}
}

func NodePoolBlocked(nodePool *v1.NodePool) events.Event {
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeNormal,
		Reason:         events.DisruptionBlocked,
		Message:        "No allowed disruptions due to blocking budget",
		DedupeValues:   []string{string(nodePool.UID)},
		// Set a small timeout as a NodePool's disruption budget can change every minute.
		DedupeTimeout: 1 * time.Minute,
	}
}

// ConsolidationCandidate is an event that informs the user that a consolidation candidate has been generated
func ConsolidationCandidate(node *corev1.Node, nodeClaim *v1.NodeClaim, command string, savings float64) []events.Event {
	message := fmt.Sprintf("Consolidation candidate: %s (savings: $%.2f)", command, savings)

	return []events.Event{
		{
			InvolvedObject: node,
			Type:           corev1.EventTypeNormal,
			Reason:         events.ConsolidationCandidate,
			Message:        message,
			DedupeValues:   []string{string(node.UID), command},
		},
		{
			InvolvedObject: nodeClaim,
			Type:           corev1.EventTypeNormal,
			Reason:         events.ConsolidationCandidate,
			Message:        message,
			DedupeValues:   []string{string(nodeClaim.UID), command},
		},
	}
}

// ConsolidationRejected is an event that informs the user that a consolidation candidate was rejected during validation
func ConsolidationRejected(node *corev1.Node, nodeClaim *v1.NodeClaim, command string, reason string, savings float64) []events.Event {
	message := fmt.Sprintf("Consolidation rejected: %s, reason: %s (savings: $%.2f)", command, reason, savings)

	return []events.Event{
		{
			InvolvedObject: node,
			Type:           corev1.EventTypeNormal,
			Reason:         events.ConsolidationRejected,
			Message:        message,
			DedupeValues:   []string{string(node.UID), command, reason},
		},
		{
			InvolvedObject: nodeClaim,
			Type:           corev1.EventTypeNormal,
			Reason:         events.ConsolidationRejected,
			Message:        message,
			DedupeValues:   []string{string(nodeClaim.UID), command, reason},
		},
	}
}

func consolidationScoreMessage(score, threshold float64, k int32, savingsPct, disruptionPct float64) string {
	return fmt.Sprintf("score %.2f >= threshold %.2f (k: %d, savings %.1f%%, disruption %.1f%%)",
		score, threshold, k, savingsPct, disruptionPct)
}

func ConsolidationApproved(node *corev1.Node, nodeClaim *v1.NodeClaim, score, threshold float64, k int32, savingsPct, disruptionPct float64) []events.Event {
	msg := consolidationScoreMessage(score, threshold, k, savingsPct, disruptionPct)
	return []events.Event{
		{
			InvolvedObject: node,
			Type:           corev1.EventTypeNormal,
			Reason:         events.ConsolidationApproved,
			Message:        msg,
			DedupeValues:   []string{string(node.UID)},
		},
		{
			InvolvedObject: nodeClaim,
			Type:           corev1.EventTypeNormal,
			Reason:         events.ConsolidationApproved,
			Message:        msg,
			DedupeValues:   []string{string(nodeClaim.UID)},
		},
	}
}

func ConsolidationApprovedMultiNode(nodePool *v1.NodePool, score, threshold float64, k int32, savingsPct, disruptionPct float64) events.Event {
	msg := consolidationScoreMessage(score, threshold, k, savingsPct, disruptionPct)
	return events.Event{
		InvolvedObject: nodePool,
		Type:           corev1.EventTypeNormal,
		Reason:         events.ConsolidationApproved,
		Message:        msg,
		DedupeValues:   []string{string(nodePool.UID)},
	}
}
