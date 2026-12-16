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

// Package starvation_test runs every Karpenter controller in a real controller-runtime manager, on the real clock,
// against an envtest API server. It checks that a static NodePool that can never launch does not stop the provisioning
// of every other NodePool. Nothing is reconciled by hand: the test only writes NodePools and pods, as a user would.
package starvation_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"sigs.k8s.io/karpenter/pkg/apis"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeoverlay"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/state/prediction"
	"sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

const (
	// podInterval is the time between two pending pods. The provisioner is triggered for a provisionable pod when it
	// appears and every 10s after that, and it batches for 1s, so a healthy Karpenter creates the NodeClaim on the first
	// attempt, about a second after the pod appears. While the static NodePool retries, an attempt that finds one of its
	// NodeClaims between creation and the failed launch is skipped, and the pod waits for its next trigger. So the test
	// asserts that every pod gets its NodeClaim within the window it watches, which leaves each pod at least 5 attempts.
	podInterval = 3 * time.Second
	// gateSampleInterval is how often the test checks whether cluster state is synced
	gateSampleInterval = 5 * time.Millisecond
	// maxUnsyncedShare is the largest share of those checks that may find cluster state unsynced while the static
	// NodePool fails every launch. Measured on a 16 CPU machine: 99.7% when cluster state waits on NodeClaims that are
	// deleted before launch, 5% when it does not.
	maxUnsyncedShare = 0.5
	// Timings measured from Karpenter's log on a cluster that hit this, with the AWS provider. They matter: against an
	// API server on the same machine every write returns in about 2ms and the NodePool's two NodeClaims fail and
	// disappear at the same instant. The retry loop then stops within a minute or two: after a NodeClaim is deleted, the
	// static provisioning controller can read cluster state before the state controller has removed the NodeClaim from
	// it, see the NodePool at its size and create no replacement. On that cluster the loop ran for two hours.
	//
	// An API write took about 5ms there ("provisioning nodeclaims" to "created nodeclaim"), so every request of
	// Karpenter's client waits this long before it is sent.
	apiLatencyMin = 2 * time.Millisecond
	apiLatencyMax = 5 * time.Millisecond
	// "failed launching nodeclaim" came 17ms (p10), 20ms (p50) and 28ms (p90) after "created nodeclaim" (551
	// NodeClaims). That span holds one API write, and the rest is the launch call, which takes this long to fail.
	launchFailureLatencyMin = 10 * time.Millisecond
	launchFailureLatencyMax = 22 * time.Millisecond
	// karpenterCPUs is the CPU count of the node that ran Karpenter on the cluster the timings come from
	karpenterCPUs = 2

	staticNodePoolName = "static-reserved"
)

// The autoscaled NodePools. Each gets one pending pod.
var dynamicNodePoolNames = []string{"gpu-a", "gpu-b", "gpu-c"}

// starvationWindow is how long the test watches the pending pods while the static NodePool keeps failing: 60s, or
// STARVATION_WINDOW for a longer run.
func starvationWindow() time.Duration {
	if v := os.Getenv("STARVATION_WINDOW"); v != "" {
		return lo.Must(time.ParseDuration(v))
	}
	return 60 * time.Second
}

// capacityConstrainedCloudProvider is the fake cloud provider, except that while noCapacity is set every launch for the
// static NodePool fails with an insufficient capacity error, which is what a NodePool on a capacity reservation with no
// instances gets.
type capacityConstrainedCloudProvider struct {
	*fake.CloudProvider

	mu         sync.Mutex
	noCapacity bool
	launches   map[string]int
}

func (c *capacityConstrainedCloudProvider) Create(ctx context.Context, nodeClaim *v1.NodeClaim) (*v1.NodeClaim, error) {
	nodePoolName := nodeClaim.Labels[v1.NodePoolLabelKey]
	c.mu.Lock()
	c.launches[nodePoolName]++
	fail := c.noCapacity && nodePoolName == staticNodePoolName
	c.mu.Unlock()
	if fail {
		time.Sleep(launchFailureLatencyMin + rand.N(launchFailureLatencyMax-launchFailureLatencyMin)) //nolint:gosec
		return nil, cloudprovider.NewInsufficientCapacityError(errors.New("all requested instance types were unavailable during launch"))
	}
	return c.CloudProvider.Create(ctx, nodeClaim)
}

// apiLatency delays every request by the time a request to a remote API server takes
type apiLatency struct{ http.RoundTripper }

func (a apiLatency) RoundTrip(req *http.Request) (*http.Response, error) {
	time.Sleep(apiLatencyMin + rand.N(apiLatencyMax-apiLatencyMin)) //nolint:gosec
	return a.RoundTripper.RoundTrip(req)
}

func (c *capacityConstrainedCloudProvider) Launches(nodePoolName string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.launches[nodePoolName]
}

func (c *capacityConstrainedCloudProvider) SetNoCapacity(noCapacity bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.noCapacity = noCapacity
}

var (
	ctx           context.Context
	env           *test.Environment
	cluster       *state.Cluster
	cloudProvider *capacityConstrainedCloudProvider
	stopManager   context.CancelFunc
	managerDone   chan struct{}
)

func TestStaticStarvation(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controllers/Static/Starvation")
}

var _ = BeforeSuite(func() {
	// The cluster the timings come from ran Karpenter with a CPU request of 1 on a 2 vCPU node. On 16 CPUs the static
	// NodePool's retry loop stopped within half a minute in two runs of three (see the timings above for how it stops).
	previous := runtime.GOMAXPROCS(karpenterCPUs)
	DeferCleanup(func() { runtime.GOMAXPROCS(previous) })

	env = test.NewEnvironment(test.WithCRDs(apis.CRDs...), test.WithCRDs(v1alpha1.CRDs...))

	// Karpenter's log goes to the file named by STARVATION_LOG, when set, so a run can be compared with a real cluster's log
	logger := logr.Discard()
	if path := os.Getenv("STARVATION_LOG"); path != "" {
		f := lo.Must(os.Create(path))
		DeferCleanup(f.Close)
		logger = zap.New(zap.WriteTo(f), zap.UseDevMode(false), zap.Level(zapcore.Level(-1)),
			func(o *zap.Options) { o.TimeEncoder = zapcore.RFC3339NanoTimeEncoder })
	}
	log.SetLogger(logger)

	// The same cluster's settings: Karpenter's defaults, a CPU request of 1 and the staticCapacity feature gate
	opts := test.Options(test.OptionsFields{
		CPURequests:  new(int64(1000)),
		FeatureGates: test.FeatureGates{StaticCapacity: new(true)},
	})
	ctx = options.ToContext(log.IntoContext(context.Background(), logger), opts)

	config := rest.CopyConfig(env.Config)
	config.Wrap(func(rt http.RoundTripper) http.RoundTripper { return apiLatency{rt} })
	mgr := lo.Must(controllerruntime.NewManager(config, controllerruntime.Options{
		Scheme:                 scheme.Scheme,
		Logger:                 logger,
		LeaderElection:         false,
		Metrics:                server.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		BaseContext:            func() context.Context { return ctx },
		Controller:             ctrlconfig.Controller{SkipNameValidation: new(true)},
	}))
	setupIndexers(mgr)

	cloudProvider = &capacityConstrainedCloudProvider{
		CloudProvider: fake.NewCloudProvider(),
		launches:      map[string]int{},
	}
	clk := clock.RealClock{}
	cluster = state.NewCluster(clk, mgr.GetClient(), cloudProvider)
	// The same controller set the Karpenter binary registers (see kwok/main.go)
	for _, c := range controllers.NewControllers(
		ctx, mgr, clk, mgr.GetClient(),
		events.NewRecorder(mgr.GetEventRecorderFor("karpenter")), //nolint:staticcheck // SA1019: mirrors the operator
		cloudProvider, cloudProvider, cluster,
		nodeoverlay.NewInstanceTypeStore(), prediction.NewStore(mgr.GetClient()),
	) {
		Expect(c.Register(ctx, mgr)).To(Succeed())
	}

	var mgrCtx context.Context
	mgrCtx, stopManager = context.WithCancel(ctx)
	managerDone = make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(managerDone)
		Expect(mgr.Start(mgrCtx)).To(Succeed())
	}()
	Expect(mgr.GetCache().WaitForCacheSync(mgrCtx)).To(BeTrue())
})

var _ = AfterSuite(func() {
	stopManager()
	Eventually(managerDone, 30*time.Second).Should(BeClosed())
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = Describe("Static NodePool that can't launch", func() {
	var nodeClass *v1alpha1.TestNodeClass
	var staticNodePool *v1.NodePool
	var dynamicNodePools []*v1.NodePool
	var pods []*corev1.Pod

	BeforeEach(func() {
		nodeClass = test.NodeClass(v1alpha1.TestNodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
		// A static NodePool of 2 nodes that Karpenter never disrupts. A real one would also require an instance type
		// and the reserved capacity type, which the fake cloud provider does not have.
		staticNodePool = test.StaticNodePool(v1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: staticNodePoolName},
			Spec: v1.NodePoolSpec{
				Replicas: new(int64(2)),
				Limits:   v1.Limits(corev1.ResourceList{resources.Node: resource.MustParse("2")}),
				Disruption: v1.Disruption{
					ConsolidateAfter: v1.MustParseNillableDuration("0s"),
					Budgets:          []v1.Budget{{Nodes: "0"}},
				},
				Template: v1.NodeClaimTemplate{
					ObjectMeta: v1.ObjectMeta{Labels: map[string]string{"example.com/pool": "static-reserved"}},
					Spec: v1.NodeClaimTemplateSpec{
						ExpireAfter: v1.MustParseNillableDuration("Never"),
						Taints: []corev1.Taint{
							{Key: "nvidia.com/gpu", Value: "true", Effect: corev1.TaintEffectNoSchedule},
							{Key: "example.com/pool", Value: "static-reserved", Effect: corev1.TaintEffectNoSchedule},
						},
					},
				},
			},
		})
		// The autoscaled GPU NodePools, far under their limits, and one pending pod for each
		dynamicNodePools, pods = nil, nil
		for _, name := range dynamicNodePoolNames {
			dynamicNodePools = append(dynamicNodePools, test.NodePool(v1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: v1.NodePoolSpec{
					Disruption: v1.Disruption{
						ConsolidationPolicy: v1.ConsolidationPolicyWhenEmpty,
						ConsolidateAfter:    v1.MustParseNillableDuration("2m"),
					},
				},
			}))
			pods = append(pods, test.UnschedulablePod(test.PodOptions{
				NodeSelector: map[string]string{v1.NodePoolLabelKey: name},
			}))
		}
	})

	AfterEach(func() {
		// Stop the static NodePool from replacing its NodeClaims, then remove every NodeClaim: envtest runs no garbage
		// collector that would do it after the NodePools are gone.
		for _, pod := range pods {
			Expect(client.IgnoreNotFound(env.Client.Delete(ctx, pod))).To(Succeed())
		}
		scaleStaticNodePool(staticNodePool, 0)
		Eventually(func(g Gomega) {
			nodeClaims := &v1.NodeClaimList{}
			g.Expect(env.Client.List(ctx, nodeClaims)).To(Succeed())
			for i := range nodeClaims.Items {
				g.Expect(client.IgnoreNotFound(env.Client.Delete(ctx, &nodeClaims.Items[i]))).To(Succeed())
			}
			g.Expect(nodeClaims.Items).To(BeEmpty())
		}, time.Minute, 500*time.Millisecond).Should(Succeed())
		for _, obj := range append(lo.Map(dynamicNodePools, func(np *v1.NodePool, _ int) client.Object { return np }), staticNodePool, nodeClass) {
			Expect(client.IgnoreNotFound(env.Client.Delete(ctx, obj))).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(env.Client.Get(ctx, client.ObjectKeyFromObject(obj), obj))
			}, time.Minute, 100*time.Millisecond).Should(BeTrue())
		}
	})

	// provisioned returns the autoscaled NodePools that have a NodeClaim
	provisioned := func() sets.Set[string] {
		GinkgoHelper()
		nodeClaims := &v1.NodeClaimList{}
		Expect(env.Client.List(ctx, nodeClaims)).To(Succeed())
		names := sets.New[string]()
		for i := range nodeClaims.Items {
			if name := nodeClaims.Items[i].Labels[v1.NodePoolLabelKey]; name != staticNodePoolName {
				names.Insert(name)
			}
		}
		return names
	}

	// submitAndWatch creates one pending pod per autoscaled NodePool, a pod every interval, and watches for the window.
	// It returns how long each pod waited for its NodeClaim. A pod that got none in the window is missing.
	submitAndWatch := func(interval, window time.Duration) map[string]time.Duration {
		GinkgoHelper()
		start := time.Now()
		submitted := map[string]time.Time{}
		waited := map[string]time.Duration{}
		for time.Since(start) < window && len(waited) < len(pods) {
			if len(submitted) < len(pods) && time.Since(start) >= time.Duration(len(submitted))*interval {
				applyWithStatus(pods[len(submitted)])
				submitted[dynamicNodePoolNames[len(submitted)]] = time.Now()
			}
			for name := range provisioned() {
				if _, ok := waited[name]; !ok {
					waited[name] = time.Since(submitted[name])
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
		Expect(submitted).To(HaveLen(len(pods)), "the window is too short to submit every pod")
		return waited
	}

	report := func(waited map[string]time.Duration, window time.Duration) {
		GinkgoHelper()
		for _, name := range dynamicNodePoolNames {
			if d, ok := waited[name]; ok {
				AddReportEntry(fmt.Sprintf("pending pod for %s got its NodeClaim after", name), d.Round(100*time.Millisecond).String())
			} else {
				AddReportEntry(fmt.Sprintf("pending pod for %s", name), fmt.Sprintf("no NodeClaim in the %s window", window))
			}
		}
	}

	// Control: the same objects, with capacity for the static NodePool. It shows that this harness provisions.
	It("provisions for the other NodePools while a static NodePool launches normally", func() {
		cloudProvider.SetNoCapacity(false)
		applyWithStatus(nodeClass, staticNodePool)
		for _, np := range dynamicNodePools {
			applyWithStatus(np)
		}
		launchesAtStart := cloudProvider.Launches(staticNodePoolName)
		Eventually(func() int { return cloudProvider.Launches(staticNodePoolName) - launchesAtStart }, 30*time.Second).Should(Equal(2))

		window := 30 * time.Second
		waited := submitAndWatch(podInterval, window)
		report(waited, window)
		for _, name := range dynamicNodePoolNames {
			Expect(waited).To(HaveKey(name), "the pending pod for %s got no NodeClaim within %s", name, window)
		}
	})

	It("provisions for the other NodePools while a static NodePool fails every launch with insufficient capacity", func() {
		cloudProvider.SetNoCapacity(true)
		applyWithStatus(nodeClass, staticNodePool)
		for _, np := range dynamicNodePools {
			applyWithStatus(np)
		}
		// Wait until the static NodePool has failed its first launches, so the retry loop is running
		launchesAtStart := cloudProvider.Launches(staticNodePoolName)
		Eventually(func() int { return cloudProvider.Launches(staticNodePoolName) - launchesAtStart }, 30*time.Second).Should(BeNumerically(">=", 2))

		// Sample what the provisioner checks before it schedules: whether cluster state is synced. The provisioner skips
		// an attempt that finds it unsynced.
		var samples, unsynced int
		stopSampling := make(chan struct{})
		samplingDone := make(chan struct{})
		go func() {
			defer close(samplingDone)
			ticker := time.NewTicker(gateSampleInterval)
			defer ticker.Stop()
			for {
				select {
				case <-stopSampling:
					return
				case <-ticker.C:
					samples++
					if !cluster.Synced(ctx) {
						unsynced++
					}
				}
			}
		}()

		start := time.Now()
		launchesAtStart = cloudProvider.Launches(staticNodePoolName)
		window := starvationWindow()
		waited := submitAndWatch(podInterval, window)
		close(stopSampling)
		<-samplingDone
		watched := time.Since(start).Round(time.Second)
		failedLaunches := cloudProvider.Launches(staticNodePoolName) - launchesAtStart
		unsyncedShare := float64(unsynced) / float64(max(samples, 1))
		AddReportEntry("static NodePool failed launches while watching",
			fmt.Sprintf("%d in %s (%.2f/s)", failedLaunches, watched, float64(failedLaunches)/watched.Seconds()))
		AddReportEntry("cluster state unsynced, share of samples",
			fmt.Sprintf("%d of %d (%.1f%%)", unsynced, samples, 100*unsyncedShare))
		report(waited, window)

		if len(waited) < len(pods) {
			// The workaround: `kubectl scale nodepool static-reserved --replicas=0`
			scaled := time.Now()
			scaleStaticNodePool(staticNodePool, 0)
			Eventually(provisioned, 30*time.Second, 100*time.Millisecond).Should(HaveLen(len(pods)),
				"every pending pod should get its NodeClaim once the static NodePool stops retrying")
			AddReportEntry("after scaling the static NodePool to 0, every pending pod had its NodeClaim after",
				time.Since(scaled).Round(100*time.Millisecond).String())
		}

		Expect(unsyncedShare).To(BeNumerically("<", maxUnsyncedShare),
			"cluster state was unsynced in %d of %d samples while the static NodePool failed %d launches in %s",
			unsynced, samples, failedLaunches, watched)
		for _, name := range dynamicNodePoolNames {
			Expect(waited).To(HaveKey(name), "the pending pod for %s got no NodeClaim within %s", name, window)
		}
	})
})

// scaleStaticNodePool sets spec.replicas, as `kubectl scale nodepool` does
func scaleStaticNodePool(nodePool *v1.NodePool, replicas int64) {
	GinkgoHelper()
	current := &v1.NodePool{}
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(nodePool), current); err != nil {
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		return
	}
	stored := current.DeepCopy()
	current.Spec.Replicas = new(replicas)
	Expect(env.Client.Patch(ctx, current, client.MergeFrom(stored))).To(Succeed())
}

// applyWithStatus creates the objects and then writes the status of the NodeClass and the pod, which is where the
// fixtures keep the conditions that make a NodeClass ready and a pod unschedulable. A NodePool's status is left to
// Karpenter's own controllers.
func applyWithStatus(objects ...client.Object) {
	GinkgoHelper()
	for _, obj := range objects {
		withStatus := obj.DeepCopyObject().(client.Object)
		Expect(env.Client.Create(ctx, obj)).To(Succeed())
		if _, ok := obj.(*v1.NodePool); ok {
			continue
		}
		withStatus.SetResourceVersion(obj.GetResourceVersion())
		Expect(env.Client.Status().Update(ctx, withStatus)).To(Succeed())
	}
}

// setupIndexers registers the field indexes that operator.NewOperator registers on the manager's cache
func setupIndexers(mgr manager.Manager) {
	indexer := mgr.GetFieldIndexer()
	lo.Must0(indexer.IndexField(ctx, &corev1.Pod{}, "spec.nodeName", func(o client.Object) []string {
		return []string{o.(*corev1.Pod).Spec.NodeName}
	}))
	lo.Must0(indexer.IndexField(ctx, &corev1.Node{}, "spec.providerID", func(o client.Object) []string {
		return []string{o.(*corev1.Node).Spec.ProviderID}
	}))
	lo.Must0(indexer.IndexField(ctx, &storagev1.VolumeAttachment{}, "spec.nodeName", func(o client.Object) []string {
		return []string{o.(*storagev1.VolumeAttachment).Spec.NodeName}
	}))
	lo.Must0(indexer.IndexField(ctx, &v1.NodeClaim{}, "status.providerID", func(o client.Object) []string {
		return []string{o.(*v1.NodeClaim).Status.ProviderID}
	}))
	lo.Must0(indexer.IndexField(ctx, &v1.NodeClaim{}, "spec.nodeClassRef.group", func(o client.Object) []string {
		return []string{o.(*v1.NodeClaim).Spec.NodeClassRef.Group}
	}))
	lo.Must0(indexer.IndexField(ctx, &v1.NodeClaim{}, "spec.nodeClassRef.kind", func(o client.Object) []string {
		return []string{o.(*v1.NodeClaim).Spec.NodeClassRef.Kind}
	}))
	lo.Must0(indexer.IndexField(ctx, &v1.NodeClaim{}, "spec.nodeClassRef.name", func(o client.Object) []string {
		return []string{o.(*v1.NodeClaim).Spec.NodeClassRef.Name}
	}))
	lo.Must0(indexer.IndexField(ctx, &v1.NodePool{}, "spec.template.spec.nodeClassRef.group", func(o client.Object) []string {
		return []string{o.(*v1.NodePool).Spec.Template.Spec.NodeClassRef.Group}
	}))
	lo.Must0(indexer.IndexField(ctx, &v1.NodePool{}, "spec.template.spec.nodeClassRef.kind", func(o client.Object) []string {
		return []string{o.(*v1.NodePool).Spec.Template.Spec.NodeClassRef.Kind}
	}))
	lo.Must0(indexer.IndexField(ctx, &v1.NodePool{}, "spec.template.spec.nodeClassRef.name", func(o client.Object) []string {
		return []string{o.(*v1.NodePool).Spec.Template.Spec.NodeClassRef.Name}
	}))
}
