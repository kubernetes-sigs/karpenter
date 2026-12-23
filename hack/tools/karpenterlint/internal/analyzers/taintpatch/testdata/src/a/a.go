package a

import (
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func addTaint(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: "a"})
	return c.Patch(node, client.MergeFrom(stored)) // want `Node taints are a list`
}

func addTaintNoLock(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: "a"})
	return c.Patch(node, client.MergeFromWithOptions(stored)) // want `Node taints are a list`
}

func replaceTaint(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Spec.Taints[0] = corev1.Taint{Key: "b"}
	return c.Patch(node, client.MergeFrom(stored)) // want `Node taints are a list`
}

func addTaintLocked(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: "a"})
	return c.Patch(node, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{}))
}

func addTaintStrategic(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: "a"})
	return c.Patch(node, client.StrategicMergeFrom(stored)) // want `Node taints are a list`
}

func addTaintStrategicLocked(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: "a"})
	return c.Patch(node, client.StrategicMergeFrom(stored, client.MergeFromWithOptimisticLock{}))
}

func changeTaintField(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Spec.Taints[0].Value = "b"
	return c.Patch(node, client.MergeFrom(stored)) // want `Node taints are a list`
}

func changeTaintFieldInLoop(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	for i := range node.Spec.Taints {
		node.Spec.Taints[i].Effect = "NoExecute"
	}
	return c.Patch(node, client.MergeFrom(stored)) // want `Node taints are a list`
}

func removeFinalizerStrategic(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Finalizers = nil
	return c.Patch(node, client.StrategicMergeFrom(stored))
}

func addLabel(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Labels["a"] = "b"
	return c.Patch(node, client.MergeFrom(stored))
}

var _ = func(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	node.Spec.Taints = nil
	return c.Patch(node, client.MergeFrom(stored)) // want `Node taints are a list`
}

func taintInClosureOnly(c client.Client, node *corev1.Node) error {
	stored := node.DeepCopy()
	func() { node.Spec.Taints = nil }()
	return c.Patch(node, client.MergeFrom(stored))
}
