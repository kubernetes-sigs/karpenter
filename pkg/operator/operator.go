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

package operator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"time"

	"github.com/awslabs/operatorpkg/controller"
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/awslabs/operatorpkg/option"
	"github.com/awslabs/operatorpkg/serrors"
	"github.com/go-logr/zapr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/samber/lo"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	clientmetrics "k8s.io/client-go/tools/metrics"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeoverlay"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	"sigs.k8s.io/karpenter/pkg/operator/logging"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/state/prediction"
	"sigs.k8s.io/karpenter/pkg/utils/env"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

var AppName = "karpenter"

// build_info metric dimensions. These describe the build the running binary was
// produced from.
var (
	buildVersion   = opmetrics.Label{Name: "version", Help: "The Karpenter version the binary was built from."}
	buildGoVersion = opmetrics.Label{Name: "goversion", Help: "The Go version the binary was compiled with."}
	buildGoArch    = opmetrics.Label{Name: "goarch", Help: "The target architecture the binary was compiled for."}
	buildCommit    = opmetrics.Label{Name: "commit", Help: "The git commit the binary was built from."}
)

var (
	BuildInfo = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Name:      "build_info",
			Help:      "A metric with a constant '1' value labeled by version from which karpenter was built.",
		},
		[]opmetrics.Label{buildVersion, buildGoVersion, buildGoArch, buildCommit},
		opmetrics.GA,
	)
)

// client-go request dimensions. These match the dimensions operatorpkg's
// LatencyAdapter emits, derived from the request's URL template.
var (
	clientVerb        = opmetrics.Label{Name: "verb", Help: "The action of the Kubernetes API request, e.g. `GET`, `LIST`, `CREATE`, `UPDATE`."}
	clientGroup       = opmetrics.Label{Name: "group", Help: "The API group of the request's target resource."}
	clientVersion     = opmetrics.Label{Name: "version", Help: "The API version of the request's target resource."}
	clientKind        = opmetrics.Label{Name: "kind", Help: "The kind of the request's target resource."}
	clientSubresource = opmetrics.Label{Name: "subresource", Help: "The subresource of the request, if any."}
)

var (
	ClientRateLimiterDuration = opmetrics.NewPrometheusHistogram(
		crmetrics.Registry,
		prometheus.HistogramOpts{
			Name:    "client_go_rate_limiter_duration_seconds",
			Help:    "Time spent waiting on the client-side rate limiter before sending a Kubernetes API request. Broken down by verb, group, version, kind, and subresource.",
			Buckets: []float64{0.005, 0.025, 0.1, 0.25, 0.5, 1.0, 2.0, 4.0, 8.0, 15.0, 30.0, 60.0},
		},
		[]opmetrics.Label{clientVerb, clientGroup, clientVersion, clientKind, clientSubresource},
		opmetrics.Alpha,
	)
)

// Version is the karpenter app version injected during compilation
// when using the Makefile
var Version = "unspecified"

func init() {
	opmetrics.RegisterClientMetrics(crmetrics.Registry)
	clientmetrics.RateLimiterLatency = &opmetrics.LatencyAdapter{Metric: ClientRateLimiterDuration}

	BuildInfo.Set(1, map[string]string{
		"version":   Version,
		"goversion": runtime.Version(),
		"goarch":    runtime.GOARCH,
		"commit":    env.GetRevision(),
	})
}

type Operator struct {
	manager.Manager

	KubernetesInterface kubernetes.Interface
	EventRecorder       events.Recorder
	Clock               clock.Clock
	InstanceTypeStore   *nodeoverlay.InstanceTypeStore
	PredictionStore     *prediction.Store
}

type Options struct {
	LeaderElectionLabels map[string]string
	LeaderElectionConfig *rest.Config // Optional separate config for leader election
}

// Adds LeaderElectionLabels to the underlying manager's LeaderElectionOptions
func WithLeaderElectionLabels(labels map[string]string) option.Function[Options] {
	return func(opts *Options) {
		opts.LeaderElectionLabels = labels
	}
}

// Adds LeaderElectionConfig to the underlying manager's LeaderElectionOptions allowing for custom client config
func WithLeaderElectionConfig(config *rest.Config) option.Function[Options] {
	return func(opts *Options) {
		opts.LeaderElectionConfig = config
	}
}

// ConfigurePodOverheadAccounting sets the process-wide pod overhead accounting mode the resource helpers use from the
// PodOverheadDoubleCounting feature gate in ctx and the cluster's Kubernetes version, which may be nil when the gate is
// disabled. TEMPORARY: see pkg/utils/resources/overhead_compat.go (kubernetes/kubernetes#143257).
func ConfigurePodOverheadAccounting(ctx context.Context, serverVersion *version.Info) {
	enabled := options.FromContext(ctx).FeatureGates.PodOverheadDoubleCounting
	mode, err := resources.PodOverheadAccountingFor(enabled, serverVersion)
	resources.SetPodOverheadAccounting(mode)
	if !enabled {
		return
	}
	v := lo.FromPtr(serverVersion)
	logger := log.FromContext(ctx).WithValues("feature-gate", options.PodOverheadDoubleCountingFeatureGate.Name,
		"kubernetes-version", v.GitVersion, "major", v.Major, "minor", v.Minor, "mode", mode.String())
	switch {
	case err != nil:
		logger.Error(err, "failed to detect the Kubernetes version, counting pod overhead once")
	case mode == resources.PodOverheadAccountingStandard:
		logger.Info("feature gate has no effect on this Kubernetes version, counting pod overhead once")
	default:
		logger.Info("counting pod overhead the way affected kube-scheduler and kubelet versions do (kubernetes/kubernetes#143257), restart Karpenter after a control plane minor version upgrade")
	}
}

// NewOperator instantiates a controller manager or panics
func NewOperator(o ...option.Function[Options]) (context.Context, *Operator) {
	opts := option.Resolve(o...)

	// Root Context, canceled on SIGTERM/SIGINT so the manager stops and releases the leader lease
	ctx := ctrl.SetupSignalHandler()

	// Options
	ctx = injection.WithOptionsOrDie(ctx, options.Injectables...)

	// Make the Karpenter binary aware of the container memory limit
	// https://pkg.go.dev/runtime/debug#SetMemoryLimit
	if options.FromContext(ctx).MemoryLimit > 0 {
		newLimit := int64(float64(options.FromContext(ctx).MemoryLimit) * 0.9)
		debug.SetMemoryLimit(newLimit)
	}

	// Logging
	logger := serrors.NewLogger(zapr.NewLogger(logging.NewLogger(ctx, "controller")))
	log.SetLogger(logger)
	klog.SetLogger(logger)

	// Client Config
	config := ctrl.GetConfigOrDie()
	// Copy the leader config for lower QPS/Burst
	// We changed this from explicitly setting the RateLimiter on the config and not creating
	// a separate leaderConfig ourselves because this caused a subtle bug when copying the leaderConfig
	// for the leader election client. The leaderConfig would use the same RateLimiter, so client-side rate
	// limiting on the regular config would also cause client-side rate limiting on the leader election client,
	// often leading to leader loss during large scale-ups or periods of high churn
	leaderConfig := rest.CopyConfig(config)

	if opts.LeaderElectionConfig != nil {
		leaderConfig = opts.LeaderElectionConfig
	}

	config.QPS = float32(options.FromContext(ctx).KubeClientQPS)
	config.Burst = options.FromContext(ctx).KubeClientBurst
	config.UserAgent = fmt.Sprintf("%s/%s", AppName, Version)

	// Client
	kubernetesInterface := kubernetes.NewForConfigOrDie(config)

	log.FromContext(ctx).WithValues("version", Version).V(1).Info("discovered karpenter version")

	if err := validateDRASupport(ctx, kubernetesInterface.Discovery()); err != nil {
		log.FromContext(ctx).Error(err, "unsupported configuration")
		os.Exit(1)
	}

	logSchedulerConfig(ctx)

	// TEMPORARY: kubernetes/kubernetes#143257, see pkg/utils/resources/overhead_compat.go
	var serverVersion *version.Info
	if options.FromContext(ctx).FeatureGates.PodOverheadDoubleCounting {
		v, err := kubernetesInterface.Discovery().ServerVersion()
		if err != nil {
			log.FromContext(ctx).Error(err, "failed to get the Kubernetes version required by the PodOverheadDoubleCounting feature gate")
			os.Exit(1)
		}
		serverVersion = v
	}
	ConfigurePodOverheadAccounting(ctx, serverVersion)

	// Manager
	mgrOpts := ctrl.Options{
		Logger:                        logging.IgnoreDebugEvents(logger),
		LeaderElection:                !options.FromContext(ctx).DisableLeaderElection,
		LeaderElectionID:              options.FromContext(ctx).LeaderElectionName,
		LeaderElectionNamespace:       options.FromContext(ctx).LeaderElectionNamespace,
		LeaderElectionResourceLock:    resourcelock.LeasesResourceLock,
		LeaderElectionReleaseOnCancel: true,
		GracefulShutdownTimeout:       new(15 * time.Second), // under the default 30s pod grace period, so the lease is released even if a runnable is slow to stop
		LeaderElectionConfig:          leaderConfig,
		LeaderElectionLabels:          opts.LeaderElectionLabels,
		Metrics: server.Options{
			BindAddress: fmt.Sprintf(":%d", options.FromContext(ctx).MetricsPort),
		},
		HealthProbeBindAddress: fmt.Sprintf(":%d", options.FromContext(ctx).HealthProbePort),
		BaseContext: func() context.Context {
			ctx := log.IntoContext(context.Background(), logger)
			ctx = injection.WithOptionsOrDie(ctx, options.Injectables...)
			return ctx
		},
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				&coordinationv1.Lease{}: {
					Field: fields.SelectorFromSet(fields.Set{"metadata.namespace": "kube-node-lease"}),
				},
				// Services are only read for their spec.selector (to deduce default topology spread selectors), so
				// drop managedFields before they're stored. This is roughly a quarter to a third of each cached Service.
				&corev1.Service{}: {
					Transform: cache.TransformStripManagedFields(),
				},
			},
		},
		Controller: ctrlconfig.Controller{
			// EnableWarmup allows controllers to start their sources (watches/informers) before leader election
			// is won. This pre-populates caches and improves leader failover time. Only effective when leader
			// election is enabled, so we only set it when both conditions are true.
			EnableWarmup: new(!options.FromContext(ctx).DisableLeaderElection && !options.FromContext(ctx).DisableControllerWarmup),
		},
	}
	if options.FromContext(ctx).EnableProfiling {
		// TODO @joinnis: Investigate the mgrOpts.PprofBindAddress that would allow native support for pprof
		// On initial look, it seems like this native pprof doesn't support some of the routes that we have here
		// like "/debug/pprof/heap" or "/debug/pprof/block"
		mgrOpts.Metrics.ExtraHandlers = lo.Assign(mgrOpts.Metrics.ExtraHandlers, map[string]http.Handler{
			"/debug/pprof/":             http.HandlerFunc(pprof.Index),
			"/debug/pprof/cmdline":      http.HandlerFunc(pprof.Cmdline),
			"/debug/pprof/profile":      http.HandlerFunc(pprof.Profile),
			"/debug/pprof/symbol":       http.HandlerFunc(pprof.Symbol),
			"/debug/pprof/trace":        http.HandlerFunc(pprof.Trace),
			"/debug/pprof/allocs":       pprof.Handler("allocs"),
			"/debug/pprof/heap":         pprof.Handler("heap"),
			"/debug/pprof/block":        pprof.Handler("block"),
			"/debug/pprof/goroutine":    pprof.Handler("goroutine"),
			"/debug/pprof/threadcreate": pprof.Handler("threadcreate"),
		})
	}
	mgr, err := ctrl.NewManager(config, mgrOpts)
	mgr = lo.Must(mgr, err, "failed to setup manager")

	setupIndexers(ctx, mgr)

	lo.Must0(mgr.AddReadyzCheck("manager", func(req *http.Request) error {
		return lo.Ternary(mgr.GetCache().WaitForCacheSync(req.Context()), nil, fmt.Errorf("failed to sync caches"))
	}))
	lo.Must0(mgr.AddReadyzCheck("crd", func(_ *http.Request) error {
		objects := []client.Object{&v1.NodePool{}, &v1.NodeClaim{}}
		for _, obj := range objects {
			gvk, err := apiutil.GVKForObject(obj, scheme.Scheme)
			if err != nil {
				return err
			}
			if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
				return err
			}
		}
		return nil
	}))
	lo.Must0(mgr.AddHealthzCheck("healthz", healthz.Ping))
	lo.Must0(mgr.AddReadyzCheck("readyz", healthz.Ping))
	instanceTypeStore := nodeoverlay.NewInstanceTypeStore()
	predictionStore := prediction.NewStore(mgr.GetClient())

	return ctx, &Operator{
		Manager:             mgr,
		KubernetesInterface: kubernetesInterface,
		EventRecorder:       events.NewRecorder(mgr.GetEventRecorderFor(AppName)), //nolint:staticcheck // SA1019: will be replaced by mgr.GetEventRecorder once events.Recorder is updated
		Clock:               clock.RealClock{},
		InstanceTypeStore:   instanceTypeStore,
		PredictionStore:     predictionStore,
	}
}

// validateDRASupport returns an error when DRA is enabled but the API server doesn't serve resource.k8s.io/v1.
func validateDRASupport(ctx context.Context, dc discovery.DiscoveryInterface) error {
	if options.FromContext(ctx).IgnoreDRARequests {
		return nil
	}
	gv := resourcev1.SchemeGroupVersion.String()
	if _, err := dc.ServerResourcesForGroupVersion(gv); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("--ignore-dra-requests=false (IGNORE_DRA_REQUESTS) requires the %s API, which is served by Kubernetes 1.34+, upgrade the cluster or set it to true", gv)
		}
		return fmt.Errorf("checking for the %s API required by --ignore-dra-requests=false (IGNORE_DRA_REQUESTS), %w", gv, err)
	}
	return nil
}

func (o *Operator) WithControllers(ctx context.Context, controllers ...controller.Controller) *Operator {
	for _, c := range controllers {
		lo.Must0(c.Register(ctx, o.Manager))
	}
	return o
}

func (o *Operator) Start(ctx context.Context) {
	wg := &sync.WaitGroup{}
	wg.Go(func() {
		lo.Must0(o.Manager.Start(ctx))
	})
	wg.Wait()
}

// logSchedulerConfig logs the kube-scheduler behavior that scheduler-config makes Karpenter mirror during scheduling
func logSchedulerConfig(ctx context.Context) {
	cfg := options.FromContext(ctx).SchedulerConfig
	if cfg == nil {
		return
	}
	if cfg.PodTopologySpread != nil && len(cfg.PodTopologySpread.DefaultConstraints) != 0 {
		log.FromContext(ctx).WithValues("default-topology-spread-constraints", cfg.PodTopologySpread.DefaultConstraints).Info("scheduler-config is set: applying these default topology spread constraints during scheduling to pods that declare none of their own")
	}
	if cfg.NodeResourcesFit != nil && cfg.NodeResourcesFit.ScoringStrategy != nil {
		log.FromContext(ctx).WithValues("scoring-strategy", cfg.NodeResourcesFit.ScoringStrategy).Info("scheduler-config is set: ordering existing nodes during scheduling by this node resources fit scoring strategy")
	}
}

func setupIndexers(ctx context.Context, mgr manager.Manager) {
	lo.Must0(mgr.GetFieldIndexer().IndexField(ctx, &corev1.Pod{}, "spec.nodeName", func(o client.Object) []string {
		return []string{o.(*corev1.Pod).Spec.NodeName}
	}), "failed to setup pod indexer")
	lo.Must0(mgr.GetFieldIndexer().IndexField(ctx, &corev1.Node{}, "spec.providerID", func(o client.Object) []string {
		return []string{o.(*corev1.Node).Spec.ProviderID}
	}), "failed to setup node provider id indexer")
	lo.Must0(mgr.GetFieldIndexer().IndexField(ctx, &storagev1.VolumeAttachment{}, "spec.nodeName", func(o client.Object) []string {
		return []string{o.(*storagev1.VolumeAttachment).Spec.NodeName}
	}), "failed to setup volumeattachment indexer")

	// If the CRD does not exist, we should fail open when setting up indexers. This ensures controllers that aren't reliant on those CRDs may continue to function
	handleCRDIndexerError := func(err error, msg string) {
		noKindMatchError := &meta.NoKindMatchError{}
		if errors.As(err, &noKindMatchError) {
			log.FromContext(ctx).Error(err, msg)
		} else if err != nil {
			// lo.Must0 also does a panic
			panic(fmt.Sprintf("%s, %s", err, msg))
		}
	}
	handleCRDIndexerError(mgr.GetFieldIndexer().IndexField(ctx, &v1.NodeClaim{}, "status.providerID", func(o client.Object) []string {
		return []string{o.(*v1.NodeClaim).Status.ProviderID}
	}), "failed to setup nodeclaim provider id indexer")
	handleCRDIndexerError(mgr.GetFieldIndexer().IndexField(ctx, &v1.NodeClaim{}, "spec.nodeClassRef.group", func(o client.Object) []string {
		return []string{o.(*v1.NodeClaim).Spec.NodeClassRef.Group}
	}), "failed to setup nodeclaim nodeclassref apiversion indexer")
	handleCRDIndexerError(mgr.GetFieldIndexer().IndexField(ctx, &v1.NodeClaim{}, "spec.nodeClassRef.kind", func(o client.Object) []string {
		return []string{o.(*v1.NodeClaim).Spec.NodeClassRef.Kind}
	}), "failed to setup nodeclaim nodeclassref kind indexer")
	handleCRDIndexerError(mgr.GetFieldIndexer().IndexField(ctx, &v1.NodeClaim{}, "spec.nodeClassRef.name", func(o client.Object) []string {
		return []string{o.(*v1.NodeClaim).Spec.NodeClassRef.Name}
	}), "failed to setup nodeclaim nodeclassref name indexer")

	handleCRDIndexerError(mgr.GetFieldIndexer().IndexField(ctx, &v1.NodePool{}, "spec.template.spec.nodeClassRef.group", func(o client.Object) []string {
		return []string{o.(*v1.NodePool).Spec.Template.Spec.NodeClassRef.Group}
	}), "failed to setup nodepool nodeclassref apiversion indexer")
	handleCRDIndexerError(mgr.GetFieldIndexer().IndexField(ctx, &v1.NodePool{}, "spec.template.spec.nodeClassRef.kind", func(o client.Object) []string {
		return []string{o.(*v1.NodePool).Spec.Template.Spec.NodeClassRef.Kind}
	}), "failed to setup nodepool nodeclassref kind indexer")
	handleCRDIndexerError(mgr.GetFieldIndexer().IndexField(ctx, &v1.NodePool{}, "spec.template.spec.nodeClassRef.name", func(o client.Object) []string {
		return []string{o.(*v1.NodePool).Spec.Template.Spec.NodeClassRef.Name}
	}), "failed to setup nodepool nodeclassref name indexer")
}
