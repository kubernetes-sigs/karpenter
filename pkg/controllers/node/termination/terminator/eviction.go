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

package terminator

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/awslabs/operatorpkg/serrors"
	"github.com/samber/lo"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	terminatorevents "sigs.k8s.io/karpenter/pkg/controllers/node/termination/terminator/events"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	utilscontroller "sigs.k8s.io/karpenter/pkg/utils/controller"
	nodeutils "sigs.k8s.io/karpenter/pkg/utils/node"
	podutils "sigs.k8s.io/karpenter/pkg/utils/pod"
)

const (
	evictionQueueBaseDelay = 100 * time.Millisecond
	evictionQueueMaxDelay  = 10 * time.Second
	minReconciles          = 100
	maxReconciles          = 5000

	multiplePodDisruptionBudgetsError = "This pod has more than one PodDisruptionBudget, which the eviction subresource does not support."
)

type NodeDrainError struct {
	error
	// Undeleted lists the pods the drain still has to remove that haven't been deleted yet.
	Undeleted []*corev1.Pod
}

func NewNodeDrainError(err error) *NodeDrainError {
	return &NodeDrainError{error: err}
}

func IsNodeDrainError(err error) bool {
	if err == nil {
		return false
	}
	var nodeDrainErr *NodeDrainError
	return errors.As(err, &nodeDrainErr)
}

type QueueKey struct {
	types.NamespacedName
	UID types.UID
}

func NewQueueKey(pod *corev1.Pod) QueueKey {
	return QueueKey{
		NamespacedName: client.ObjectKeyFromObject(pod),
		UID:            pod.UID,
	}
}

type Queue struct {
	sync.Mutex

	source chan event.TypedGenericEvent[*corev1.Pod]
	// items maps each enqueued pod to its drain deadline. The reconciler decides per reconcile whether to evict or delete
	// by the deadline, from that deadline plus the pod's own grace period; a nil deadline means "always evict".
	items map[QueueKey]queueItem

	clock      clock.Clock
	kubeClient client.Client
	recorder   events.Recorder
}

func NewQueue(clk clock.Clock, kubeClient client.Client, recorder events.Recorder) *Queue {
	return &Queue{
		source:     make(chan event.TypedGenericEvent[*corev1.Pod], 10000),
		items:      map[QueueKey]queueItem{},
		clock:      clk,
		kubeClient: kubeClient,
		recorder:   recorder,
	}
}

func (q *Queue) Name() string {
	return "eviction-queue"
}

func (q *Queue) Register(ctx context.Context, m manager.Manager) error {
	maxConcurrentReconciles := utilscontroller.LinearScaleReconciles(utilscontroller.CPUCount(ctx), minReconciles, maxReconciles)
	qps, bucketSize := utilscontroller.GetTypedBucketConfigs(100, minReconciles, maxConcurrentReconciles)
	return controllerruntime.NewControllerManagedBy(m).
		Named(q.Name()).
		WatchesRawSource(source.Channel(q.source, handler.TypedFuncs[*corev1.Pod, reconcile.Request]{
			GenericFunc: func(_ context.Context, e event.TypedGenericEvent[*corev1.Pod], queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				queue.Add(reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(e.Object),
				})
			},
		})).
		WithOptions(controller.Options{
			RateLimiter: workqueue.NewTypedMaxOfRateLimiter[reconcile.Request](
				workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](evictionQueueBaseDelay, evictionQueueMaxDelay),
				// qps scales linearly with concurrentReconciles, bucket size is 10 * qps
				&workqueue.TypedBucketRateLimiter[reconcile.Request]{Limiter: rate.NewLimiter(rate.Limit(qps), bucketSize)},
			),
			MaxConcurrentReconciles: maxConcurrentReconciles,
		}).
		Complete(reconcile.AsReconciler(m.GetClient(), q))
}

// Add enqueues pods for drain. The queue decides per reconcile whether to
// evict (respecting PDB) or delete by the deadline based on whether the pod's grace
// period would extend past nodeTerminationTime; pass nil to disable the
// delete-by-deadline path entirely. Re-adding a pod keeps the earlier of the
// existing and new deadlines — a later Add can tighten the deadline but never
// push it out or clear it, so an in-flight delete by the deadline cannot be downgraded.
func (q *Queue) Add(nodeTerminationTime *time.Time, pods ...*corev1.Pod) {
	q.add(queueItem{deadline: nodeTerminationTime}, pods...)
}

type queueItem struct {
	deadline *time.Time
	// fenced marks a pod enqueued only by fenced drains, which already chose it for their fence, so the queue doesn't
	// recheck its tolerations.
	fenced bool
}

func (q *Queue) add(item queueItem, pods ...*corev1.Pod) {
	q.Lock()
	defer q.Unlock()

	for _, pod := range pods {
		qk := NewQueueKey(pod)
		existing, enqueued := q.items[qk]
		q.items[qk] = merge(existing, enqueued, item)
		if !enqueued {
			q.source <- event.TypedGenericEvent[*corev1.Pod]{Object: pod}
		}
	}
}

// merge combines a pod's queued item with a new one, keeping the earlier deadline. A pod stays fenced only while
// every drain that enqueued it is fenced, so an unfenced drain's evictability check still applies.
func merge(existing queueItem, enqueued bool, item queueItem) queueItem {
	if !enqueued {
		return item
	}
	return queueItem{deadline: earlier(existing.deadline, item.deadline), fenced: existing.fenced && item.fenced}
}

// earlier returns the earlier of a and b, treating nil as "no deadline" (+∞).
// Returns nil only when both are nil.
func earlier(a, b *time.Time) *time.Time {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if a.Before(*b) {
		return a
	}
	return b
}

func (q *Queue) Has(pod *corev1.Pod) bool {
	q.Lock()
	defer q.Unlock()

	_, ok := q.items[NewQueueKey(pod)]
	return ok
}

func (q *Queue) Reconcile(ctx context.Context, pod *corev1.Pod) (reconcile.Result, error) {
	ctx = injection.WithControllerName(ctx, q.Name())

	q.Lock()
	item, ok := q.items[NewQueueKey(pod)]
	q.Unlock()
	if !ok {
		//This is a different pod than the one the queue, we should exit without evicting
		//This race happens when a pod is replaced with one that has the same namespace and name
		//but a different UID after the original pod is added to the queue but before the
		//controller can reconcile on it
		return reconcile.Result{}, nil
	}

	if NeedsDeleteByDeadline(pod, item.deadline, q.clock) {
		return q.deleteByDeadline(ctx, pod, item.deadline)
	}
	// Pod is terminal (Failed/Succeeded) or terminating so drop the queue entry.
	// Reconcile won't fire again once the pod is gone, so this is our only chance to clean up.
	if !podutils.IsActive(pod) {
		q.complete(pod)
		return reconcile.Result{}, nil
	}
	// Active but not evictable (do-not-disrupt). Stay enqueued under the queue's exponential backoff.
	// The next reconcile picks the right path when the
	// annotation clears or the deadline crosses NeedsDeleteByDeadline's threshold. A fenced drain already chose which
	// pods to enqueue, so their tolerations aren't rechecked.
	if item.fenced {
		if podutils.IsDoNotDisruptActive(pod, q.clock, q.recorder) {
			return reconcile.Result{Requeue: true}, nil
		}
	} else if !podutils.IsEvictable(pod, q.clock, q.recorder) {
		return reconcile.Result{Requeue: true}, nil
	}
	return q.evict(ctx, pod)
}

// NeedsDeleteByDeadline reports whether the pod should be deleted now rather than evicted: its
// grace period would (or already does) extend past nodeTerminationTime if
// allowed to run on its own. Shared between Drain (which enqueues past-deadline
// pods across all tiers immediately), Queue.Reconcile (which re-evaluates on
// every reconcile, so a pod stuck on a PDB upgrades to deleteByDeadline naturally
// once the deadline passes), and provisioning's blocked-reboot check.
func NeedsDeleteByDeadline(pod *corev1.Pod, nodeTerminationTime *time.Time, clk clock.Clock) bool {
	if nodeTerminationTime == nil {
		return false
	}
	if podutils.IsTerminating(pod) {
		return podutils.IsPodEligibleForForcedEviction(pod, nodeTerminationTime)
	}
	if pod.Spec.TerminationGracePeriodSeconds == nil {
		return false
	}
	deleteTime := nodeTerminationTime.Add(time.Duration(*pod.Spec.TerminationGracePeriodSeconds) * time.Second * -1)
	return clk.Now().After(deleteTime)
}

// evict removes a pod via the Kubernetes eviction subresource, respecting PDBs.
func (q *Queue) evict(ctx context.Context, pod *corev1.Pod) (reconcile.Result, error) {
	if err := q.kubeClient.SubResource("eviction").Create(ctx,
		pod,
		&policyv1.Eviction{
			DeleteOptions: &metav1.DeleteOptions{
				Preconditions: &metav1.Preconditions{
					UID: new(pod.UID),
				},
			},
		}); err != nil {
		var apiStatus apierrors.APIStatus
		var message string
		if errors.As(err, &apiStatus) {
			code := apiStatus.Status().Code
			message = apiStatus.Status().Message
			PodsEvictionRequestsTotal.Inc(map[string]string{CodeLabel: fmt.Sprint(code)})
		}
		// status codes for the eviction API are defined here:
		// https://kubernetes.io/docs/concepts/scheduling-eviction/api-eviction/#how-api-initiated-eviction-works
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			// 404 - The pod no longer exists
			// https://github.com/kubernetes/kubernetes/blob/ad19beaa83363de89a7772f4d5af393b85ce5e61/pkg/registry/core/pod/storage/eviction.go#L160
			// 409 - The pod exists, but it is not the same pod that we initiated the eviction on
			// https://github.com/kubernetes/kubernetes/blob/ad19beaa83363de89a7772f4d5af393b85ce5e61/pkg/registry/core/pod/storage/eviction.go#L318
			q.complete(pod)
			return reconcile.Result{}, nil
		}
		// The pod exists and is the same pod, we need to continue
		// 429 - PDB violation
		// Regardless of whether the PDBs allow disruptions, Kubernetes doesn't support multiple PDBs on a single pod:
		// https://github.com/kubernetes/kubernetes/blob/84cacae7046df93c1f6f8ea97c912d948e1ad06a/pkg/registry/core/pod/storage/eviction.go#L226
		if apierrors.IsTooManyRequests(err) || message == multiplePodDisruptionBudgetsError {
			node, err2 := podutils.NodeForPod(ctx, q.kubeClient, pod)
			if err2 != nil {
				// If the pod has no node, we should exit without evicting
				if apierrors.IsNotFound(err2) {
					return reconcile.Result{}, nil
				}
				return reconcile.Result{}, err2
			}
			errorMessage := lo.Ternary(message == multiplePodDisruptionBudgetsError, "eviction does not support multiple PDBs", "evicting pod violates a PDB")
			q.recorder.Publish(terminatorevents.NodeFailedToDrain(node, serrors.Wrap(errors.New(errorMessage), "Pod", klog.KRef(pod.Namespace, pod.Name))))
			return reconcile.Result{Requeue: true}, nil
		}
		// Its not a PDB, we should requeue
		return reconcile.Result{}, err
	}
	PodsEvictionRequestsTotal.Inc(map[string]string{CodeLabel: "200"})
	reason := evictionReason(ctx, pod, q.kubeClient)
	q.recorder.Publish(terminatorevents.EvictPod(pod, reason))
	PodsDrainedTotal.Inc(map[string]string{metrics.ReasonLabel: reason})
	q.complete(pod)
	return reconcile.Result{}, nil
}

// deleteByDeadline removes a pod via kubeClient.Delete with a grace period clamped
// to the node's remaining terminationGracePeriod. PDBs and the
// do-not-disrupt annotation are bypassed: the node is being forcefully
// terminated and the pod's full grace period would otherwise extend past it.
func (q *Queue) deleteByDeadline(ctx context.Context, pod *corev1.Pod, nodeTerminationTime *time.Time) (reconcile.Result, error) {
	// Clamp the grace period to the node's remaining terminationGracePeriod, with a minimum of 1s
	// to prevent a force-deletion from etcd (gracePeriodSeconds=0), which would violate at-most-one
	// pod semantics. The node's terminationGracePeriod may already have elapsed by the time we reconcile.
	gracePeriodSeconds := new(max(int64(lo.FromPtr(nodeTerminationTime).Sub(q.clock.Now()).Seconds()), 1))
	q.recorder.Publish(terminatorevents.DisruptPodDelete(pod, gracePeriodSeconds, nodeTerminationTime))
	if err := q.kubeClient.Delete(ctx, pod, &client.DeleteOptions{
		GracePeriodSeconds: gracePeriodSeconds,
		Preconditions: &metav1.Preconditions{
			UID: new(pod.UID),
		},
	}); err != nil {
		if apierrors.IsNotFound(err) {
			q.complete(pod)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("deleting pod by deadline, %w", err)
	}
	log.FromContext(ctx).WithValues(
		"namespace", pod.Namespace,
		"name", pod.Name,
		"pod.terminationGracePeriodSeconds", lo.FromPtr(pod.Spec.TerminationGracePeriodSeconds),
		"delete.gracePeriodSeconds", lo.FromPtr(gracePeriodSeconds),
		"nodeclaim.terminationTime", lo.FromPtr(nodeTerminationTime),
	).V(1).Info("deleting pod")
	PodsDrainedTotal.Inc(map[string]string{metrics.ReasonLabel: evictionReason(ctx, pod, q.kubeClient)})
	q.complete(pod)
	return reconcile.Result{}, nil
}

// Remove drops pods from the queue. A drain that still wants a pod re-adds it with its own deadline.
func (q *Queue) Remove(pods ...*corev1.Pod) {
	q.Lock()
	defer q.Unlock()
	for _, pod := range pods {
		delete(q.items, NewQueueKey(pod))
	}
}

// complete removes the pod from the queue.
func (q *Queue) complete(pod *corev1.Pod) {
	q.Lock()
	defer q.Unlock()
	delete(q.items, NewQueueKey(pod))
}

func evictionReason(ctx context.Context, pod *corev1.Pod, kubeClient client.Client) string {
	node, err := podutils.NodeForPod(ctx, kubeClient, pod)
	if err != nil {
		log.FromContext(ctx).V(1).Error(err, "pod has no node, failed looking up pod eviction reason")
		return ""
	}
	nodeClaim, err := nodeutils.NodeClaimForNode(ctx, kubeClient, node)
	if err != nil {
		log.FromContext(ctx).V(1).Error(err, "node has no nodeclaim, failed looking up pod eviction reason")
		return ""
	}
	if cond := nodeClaim.StatusConditions().Get(v1.ConditionTypeDisruptionReason); cond.IsTrue() {
		return cond.Reason
	}
	return ForcefulTerminationReason
}
