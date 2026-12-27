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

package options

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/awslabs/operatorpkg/docs"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	cliflag "k8s.io/component-base/cli/flag"
	"sigs.k8s.io/yaml"

	"sigs.k8s.io/karpenter/pkg/utils/env"
)

type PreferencePolicy string

const (
	PreferencePolicyIgnore  PreferencePolicy = "Ignore"
	PreferencePolicyRespect PreferencePolicy = "Respect"
)

type MinValuesPolicy string

const (
	MinValuesPolicyStrict     MinValuesPolicy = "Strict"
	MinValuesPolicyBestEffort MinValuesPolicy = "BestEffort"
)

var (
	validLogLevels          = []string{"", "debug", "info", "error"}
	validPreferencePolicies = []PreferencePolicy{PreferencePolicyIgnore, PreferencePolicyRespect}

	Injectables = []Injectable{&Options{}}
)

type optionsKey struct{}

type FeatureGates struct {
	inputStr string

	NodeRepair                bool
	ReservedCapacity          bool
	SpotToSpotConsolidation   bool
	NodeOverlay               bool
	StaticCapacity            bool
	CapacityBuffer            bool
	TerminateFirstDrift       bool
	TerminateFirstRepair      bool
	PodDeletionCostManagement bool
	PredictionEnabled         bool
	NodePoolDriftBackoff      bool
	InPlaceDrift              bool
	PodOverheadDoubleCounting bool
}

// FeatureGate is the source-of-truth description of a feature gate. Declaring gates as FeatureGates keeps each gate's
// name, default, and stage in one place, and lets a docs generator render a feature gate reference from them.
type FeatureGate struct {
	// Name is the gate's name in --feature-gates, e.g. "NodeRepair".
	Name string
	// Default is whether the gate is enabled when it isn't set.
	Default bool
	// Stage is the stability of the gated feature.
	Stage docs.Stage
	// Help is human-readable documentation for the gate: what enabling it does.
	Help string
}

var (
	NodeRepairFeatureGate = FeatureGate{
		Name:    "NodeRepair",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Enables node repair. Karpenter replaces nodes with an unhealthy condition matching one of the cloud " +
			"provider's repair policies, subject to disruption budgets.",
	}
	ReservedCapacityFeatureGate = FeatureGate{
		Name:    "ReservedCapacity",
		Default: true,
		Stage:   docs.Beta,
		Help: "Enables capacity reservations. Karpenter can launch nodes into reserved capacity, and prefers it " +
			"over on-demand and spot capacity.",
	}
	SpotToSpotConsolidationFeatureGate = FeatureGate{
		Name:    "SpotToSpotConsolidation",
		Default: false,
		Stage:   docs.Alpha,
		Help:    "Enables spot-to-spot consolidation. Karpenter can replace spot nodes with cheaper spot nodes.",
	}
	NodeOverlayFeatureGate = FeatureGate{
		Name:    "NodeOverlay",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Enables the NodeOverlay API. Karpenter applies NodeOverlay price and capacity adjustments to " +
			"instance types when scheduling.",
	}
	StaticCapacityFeatureGate = FeatureGate{
		Name:    "StaticCapacity",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Enables static NodePools. Karpenter keeps NodePools that set spec.replicas at that number of nodes, " +
			"regardless of pod demand.",
	}
	CapacityBufferFeatureGate = FeatureGate{
		Name:    "CapacityBuffer",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Enables the CapacityBuffer API (autoscaling.x-k8s.io). Karpenter provisions and keeps the spare " +
			"capacity CapacityBuffers describe.",
	}
	TerminateFirstDriftFeatureGate = FeatureGate{
		Name:    "TerminateFirstDrift",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Karpenter terminates a drifted node before its replacement is ready when it can't launch the " +
			"replacement first, e.g. for a full capacity reservation or a static NodePool at its node limit.",
	}
	TerminateFirstRepairFeatureGate = FeatureGate{
		Name:    "TerminateFirstRepair",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Karpenter terminates an unhealthy node before its replacement is ready when it can't launch the " +
			"replacement first. Requires NodeRepair.",
	}
	PodDeletionCostManagementFeatureGate = FeatureGate{
		Name:    "PodDeletionCostManagement",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Karpenter sets controller.kubernetes.io/pod-deletion-cost on pods so ReplicaSet scale-down prefers " +
			"nodes it plans to consolidate, and stops reading that annotation as a disruption cost.",
	}
	PredictionEnabledFeatureGate = FeatureGate{
		Name:    "PredictionEnabled",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Karpenter sizes nodes during provisioning and disruption using the post-recreation resource requests " +
			"predicted by a registered prediction source, and waits for that source to hydrate before scheduling. " +
			"Requires a registered prediction source.",
	}
	NodePoolDriftBackoffFeatureGate = FeatureGate{
		Name:    "NodePoolDriftBackoff",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Karpenter backs off drift disruption for a NodePool after its drift replacements fail, so a NodePool " +
			"that can't launch replacements doesn't keep cycling drifted nodes.",
	}
	InPlaceDriftFeatureGate = FeatureGate{
		Name:    "InPlaceDrift",
		Default: false,
		Stage:   docs.Alpha,
		Help: "Karpenter asks the cloud provider at commit time whether drift can be resolved in place, and reboots " +
			"the node instead of replacing it when the provider says so. Has no effect unless the cloud provider " +
			"resolves drift in place.",
	}
	// PodOverheadDoubleCountingFeatureGate is TEMPORARY: see pkg/utils/resources/overhead_compat.go.
	PodOverheadDoubleCountingFeatureGate = FeatureGate{
		Name:    "PodOverheadDoubleCounting",
		Default: false,
		Stage:   docs.Alpha,
		Help: "TEMPORARY workaround for kubernetes/kubernetes#143257. Karpenter counts RuntimeClass pod overhead " +
			"the way affected kube-scheduler and kubelet versions do, based on the cluster's Kubernetes version: on " +
			"1.36, overhead for pod-level cpu, memory and hugepages requests is counted twice; on 1.37, all overhead " +
			"is counted twice; on other versions, the gate has no effect. Only enable it on 1.36/1.37 releases " +
			"without kubernetes/kubernetes#144295: it also adds the duplicated overhead to node pod requests " +
			"(consolidation, metrics) and overprovisions nodes on releases that include the fix. The version is read from the " +
			"API server once at startup, so restart Karpenter after a control plane minor version upgrade; nodes " +
			"running an older kubelet than the API server are counted with the API server's rule. This gate is a " +
			"short-term workaround and will be removed in an upcoming Karpenter release.",
	}
)

// KarpenterFeatureGates are the feature gates Karpenter supports, in the order --feature-gates lists them.
var KarpenterFeatureGates = []FeatureGate{
	NodeRepairFeatureGate,
	ReservedCapacityFeatureGate,
	SpotToSpotConsolidationFeatureGate,
	NodeOverlayFeatureGate,
	StaticCapacityFeatureGate,
	CapacityBufferFeatureGate,
	TerminateFirstDriftFeatureGate,
	TerminateFirstRepairFeatureGate,
	PodDeletionCostManagementFeatureGate,
	PredictionEnabledFeatureGate,
	NodePoolDriftBackoffFeatureGate,
	InPlaceDriftFeatureGate,
	PodOverheadDoubleCountingFeatureGate,
}

// Options contains all CLI flags / env vars for karpenter-core. It adheres to the options.Injectable interface.
type Options struct {
	ServiceName                      string
	MetricsPort                      int
	HealthProbePort                  int
	KubeClientQPS                    int
	KubeClientBurst                  int
	EnableProfiling                  bool
	DisableControllerWarmup          bool
	DisableLeaderElection            bool
	DisableClusterStateObservability bool
	LeaderElectionName               string
	LeaderElectionNamespace          string
	MemoryLimit                      int64
	CPURequests                      int64
	LogLevel                         string
	LogOutputPaths                   string
	LogErrorOutputPaths              string
	BatchMaxDuration                 time.Duration
	BatchIdleDuration                time.Duration
	preferencePolicyRaw              string
	PreferencePolicy                 PreferencePolicy
	minValuesPolicyRaw               string
	MinValuesPolicy                  MinValuesPolicy
	IgnoreDRARequests                bool // NOTE: This flag will be removed once formal DRA support is GA in Karpenter.
	LegacyNodeRepair                 bool // NOTE: This flag is planned for deprecation along with the legacy node repair controller.
	FeatureGates                     FeatureGates
	schedulerConfigRaw               string
	SchedulerConfig                  *SchedulerConfiguration
}

type FlagSet struct {
	*flag.FlagSet
}

// BoolVarWithEnv defines a bool flag with a specified name, default value, usage string, and fallback environment
// variable.
func (fs *FlagSet) BoolVarWithEnv(p *bool, name string, envVar string, val bool, usage string) {
	*p = env.WithDefaultBool(envVar, val)
	fs.BoolFunc(name, usage, func(val string) error {
		if val != "true" && val != "false" {
			return fmt.Errorf("%q is not a valid value, must be true or false", val)
		}
		*p = (val) == "true"
		return nil
	})
}

func (o *Options) AddFlags(fs *FlagSet) {
	fs.StringVar(&o.ServiceName, "karpenter-service", env.WithDefaultString("KARPENTER_SERVICE", ""), "The Karpenter Service name for the dynamic webhook certificate")
	fs.IntVar(&o.MetricsPort, "metrics-port", env.WithDefaultInt("METRICS_PORT", 8080), "The port the metric endpoint binds to for operating metrics about the controller itself")
	fs.IntVar(&o.HealthProbePort, "health-probe-port", env.WithDefaultInt("HEALTH_PROBE_PORT", 8081), "The port the health probe endpoint binds to for reporting controller health")
	fs.IntVar(&o.KubeClientQPS, "kube-client-qps", env.WithDefaultInt("KUBE_CLIENT_QPS", 200), "The smoothed rate of qps to kube-apiserver")
	fs.IntVar(&o.KubeClientBurst, "kube-client-burst", env.WithDefaultInt("KUBE_CLIENT_BURST", 300), "The maximum allowed burst of queries to the kube-apiserver")
	fs.BoolVarWithEnv(&o.EnableProfiling, "enable-profiling", "ENABLE_PROFILING", false, "Enable the profiling on the metric endpoint")
	fs.BoolVarWithEnv(&o.DisableControllerWarmup, "disable-controller-warmup", "DISABLE_CONTROLLER_WARMUP", true, "Disable controller warmup which starts controller sources before leader election is won. Controller warmup pre-populates caches and improves leader failover time.")
	fs.BoolVarWithEnv(&o.DisableLeaderElection, "disable-leader-election", "DISABLE_LEADER_ELECTION", false, "Disable the leader election client before executing the main loop. Disable when running replicated components for high availability is not desired.")
	fs.BoolVarWithEnv(&o.DisableClusterStateObservability, "disable-cluster-state-observability", "DISABLE_CLUSTER_STATE_OBSERVABILITY", false, "Disable cluster state metrics and events")
	fs.StringVar(&o.LeaderElectionName, "leader-election-name", env.WithDefaultString("LEADER_ELECTION_NAME", "karpenter-leader-election"), "Leader election name to create and monitor the lease if running outside the cluster")
	fs.StringVar(&o.LeaderElectionNamespace, "leader-election-namespace", env.WithDefaultString("LEADER_ELECTION_NAMESPACE", ""), "Leader election namespace to create and monitor the lease if running outside the cluster")
	fs.Int64Var(&o.MemoryLimit, "memory-limit", env.WithDefaultInt64("MEMORY_LIMIT", -1), "Memory limit on the container running the controller. The GC soft memory limit is set to 90% of this value.")
	fs.Int64Var(&o.CPURequests, "cpu-requests", env.WithDefaultInt64("CPU_REQUESTS", 1000), "CPU requests in millicores on the container running the controller.")
	fs.StringVar(&o.LogLevel, "log-level", env.WithDefaultString("LOG_LEVEL", "info"), "Log verbosity level. Can be one of 'debug', 'info', or 'error'")
	fs.StringVar(&o.LogOutputPaths, "log-output-paths", env.WithDefaultString("LOG_OUTPUT_PATHS", "stdout"), "Optional comma separated paths for directing log output")
	fs.StringVar(&o.LogErrorOutputPaths, "log-error-output-paths", env.WithDefaultString("LOG_ERROR_OUTPUT_PATHS", "stderr"), "Optional comma separated paths for logging error output")
	fs.DurationVar(&o.BatchMaxDuration, "batch-max-duration", env.WithDefaultDuration("BATCH_MAX_DURATION", 10*time.Second), "The maximum length of a batch window. The longer this is, the more pods we can consider for provisioning at one time which usually results in fewer but larger nodes.")
	fs.DurationVar(&o.BatchIdleDuration, "batch-idle-duration", env.WithDefaultDuration("BATCH_IDLE_DURATION", time.Second), "The maximum amount of time with no new pending pods that if exceeded ends the current batching window. If pods arrive faster than this time, the batching window will be extended up to the maxDuration. If they arrive slower, the pods will be batched separately.")
	fs.StringVar(&o.preferencePolicyRaw, "preference-policy", env.WithDefaultString("PREFERENCE_POLICY", string(PreferencePolicyRespect)), "How the Karpenter scheduler should treat preferences. Preferences include preferredDuringSchedulingIgnoreDuringExecution node and pod affinities/anti-affinities and ScheduleAnyways topologySpreadConstraints. Can be one of 'Ignore' and 'Respect'")
	fs.StringVar(&o.minValuesPolicyRaw, "min-values-policy", env.WithDefaultString("MIN_VALUES_POLICY", string(MinValuesPolicyStrict)), "Min values policy for scheduling. Options include 'Strict' for existing behavior where min values are strictly enforced or 'BestEffort' where Karpenter relaxes min values when it isn't satisfied.")
	fs.BoolVarWithEnv(&o.IgnoreDRARequests, "ignore-dra-requests", "IGNORE_DRA_REQUESTS", true, "When set, Karpenter will ignore pods' DRA requests during scheduling simulations. NOTE: This flag will be removed once formal DRA support is GA in Karpenter.")
	fs.BoolVarWithEnv(&o.LegacyNodeRepair, "legacy-node-repair", "LEGACY_NODE_REPAIR", false, "When set with the NodeRepair feature gate, Karpenter runs the legacy node repair controller instead of node repair as a disruption method. The legacy controller only replaces nodes: it does not support terminate-first repair, reboot, repair policy priority or termination grace periods, or the karpenter.sh/do-not-repair annotation. NOTE: The legacy node repair controller is planned for deprecation. If you use it because the new one does not work for you, please open an issue with your use case or problem.")
	fs.StringVar(&o.FeatureGates.inputStr, "feature-gates", env.WithDefaultString("FEATURE_GATES", featureGatesDefault()), featureGatesHelp())
	fs.StringVar(&o.schedulerConfigRaw, "scheduler-config", env.WithDefaultString("SCHEDULER_CONFIG", ""), "A YAML/JSON document configuring the parts of the cluster's kube-scheduler behavior that Karpenter must mirror during scheduling simulation: podTopologySpread.defaultConstraints and nodeResourcesFit.scoringStrategy. Empty means no scheduler-config overrides.")
}

func (o *Options) Parse(fs *FlagSet, args ...string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		return fmt.Errorf("parsing flags, %w", err)
	}
	if !lo.Contains(validLogLevels, o.LogLevel) {
		return fmt.Errorf("validating cli flags / env vars, invalid LOG_LEVEL %q", o.LogLevel)
	}
	if !lo.Contains(validPreferencePolicies, PreferencePolicy(o.preferencePolicyRaw)) {
		return fmt.Errorf("validating cli flags / env vars, invalid PREFERENCE_POLICY %q", o.preferencePolicyRaw)
	}
	if !lo.Contains([]MinValuesPolicy{MinValuesPolicyStrict, MinValuesPolicyBestEffort}, MinValuesPolicy(o.minValuesPolicyRaw)) {
		return fmt.Errorf("validating cli flags / env vars, invalid MIN_VALUES_POLICY %q", o.minValuesPolicyRaw)
	}
	if o.CPURequests <= 0 {
		o.CPURequests = 1000
	}
	gates, err := ParseFeatureGates(o.FeatureGates.inputStr)
	if err != nil {
		return fmt.Errorf("parsing feature gates, %w", err)
	}
	o.FeatureGates = gates
	schedulerConfig, err := ParseSchedulerConfiguration(o.schedulerConfigRaw)
	if err != nil {
		return fmt.Errorf("parsing scheduler config, %w", err)
	}
	o.SchedulerConfig = schedulerConfig
	o.PreferencePolicy = PreferencePolicy(o.preferencePolicyRaw)
	o.MinValuesPolicy = MinValuesPolicy(o.minValuesPolicyRaw)
	return nil
}

func (o *Options) ToContext(ctx context.Context) context.Context {
	return ToContext(ctx, o)
}

func DefaultFeatureGates() FeatureGates {
	return FeatureGates{
		NodeRepair:                NodeRepairFeatureGate.Default,
		ReservedCapacity:          ReservedCapacityFeatureGate.Default,
		SpotToSpotConsolidation:   SpotToSpotConsolidationFeatureGate.Default,
		NodeOverlay:               NodeOverlayFeatureGate.Default,
		StaticCapacity:            StaticCapacityFeatureGate.Default,
		CapacityBuffer:            CapacityBufferFeatureGate.Default,
		TerminateFirstDrift:       TerminateFirstDriftFeatureGate.Default,
		TerminateFirstRepair:      TerminateFirstRepairFeatureGate.Default,
		PodDeletionCostManagement: PodDeletionCostManagementFeatureGate.Default,
		PredictionEnabled:         PredictionEnabledFeatureGate.Default,
		NodePoolDriftBackoff:      NodePoolDriftBackoffFeatureGate.Default,
		InPlaceDrift:              InPlaceDriftFeatureGate.Default,
		PodOverheadDoubleCounting: PodOverheadDoubleCountingFeatureGate.Default,
	}
}

func ParseFeatureGates(gateStr string) (FeatureGates, error) {
	gateMap := map[string]bool{}
	gates := DefaultFeatureGates()

	// Parses feature gates with the upstream mechanism. This is meant to be used with flag directly but this enables
	// simple merging with environment vars.
	if err := cliflag.NewMapStringBool(&gateMap).Set(gateStr); err != nil {
		return gates, err
	}
	for name, gate := range map[string]*bool{
		NodeRepairFeatureGate.Name:                &gates.NodeRepair,
		SpotToSpotConsolidationFeatureGate.Name:   &gates.SpotToSpotConsolidation,
		ReservedCapacityFeatureGate.Name:          &gates.ReservedCapacity,
		NodeOverlayFeatureGate.Name:               &gates.NodeOverlay,
		StaticCapacityFeatureGate.Name:            &gates.StaticCapacity,
		CapacityBufferFeatureGate.Name:            &gates.CapacityBuffer,
		TerminateFirstDriftFeatureGate.Name:       &gates.TerminateFirstDrift,
		TerminateFirstRepairFeatureGate.Name:      &gates.TerminateFirstRepair,
		PodDeletionCostManagementFeatureGate.Name: &gates.PodDeletionCostManagement,
		PredictionEnabledFeatureGate.Name:         &gates.PredictionEnabled,
		NodePoolDriftBackoffFeatureGate.Name:      &gates.NodePoolDriftBackoff,
		InPlaceDriftFeatureGate.Name:              &gates.InPlaceDrift,
		PodOverheadDoubleCountingFeatureGate.Name: &gates.PodOverheadDoubleCounting,
	} {
		if val, ok := gateMap[name]; ok {
			*gate = val
		}
	}

	return gates, nil
}

// SchedulerConfiguration is a Karpenter-owned configuration type that mirrors the parts of the cluster's
// kube-scheduler behavior that Karpenter must reflect during its scheduling simulation. It is supplied to the
// controller via the --scheduler-config flag / SCHEDULER_CONFIG env var as a YAML/JSON document. It is intentionally
// structured so future scheduler-mirroring settings can be added as additional fields without a new flag or env var.
//
// The type mirrors the shape of the relevant kube-scheduler fields so values are near-copy-paste, but it is not the
// upstream KubeSchedulerConfiguration schema; Karpenter takes no dependency on that versioned API.
type SchedulerConfiguration struct {
	PodTopologySpread *PodTopologySpreadConfig `json:"podTopologySpread,omitempty"`
	NodeResourcesFit  *NodeResourcesFitConfig  `json:"nodeResourcesFit,omitempty"`
}

// NodeResourcesFitConfig mirrors the relevant fields of kube-scheduler's NodeResourcesFit plugin args.
type NodeResourcesFitConfig struct {
	// ScoringStrategy mirrors kube-scheduler's NodeResourcesFit `scoringStrategy`. During scheduling simulation,
	// existing nodes are tried in the order this strategy ranks them, so that Karpenter predicts the node kube-scheduler
	// would bind each pod to. When unset, existing nodes are tried in name order.
	ScoringStrategy *ScoringStrategy `json:"scoringStrategy,omitempty"`
}

type ScoringStrategyType string

const (
	LeastAllocated ScoringStrategyType = "LeastAllocated"
	MostAllocated  ScoringStrategyType = "MostAllocated"
)

// ScoringStrategy mirrors kube-scheduler's ScoringStrategy. RequestedToCapacityRatio is not supported.
type ScoringStrategy struct {
	Type ScoringStrategyType `json:"type"`
	// Resources are the resources scored and their weights. As in kube-scheduler, an empty list means cpu and memory
	// with a weight of 1 each, and a weight of 0 means 1.
	Resources []ResourceSpec `json:"resources,omitempty"`
}

// ResourceSpec mirrors kube-scheduler's ResourceSpec.
type ResourceSpec struct {
	Name   string `json:"name"`
	Weight int64  `json:"weight,omitempty"`
}

// DefaultScoringResources mirrors the resources kube-scheduler scores when a scoring strategy lists none.
var DefaultScoringResources = []ResourceSpec{{Name: string(corev1.ResourceCPU), Weight: 1}, {Name: string(corev1.ResourceMemory), Weight: 1}}

// PodTopologySpreadConfig mirrors the relevant fields of kube-scheduler's PodTopologySpread plugin args.
type PodTopologySpreadConfig struct {
	// DefaultConstraints mirrors kube-scheduler's PodTopologySpread plugin `defaultConstraints`. During scheduling
	// simulation these are applied to any pod that declares no topologySpreadConstraints of its own.
	//
	// As upstream requires, a constraint here must not carry a labelSelector: kube-scheduler deduces the selector for
	// each pod from the Services and the ReplicationController / ReplicaSet / StatefulSet that select it, and Karpenter
	// deduces the same selector so that it counts the same pods.
	DefaultConstraints []corev1.TopologySpreadConstraint `json:"defaultConstraints,omitempty"`
}

// ParseSchedulerConfiguration decodes and validates the raw --scheduler-config value. An empty value is valid and
// returns a nil configuration, meaning "no overrides" (behavior is exactly today's). Unknown fields and malformed
// documents produce an error so misconfiguration fails fast at operator startup rather than at scheduling time.
func ParseSchedulerConfiguration(raw string) (*SchedulerConfiguration, error) {
	if raw == "" {
		return nil, nil
	}
	config := &SchedulerConfiguration{}
	if err := yaml.UnmarshalStrict([]byte(raw), config); err != nil {
		return nil, fmt.Errorf("decoding scheduler config, %w", err)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	config.setDefaults()
	return config, nil
}

// setDefaults mirrors kube-scheduler's SetDefaults_NodeResourcesFitArgs for an explicitly configured scoring strategy.
func (c *SchedulerConfiguration) setDefaults() {
	if c.NodeResourcesFit == nil || c.NodeResourcesFit.ScoringStrategy == nil {
		return
	}
	strategy := c.NodeResourcesFit.ScoringStrategy
	if len(strategy.Resources) == 0 {
		strategy.Resources = append([]ResourceSpec{}, DefaultScoringResources...)
	}
	for i := range strategy.Resources {
		if strategy.Resources[i].Weight == 0 {
			strategy.Resources[i].Weight = 1
		}
	}
}

// Validate mirrors kube-scheduler's ValidatePodTopologySpreadArgs and ValidateNodeResourcesFitArgs so that a config
// accepted here is one kube-scheduler would also accept, and vice versa.
func (c *SchedulerConfiguration) Validate() error {
	if err := c.NodeResourcesFit.validate(); err != nil {
		return err
	}
	if c.PodTopologySpread == nil {
		return nil
	}
	constraints := c.PodTopologySpread.DefaultConstraints
	for i := range constraints {
		if err := validateDefaultConstraint(constraints[i]); err != nil {
			return fmt.Errorf("validating scheduler config, podTopologySpread.defaultConstraints[%d]%w", i, err)
		}
		// Mirrors upstream's validateConstraintNotRepeat.
		for j := range constraints[:i] {
			if constraints[i].TopologyKey == constraints[j].TopologyKey && constraints[i].WhenUnsatisfiable == constraints[j].WhenUnsatisfiable {
				return fmt.Errorf("validating scheduler config, podTopologySpread.defaultConstraints[%d] is a duplicate of [%d], {%v, %v}",
					i, j, constraints[i].TopologyKey, constraints[i].WhenUnsatisfiable)
			}
		}
	}
	return nil
}

// validate mirrors the scoringStrategy part of kube-scheduler's ValidateNodeResourcesFitArgs. Weights are checked
// before defaulting, so 0 is accepted here and defaulted to 1, as kube-scheduler does.
func (c *NodeResourcesFitConfig) validate() error {
	if c == nil || c.ScoringStrategy == nil {
		return nil
	}
	strategy := c.ScoringStrategy
	if strategy.Type != LeastAllocated && strategy.Type != MostAllocated {
		return fmt.Errorf("validating scheduler config, nodeResourcesFit.scoringStrategy.type %q must be one of %q or %q", strategy.Type, LeastAllocated, MostAllocated)
	}
	for i, r := range strategy.Resources {
		if r.Weight < 0 || r.Weight > 100 {
			return fmt.Errorf("validating scheduler config, nodeResourcesFit.scoringStrategy.resources[%d].weight of %s not in valid range [0, 100]", i, r.Name)
		}
	}
	return nil
}

// validateDefaultConstraint validates a single default constraint. The returned error is a fragment appended to the
// field path of the constraint being validated, so it begins with the offending field rather than a capital letter.
func validateDefaultConstraint(tsc corev1.TopologySpreadConstraint) error {
	if tsc.MaxSkew <= 0 {
		return fmt.Errorf(".maxSkew must be greater than 0")
	}
	if tsc.TopologyKey == "" {
		return fmt.Errorf(".topologyKey must be set")
	}
	if errs := validation.IsQualifiedName(tsc.TopologyKey); len(errs) != 0 {
		return fmt.Errorf(".topologyKey %q is not a valid label name, %s", tsc.TopologyKey, strings.Join(errs, ", "))
	}
	if tsc.WhenUnsatisfiable != corev1.DoNotSchedule && tsc.WhenUnsatisfiable != corev1.ScheduleAnyway {
		return fmt.Errorf(".whenUnsatisfiable %q must be one of %q or %q", tsc.WhenUnsatisfiable, corev1.DoNotSchedule, corev1.ScheduleAnyway)
	}
	// Upstream forbids a selector here because it deduces one per pod, and so does Karpenter. Accepting one would
	// silently diverge: a static selector matches an unrelated set of pods in every other workload.
	if tsc.LabelSelector != nil {
		return fmt.Errorf(".labelSelector must not be set, as selectors are deduced for each pod")
	}
	// matchLabelKeys is inert upstream: the plugin merges it into the selector and then overwrites that selector
	// with the per-pod deduced one. Rejecting it avoids implying Karpenter honors a key kube-scheduler ignores.
	if len(tsc.MatchLabelKeys) != 0 {
		return fmt.Errorf(".matchLabelKeys must not be set, as it has no effect on default constraints")
	}
	return nil
}

func ToContext(ctx context.Context, opts *Options) context.Context {
	return context.WithValue(ctx, optionsKey{}, opts)
}

func FromContext(ctx context.Context) *Options {
	retval := ctx.Value(optionsKey{})
	if retval == nil {
		// This is a developer error if this happens, so we should panic
		panic("options doesn't exist in context")
	}
	return retval.(*Options)
}

// featureGatesDefault is the default --feature-gates value, e.g. "NodeRepair=false,ReservedCapacity=true".
func featureGatesDefault() string {
	return strings.Join(lo.Map(KarpenterFeatureGates, func(g FeatureGate, _ int) string {
		return fmt.Sprintf("%s=%t", g.Name, g.Default)
	}), ",")
}

func featureGatesHelp() string {
	names := lo.Map(KarpenterFeatureGates, func(g FeatureGate, _ int) string { return g.Name })
	return fmt.Sprintf("Optional features can be enabled / disabled using feature gates. Current options are: %s, and %s.",
		strings.Join(names[:len(names)-1], ", "), names[len(names)-1])
}
