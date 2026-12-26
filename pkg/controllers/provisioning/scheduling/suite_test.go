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

//nolint:gosec
package scheduling_test

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	cloudproviderapi "k8s.io/cloud-provider/api"
	"k8s.io/csi-translation-lib/plugins"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeClient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/karpenter/pkg/state/virtualpods"

	"sigs.k8s.io/karpenter/pkg/apis"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/controllers/state/informer"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	pscheduling "sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/state/cost"
	"sigs.k8s.io/karpenter/pkg/state/prediction"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var prov *provisioning.Provisioner
var predictionStore *prediction.Store
var env *test.Environment
var clusterCost *cost.ClusterCost
var cluster *state.Cluster
var cloudProvider *fake.CloudProvider
var nodeStateController *informer.NodeController
var nodeClaimStateController *informer.NodeClaimController
var podStateController *informer.PodController
var podController *provisioning.PodController

const csiProvider = "fake.csi.provider"
const isDefaultStorageClassAnnotation = "storageclass.kubernetes.io/is-default-class"

var podLabels = map[string]string{"pdb-test": "value"}

func TestScheduling(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "Scheduling")
}

var _ = BeforeSuite(func() {
	env = test.NewEnvironment(test.WithCRDs(apis.CRDs...), test.WithCRDs(v1alpha1.CRDs...))
	ctx = options.ToContext(ctx, test.Options())
	cloudProvider = fake.NewCloudProvider()
	instanceTypes, _ := cloudProvider.GetInstanceTypes(ctx, nil)
	// set these on the cloud provider, so we can manipulate them if needed
	cloudProvider.InstanceTypes = instanceTypes
	clusterCost = cost.NewClusterCost(ctx, cloudProvider, env.Client)
	cluster = state.NewCluster(env.Clock, env.Client, cloudProvider)
	nodeStateController = informer.NewNodeController(env.Client, cluster)
	nodeClaimStateController = informer.NewNodeClaimController(env.Client, cloudProvider, cluster, clusterCost)
	podStateController = informer.NewPodController(env.Client, cluster)
	predictionStore = prediction.NewStore(env.Client)
	prov = provisioning.NewProvisioner(env.Client, events.NewRecorder(&record.FakeRecorder{}), cloudProvider, cluster, env.Clock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client), predictionStore)
	podController = provisioning.NewPodController(env.Client, prov, cluster)
})

var _ = AfterSuite(func() {
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = BeforeEach(func() {
	// reset instance types
	newCP := fake.CloudProvider{}
	*predictionStore = *prediction.NewStore(env.Client)
	cloudProvider.InstanceTypes, _ = newCP.GetInstanceTypes(ctx, nil)
	cloudProvider.CreateCalls = nil
	scheduling.MaxInstanceTypes = 60
	state.PodSchedulingDecisionSeconds.Reset()
	scheduling.UnsupportedProvisioners = sets.New[string]()
	scheduling.UnsupportedTopologyKeys = sets.New[string]()
})

var _ = AfterEach(func() {
	ExpectCleanedUp(ctx, env.Client)
	cluster.Reset()
	scheduling.QueueDepth.Reset()
	scheduling.DurationSeconds.Reset()
	scheduling.UnschedulablePodsCount.Reset()
	scheduling.PendingPodsByEffectiveZone.Reset()
})

var _ = Context("Scheduling", func() {
	var nodePool *v1.NodePool
	BeforeEach(func() {
		nodePool = test.NodePool(v1.NodePool{
			Spec: v1.NodePoolSpec{
				Template: v1.NodeClaimTemplate{
					Spec: v1.NodeClaimTemplateSpec{
						Requirements: []v1.NodeSelectorRequirementWithMinValues{
							{
								Key:      v1.CapacityTypeLabelKey,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{v1.CapacityTypeSpot, v1.CapacityTypeOnDemand, v1.CapacityTypeReserved},
							},
						},
					},
				},
			},
		})
	})

	Describe("Custom Constraints", func() {
		Context("NodePool with Labels", func() {
			It("should schedule unconstrained pods that don't have matching node selectors", func() {
				nodePool.Spec.Template.Labels = map[string]string{"test-key": "test-value"}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should not schedule pods that have conflicting node selectors", func() {
				nodePool.Spec.Template.Labels = map[string]string{"test-key": "test-value"}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{"test-key": "different-value"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should not schedule pods that have node selectors with undefined key", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{"test-key": "test-value"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule pods that have matching requirements", func() {
				nodePool.Spec.Template.Labels = map[string]string{"test-key": "test-value"}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value", "another-value"}},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should not schedule pods that have conflicting requirements", func() {
				nodePool.Spec.Template.Labels = map[string]string{"test-key": "test-value"}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"another-value"}},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
		})
		Context("Well Known Labels", func() {
			It("should use NodePool constraints", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-2"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-2"))
			})
			It("should use node selectors", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-2"))
			})
			It("should not schedule nodes with a hostname selector", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{corev1.LabelHostname: "red-node"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should not schedule the pod if nodeselector unknown", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "unknown"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should not schedule if node selector outside of NodePool constraints", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible requirements with Operator=In", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-3"}},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-3"))
			})
			It("should schedule compatible requirements with Operator=Gt", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: fake.IntegerInstanceLabelKey, Operator: corev1.NodeSelectorOpGt, Values: []string{"8"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(fake.IntegerInstanceLabelKey, "16"))
			})
			It("should schedule compatible requirements with Operator=Lt", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: fake.IntegerInstanceLabelKey, Operator: corev1.NodeSelectorOpLt, Values: []string{"8"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(fake.IntegerInstanceLabelKey, "2"))
			})
			It("should schedule compatible requirements with Operator=Gte", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: fake.IntegerInstanceLabelKey, Operator: v1.NodeSelectorOpGte, Values: []string{"16"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(fake.IntegerInstanceLabelKey, "16"))
			})
			It("should schedule compatible requirements with Operator=Lte", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: fake.IntegerInstanceLabelKey, Operator: v1.NodeSelectorOpLte, Values: []string{"2"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(fake.IntegerInstanceLabelKey, "2"))
			})
			It("should not schedule incompatible preferences and requirements with Operator=In", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"unknown"}},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible requirements with Operator=NotIn", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-zone-1", "test-zone-2", "unknown"}},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-3"))
			})
			It("should not schedule incompatible preferences and requirements with Operator=NotIn", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}},
						}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible preferences and requirements with Operator=In", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-2", "unknown"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-2"))
			})
			It("should schedule incompatible preferences and requirements with Operator=In", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"unknown"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible preferences and requirements with Operator=NotIn", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-zone-1", "test-zone-3"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-2"))
			})
			It("should schedule incompatible preferences and requirements with Operator=NotIn", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible node selectors, preferences and requirements", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-3"},
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-3"))
			})
			It("should combine multidimensional node selectors, preferences and requirements", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeSelector: map[string]string{
							corev1.LabelTopologyZone:       "test-zone-3",
							corev1.LabelInstanceTypeStable: "arm-instance-type",
						},
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-3"}},
							{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"default-instance-type", "arm-instance-type"}},
						},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"unknown"}},
							{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"unknown"}},
						},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-3"))
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "arm-instance-type"))
			})
		})
		Context("Constraints Validation", func() {
			It("should not schedule pods that have node selectors with restricted labels", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				for label := range v1.RestrictedLabels {
					pod := test.UnschedulablePod(
						test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: label, Operator: corev1.NodeSelectorOpIn, Values: []string{"test"}},
						}})
					nn := client.ObjectKeyFromObject(pod)
					cluster.AckPods(pod)
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
					ExpectNotScheduled(ctx, env.Client, pod)
					Expect(cluster.PodSchedulingSuccessTime(nn).IsZero()).To(BeTrue())
					Expect(cluster.PodSchedulingDecisionTime(nn).IsZero()).To(BeFalse())
					ExpectMetricHistogramSampleCountValue("karpenter_pods_scheduling_decision_duration_seconds", 1, nil)
				}
			})
			It("should not schedule pods that have node selectors with restricted domains", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				for domain := range v1.RestrictedLabelDomains {
					pod := test.UnschedulablePod(
						test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: domain + "/test", Operator: corev1.NodeSelectorOpIn, Values: []string{"test"}},
						}})
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
					ExpectNotScheduled(ctx, env.Client, pod)
				}
			})
			It("should schedule pods that have node selectors with label in the kubernetes domains", func() {
				var requirements []v1.NodeSelectorRequirementWithMinValues
				for _, domain := range []string{"kubernetes.io", "k8s.io"} {
					requirements = append(requirements, v1.NodeSelectorRequirementWithMinValues{Key: domain + "/test", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}})
				}
				nodePool.Spec.Template.Spec.Requirements = requirements
				ExpectApplied(ctx, env.Client, nodePool)
				for _, domain := range []string{"kubernetes.io", "k8s.io"} {
					pod := test.UnschedulablePod()
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
					node := ExpectScheduled(ctx, env.Client, pod)
					Expect(node.Labels).To(HaveKeyWithValue(domain+"/test", "test-value"))
				}
			})
			It("should schedule pods that have node selectors with label in subdomain from kubernetes domains", func() {
				var requirements []v1.NodeSelectorRequirementWithMinValues
				for _, domain := range []string{"kubernetes.io", "k8s.io"} {
					requirements = append(requirements, v1.NodeSelectorRequirementWithMinValues{Key: "subdomain." + domain + "/test", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}})
				}
				nodePool.Spec.Template.Spec.Requirements = requirements
				ExpectApplied(ctx, env.Client, nodePool)
				for _, domain := range []string{"kubernetes.io", "k8s.io"} {
					pod := test.UnschedulablePod()
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
					node := ExpectScheduled(ctx, env.Client, pod)
					Expect(node.Labels).To(HaveKeyWithValue("subdomain."+domain+"/test", "test-value"))
				}
			})
			It("should schedule pods that have node selectors with label in wellknown label list", func() {
				schedulable := []*corev1.Pod{
					// Constrained by zone
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"}}),
					// Constrained by instanceType
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelInstanceTypeStable: "default-instance-type"}}),
					// Constrained by architecture
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelArchStable: "arm64"}}),
					// Constrained by operatingSystem
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelOSStable: string(corev1.Linux)}}),
					// Constrained by capacity type
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{v1.CapacityTypeLabelKey: "spot"}}),
				}
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, schedulable...)
				for _, pod := range schedulable {
					ExpectScheduled(ctx, env.Client, pod)
				}
			})
		})
		Context("Scheduling Logic", func() {
			It("should not schedule pods with nodePool which is not ready ", func() {
				nodePool.StatusConditions().SetFalse(status.ConditionReady, "NodePoolNotReady", "Node Pool Not Ready")
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should not schedule pods that have node selectors with In operator and undefined key", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule pods that have node selectors with NotIn operator and undefined key", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).ToNot(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should not schedule pods that have node selectors with Exists operator and undefined key", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpExists},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule pods that with DoesNotExists operator and undefined key", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpDoesNotExist},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).ToNot(HaveKey("test-key"))
			})
			It("should schedule unconstrained pods that don't have matching node selectors", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should schedule pods that have node selectors with matching value and In operator", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should not schedule pods that have node selectors with matching value and NotIn operator", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule the pod with Exists operator and defined key", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpExists},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should not schedule the pod with DoesNotExists operator and defined key", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpDoesNotExist},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should not schedule pods that have node selectors with different value and In operator", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"another-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule pods that have node selectors with different value and NotIn operator", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"another-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should schedule compatible pods to the same node", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value", "another-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pods := []*corev1.Pod{
					test.UnschedulablePod(
						test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}},
						}}),
					test.UnschedulablePod(test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"another-value"}},
					}}),
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				node1 := ExpectScheduled(ctx, env.Client, pods[0])
				node2 := ExpectScheduled(ctx, env.Client, pods[1])
				Expect(node1.Labels).To(HaveKeyWithValue("test-key", "test-value"))
				Expect(node2.Labels).To(HaveKeyWithValue("test-key", "test-value"))
				Expect(node1.Name).To(Equal(node2.Name))
			})
			It("should schedule incompatible pods to the different node", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value", "another-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pods := []*corev1.Pod{
					test.UnschedulablePod(
						test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}},
						}}),
					test.UnschedulablePod(test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"another-value"}},
					}}),
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				node1 := ExpectScheduled(ctx, env.Client, pods[0])
				node2 := ExpectScheduled(ctx, env.Client, pods[1])
				Expect(node1.Labels).To(HaveKeyWithValue("test-key", "test-value"))
				Expect(node2.Labels).To(HaveKeyWithValue("test-key", "another-value"))
				Expect(node1.Name).ToNot(Equal(node2.Name))
			})
			It("Exists operator should not overwrite the existing value", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"non-existent-zone"}},
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpExists},
						}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
		})
		Context("Well Known Labels", func() {
			It("should use NodePool constraints", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-2"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-2"))
			})
			It("should use node selectors", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-2"))
			})
			It("should not schedule nodes with a hostname selector", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{corev1.LabelHostname: "red-node"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should not schedule the pod if nodeselector unknown", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "unknown"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should not schedule if node selector outside of NodePool constraints", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible requirements with Operator=In", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-3"}},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-3"))
			})
			It("should schedule compatible requirements with Operator=Gt", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: fake.IntegerInstanceLabelKey, Operator: corev1.NodeSelectorOpGt, Values: []string{"8"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(fake.IntegerInstanceLabelKey, "16"))
			})
			It("should schedule compatible requirements with Operator=Lt", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: fake.IntegerInstanceLabelKey, Operator: corev1.NodeSelectorOpLt, Values: []string{"8"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(fake.IntegerInstanceLabelKey, "2"))
			})
			It("should not schedule incompatible preferences and requirements with Operator=In", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"unknown"}},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible requirements with Operator=NotIn", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-zone-1", "test-zone-2", "unknown"}},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-3"))
			})
			It("should not schedule incompatible preferences and requirements with Operator=NotIn", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}},
						}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible preferences and requirements with Operator=In", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-2", "unknown"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-2"))
			})
			It("should schedule incompatible preferences and requirements with Operator=In", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"unknown"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible preferences and requirements with Operator=NotIn", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-zone-1", "test-zone-3"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-2"))
			})
			It("should schedule incompatible preferences and requirements with Operator=NotIn", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3", "unknown"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should schedule compatible node selectors, preferences and requirements", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-3"},
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3"}}},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2", "test-zone-3"}}},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-3"))
			})
			It("should combine multidimensional node selectors, preferences and requirements", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeSelector: map[string]string{
							corev1.LabelTopologyZone:       "test-zone-3",
							corev1.LabelInstanceTypeStable: "arm-instance-type",
						},
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-3"}},
							{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"default-instance-type", "arm-instance-type"}},
						},
						NodePreferences: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"unknown"}},
							{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"unknown"}},
						},
					},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-3"))
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "arm-instance-type"))
			})
		})
		Context("Constraints Validation", func() {
			It("should not schedule pods that have node selectors with restricted labels", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				for label := range v1.RestrictedLabels {
					pod := test.UnschedulablePod(
						test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: label, Operator: corev1.NodeSelectorOpIn, Values: []string{"test"}},
						}})
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
					ExpectNotScheduled(ctx, env.Client, pod)
				}
			})
			It("should not schedule pods that have node selectors with restricted domains", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				for domain := range v1.RestrictedLabelDomains {
					pod := test.UnschedulablePod(
						test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: domain + "/test", Operator: corev1.NodeSelectorOpIn, Values: []string{"test"}},
						}})
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
					ExpectNotScheduled(ctx, env.Client, pod)
				}
			})
			It("should schedule pods that have node selectors with label in kubernetes domains", func() {
				var requirements []v1.NodeSelectorRequirementWithMinValues
				for _, domain := range []string{"kubernetes.io", "k8s.io"} {
					requirements = append(requirements, v1.NodeSelectorRequirementWithMinValues{Key: domain + "/test", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}})
				}
				nodePool.Spec.Template.Spec.Requirements = requirements
				ExpectApplied(ctx, env.Client, nodePool)
				for _, domain := range []string{"kubernetes.io", "k8s.io"} {
					pod := test.UnschedulablePod()
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
					node := ExpectScheduled(ctx, env.Client, pod)
					Expect(node.Labels).To(HaveKeyWithValue(domain+"/test", "test-value"))
				}
			})
			It("should schedule pods that have node selectors with label in subdomain from kubernetes domains", func() {
				var requirements []v1.NodeSelectorRequirementWithMinValues
				for _, domain := range []string{"kubernetes.io", "k8s.io"} {
					requirements = append(requirements, v1.NodeSelectorRequirementWithMinValues{Key: "subdomain." + domain + "/test", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}})
				}
				nodePool.Spec.Template.Spec.Requirements = requirements
				ExpectApplied(ctx, env.Client, nodePool)
				for _, domain := range []string{"kubernetes.io", "k8s.io"} {
					pod := test.UnschedulablePod()
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
					node := ExpectScheduled(ctx, env.Client, pod)
					Expect(node.Labels).To(HaveKeyWithValue("subdomain."+domain+"/test", "test-value"))
				}
			})
			It("should schedule pods that have node selectors with label in wellknown label list", func() {
				schedulable := []*corev1.Pod{
					// Constrained by zone
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"}}),
					// Constrained by instanceType
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelInstanceTypeStable: "default-instance-type"}}),
					// Constrained by architecture
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelArchStable: "arm64"}}),
					// Constrained by operatingSystem
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelOSStable: string(corev1.Linux)}}),
					// Constrained by capacity type
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{v1.CapacityTypeLabelKey: "spot"}}),
				}
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, schedulable...)
				for _, pod := range schedulable {
					ExpectScheduled(ctx, env.Client, pod)
				}
			})
		})
		Context("Scheduling Logic", func() {
			It("should not schedule pods that have node selectors with In operator and undefined key", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule pods that have node selectors with NotIn operator and undefined key", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).ToNot(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should not schedule pods that have node selectors with Exists operator and undefined key", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpExists},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule pods that with DoesNotExists operator and undefined key", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpDoesNotExist},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).ToNot(HaveKey("test-key"))
			})
			It("should schedule unconstrained pods that don't have matching node selectors", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should schedule pods that have node selectors with matching value and In operator", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should not schedule pods that have node selectors with matching value and NotIn operator", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule the pod with Exists operator and defined key", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpExists},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should not schedule the pod with DoesNotExists operator and defined key", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpDoesNotExist},
					}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should not schedule pods that have node selectors with different value and In operator", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"another-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should schedule pods that have node selectors with different value and NotIn operator", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"another-value"}},
					}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue("test-key", "test-value"))
			})
			It("should schedule compatible pods to the same node", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value", "another-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pods := []*corev1.Pod{
					test.UnschedulablePod(
						test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}},
						}}),
					test.UnschedulablePod(test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
						{Key: "test-key", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"another-value"}},
					}}),
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				node1 := ExpectScheduled(ctx, env.Client, pods[0])
				node2 := ExpectScheduled(ctx, env.Client, pods[1])
				Expect(node1.Labels).To(HaveKeyWithValue("test-key", "test-value"))
				Expect(node2.Labels).To(HaveKeyWithValue("test-key", "test-value"))
				Expect(node1.Name).To(Equal(node2.Name))
			})
			It("should schedule incompatible pods to the different node", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value", "another-value"}}}
				ExpectApplied(ctx, env.Client, nodePool)
				pods := []*corev1.Pod{
					test.UnschedulablePod(
						test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"test-value"}},
						}}),
					test.UnschedulablePod(
						test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: "test-key", Operator: corev1.NodeSelectorOpIn, Values: []string{"another-value"}},
						}}),
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				node1 := ExpectScheduled(ctx, env.Client, pods[0])
				node2 := ExpectScheduled(ctx, env.Client, pods[1])
				Expect(node1.Labels).To(HaveKeyWithValue("test-key", "test-value"))
				Expect(node2.Labels).To(HaveKeyWithValue("test-key", "another-value"))
				Expect(node1.Name).ToNot(Equal(node2.Name))
			})
			It("Exists operator should not overwrite the existing value", func() {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"non-existent-zone"}},
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpExists},
						}},
				)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
		})
	})

	Describe("Preferential Fallback", func() {
		Context("Required", func() {
			It("should not relax the final term", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}},
					{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"default-instance-type"}},
				}
				pod := test.UnschedulablePod()
				pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"invalid"}}, // Should not be relaxed
					}},
				}}}}
				// Don't relax
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should relax multiple terms", func() {
				pod := test.UnschedulablePod()
				pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"invalid"}},
					}},
					{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"invalid"}},
					}},
					{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}},
					}},
					{MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-2"}}, // OR operator, never get to this one
					}},
				}}}}
				// Success
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-1"))
			})
		})
		Context("Preferred", func() {
			It("should relax all terms", func() {
				pod := test.UnschedulablePod()
				pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
					{
						Weight: 1, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"invalid"}},
						}},
					},
					{
						Weight: 1, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"invalid"}},
						}},
					},
				}}}
				// Success
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
			It("should relax to use lighter weights", func() {
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1", "test-zone-2"}}}
				pod := test.UnschedulablePod()
				pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
					{
						Weight: 100, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-3"}},
						}},
					},
					{
						Weight: 50, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-2"}},
						}},
					},
					{
						Weight: 1, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{ // OR operator, never get to this one
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}},
						}},
					},
				}}}
				// Success
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-2"))
			})
			It("should schedule even if preference is conflicting with requirement", func() {
				pod := test.UnschedulablePod()
				pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
					{
						Weight: 1, Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"test-zone-3"}},
						}},
					},
				},
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{MatchExpressions: []corev1.NodeSelectorRequirement{
							{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-3"}}, // Should not be relaxed
						}},
					}},
				}}
				// Success
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-3"))
			})
			It("should schedule even if preference requirements are conflicting", func() {
				pod := test.UnschedulablePod(test.PodOptions{NodePreferences: []corev1.NodeSelectorRequirement{
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"invalid"}},
					{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"invalid"}},
				}})
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectScheduled(ctx, env.Client, pod)
			})
		})
	})

	Describe("Instance Type Compatibility", func() {
		It("should not schedule if requesting more resources than any instance type has", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("512"),
					}},
			})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should launch pods with different archs on different instances", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{v1.ArchitectureArm64, v1.ArchitectureAmd64},
				},
			}
			nodeNames := sets.New[string]()
			ExpectApplied(ctx, env.Client, nodePool)
			pods := []*corev1.Pod{
				test.UnschedulablePod(test.PodOptions{
					NodeSelector: map[string]string{corev1.LabelArchStable: v1.ArchitectureAmd64},
				}),
				test.UnschedulablePod(test.PodOptions{
					NodeSelector: map[string]string{corev1.LabelArchStable: v1.ArchitectureArm64},
				}),
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			for _, pod := range pods {
				node := ExpectScheduled(ctx, env.Client, pod)
				nodeNames.Insert(node.Name)
			}
			Expect(nodeNames.Len()).To(Equal(2))
		})
		It("should exclude instance types that are not supported by the pod constraints (node affinity/instance type)", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{v1.ArchitectureAmd64},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(test.PodOptions{
				NodeRequirements: []corev1.NodeSelectorRequirement{
					{
						Key:      corev1.LabelInstanceTypeStable,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"arm-instance-type"},
					},
				}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			// arm instance type conflicts with the nodePool limitation of AMD only
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should exclude instance types that are not supported by the pod constraints (node affinity/operating system)", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{v1.ArchitectureAmd64},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(test.PodOptions{
				NodeRequirements: []corev1.NodeSelectorRequirement{
					{
						Key:      corev1.LabelOSStable,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"ios"},
					},
				}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			// there's an instance with an OS of ios, but it has an arm processor so the provider requirements will
			// exclude it
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should exclude instance types that are not supported by the provider constraints (arch)", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{v1.ArchitectureAmd64},
				},
			}
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{corev1.ResourceCPU: resource.MustParse("14")}}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			// only the ARM instance has enough CPU, but it's not allowed per the nodePool
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should launch pods with different operating systems on different instances", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{v1.ArchitectureArm64, v1.ArchitectureAmd64},
				},
			}
			nodeNames := sets.New[string]()
			ExpectApplied(ctx, env.Client, nodePool)
			pods := []*corev1.Pod{
				test.UnschedulablePod(test.PodOptions{
					NodeSelector: map[string]string{corev1.LabelOSStable: string(corev1.Linux)},
				}),
				test.UnschedulablePod(test.PodOptions{
					NodeSelector: map[string]string{corev1.LabelOSStable: string(corev1.Windows)},
				}),
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			for _, pod := range pods {
				node := ExpectScheduled(ctx, env.Client, pod)
				nodeNames.Insert(node.Name)
			}
			Expect(nodeNames.Len()).To(Equal(2))
		})
		It("should launch pods with different instance type node selectors on different instances", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{v1.ArchitectureArm64, v1.ArchitectureAmd64},
				},
			}
			nodeNames := sets.New[string]()
			ExpectApplied(ctx, env.Client, nodePool)
			pods := []*corev1.Pod{
				test.UnschedulablePod(test.PodOptions{
					NodeSelector: map[string]string{corev1.LabelInstanceType: "small-instance-type"},
				}),
				test.UnschedulablePod(test.PodOptions{
					NodeSelector: map[string]string{corev1.LabelInstanceTypeStable: "default-instance-type"},
				}),
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			for _, pod := range pods {
				node := ExpectScheduled(ctx, env.Client, pod)
				nodeNames.Insert(node.Name)
			}
			Expect(nodeNames.Len()).To(Equal(2))
		})
		It("should launch pods with different zone selectors on different instances", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{v1.ArchitectureArm64, v1.ArchitectureAmd64},
				},
			}
			nodeNames := sets.New[string]()
			ExpectApplied(ctx, env.Client, nodePool)
			pods := []*corev1.Pod{
				test.UnschedulablePod(test.PodOptions{
					NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"},
				}),
				test.UnschedulablePod(test.PodOptions{
					NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"},
				}),
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			for _, pod := range pods {
				node := ExpectScheduled(ctx, env.Client, pod)
				nodeNames.Insert(node.Name)
			}
			Expect(nodeNames.Len()).To(Equal(2))
		})
		It("should launch pods with resources that aren't on any single instance type on different instances", func() {
			cloudProvider.InstanceTypes = fake.InstanceTypes(5)
			const fakeGPU1 = "karpenter.sh/super-great-gpu"
			const fakeGPU2 = "karpenter.sh/even-better-gpu"
			cloudProvider.InstanceTypes[0].Capacity[fakeGPU1] = resource.MustParse("25")
			cloudProvider.InstanceTypes[1].Capacity[fakeGPU2] = resource.MustParse("25")

			nodeNames := sets.New[string]()
			ExpectApplied(ctx, env.Client, nodePool)
			pods := []*corev1.Pod{
				test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{fakeGPU1: resource.MustParse("1")},
					},
				}),
				// Should pack onto a different instance since no instance type has both GPUs
				test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{fakeGPU2: resource.MustParse("1")},
					},
				}),
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			for _, pod := range pods {
				node := ExpectScheduled(ctx, env.Client, pod)
				nodeNames.Insert(node.Name)
			}
			Expect(nodeNames.Len()).To(Equal(2))
		})
		It("should fail to schedule a pod with resources requests that aren't on a single instance type", func() {
			cloudProvider.InstanceTypes = fake.InstanceTypes(5)
			const fakeGPU1 = "karpenter.sh/super-great-gpu"
			const fakeGPU2 = "karpenter.sh/even-better-gpu"
			cloudProvider.InstanceTypes[0].Capacity[fakeGPU1] = resource.MustParse("25")
			cloudProvider.InstanceTypes[1].Capacity[fakeGPU2] = resource.MustParse("25")

			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						fakeGPU1: resource.MustParse("1"),
						fakeGPU2: resource.MustParse("1")},
				},
			})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		Context("Provider Specific Labels", func() {
			It("should filter instance types that match labels", func() {
				cloudProvider.InstanceTypes = fake.InstanceTypes(5)
				ExpectApplied(ctx, env.Client, nodePool)
				pods := []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{fake.LabelInstanceSize: "large"}}),
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{fake.LabelInstanceSize: "small"}}),
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				node := ExpectScheduled(ctx, env.Client, pods[0])
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "fake-it-4"))
				node = ExpectScheduled(ctx, env.Client, pods[1])
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "fake-it-0"))
			})
			It("should not schedule with incompatible labels", func() {
				cloudProvider.InstanceTypes = fake.InstanceTypes(5)
				ExpectApplied(ctx, env.Client, nodePool)
				pods := []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{
						fake.LabelInstanceSize:         "large",
						corev1.LabelInstanceTypeStable: cloudProvider.InstanceTypes[0].Name,
					}}),
					test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{
						fake.LabelInstanceSize:         "small",
						corev1.LabelInstanceTypeStable: cloudProvider.InstanceTypes[4].Name,
					}}),
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				ExpectNotScheduled(ctx, env.Client, pods[0])
				ExpectNotScheduled(ctx, env.Client, pods[1])
			})
			It("should schedule optional labels", func() {
				cloudProvider.InstanceTypes = fake.InstanceTypes(5)
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
					// Only some instance types have this key
					{Key: fake.ExoticInstanceLabelKey, Operator: corev1.NodeSelectorOpExists},
				}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).To(HaveKey(fake.ExoticInstanceLabelKey))
				Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, cloudProvider.InstanceTypes[4].Name))
			})
			It("should schedule without optional labels if disallowed", func() {
				cloudProvider.InstanceTypes = fake.InstanceTypes(5)
				ExpectApplied(ctx, env.Client, test.NodePool())
				pod := test.UnschedulablePod(test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
					// Only some instance types have this key
					{Key: fake.ExoticInstanceLabelKey, Operator: corev1.NodeSelectorOpDoesNotExist},
				}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels).ToNot(HaveKey(fake.ExoticInstanceLabelKey))
			})
		})
	})

	Describe("Binpacking", func() {
		It("should schedule a small pod on the smallest instance", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(
				test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("100M"),
					},
				}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))
		})
		It("should schedule a small pod on the smallest possible instance type", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(
				test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("2000M"),
					},
				}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))
		})
		It("should take pod runtime class into consideration", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(
				test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
				}})
			// the pod has overhead of 2 CPUs
			runtimeClass := &nodev1.RuntimeClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-runtime-class",
				},
				Handler: "default",
				Overhead: &nodev1.Overhead{
					PodFixed: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
				},
			}
			pod.Spec.RuntimeClassName = &runtimeClass.Name
			ExpectApplied(ctx, env.Client, runtimeClass)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			// overhead of 2 + request of 1 = at least 3 CPUs, so it won't fit on small-instance-type which it otherwise
			// would
			Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("default-instance-type"))
		})
		It("should schedule multiple small pods on the smallest possible instance type", func() {
			opts := test.PodOptions{
				Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse}},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("10M"),
					},
				}}
			pods := test.Pods(5, opts)
			ExpectApplied(ctx, env.Client, nodePool)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			nodeNames := sets.New[string]()
			for _, p := range pods {
				node := ExpectScheduled(ctx, env.Client, p)
				nodeNames.Insert(node.Name)
				Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))
			}
			Expect(nodeNames).To(HaveLen(1))
		})
		It("should create new nodes when a node is at capacity", func() {
			opts := test.PodOptions{
				NodeSelector: map[string]string{corev1.LabelArchStable: "amd64"},
				Conditions:   []corev1.PodCondition{{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse}},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("1.8G"),
					},
				}}
			ExpectApplied(ctx, env.Client, nodePool)
			pods := test.Pods(40, opts)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			nodeNames := sets.New[string]()
			for _, p := range pods {
				node := ExpectScheduled(ctx, env.Client, p)
				nodeNames.Insert(node.Name)
				Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("default-instance-type"))
			}
			Expect(nodeNames).To(HaveLen(20))
		})
		It("should pack small and large pods together", func() {
			largeOpts := test.PodOptions{
				NodeSelector: map[string]string{corev1.LabelArchStable: "amd64"},
				Conditions:   []corev1.PodCondition{{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse}},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("1.8G"),
					},
				}}
			smallOpts := test.PodOptions{
				NodeSelector: map[string]string{corev1.LabelArchStable: "amd64"},
				Conditions:   []corev1.PodCondition{{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse}},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("400M"),
					},
				}}

			// Two large pods are all that will fit on the default-instance type (the largest instance type) which will create
			// twenty nodes. This leaves just enough room on each of those nodes for one additional small pod per node, so we
			// should only end up with 20 nodes total.
			provPods := append(test.Pods(40, largeOpts), test.Pods(20, smallOpts)...)
			ExpectApplied(ctx, env.Client, nodePool)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, provPods...)
			nodeNames := sets.New[string]()
			for _, p := range provPods {
				node := ExpectScheduled(ctx, env.Client, p)
				nodeNames.Insert(node.Name)
				Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("default-instance-type"))
			}
			Expect(nodeNames).To(HaveLen(20))
		})
		It("should pack nodes tightly", func() {
			cloudProvider.InstanceTypes = fake.InstanceTypes(5)
			var nodes []*corev1.Node
			ExpectApplied(ctx, env.Client, nodePool)
			pods := []*corev1.Pod{
				test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4.5")},
					},
				}),
				test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					},
				}),
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			for _, pod := range pods {
				node := ExpectScheduled(ctx, env.Client, pod)
				nodes = append(nodes, node)
			}
			Expect(nodes).To(HaveLen(2))
			// the first pod consumes nearly all CPU of the largest instance type with no room for the second pod, the
			// second pod is much smaller in terms of resources and should get a smaller node
			Expect(nodes[0].Labels[corev1.LabelInstanceTypeStable]).ToNot(Equal(nodes[1].Labels[corev1.LabelInstanceTypeStable]))
		})
		It("should handle zero-quantity resource requests", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{"foo.com/weird-resources": resource.MustParse("0")},
					Limits:   corev1.ResourceList{"foo.com/weird-resources": resource.MustParse("0")},
				},
			})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			// requesting a resource of quantity zero of a type unsupported by any instance is fine
			ExpectScheduled(ctx, env.Client, pod)
		})
		It("should not schedule pods that exceed every instance type's capacity", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(
				test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("2Ti"),
					},
				}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should create new nodes when a node is at capacity due to pod limits per node", func() {
			opts := test.PodOptions{
				NodeSelector: map[string]string{corev1.LabelArchStable: "amd64"},
				Conditions:   []corev1.PodCondition{{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse}},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("1m"),
						corev1.ResourceCPU:    resource.MustParse("1m"),
					},
				}}
			ExpectApplied(ctx, env.Client, nodePool)
			pods := test.Pods(25, opts)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			nodeNames := sets.New[string]()
			// all of the test instance types support 5 pods each, so we use the 5 instances of the smallest one for our 25 pods
			for _, p := range pods {
				node := ExpectScheduled(ctx, env.Client, p)
				nodeNames.Insert(node.Name)
				Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))
			}
			Expect(nodeNames).To(HaveLen(5))
		})
		It("should take into account initContainer resource requests when binpacking", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(
				test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourceCPU:    resource.MustParse("1"),
					},
				},
					InitContainers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{

								Requests: map[corev1.ResourceName]resource.Quantity{
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourceCPU:    resource.MustParse("2"),
								},
							},
						},
					},
				})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("default-instance-type"))
		})
		It("should not schedule pods when initContainer resource requests are greater than available instance types", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(
				test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourceCPU:    resource.MustParse("1"),
					},
				},
					InitContainers: []corev1.Container{{
						Resources: corev1.ResourceRequirements{

							Requests: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceMemory: resource.MustParse("1Ti"),
								corev1.ResourceCPU:    resource.MustParse("2"),
							},
						},
					}},
				})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should select for valid instance types, regardless of price", func() {
			// capacity sizes and prices don't correlate here, regardless we should filter and see that all three instance types
			// are valid before preferring the cheapest one 'large'
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
				fake.NewInstanceType("medium",
					fake.WithResources(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					}),
					fake.WithOfferings(cloudprovider.Offering{
						Available:  true,
						Compatible: true,
						Requirements: pscheduling.NewLabelRequirements(map[string]string{
							v1.CapacityTypeLabelKey:  v1.CapacityTypeOnDemand,
							corev1.LabelTopologyZone: "test-zone-1a",
						}),
						Price: 3.00,
					}),
				),
				fake.NewInstanceType("small",
					fake.WithResources(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					}),
					fake.WithOfferings(cloudprovider.Offering{
						Available:  true,
						Compatible: true,
						Requirements: pscheduling.NewLabelRequirements(map[string]string{
							v1.CapacityTypeLabelKey:  v1.CapacityTypeOnDemand,
							corev1.LabelTopologyZone: "test-zone-1a",
						}),
						Price: 2.00,
					}),
				),
				fake.NewInstanceType("large",
					fake.WithResources(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					}),
					fake.WithOfferings(cloudprovider.Offering{
						Available:  true,
						Compatible: true,
						Requirements: pscheduling.NewLabelRequirements(map[string]string{
							v1.CapacityTypeLabelKey:  v1.CapacityTypeOnDemand,
							corev1.LabelTopologyZone: "test-zone-1a",
						}),
						Price: 1.00,
					}),
				),
			}
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(
				test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("1m"),
						corev1.ResourceMemory: resource.MustParse("1Mi"),
					},
				}},
			)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			// large is the cheapest, so we should pick it, but the other two types are also valid options
			Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("large"))
			// all three options should be passed to the cloud provider
			possibleInstanceType := sets.New[string](pscheduling.NewNodeSelectorRequirementsWithMinValues(cloudProvider.CreateCalls[0].Spec.Requirements...).Get(corev1.LabelInstanceTypeStable).Values()...)
			Expect(possibleInstanceType).To(Equal(sets.New[string]("small", "medium", "large")))
		})
	})

	Describe("In-Flight Nodes", func() {
		It("should not launch a second node if there is an in-flight node that can support the pod", func() {
			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			}}
			ExpectApplied(ctx, env.Client, nodePool)
			initialPod := test.UnschedulablePod(opts)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node1 := ExpectScheduled(ctx, env.Client, initialPod)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

			secondPod := test.UnschedulablePod(opts)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
			node2 := ExpectScheduled(ctx, env.Client, secondPod)
			Expect(node1.Name).To(Equal(node2.Name))
		})
		It("should not launch a second node if there is an in-flight node that can support the pod (node selectors)", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			initialPod := test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			},
				NodeRequirements: []corev1.NodeSelectorRequirement{{
					Key:      corev1.LabelTopologyZone,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"test-zone-2"},
				}}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node1 := ExpectScheduled(ctx, env.Client, initialPod)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

			// the node gets created in test-zone-2
			secondPod := test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			},
				NodeRequirements: []corev1.NodeSelectorRequirement{{
					Key:      corev1.LabelTopologyZone,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"test-zone-1", "test-zone-2"},
				}}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
			// test-zone-2 is in the intersection of their node selectors and the node has capacity, so we shouldn't create a new node
			node2 := ExpectScheduled(ctx, env.Client, secondPod)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))
			Expect(node1.Name).To(Equal(node2.Name))

			// the node gets created in test-zone-2
			thirdPod := test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			},
				NodeRequirements: []corev1.NodeSelectorRequirement{{
					Key:      corev1.LabelTopologyZone,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"test-zone-1", "test-zone-3"},
				}}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, thirdPod)
			// node is in test-zone-2, so this pod needs a new node
			node3 := ExpectScheduled(ctx, env.Client, thirdPod)
			Expect(node1.Name).ToNot(Equal(node3.Name))
		})
		It("should launch a second node if a pod won't fit on the existingNodes node", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("1001m"),
				},
			}}
			initialPod := test.UnschedulablePod(opts)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node1 := ExpectScheduled(ctx, env.Client, initialPod)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

			// the node will have 2000m CPU, so these two pods can't both fit on it
			opts.ResourceRequirements.Limits[corev1.ResourceCPU] = resource.MustParse("1")
			secondPod := test.UnschedulablePod(opts)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
			node2 := ExpectScheduled(ctx, env.Client, secondPod)
			Expect(node1.Name).ToNot(Equal(node2.Name))
		})
		It("should launch a second node if a pod isn't compatible with the existingNodes node (node selector)", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			}}
			initialPod := test.UnschedulablePod(opts)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node1 := ExpectScheduled(ctx, env.Client, initialPod)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

			secondPod := test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelArchStable: "arm64"}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
			node2 := ExpectScheduled(ctx, env.Client, secondPod)
			Expect(node1.Name).ToNot(Equal(node2.Name))
		})
		It("should launch a second node if an in-flight node is terminating", func() {
			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			}}
			ExpectApplied(ctx, env.Client, nodePool)
			initialPod := test.UnschedulablePod(opts)
			bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			ExpectScheduled(ctx, env.Client, initialPod)

			// delete the node/nodeclaim
			nodeClaim1 := bindings.Get(initialPod).NodeClaim
			node1 := bindings.Get(initialPod).Node
			nodeClaim1.Finalizers = nil
			node1.Finalizers = nil
			ExpectApplied(ctx, env.Client, nodeClaim1, node1)
			ExpectDeleted(ctx, env.Client, nodeClaim1, node1)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim1))

			secondPod := test.UnschedulablePod(opts)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
			node2 := ExpectScheduled(ctx, env.Client, secondPod)
			Expect(node1.Name).ToNot(Equal(node2.Name))
		})
		Context("Topology", func() {
			It("should balance pods across zones with in-flight nodes", func() {
				labels := map[string]string{"foo": "bar"}
				topology := []corev1.TopologySpreadConstraint{{
					TopologyKey:       corev1.LabelTopologyZone,
					WhenUnsatisfiable: corev1.DoNotSchedule,
					LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
					MaxSkew:           1,
				}}
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov,
					test.UnschedulablePods(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: labels}, TopologySpreadConstraints: topology}, 4)...,
				)
				ExpectSkew(ctx, env.Client, "default", &topology[0]).To(ConsistOf(1, 1, 2))

				// reconcile our nodes with the cluster state so they'll show up as in-flight
				var nodeList corev1.NodeList
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
				for _, node := range nodeList.Items {
					ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKey{Name: node.Name})
				}

				firstRoundNumNodes := len(nodeList.Items)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov,
					test.UnschedulablePods(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: labels}, TopologySpreadConstraints: topology}, 5)...,
				)
				ExpectSkew(ctx, env.Client, "default", &topology[0]).To(ConsistOf(3, 3, 3))
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())

				// shouldn't create any new nodes as the in-flight ones can support the pods
				Expect(nodeList.Items).To(HaveLen(firstRoundNumNodes))
			})
			It("should balance pods across hostnames with in-flight nodes", func() {
				labels := map[string]string{"foo": "bar"}
				topology := []corev1.TopologySpreadConstraint{{
					TopologyKey:       corev1.LabelHostname,
					WhenUnsatisfiable: corev1.DoNotSchedule,
					LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
					MaxSkew:           1,
				}}
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov,
					test.UnschedulablePods(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: labels}, TopologySpreadConstraints: topology}, 4)...,
				)
				ExpectSkew(ctx, env.Client, "default", &topology[0]).To(ConsistOf(1, 1, 1, 1))

				// reconcile our nodes with the cluster state so they'll show up as in-flight
				var nodeList corev1.NodeList
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
				for _, node := range nodeList.Items {
					ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKey{Name: node.Name})
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov,
					test.UnschedulablePods(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: labels}, TopologySpreadConstraints: topology}, 5)...,
				)
				// we prefer to launch new nodes to satisfy the topology spread even though we could technically schedule against existingNodes
				ExpectSkew(ctx, env.Client, "default", &topology[0]).To(ConsistOf(1, 1, 1, 1, 1, 1, 1, 1, 1))
			})
		})
		Context("Taints", func() {
			It("should assume pod will schedule to a tainted node with no taints", func() {
				opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("8"),
					},
				}}
				ExpectApplied(ctx, env.Client, nodePool)
				initialPod := test.UnschedulablePod(opts)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
				node1 := ExpectScheduled(ctx, env.Client, initialPod)

				// delete the pod so that the node is empty
				ExpectDeleted(ctx, env.Client, initialPod)
				node1.Spec.Taints = nil
				ExpectApplied(ctx, env.Client, node1)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

				secondPod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
				node2 := ExpectScheduled(ctx, env.Client, secondPod)
				Expect(node1.Name).To(Equal(node2.Name))
			})
			It("should assume pod will schedule to a node with ephemeral taint node.kubernetes.io/not-ready:NoExecute when the node is uninitialized", func() {
				kubeClient := fakeClient.NewClientBuilder().WithScheme(scheme.Scheme).WithStatusSubresource(&v1.NodeClaim{}, &v1.NodePool{}).WithIndex(
					&corev1.Pod{},
					"spec.nodeName",
					func(o client.Object) []string {
						return []string{o.(*corev1.Pod).Spec.NodeName}
					},
				).Build()
				provisioner := provisioning.NewProvisioner(kubeClient, events.NewRecorder(&record.FakeRecorder{}), cloudProvider, cluster, env.Clock, deviceallocation.NewController(kubeClient), virtualpods.NewVirtualPodCache(kubeClient), nil)
				controller := informer.NewNodeController(kubeClient, cluster)
				// We try to provision a node for an initial unschedulable pod that will create nodeClaim and node bindings
				ExpectApplied(ctx, kubeClient, nodePool)
				initialPod := test.UnschedulablePod()
				bindings := ExpectProvisioned(ctx, kubeClient, cluster, cloudProvider, provisioner, initialPod)
				// delete the pod so that the node is empty
				ExpectDeleted(ctx, kubeClient, initialPod)
				node1 := bindings.Get(initialPod).Node
				node1.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoExecute}}

				// We try to schedule another pod that does not have any toleration. This should schedule to the existing node because we
				// consider node.kubernetes.io/not-ready:NoExecute as ephemeral during provisioning if node is not initialized.
				ExpectApplied(ctx, kubeClient, node1)
				ExpectReconcileSucceeded(ctx, controller, client.ObjectKeyFromObject(node1))
				secondPod := test.UnschedulablePod()
				bindings = ExpectProvisioned(ctx, kubeClient, cluster, cloudProvider, provisioner, secondPod)
				Expect(bindings.Get(secondPod).Node.Name).To(BeEquivalentTo(node1.Name))
				// delete the pod so that the node is empty
				ExpectDeleted(ctx, kubeClient, secondPod)

				// We try to schedule another pod that does not have any toleration. This should not schedule to the existing node because
				// we do not consider node.kubernetes.io/not-ready:NoExecute as ephemeral during provisioning if node is initialized.
				node1.Labels = lo.Assign(node1.Labels, map[string]string{v1.NodeInitializedLabelKey: "true"})
				ExpectApplied(ctx, kubeClient, node1)
				ExpectReconcileSucceeded(ctx, controller, client.ObjectKeyFromObject(node1))
				thirdPod := test.UnschedulablePod()
				bindings = ExpectProvisioned(ctx, kubeClient, cluster, cloudProvider, provisioner, thirdPod)
				Expect(bindings.Get(thirdPod).Node.Name).ToNot(BeEquivalentTo(node1.Name))
			})
			It("should not assume pod will schedule to a tainted node", func() {
				opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("8"),
					},
				}}
				ExpectApplied(ctx, env.Client, nodePool)
				initialPod := test.UnschedulablePod(opts)
				bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
				ExpectScheduled(ctx, env.Client, initialPod)

				nodeClaim1 := bindings.Get(initialPod).NodeClaim
				node1 := bindings.Get(initialPod).Node
				nodeClaim1.StatusConditions().SetTrue(v1.ConditionTypeInitialized)
				node1.Labels = lo.Assign(node1.Labels, map[string]string{v1.NodeInitializedLabelKey: "true"})

				// delete the pod so that the node is empty
				ExpectDeleted(ctx, env.Client, initialPod)
				// and taint it
				node1.Spec.Taints = append(node1.Spec.Taints, corev1.Taint{
					Key:    "foo.com/taint",
					Value:  "tainted",
					Effect: corev1.TaintEffectNoSchedule,
				})
				ExpectApplied(ctx, env.Client, nodeClaim1, node1)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

				secondPod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
				node2 := ExpectScheduled(ctx, env.Client, secondPod)
				Expect(node1.Name).ToNot(Equal(node2.Name))
			})
			It("should assume pod will schedule to a tainted node with a custom startup taint", func() {
				opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("8"),
					},
				}}
				nodePool.Spec.Template.Spec.StartupTaints = append(nodePool.Spec.Template.Spec.StartupTaints, corev1.Taint{
					Key:    "foo.com/taint",
					Value:  "tainted",
					Effect: corev1.TaintEffectNoSchedule,
				})
				ExpectApplied(ctx, env.Client, nodePool)
				initialPod := test.UnschedulablePod(opts)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
				node1 := ExpectScheduled(ctx, env.Client, initialPod)

				// delete the pod so that the node is empty
				ExpectDeleted(ctx, env.Client, initialPod)
				// startup taint + node not ready taint = 2
				Expect(node1.Spec.Taints).To(HaveLen(2))
				Expect(node1.Spec.Taints).To(ContainElement(corev1.Taint{
					Key:    "foo.com/taint",
					Value:  "tainted",
					Effect: corev1.TaintEffectNoSchedule,
				}))
				ExpectApplied(ctx, env.Client, node1)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

				secondPod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
				node2 := ExpectScheduled(ctx, env.Client, secondPod)
				Expect(node1.Name).To(Equal(node2.Name))
			})
			It("should not assume pod will schedule to a node with startup taints after initialization", func() {
				startupTaint := corev1.Taint{Key: "ignore-me", Value: "nothing-to-see-here", Effect: corev1.TaintEffectNoSchedule}
				nodePool.Spec.Template.Spec.StartupTaints = []corev1.Taint{startupTaint}
				ExpectApplied(ctx, env.Client, nodePool)
				initialPod := test.UnschedulablePod()
				bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
				ExpectScheduled(ctx, env.Client, initialPod)

				// delete the pod so that the node is empty
				ExpectDeleted(ctx, env.Client, initialPod)

				// Mark it initialized which only occurs once the startup taint was removed and re-apply only the startup taint.
				// We also need to add resource capacity as after initialization we assume that kubelet has recorded them.

				nodeClaim1 := bindings.Get(initialPod).NodeClaim
				node1 := bindings.Get(initialPod).Node
				nodeClaim1.StatusConditions().SetTrue(v1.ConditionTypeInitialized)
				node1.Labels = lo.Assign(node1.Labels, map[string]string{v1.NodeInitializedLabelKey: "true"})

				node1.Spec.Taints = []corev1.Taint{startupTaint}
				node1.Status.Capacity = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("10")}
				ExpectApplied(ctx, env.Client, nodeClaim1, node1)

				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

				// we should launch a new node since the startup taint is there, but was gone at some point
				secondPod := test.UnschedulablePod()
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
				node2 := ExpectScheduled(ctx, env.Client, secondPod)
				Expect(node1.Name).ToNot(Equal(node2.Name))
			})
			It("should consider a tainted NotReady node as in-flight even if initialized", func() {
				opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{corev1.ResourceCPU: resource.MustParse("10m")},
				}}
				ExpectApplied(ctx, env.Client, nodePool)

				// Schedule to New NodeClaim
				pod := test.UnschedulablePod(opts)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node1 := ExpectScheduled(ctx, env.Client, pod)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))
				// Mark Initialized
				node1.Labels[v1.NodeInitializedLabelKey] = "true"
				node1.Spec.Taints = []corev1.Taint{
					{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoSchedule},
					{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoSchedule},
					{Key: cloudproviderapi.TaintExternalCloudProvider, Effect: corev1.TaintEffectNoSchedule, Value: "true"},
				}
				ExpectApplied(ctx, env.Client, node1)
				// Schedule to In Flight NodeClaim
				pod = test.UnschedulablePod(opts)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node2 := ExpectScheduled(ctx, env.Client, pod)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node2))

				Expect(node1.Name).To(Equal(node2.Name))
			})
		})
		Context("Daemonsets", func() {
			It("should track daemonset usage separately so we know how many DS resources are remaining to be scheduled", func() {
				ds := test.DaemonSet(
					test.DaemonSetOptions{PodOptions: test.PodOptions{
						ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi")}},
					}},
				)
				ExpectApplied(ctx, env.Client, nodePool, ds)
				Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(Succeed())

				opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("8"),
					},
				}}
				initialPod := test.UnschedulablePod(opts)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
				node1 := ExpectScheduled(ctx, env.Client, initialPod)

				// create our daemonset pod and manually bind it to the node
				dsPod := test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						}},
				})
				dsPod.OwnerReferences = append(dsPod.OwnerReferences, metav1.OwnerReference{
					APIVersion:         "apps/v1",
					Kind:               "DaemonSet",
					Name:               ds.Name,
					UID:                ds.UID,
					Controller:         new(true),
					BlockOwnerDeletion: new(true),
				})

				// delete the pod so that the node is empty
				ExpectDeleted(ctx, env.Client, initialPod)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

				ExpectApplied(ctx, env.Client, nodePool, dsPod)
				for n := range cluster.Nodes() {
					dsRequests := n.DaemonSetRequests()
					available := n.Available()
					Expect(dsRequests.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 0))
					// no pods so we have the full (16 cpu - 100m overhead)
					Expect(available.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 15.9))
				}
				ExpectManualBinding(ctx, env.Client, dsPod, node1)
				ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(dsPod))

				for f := range cluster.Nodes() {
					dsRequests := f.DaemonSetRequests()
					available := f.Available()
					Expect(dsRequests.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 1))
					// only the DS pod is bound, so available is reduced by one and the DS requested is incremented by one
					Expect(available.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 14.9))
				}

				opts = test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("14.9"),
					},
				}}
				// this pod should schedule on the existingNodes node as the daemonset pod has already bound, meaning that the
				// remaining daemonset resources should be zero leaving 14.9 CPUs for the pod
				secondPod := test.UnschedulablePod(opts)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
				node2 := ExpectScheduled(ctx, env.Client, secondPod)
				Expect(node1.Name).To(Equal(node2.Name))
			})
			It("should handle unexpected daemonset pods binding to the node", func() {
				ds1 := test.DaemonSet(
					test.DaemonSetOptions{PodOptions: test.PodOptions{
						NodeSelector: map[string]string{
							"my-node-label": "value",
						},
						ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi")}},
					}},
				)
				ds2 := test.DaemonSet(
					test.DaemonSetOptions{PodOptions: test.PodOptions{
						ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1m"),
						}}}})
				ExpectApplied(ctx, env.Client, nodePool, ds1, ds2)
				Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(ds1), ds1)).To(Succeed())

				opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("8"),
					},
				}}
				initialPod := test.UnschedulablePod(opts)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
				node1 := ExpectScheduled(ctx, env.Client, initialPod)
				// this label appears on the node for some reason that Karpenter can't track
				node1.Labels["my-node-label"] = "value"
				ExpectApplied(ctx, env.Client, node1)

				// create our daemonset pod and manually bind it to the node
				dsPod := test.UnschedulablePod(test.PodOptions{
					NodeSelector: map[string]string{
						"my-node-label": "value",
					},
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						}},
				})
				dsPod.OwnerReferences = append(dsPod.OwnerReferences, metav1.OwnerReference{
					APIVersion:         "apps/v1",
					Kind:               "DaemonSet",
					Name:               ds1.Name,
					UID:                ds1.UID,
					Controller:         new(true),
					BlockOwnerDeletion: new(true),
				})

				// delete the pod so that the node is empty
				ExpectDeleted(ctx, env.Client, initialPod)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

				ExpectApplied(ctx, env.Client, nodePool, dsPod)
				for n := range cluster.Nodes() {
					dsRequests := n.DaemonSetRequests()
					available := n.Available()
					Expect(dsRequests.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 0))
					// no pods, so we have the full (16 CPU - 100m overhead)
					Expect(available.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 15.9))
				}
				ExpectManualBinding(ctx, env.Client, dsPod, node1)
				ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(dsPod))

				for n := range cluster.Nodes() {
					dsRequests := n.DaemonSetRequests()
					available := n.Available()
					Expect(dsRequests.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 1))
					// only the DS pod is bound, so available is reduced by one and the DS requested is incremented by one
					Expect(available.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 14.9))
				}

				opts = test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("15.5"),
					},
				}}
				// This pod should not schedule on the inflight node as it requires more CPU than we have.  This verifies
				// we don't reintroduce a bug where more daemonsets scheduled than anticipated due to unexepected labels
				// appearing on the node which caused us to compute a negative amount of resources remaining for daemonsets
				// which in turn caused us to mis-calculate the amount of resources that were free on the node.
				secondPod := test.UnschedulablePod(opts)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
				node2 := ExpectScheduled(ctx, env.Client, secondPod)
				// must create a new node
				Expect(node1.Name).ToNot(Equal(node2.Name))
			})
			It("Should properly handle DaemonSet resources with Node Affinity for `karpenter.sh/initialized` and `karpenter.sh/registered`", func() {

				// This test verifies that when DaemonSets are configured with node affinity for the "karpenter.sh/initialized"
				// and "karpenter.sh/registered" labels, nodes are launched with properly calculated
				// daemonOverhead. (Issue #2116)

				// Daemonset with node affinity for `karpenter.sh/initialized`
				ds1 := test.DaemonSet(
					test.DaemonSetOptions{
						PodOptions: test.PodOptions{
							NodeRequirements: []corev1.NodeSelectorRequirement{
								{
									Key:      v1.NodeInitializedLabelKey,
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"true"},
								},
							},
							ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("1"),
							}},
						},
					},
				)
				ExpectApplied(ctx, env.Client, nodePool, ds1)
				Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(ds1), ds1)).To(Succeed())

				// Daemonset with node affinity for `karpenter.sh/registered`
				ds2 := test.DaemonSet(
					test.DaemonSetOptions{
						PodOptions: test.PodOptions{
							NodeRequirements: []corev1.NodeSelectorRequirement{
								{
									Key:      v1.NodeRegisteredLabelKey,
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"true"},
								},
							},
							ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("1"),
							}},
						},
					},
				)
				ExpectApplied(ctx, env.Client, nodePool, ds2)
				Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(ds2), ds2)).To(Succeed())

				opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
				}}
				initialPod := test.UnschedulablePod(opts)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
				node1 := ExpectScheduled(ctx, env.Client, initialPod)

				// Verify simulation-only requirements don't leak into the created NodeClaim
				Expect(cloudProvider.CreateCalls).To(HaveLen(1))
				createdNodeClaim := cloudProvider.CreateCalls[0]
				reqs := pscheduling.NewNodeSelectorRequirementsWithMinValues(createdNodeClaim.Spec.Requirements...)
				Expect(reqs).ToNot(HaveKey(v1.NodeRegisteredLabelKey))
				Expect(reqs).ToNot(HaveKey(v1.NodeInitializedLabelKey))
				Expect(createdNodeClaim.Labels).ToNot(HaveKey(v1.NodeRegisteredLabelKey))
				Expect(createdNodeClaim.Labels).ToNot(HaveKey(v1.NodeInitializedLabelKey))

				// create our daemonset pod and manually bind it to the node
				ds1Pod := test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU: resource.MustParse("1"),
						}},
				})
				ds1Pod.OwnerReferences = append(ds1Pod.OwnerReferences, metav1.OwnerReference{
					APIVersion:         "apps/v1",
					Kind:               "DaemonSet",
					Name:               ds1.Name,
					UID:                ds1.UID,
					Controller:         new(true),
					BlockOwnerDeletion: new(true),
				})
				ExpectApplied(ctx, env.Client, nodePool, ds1Pod)

				ds2Pod := test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU: resource.MustParse("1"),
						}},
				})
				ds2Pod.OwnerReferences = append(ds2Pod.OwnerReferences, metav1.OwnerReference{
					APIVersion:         "apps/v1",
					Kind:               "DaemonSet",
					Name:               ds2.Name,
					UID:                ds2.UID,
					Controller:         new(true),
					BlockOwnerDeletion: new(true),
				})
				ExpectApplied(ctx, env.Client, nodePool, ds2Pod)

				// delete the pod so that the node is empty
				ExpectDeleted(ctx, env.Client, initialPod)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))

				for n := range cluster.Nodes() {
					dsRequests := n.DaemonSetRequests()
					available := n.Available()
					Expect(dsRequests.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 0))
					// When daemonOverhead is considered for both ds1 and ds2, a 16 CPU Node is launched,
					// whereas when only one or neither is considered, only a 4 CPU Node is launched.
					// no pods so we have the full (16 cpu - 100m overhead)
					Expect(available.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 15.9))
				}

				// manually bind the daemonset pods to the node
				ExpectManualBinding(ctx, env.Client, ds1Pod, node1)
				ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(ds1Pod))

				ExpectManualBinding(ctx, env.Client, ds2Pod, node1)
				ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(ds2Pod))

				for n := range cluster.Nodes() {
					dsRequests := n.DaemonSetRequests()
					available := n.Available()
					Expect(dsRequests.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 2))
					// only the DS pods are bound, so available is reduced by two and the DS requested is incremented by two
					Expect(available.Cpu().AsApproximateFloat64()).To(BeNumerically("~", 13.9))
				}
			})
		})
		// nolint:gosec
		It("should pack in-flight nodes before launching new nodes", func() {
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
				fake.NewInstanceType("medium",
					fake.WithResources(corev1.ResourceList{
						// enough CPU for four pods + a bit of overhead
						corev1.ResourceCPU:  resource.MustParse("4.25"),
						corev1.ResourcePods: resource.MustParse("4"),
					}),
				),
			}
			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("1"),
				},
			}}

			ExpectApplied(ctx, env.Client, nodePool)

			// scheduling in multiple batches random sets of pods
			for range 10 {
				initialPods := test.UnschedulablePods(opts, rand.Intn(10))
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPods...)
				for _, pod := range initialPods {
					node := ExpectScheduled(ctx, env.Client, pod)
					ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))
				}
			}

			// due to the in-flight node support, we should pack existing nodes before launching new node. The end result
			// is that we should only have some spare capacity on our final node
			nodesWithCPUFree := 0
			for n := range cluster.Nodes() {
				available := n.Available()
				if available.Cpu().AsApproximateFloat64() >= 1 {
					nodesWithCPUFree++
				}
			}
			Expect(nodesWithCPUFree).To(BeNumerically("<=", 1))
		})
		It("should not launch a second node if there is an in-flight node that can support the pod (#2011)", func() {
			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			}}

			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(opts)
			ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, prov, pod)
			var nodes corev1.NodeList
			Expect(env.Client.List(ctx, &nodes)).To(Succeed())
			Expect(nodes.Items).To(HaveLen(1))
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(&nodes.Items[0]))

			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse}}
			ExpectApplied(ctx, env.Client, pod)
			ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, prov, pod)
			Expect(env.Client.List(ctx, &nodes)).To(Succeed())
			// shouldn't create a second node
			Expect(nodes.Items).To(HaveLen(1))
		})
		It("should order initialized nodes for scheduling uninitialized nodes when all other nodes are inflight", func() {
			ExpectApplied(ctx, env.Client, nodePool)

			var nodeClaims []*v1.NodeClaim
			var node *corev1.Node
			//nolint:gosec
			elem := rand.Intn(100) // The nodeclaim/node that will be marked as initialized
			for i := range 100 {
				nc := test.NodeClaim(v1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							v1.NodePoolLabelKey: nodePool.Name,
						},
					},
				})
				ExpectApplied(ctx, env.Client, nc)
				if i == elem {
					nc, node = ExpectNodeClaimDeployedAndStateUpdated(ctx, env.Client, cluster, cloudProvider, nc)
				} else {
					var err error
					nc, err = ExpectNodeClaimDeployedNoNode(ctx, env.Client, cloudProvider, nc)
					cluster.UpdateNodeClaim(nc)
					Expect(err).ToNot(HaveOccurred())
				}
				nodeClaims = append(nodeClaims, nc)
			}

			// Make one of the nodes and nodeClaims initialized
			ExpectMakeNodeClaimsInitialized(ctx, env.Client, env.Clock, nodeClaims[elem])
			ExpectMakeNodesInitialized(ctx, env.Client, env.Clock, node)
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaims[elem]))
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			pod := test.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			scheduledNode := ExpectScheduled(ctx, env.Client, pod)

			// Expect that the scheduled node is equal to node3 since it's initialized
			Expect(scheduledNode.Name).To(Equal(node.Name))
		})
		It("should schedule pods with the same host port to different nodes", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pods := []*corev1.Pod{
				test.UnschedulablePod(test.PodOptions{HostPorts: []int32{8080}}),
				test.UnschedulablePod(test.PodOptions{HostPorts: []int32{8080}}),
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			node1 := ExpectScheduled(ctx, env.Client, pods[0])
			node2 := ExpectScheduled(ctx, env.Client, pods[1])
			Expect(node1.Name).ToNot(Equal(node2.Name))
		})
		It("should schedule pods with the same native sidecar host port to different nodes", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pods := []*corev1.Pod{
				test.UnschedulablePod(),
				test.UnschedulablePod(),
			}
			for _, pod := range pods {
				pod.Spec.InitContainers = []corev1.Container{{
					Name:          "sidecar",
					Image:         "registry.k8s.io/pause:3.10",
					RestartPolicy: new(corev1.ContainerRestartPolicyAlways),
					Ports: []corev1.ContainerPort{{
						ContainerPort: 8080,
						HostPort:      8080,
						Protocol:      corev1.ProtocolTCP,
					}},
				}}
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			node1 := ExpectScheduled(ctx, env.Client, pods[0])
			node2 := ExpectScheduled(ctx, env.Client, pods[1])
			Expect(node1.Name).ToNot(Equal(node2.Name))
		})
	})

	Describe("Existing Nodes", func() {
		It("should schedule a pod to an existing node unowned by Karpenter", func() {
			node := test.Node(test.NodeOptions{
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("10"),
					corev1.ResourceMemory: resource.MustParse("10Gi"),
					corev1.ResourcePods:   resource.MustParse("110"),
				},
			})
			ExpectApplied(ctx, env.Client, node)
			ExpectMakeNodesInitialized(ctx, env.Client, env.Clock, node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Requests: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			}}
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(opts)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			scheduledNode := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Name).To(Equal(scheduledNode.Name))
		})
		It("should schedule multiple pods to an existing node unowned by Karpenter", func() {
			node := test.Node(test.NodeOptions{
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("10"),
					corev1.ResourceMemory: resource.MustParse("100Gi"),
					corev1.ResourcePods:   resource.MustParse("110"),
				},
			})
			ExpectApplied(ctx, env.Client, node)
			ExpectMakeNodesInitialized(ctx, env.Client, env.Clock, node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Requests: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			}}
			ExpectApplied(ctx, env.Client, nodePool)
			pods := test.UnschedulablePods(opts, 100)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)

			for _, pod := range pods {
				scheduledNode := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Name).To(Equal(scheduledNode.Name))
			}
		})
		It("should order initialized nodes for scheduling uninitialized nodes", func() {
			ExpectApplied(ctx, env.Client, nodePool)

			var nodeClaims []*v1.NodeClaim
			var nodes []*corev1.Node
			for range 100 {
				nc := test.NodeClaim(v1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							v1.NodePoolLabelKey: nodePool.Name,
						},
					},
				})
				ExpectApplied(ctx, env.Client, nc)
				nc, n := ExpectNodeClaimDeployedAndStateUpdated(ctx, env.Client, cluster, cloudProvider, nc)
				nodeClaims = append(nodeClaims, nc)
				nodes = append(nodes, n)
			}

			// Make one of the nodes and nodeClaims initialized
			elem := rand.Intn(100) //nolint:gosec
			ExpectMakeNodeClaimsInitialized(ctx, env.Client, env.Clock, nodeClaims[elem])
			ExpectMakeNodesInitialized(ctx, env.Client, env.Clock, nodes[elem])
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaims[elem]))
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(nodes[elem]))

			pod := test.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			scheduledNode := ExpectScheduled(ctx, env.Client, pod)

			// Expect that the scheduled node is equal to the ready node since it's initialized
			Expect(scheduledNode.Name).To(Equal(nodes[elem].Name))
		})
		It("should consider a pod incompatible with an existing node but compatible with NodePool", func() {
			nodeClaim, node := test.NodeClaimAndNode(v1.NodeClaim{
				Status: v1.NodeClaimStatus{
					Allocatable: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10"),
						corev1.ResourceMemory: resource.MustParse("10Gi"),
						corev1.ResourcePods:   resource.MustParse("110"),
					},
				},
			})
			ExpectApplied(ctx, env.Client, nodeClaim, node)
			ExpectMakeNodeClaimsInitialized(ctx, env.Client, env.Clock, nodeClaim)
			ExpectMakeNodesInitialized(ctx, env.Client, env.Clock, node)

			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			pod := test.UnschedulablePod(test.PodOptions{
				NodeRequirements: []corev1.NodeSelectorRequirement{
					{
						Key:      corev1.LabelTopologyZone,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"test-zone-1"},
					},
				},
			})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)

			ExpectApplied(ctx, env.Client, nodePool)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectScheduled(ctx, env.Client, pod)
		})
		// TEMPORARY: remove with overhead_compat.go and the PodOverheadDoubleCounting feature gate (kubernetes/kubernetes#143257).
		Context("PodOverheadAccounting", func() {
			// Each pod requests 2500Mi + 256Mi RuntimeClass overhead, so it's counted as 2756Mi (Standard) or 3012Mi
			// (overhead counted twice).
			var runtimeClass *nodev1.RuntimeClass
			var node *corev1.Node
			podOptions := func(podLevel bool) test.PodOptions {
				opts := test.PodOptions{Overhead: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")}}
				if podLevel {
					opts.PodResourceRequirements = corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2500Mi")}}
				} else {
					opts.ResourceRequirements = corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2500Mi")}}
				}
				return opts
			}
			withRuntimeClass := func(pod *corev1.Pod) *corev1.Pod {
				pod.Spec.RuntimeClassName = &runtimeClass.Name
				return pod
			}
			// bindPods binds count overhead pods to the existing node and syncs them into cluster state
			bindPods := func(count int, podLevel bool) {
				GinkgoHelper()
				for range count {
					pod := withRuntimeClass(test.Pod(podOptions(podLevel)))
					ExpectApplied(ctx, env.Client, pod)
					ExpectManualBinding(ctx, env.Client, pod, node)
					ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(pod))
				}
			}
			// expectProvisioned provisions an overhead pod. If it doesn't fit on the existing node, the new NodeClaim must
			// request newNodeClaimMemory, which includes the pod's duplicated overhead and any DaemonSet requests.
			expectProvisioned := func(podLevel bool, toExistingNode bool, newNodeClaimMemory string) {
				GinkgoHelper()
				pod := withRuntimeClass(test.UnschedulablePod(podOptions(podLevel)))
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				scheduledNode := ExpectScheduled(ctx, env.Client, pod)
				if toExistingNode {
					Expect(scheduledNode.Name).To(Equal(node.Name))
					Expect(cloudProvider.CreateCalls).To(BeEmpty())
				} else {
					Expect(scheduledNode.Name).ToNot(Equal(node.Name))
					Expect(cloudProvider.CreateCalls).To(HaveLen(1))
					memory := cloudProvider.CreateCalls[0].Spec.Resources.Requests[corev1.ResourceMemory]
					Expect(memory.Cmp(resource.MustParse(newNodeClaimMemory))).To(Equal(0), "got %s, expected %s", memory.String(), newNodeClaimMemory)
				}
			}

			BeforeEach(func() {
				runtimeClass = &nodev1.RuntimeClass{
					ObjectMeta: metav1.ObjectMeta{Name: "overhead-test"},
					Handler:    "overhead-test",
					Overhead:   &nodev1.Overhead{PodFixed: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")}},
				}
				node = test.Node(test.NodeOptions{
					Allocatable: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("64"),
						corev1.ResourceMemory: resource.MustParse("28813Mi"),
						corev1.ResourcePods:   resource.MustParse("110"),
					},
				})
				ExpectApplied(ctx, env.Client, nodePool, runtimeClass, node)
				ExpectMakeNodesInitialized(ctx, env.Client, env.Clock, node)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))
			})
			AfterEach(func() {
				resources.SetPodOverheadAccounting(resources.PodOverheadAccountingStandard)
			})

			// With 9 pods bound, 28813Mi - 9*2756Mi = 4009Mi is left for a 2756Mi pod under Standard accounting, but
			// 28813Mi - 9*3012Mi = 1705Mi is left for a 3012Mi pod when overhead is counted twice.
			DescribeTable("should only schedule to the existing node when it fits with the configured overhead accounting",
				func(mode resources.PodOverheadAccounting, podLevel bool, toExistingNode bool) {
					if podLevel && env.Version.Minor() < 34 {
						Skip("Pod level resources is only on by default starting in K8s version >= 1.34.x")
					}
					resources.SetPodOverheadAccounting(mode)
					bindPods(9, podLevel)
					expectProvisioned(podLevel, toExistingNode, "3012Mi")
				},
				Entry("Standard, container-level requests", resources.PodOverheadAccountingStandard, false, true),
				Entry("Standard, pod-level requests", resources.PodOverheadAccountingStandard, true, true),
				Entry("DoubleCount (1.37), container-level requests", resources.PodOverheadAccountingDoubleCount, false, false),
				Entry("DoubleCount (1.37), pod-level requests", resources.PodOverheadAccountingDoubleCount, true, false),
				Entry("DoubleCountPodLevel (1.36), container-level requests", resources.PodOverheadAccountingDoubleCountPodLevel, false, true),
				Entry("DoubleCountPodLevel (1.36), pod-level requests", resources.PodOverheadAccountingDoubleCountPodLevel, true, false),
			)

			// With 8 pods bound and a 2000Mi DaemonSet (no RuntimeClass) not yet on the node:
			// Standard: 28813Mi - 8*2756Mi - 2000Mi = 4765Mi >= 2756Mi, so the pod fits.
			// DoubleCount: 28813Mi - 8*3012Mi - 2000Mi = 2717Mi < 3012Mi, so it doesn't, even though it would without the
			// DaemonSet (4717Mi).
			DescribeTable("should account for remaining daemonset requests together with duplicated overhead",
				func(mode resources.PodOverheadAccounting, withDaemonSet bool, toExistingNode bool) {
					resources.SetPodOverheadAccounting(mode)
					if withDaemonSet {
						ExpectApplied(ctx, env.Client, test.DaemonSet(test.DaemonSetOptions{PodOptions: test.PodOptions{
							ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2000Mi")}},
						}}))
					}
					bindPods(8, false)
					expectProvisioned(false, toExistingNode, "5012Mi")
				},
				Entry("Standard with a DaemonSet", resources.PodOverheadAccountingStandard, true, true),
				Entry("DoubleCount without a DaemonSet", resources.PodOverheadAccountingDoubleCount, false, true),
				Entry("DoubleCount with a DaemonSet", resources.PodOverheadAccountingDoubleCount, true, false),
			)

			// The node offers 40 example.com/sandbox and 20 pods with 1 example.com/sandbox overhead each are bound:
			// Standard: 20*1 + 1 = 21 <= 40, so the pod fits.
			// DoubleCount: 20*2 = 40 is used and the pod needs 2 more, so it doesn't.
			DescribeTable("should account for duplicated extended-resource overhead",
				func(mode resources.PodOverheadAccounting, podLevel bool, toExistingNode bool) {
					if podLevel && env.Version.Minor() < 34 {
						Skip("Pod level resources is only on by default starting in K8s version >= 1.34.x")
					}
					const extendedResource = corev1.ResourceName("example.com/sandbox")
					resources.SetPodOverheadAccounting(mode)
					// Only this instance type offers the extended resource, so a new NodeClaim must use it.
					cloudProvider.InstanceTypes = append(cloudProvider.InstanceTypes, fake.NewInstanceType("extended-resource-instance-type",
						fake.WithResources(corev1.ResourceList{extendedResource: resource.MustParse("40")}),
					))
					extendedRuntimeClass := &nodev1.RuntimeClass{
						ObjectMeta: metav1.ObjectMeta{Name: "overhead-test-extended"},
						Handler:    "overhead-test-extended",
						Overhead:   &nodev1.Overhead{PodFixed: corev1.ResourceList{extendedResource: resource.MustParse("1")}},
					}
					node = ExpectExists(ctx, env.Client, node)
					node.Status.Capacity[extendedResource] = resource.MustParse("40")
					node.Status.Allocatable[extendedResource] = resource.MustParse("40")
					ExpectApplied(ctx, env.Client, extendedRuntimeClass, node)
					ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

					requests := corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("10Mi"),
					}}
					podOptions := test.PodOptions{Overhead: corev1.ResourceList{extendedResource: resource.MustParse("1")}}
					if podLevel {
						podOptions.PodResourceRequirements = requests
					} else {
						podOptions.ResourceRequirements = requests
					}
					for range 20 {
						pod := test.Pod(podOptions)
						pod.Spec.RuntimeClassName = &extendedRuntimeClass.Name
						ExpectApplied(ctx, env.Client, pod)
						ExpectManualBinding(ctx, env.Client, pod, node)
						ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(pod))
					}

					pod := test.UnschedulablePod(podOptions)
					pod.Spec.RuntimeClassName = &extendedRuntimeClass.Name
					ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
					scheduledNode := ExpectScheduled(ctx, env.Client, pod)
					if toExistingNode {
						Expect(scheduledNode.Name).To(Equal(node.Name))
						Expect(cloudProvider.CreateCalls).To(BeEmpty())
					} else {
						Expect(scheduledNode.Name).ToNot(Equal(node.Name))
						Expect(cloudProvider.CreateCalls).To(HaveLen(1))
						Expect(scheduledNode.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "extended-resource-instance-type"))
					}
				},
				Entry("Standard", resources.PodOverheadAccountingStandard, false, true),
				Entry("DoubleCountPodLevel (1.36) with pod-level cpu and memory requests doesn't duplicate extended-resource overhead", resources.PodOverheadAccountingDoubleCountPodLevel, true, true),
				Entry("DoubleCount (1.37)", resources.PodOverheadAccountingDoubleCount, false, false),
			)
		})
		Context("Daemonsets", func() {
			It("should not subtract daemonset overhead that is not strictly compatible with an existing node", func() {
				nodeClaim, node := test.NodeClaimAndNode(v1.NodeClaim{
					Status: v1.NodeClaimStatus{
						Allocatable: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
							corev1.ResourcePods:   resource.MustParse("110"),
						},
					},
				})
				// This DaemonSet is not compatible with the existing NodeClaim/Node
				ds := test.DaemonSet(
					test.DaemonSetOptions{PodOptions: test.PodOptions{
						ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100"),
							corev1.ResourceMemory: resource.MustParse("100Gi")},
						},
						NodeRequirements: []corev1.NodeSelectorRequirement{
							{
								Key:      corev1.LabelTopologyZone,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"test-zone-1"},
							},
						},
					}},
				)
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, ds)
				ExpectMakeNodeClaimsInitialized(ctx, env.Client, env.Clock, nodeClaim)
				ExpectMakeNodesInitialized(ctx, env.Client, env.Clock, node)

				ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

				pod := test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi")},
					},
				})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				scheduledNode := ExpectScheduled(ctx, env.Client, pod)
				Expect(scheduledNode.Name).To(Equal(node.Name))

				// Add another pod and expect that pod not to schedule against a nodePool since we will model the DS against the nodePool
				// In this case, the DS overhead will take over the entire capacity for every "theoretical node" so we can't schedule a new pod to any new Node
				pod2 := test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi")},
					},
				})
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod2)
				ExpectNotScheduled(ctx, env.Client, pod2)
			})
		})
	})

	Describe("No Pre-Binding", func() {
		It("should not bind pods to nodes", func() {
			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			}}

			var nodeList corev1.NodeList
			// shouldn't have any nodes
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			Expect(nodeList.Items).To(HaveLen(0))

			ExpectApplied(ctx, env.Client, nodePool)
			initialPod := test.UnschedulablePod(opts)
			ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			ExpectNotScheduled(ctx, env.Client, initialPod)

			// should launch a single node
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			Expect(nodeList.Items).To(HaveLen(1))
			node1 := &nodeList.Items[0]

			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))
			secondPod := test.UnschedulablePod(opts)
			ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
			ExpectNotScheduled(ctx, env.Client, secondPod)
			// shouldn't create a second node as it can bind to the existingNodes node
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			Expect(nodeList.Items).To(HaveLen(1))
		})
		It("should handle resource zeroing of extended resources by kubelet", func() {
			// Issue #1459
			opts := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU:      resource.MustParse("10m"),
					fake.ResourceGPUVendorA: resource.MustParse("1"),
				},
			}}

			var nodeList corev1.NodeList
			// shouldn't have any nodes
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			Expect(nodeList.Items).To(HaveLen(0))

			ExpectApplied(ctx, env.Client, nodePool)
			initialPod := test.UnschedulablePod(opts)
			ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			ExpectNotScheduled(ctx, env.Client, initialPod)

			// should launch a single node
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			Expect(nodeList.Items).To(HaveLen(1))
			node1 := &nodeList.Items[0]

			// simulate kubelet zeroing out the extended resources on the node at startup
			node1.Status.Capacity = map[corev1.ResourceName]resource.Quantity{
				fake.ResourceGPUVendorA: resource.MustParse("0"),
			}
			node1.Status.Allocatable = map[corev1.ResourceName]resource.Quantity{
				fake.ResourceGPUVendorB: resource.MustParse("0"),
			}

			ExpectApplied(ctx, env.Client, node1)

			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node1))
			secondPod := test.UnschedulablePod(opts)
			ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, prov, secondPod)
			ExpectNotScheduled(ctx, env.Client, secondPod)
			// shouldn't create a second node as it can bind to the existingNodes node
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			Expect(nodeList.Items).To(HaveLen(1))
		})
		It("should respect self pod affinity without pod binding (zone)", func() {
			// Issue #1975
			affLabels := map[string]string{"security": "s2"}

			pods := test.UnschedulablePods(test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Labels: affLabels,
				},
				PodRequirements: []corev1.PodAffinityTerm{{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: affLabels,
					},
					TopologyKey: corev1.LabelTopologyZone,
				}},
			}, 2)
			ExpectApplied(ctx, env.Client, nodePool)
			ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, prov, pods[0])
			var nodeList corev1.NodeList
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			for i := range nodeList.Items {
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(&nodeList.Items[i]))
			}
			// the second pod can schedule against the in-flight node, but for that to work we need to be careful
			// in how we fulfill the self-affinity by taking the existing node's domain as a preference over any
			// random viable domain
			ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, prov, pods[1])
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			Expect(nodeList.Items).To(HaveLen(1))
		})
	})

	Describe("VolumeUsage", func() {
		BeforeEach(func() {
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
				fake.NewInstanceType("instance-type",
					fake.WithResources(map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:  resource.MustParse("1024"),
						corev1.ResourcePods: resource.MustParse("1024"),
					}),
				),
			}
			nodePool.Spec.Limits = nil
		})
		It("should launch multiple nodes if required due to volume limits", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			initialPod := test.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node := ExpectScheduled(ctx, env.Client, initialPod)
			csiNode := &storagev1.CSINode{
				ObjectMeta: metav1.ObjectMeta{
					Name: node.Name,
				},
				Spec: storagev1.CSINodeSpec{
					Drivers: []storagev1.CSINodeDriver{
						{
							Name:   csiProvider,
							NodeID: "fake-node-id",
							Allocatable: &storagev1.VolumeNodeResources{
								Count: new(int32(10)),
							},
						},
					},
				},
			}
			ExpectApplied(ctx, env.Client, csiNode)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta:        metav1.ObjectMeta{Name: "my-storage-class"},
				Provisioner:       new(csiProvider),
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				Zones:             []string{"test-zone-1"}})
			ExpectApplied(ctx, env.Client, sc)

			var pods []*corev1.Pod
			for i := range 6 {
				pvcA := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					StorageClassName: new("my-storage-class"),
					ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-a-%d", i)},
				})
				pvcB := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					StorageClassName: new("my-storage-class"),
					ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-b-%d", i)},
				})
				ExpectApplied(ctx, env.Client, pvcA, pvcB)
				pods = append(pods, test.UnschedulablePod(test.PodOptions{
					PersistentVolumeClaims: []string{pvcA.Name, pvcB.Name},
				}))
			}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			var nodeList corev1.NodeList
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			// we need to create a new node as the in-flight one can only contain 5 pods due to the CSINode volume limit
			Expect(nodeList.Items).To(HaveLen(2))
		})
		It("should launch a single node if all pods use the same PVC", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			initialPod := test.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node := ExpectScheduled(ctx, env.Client, initialPod)
			csiNode := &storagev1.CSINode{
				ObjectMeta: metav1.ObjectMeta{
					Name: node.Name,
				},
				Spec: storagev1.CSINodeSpec{
					Drivers: []storagev1.CSINodeDriver{
						{
							Name:   csiProvider,
							NodeID: "fake-node-id",
							Allocatable: &storagev1.VolumeNodeResources{
								Count: new(int32(10)),
							},
						},
					},
				},
			}
			ExpectApplied(ctx, env.Client, csiNode)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta:  metav1.ObjectMeta{Name: "my-storage-class"},
				Provisioner: new(csiProvider),
				Zones:       []string{"test-zone-1"}})
			ExpectApplied(ctx, env.Client, sc)

			pv := test.PersistentVolume(test.PersistentVolumeOptions{
				ObjectMeta: metav1.ObjectMeta{Name: "my-volume"},
				Zones:      []string{"test-zone-1"}})

			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta:       metav1.ObjectMeta{Name: "my-claim"},
				StorageClassName: new("my-storage-class"),
				VolumeName:       pv.Name,
			})
			ExpectApplied(ctx, env.Client, pv, pvc)

			var pods []*corev1.Pod
			for range 100 {
				pods = append(pods, test.UnschedulablePod(test.PodOptions{
					PersistentVolumeClaims: []string{pvc.Name},
				}))
			}
			ExpectApplied(ctx, env.Client, nodePool)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			var nodeList corev1.NodeList
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			// 100 of the same PVC should all be schedulable on the same node
			Expect(nodeList.Items).To(HaveLen(1))
		})
		It("should not fail for NFS volumes", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			initialPod := test.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node := ExpectScheduled(ctx, env.Client, initialPod)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			pv := test.PersistentVolume(test.PersistentVolumeOptions{
				ObjectMeta:       metav1.ObjectMeta{Name: "my-volume"},
				StorageClassName: "nfs",
				Zones:            []string{"test-zone-1"}})
			pv.Spec.NFS = &corev1.NFSVolumeSource{
				Server: "fake.server",
				Path:   "/some/path",
			}
			pv.Spec.CSI = nil

			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta:       metav1.ObjectMeta{Name: "my-claim"},
				VolumeName:       pv.Name,
				StorageClassName: new(""),
			})
			ExpectApplied(ctx, env.Client, pv, pvc)

			var pods []*corev1.Pod
			for range 5 {
				pods = append(pods, test.UnschedulablePod(test.PodOptions{
					PersistentVolumeClaims: []string{pvc.Name, pvc.Name},
				}))
			}
			ExpectApplied(ctx, env.Client, nodePool)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)

			var nodeList corev1.NodeList
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			// 5 of the same PVC should all be schedulable on the same node
			Expect(nodeList.Items).To(HaveLen(1))
		})
		Context("InstanceType VolumeAttachmentLimits", func() {
			var storageClass *storagev1.StorageClass
			BeforeEach(func() {
				cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
					fake.NewInstanceType("limited-instance-type",
						fake.WithResources(map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:  resource.MustParse("1024"),
							corev1.ResourcePods: resource.MustParse("1024"),
						}),
						fake.WithVolumeAttachmentLimits(map[string]int{csiProvider: 10}),
					),
				}
				storageClass = test.StorageClass(test.StorageClassOptions{
					ObjectMeta:        metav1.ObjectMeta{Name: "my-storage-class"},
					Provisioner:       new(csiProvider),
					VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
					Zones:             []string{"test-zone-1"},
				})
			})
			It("should launch enough nodes for all pods in a single scheduling loop", func() {
				ExpectApplied(ctx, env.Client, nodePool, storageClass)
				var pods []*corev1.Pod
				for i := range 100 {
					pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
						StorageClassName: new("my-storage-class"),
						ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-%d", i)},
					})
					ExpectApplied(ctx, env.Client, pvc)
					pods = append(pods, test.UnschedulablePod(test.PodOptions{
						PersistentVolumeClaims: []string{pvc.Name},
					}))
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				var nodeList corev1.NodeList
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
				// each node supports 10 attachments, so 100 pods with one PVC each require 10 nodes which
				// should all be created in a single scheduling loop
				Expect(nodeList.Items).To(HaveLen(10))
			})
			DescribeTable("should use instance type limits until the CSINode driver is published",
				func(registered bool) {
					ExpectApplied(ctx, env.Client, nodePool, storageClass)
					nodeClaim := test.NodeClaim(v1.NodeClaim{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{v1.NodePoolLabelKey: nodePool.Name},
						},
					})
					ExpectApplied(ctx, env.Client, nodeClaim)
					if registered {
						ExpectNodeClaimDeployedAndStateUpdated(ctx, env.Client, cluster, cloudProvider, nodeClaim)
					} else {
						var err error
						nodeClaim, err = ExpectNodeClaimDeployedNoNode(ctx, env.Client, cloudProvider, nodeClaim)
						Expect(err).ToNot(HaveOccurred())
						cluster.UpdateNodeClaim(nodeClaim)
					}

					var pods []*corev1.Pod
					for i := range 11 {
						pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
							StorageClassName: new(storageClass.Name),
							ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-%d", i)},
						})
						ExpectApplied(ctx, env.Client, pvc)
						pods = append(pods, test.UnschedulablePod(test.PodOptions{
							PersistentVolumeClaims: []string{pvc.Name},
						}))
					}
					ExpectProvisionedNoBinding(ctx, env.Client, cluster, cloudProvider, prov, pods...)
					Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(2))
				},
				Entry("before node registration", false),
				Entry("after node registration", true),
			)
			It("should account for pods with multiple volumes", func() {
				ExpectApplied(ctx, env.Client, nodePool, storageClass)
				var pods []*corev1.Pod
				for i := range 6 {
					pvcA := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
						StorageClassName: new("my-storage-class"),
						ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-a-%d", i)},
					})
					pvcB := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
						StorageClassName: new("my-storage-class"),
						ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-b-%d", i)},
					})
					ExpectApplied(ctx, env.Client, pvcA, pvcB)
					pods = append(pods, test.UnschedulablePod(test.PodOptions{
						PersistentVolumeClaims: []string{pvcA.Name, pvcB.Name},
					}))
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				var nodeList corev1.NodeList
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
				// each node can only hold 5 of the 6 pods due to the volume limit
				Expect(nodeList.Items).To(HaveLen(2))
			})
			It("should count each PVC once when shared by multiple pods", func() {
				ExpectApplied(ctx, env.Client, nodePool, storageClass)
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					StorageClassName: new("my-storage-class"),
					ObjectMeta:       metav1.ObjectMeta{Name: "my-claim"},
				})
				ExpectApplied(ctx, env.Client, pvc)
				var pods []*corev1.Pod
				for range 100 {
					pods = append(pods, test.UnschedulablePod(test.PodOptions{
						PersistentVolumeClaims: []string{pvc.Name},
					}))
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				var nodeList corev1.NodeList
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
				// 100 pods sharing the same PVC only require a single volume attachment
				Expect(nodeList.Items).To(HaveLen(1))
			})
			It("should not limit volumes for drivers without a declared limit", func() {
				cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
					fake.NewInstanceType("instance-type",
						fake.WithResources(map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:  resource.MustParse("1024"),
							corev1.ResourcePods: resource.MustParse("1024"),
						}),
						fake.WithVolumeAttachmentLimits(map[string]int{"other.csi.provider": 1}),
					),
				}
				ExpectApplied(ctx, env.Client, nodePool, storageClass)
				var pods []*corev1.Pod
				for i := range 20 {
					pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
						StorageClassName: new("my-storage-class"),
						ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-%d", i)},
					})
					ExpectApplied(ctx, env.Client, pvc)
					pods = append(pods, test.UnschedulablePod(test.PodOptions{
						PersistentVolumeClaims: []string{pvc.Name},
					}))
				}
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
				var nodeList corev1.NodeList
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
				// the declared limit is for a different driver, so the pods' volumes are not limited
				Expect(nodeList.Items).To(HaveLen(1))
			})
			It("should not schedule pods which exceed the volume limits of every instance type", func() {
				ExpectApplied(ctx, env.Client, nodePool, storageClass)
				var claimNames []string
				for i := range 11 {
					pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
						StorageClassName: new("my-storage-class"),
						ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-%d", i)},
					})
					ExpectApplied(ctx, env.Client, pvc)
					claimNames = append(claimNames, pvc.Name)
				}
				pod := test.UnschedulablePod(test.PodOptions{
					PersistentVolumeClaims: claimNames,
				})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				ExpectNotScheduled(ctx, env.Client, pod)
			})
			It("should filter out instance types which cannot support the pod's volumes", func() {
				cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
					// cheaper, but can't support the pod's volumes
					fake.NewInstanceType("small-limit",
						fake.WithResources(map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:  resource.MustParse("16"),
							corev1.ResourcePods: resource.MustParse("1024"),
						}),
						fake.WithVolumeAttachmentLimits(map[string]int{csiProvider: 2}),
					),
					fake.NewInstanceType("large-limit",
						fake.WithResources(map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:  resource.MustParse("1024"),
							corev1.ResourcePods: resource.MustParse("1024"),
						}),
						fake.WithVolumeAttachmentLimits(map[string]int{csiProvider: 20}),
					),
				}
				ExpectApplied(ctx, env.Client, nodePool, storageClass)
				var claimNames []string
				for i := range 5 {
					pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
						StorageClassName: new("my-storage-class"),
						ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-%d", i)},
					})
					ExpectApplied(ctx, env.Client, pvc)
					claimNames = append(claimNames, pvc.Name)
				}
				pod := test.UnschedulablePod(test.PodOptions{
					PersistentVolumeClaims: claimNames,
				})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("large-limit"))
			})
			It("should filter out instance types which cannot support all of the pod's volumes across multiple CSI drivers", func() {
				const localCSIProvider = "local.csi.provider"
				cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
					fake.NewInstanceType("partial-support",
						fake.WithResources(map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:  resource.MustParse("16"),
							corev1.ResourcePods: resource.MustParse("1024"),
						}),
						fake.WithVolumeAttachmentLimits(map[string]int{csiProvider: 10, localCSIProvider: 1}),
					),
					fake.NewInstanceType("full-support",
						fake.WithResources(map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:  resource.MustParse("1024"),
							corev1.ResourcePods: resource.MustParse("1024"),
						}),
						fake.WithVolumeAttachmentLimits(map[string]int{csiProvider: 10, localCSIProvider: 10}),
					),
				}
				localStorageClass := test.StorageClass(test.StorageClassOptions{
					ObjectMeta:        metav1.ObjectMeta{Name: "local-storage-class"},
					Provisioner:       new(localCSIProvider),
					VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
					Zones:             []string{"test-zone-1"},
				})
				ExpectApplied(ctx, env.Client, nodePool, storageClass, localStorageClass)
				var claimNames []string
				for i := range 2 {
					pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
						StorageClassName: new("my-storage-class"),
						ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-claim-%d", i)},
					})
					localPVC := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
						StorageClassName: new("local-storage-class"),
						ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("my-local-claim-%d", i)},
					})
					ExpectApplied(ctx, env.Client, pvc, localPVC)
					claimNames = append(claimNames, pvc.Name, localPVC.Name)
				}
				pod := test.UnschedulablePod(test.PodOptions{
					PersistentVolumeClaims: claimNames,
				})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("full-support"))
			})
		})
		It("should schedule pods using a PV with multiple zones", func() {
			// Use multiple node selector terms so the PV zones are ORed.
			nodeSelectorTerms := []corev1.NodeSelectorTerm{
				{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}}}},
				{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-2"}}}},
			}

			// Create two pods using separate PVCs with anti-affinity to force them into different zones
			var pods []*corev1.Pod
			for i := range 2 {
				pv := test.PersistentVolume(test.PersistentVolumeOptions{
					ObjectMeta:        metav1.ObjectMeta{Name: fmt.Sprintf("multi-zone-pv-%d", i)},
					NodeSelectorTerms: nodeSelectorTerms,
				})
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("multi-zone-pvc-%d", i)},
					VolumeName: pv.Name,
				})
				ExpectApplied(ctx, env.Client, pv, pvc)

				pods = append(pods, test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Name:   fmt.Sprintf("pod-%d", i),
						Labels: map[string]string{"app": "multi-zone-app"},
					},
					PersistentVolumeClaims: []string{pvc.Name},
					PodAntiRequirements: []corev1.PodAffinityTerm{{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"app": "multi-zone-app"},
						},
						TopologyKey: corev1.LabelTopologyZone,
					}},
				}))
			}

			ExpectApplied(ctx, env.Client, nodePool)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)

			// Verify that nodes are created in different zones
			node0 := ExpectScheduled(ctx, env.Client, pods[0])
			node1 := ExpectScheduled(ctx, env.Client, pods[1])

			Expect(node0.Labels[corev1.LabelTopologyZone]).To(BeElementOf("test-zone-1", "test-zone-2"))
			Expect(node1.Labels[corev1.LabelTopologyZone]).To(BeElementOf("test-zone-1", "test-zone-2"))
			Expect(node0.Labels[corev1.LabelTopologyZone]).ToNot(Equal(node1.Labels[corev1.LabelTopologyZone]))
		})
		DescribeTable("should preserve unconstrained PV alternatives after ignoring hostname affinity",
			func(volumeOptions test.PersistentVolumeOptions) {
				volumeOptions.ObjectMeta = metav1.ObjectMeta{Name: "hostname-or-zone-pv"}
				volumeOptions.NodeSelectorTerms = []corev1.NodeSelectorTerm{
					{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{"existing-host"}}}},
					{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"invalid-zone"}}}},
				}
				pv := test.PersistentVolume(volumeOptions)
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					ObjectMeta: metav1.ObjectMeta{Name: "hostname-or-zone-pvc"},
					VolumeName: pv.Name,
				})
				pod := test.UnschedulablePod(test.PodOptions{
					ObjectMeta:             metav1.ObjectMeta{Name: "hostname-or-zone-pod"},
					PersistentVolumeClaims: []string{pvc.Name},
				})

				ExpectApplied(ctx, env.Client, nodePool, pv, pvc, pod)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)

				ExpectScheduled(ctx, env.Client, pod)
			},
			Entry("for local volumes", test.PersistentVolumeOptions{UseLocal: true}),
			Entry("for hostpath volumes", test.PersistentVolumeOptions{UseHostPath: true}),
		)
		It("should schedule pods using a StorageClass with multiple zones in AllowedTopologies", func() {
			// Create a StorageClass with multiple allowed topology terms so the zones are ORed.
			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta:        metav1.ObjectMeta{Name: "multi-zone-sc"},
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				AllowedTopologies: []corev1.TopologySelectorTerm{
					{MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{Key: corev1.LabelTopologyZone, Values: []string{"test-zone-1"}}}},
					{MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{Key: corev1.LabelTopologyZone, Values: []string{"test-zone-2"}}}},
				},
			})
			ExpectApplied(ctx, env.Client, sc)

			// Create two pods with PVCs and anti-affinity to force them into different zones
			var pods []*corev1.Pod
			for i := range 2 {
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					ObjectMeta:       metav1.ObjectMeta{Name: fmt.Sprintf("multi-zone-pvc-%d", i)},
					StorageClassName: new(sc.Name),
				})
				ExpectApplied(ctx, env.Client, pvc)

				pods = append(pods, test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Name:   fmt.Sprintf("sc-pod-%d", i),
						Labels: map[string]string{"app": "multi-zone-sc-app"},
					},
					PersistentVolumeClaims: []string{pvc.Name},
					PodAntiRequirements: []corev1.PodAffinityTerm{{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"app": "multi-zone-sc-app"},
						},
						TopologyKey: corev1.LabelTopologyZone,
					}},
				}))
			}

			ExpectApplied(ctx, env.Client, nodePool)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)

			// Verify that nodes are created in different zones from the StorageClass AllowedTopologies
			node0 := ExpectScheduled(ctx, env.Client, pods[0])
			node1 := ExpectScheduled(ctx, env.Client, pods[1])

			Expect(node0.Labels[corev1.LabelTopologyZone]).To(BeElementOf("test-zone-1", "test-zone-2"))
			Expect(node1.Labels[corev1.LabelTopologyZone]).To(BeElementOf("test-zone-1", "test-zone-2"))
			Expect(node0.Labels[corev1.LabelTopologyZone]).ToNot(Equal(node1.Labels[corev1.LabelTopologyZone]))
		})
		It("should schedule pods when a valid multi-volume topology alternative remains after pruning disjoint branches", func() {
			cloudProvider.InstanceTypes = fake.InstanceTypes(5)

			scA := test.StorageClass(test.StorageClassOptions{
				ObjectMeta:        metav1.ObjectMeta{Name: "pruned-overlap-a"},
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				AllowedTopologies: []corev1.TopologySelectorTerm{
					{MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{Key: fake.ExoticInstanceLabelKey, Values: []string{"required"}}}},
					{MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{Key: fake.ExoticInstanceLabelKey, Values: []string{"optional"}}}},
				},
			})
			scB := test.StorageClass(test.StorageClassOptions{
				ObjectMeta:        metav1.ObjectMeta{Name: "pruned-overlap-b"},
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				AllowedTopologies: []corev1.TopologySelectorTerm{
					{MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{Key: corev1.LabelTopologyZone, Values: []string{"test-zone-1"}}, {Key: fake.ExoticInstanceLabelKey, Values: []string{"optional"}}}},
					{MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{Key: corev1.LabelTopologyZone, Values: []string{"test-zone-2"}}, {Key: fake.ExoticInstanceLabelKey, Values: []string{"required"}}}},
				},
			})
			pvcA := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta:       metav1.ObjectMeta{Name: "pruned-overlap-pvc-a"},
				StorageClassName: new(scA.Name),
			})
			pvcB := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta:       metav1.ObjectMeta{Name: "pruned-overlap-pvc-b"},
				StorageClassName: new(scB.Name),
			})
			pod := test.UnschedulablePod(test.PodOptions{
				ObjectMeta:             metav1.ObjectMeta{Name: "pruned-overlap-pod"},
				PersistentVolumeClaims: []string{pvcA.Name, pvcB.Name},
			})

			ExpectApplied(ctx, env.Client, nodePool, scA, scB, pvcA, pvcB, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)

			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, "test-zone-1"))
			Expect(node.Labels).To(HaveKeyWithValue(fake.ExoticInstanceLabelKey, "optional"))
		})
		It("should launch nodes for pods with ephemeral volume using the specified storage class name", func() {
			// Launch an initial pod onto a node and register the CSI Node with a volume count limit of 1
			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-storage-class",
				},
				Provisioner:       new(csiProvider),
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				Zones:             []string{"test-zone-1"}})
			// Create another default storage class that shouldn't be used and has no associated limits
			sc2 := test.StorageClass(test.StorageClassOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default-storage-class",
					Annotations: map[string]string{
						isDefaultStorageClassAnnotation: "true",
					},
				},
				Provisioner:       new("other-provider"),
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				Zones:             []string{"test-zone-1"}})

			initialPod := test.UnschedulablePod()
			// Pod has an ephemeral volume claim that has a specified storage class, so it should use the one specified
			volumeName := "tmp-ephemeral"
			initialPod.Spec.Volumes = append(initialPod.Spec.Volumes, corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							Spec: corev1.PersistentVolumeClaimSpec{
								StorageClassName: new(sc.Name),
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceStorage: resource.MustParse("1Gi"),
									},
								},
							},
						},
					},
				},
			})
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: initialPod.Namespace,
					Name:      fmt.Sprintf("%s-%s", initialPod.Name, volumeName),
				},
				StorageClassName: new(sc.Name),
			})
			ExpectApplied(ctx, env.Client, nodePool, sc, sc2, pvc, initialPod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node := ExpectScheduled(ctx, env.Client, initialPod)
			csiNode := &storagev1.CSINode{
				ObjectMeta: metav1.ObjectMeta{
					Name: node.Name,
				},
				Spec: storagev1.CSINodeSpec{
					Drivers: []storagev1.CSINodeDriver{
						{
							Name:   csiProvider,
							NodeID: "fake-node-id",
							Allocatable: &storagev1.VolumeNodeResources{
								Count: new(int32(1)),
							},
						},
						{
							Name:   "other-provider",
							NodeID: "fake-node-id",
							Allocatable: &storagev1.VolumeNodeResources{
								Count: new(int32(10)),
							},
						},
					},
				},
			}
			ExpectApplied(ctx, env.Client, csiNode)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			pod := test.UnschedulablePod()
			// Pod has an ephemeral volume claim that has a specified storage class, so it should use the one specified
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							Spec: corev1.PersistentVolumeClaimSpec{
								StorageClassName: new(sc.Name),
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceStorage: resource.MustParse("1Gi"),
									},
								},
							},
						},
					},
				},
			})
			pvc = test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: pod.Namespace,
					Name:      fmt.Sprintf("%s-%s", pod.Name, volumeName),
				},
				StorageClassName: new(sc.Name),
			})
			ExpectApplied(ctx, env.Client, nodePool, pvc, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node2 := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Name).ToNot(Equal(node2.Name))
		})
		It("should launch nodes for pods with ephemeral volume using a default storage class", func() {
			// Launch an initial pod onto a node and register the CSI Node with a volume count limit of 1
			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default-storage-class",
					Annotations: map[string]string{
						isDefaultStorageClassAnnotation: "true",
					},
				},
				Provisioner:       new(csiProvider),
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				Zones:             []string{"test-zone-1"}})

			initialPod := test.UnschedulablePod()
			// Pod has an ephemeral volume claim that has NO storage class, so it should use the default one
			volumeName := "tmp-ephemeral"
			initialPod.Spec.Volumes = append(initialPod.Spec.Volumes, corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceStorage: resource.MustParse("1Gi"),
									},
								},
							},
						},
					},
				},
			})
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: initialPod.Namespace,
					Name:      fmt.Sprintf("%s-%s", initialPod.Name, volumeName),
				},
			})
			ExpectApplied(ctx, env.Client, nodePool, sc, initialPod, pvc)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node := ExpectScheduled(ctx, env.Client, initialPod)
			csiNode := &storagev1.CSINode{
				ObjectMeta: metav1.ObjectMeta{
					Name: node.Name,
				},
				Spec: storagev1.CSINodeSpec{
					Drivers: []storagev1.CSINodeDriver{
						{
							Name:   csiProvider,
							NodeID: "fake-node-id",
							Allocatable: &storagev1.VolumeNodeResources{
								Count: new(int32(1)),
							},
						},
					},
				},
			}
			ExpectApplied(ctx, env.Client, csiNode)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			pod := test.UnschedulablePod()
			// Pod has an ephemeral volume claim that has NO storage class, so it should use the default one
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceStorage: resource.MustParse("1Gi"),
									},
								},
							},
						},
					},
				},
			})
			pvc = test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: pod.Namespace,
					Name:      fmt.Sprintf("%s-%s", pod.Name, volumeName),
				},
			})

			ExpectApplied(ctx, env.Client, sc, nodePool, pod, pvc)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node2 := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Name).ToNot(Equal(node2.Name))
		})
		It("should launch nodes for pods with ephemeral volume using the newest storage class", func() {
			if env.Version.Minor() < 26 {
				Skip("Multiple default storage classes is only available in K8s >= 1.26.x")
			}
			// Launch an initial pod onto a node and register the CSI Node with a volume count limit of 1
			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default-storage-class",
					Annotations: map[string]string{
						isDefaultStorageClassAnnotation: "true",
					},
				},
				Provisioner:       new("other-provider"),
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				Zones:             []string{"test-zone-1"}})
			sc2 := test.StorageClass(test.StorageClassOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "newer-default-storage-class",
					Annotations: map[string]string{
						isDefaultStorageClassAnnotation: "true",
					},
				},
				Provisioner:       new(csiProvider),
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				Zones:             []string{"test-zone-1"}})

			ExpectApplied(ctx, env.Client, sc)
			// Wait a few seconds to apply the second storage class to get a newer creationTimestamp
			time.Sleep(time.Second * 2)
			ExpectApplied(ctx, env.Client, sc2)

			volumeName := "tmp-ephemeral"
			initialPod := test.UnschedulablePod()
			// Pod has an ephemeral volume claim that has NO storage class, so it should use the default one
			initialPod.Spec.Volumes = append(initialPod.Spec.Volumes, corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceStorage: resource.MustParse("1Gi"),
									},
								},
							},
						},
					},
				},
			})
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: initialPod.Namespace,
					Name:      fmt.Sprintf("%s-%s", initialPod.Name, volumeName),
				},
			})
			ExpectApplied(ctx, env.Client, nodePool, sc, initialPod, pvc)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
			node := ExpectScheduled(ctx, env.Client, initialPod)
			csiNode := &storagev1.CSINode{
				ObjectMeta: metav1.ObjectMeta{
					Name: node.Name,
				},
				Spec: storagev1.CSINodeSpec{
					Drivers: []storagev1.CSINodeDriver{
						{
							Name:   csiProvider,
							NodeID: "fake-node-id",
							Allocatable: &storagev1.VolumeNodeResources{
								Count: new(int32(1)),
							},
						},
						{
							Name:   "other-provider",
							NodeID: "fake-node-id",
							Allocatable: &storagev1.VolumeNodeResources{
								Count: new(int32(10)),
							},
						},
					},
				},
			}
			ExpectApplied(ctx, env.Client, csiNode)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			pod := test.UnschedulablePod()
			// Pod has an ephemeral volume claim that has NO storage class, so it should use the default one
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceStorage: resource.MustParse("1Gi"),
									},
								},
							},
						},
					},
				},
			})
			pvc = test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: pod.Namespace,
					Name:      fmt.Sprintf("%s-%s", pod.Name, volumeName),
				},
			})
			ExpectApplied(ctx, env.Client, sc, nodePool, pod, pvc)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node2 := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Name).ToNot(Equal(node2.Name))
		})
		It("should not launch nodes for pod with storageClass that uses an unsupported provisioner", func() {
			scheduling.UnsupportedProvisioners = lo.Assign(scheduling.UnsupportedProvisioners, sets.New("other-provider"))

			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default-storage-class",
					Annotations: map[string]string{
						isDefaultStorageClassAnnotation: "true",
					},
				},
				Provisioner: new("other-provider"),
				Zones:       []string{"test-zone-1"}})

			ExpectApplied(ctx, env.Client, sc)
			volumeName := "tmp-ephemeral"
			pod := test.UnschedulablePod()
			// Pod has an ephemeral volume claim that has NO storage class, so it should use the default one
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceStorage: resource.MustParse("1Gi"),
									},
								},
							},
						},
					},
				},
			})
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: pod.Namespace,
					Name:      fmt.Sprintf("%s-%s", pod.Name, volumeName),
				},
				StorageClassName: new(sc.Name),
			})

			ExpectApplied(ctx, env.Client, nodePool, pvc, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)

			var nodeList corev1.NodeList
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			// no nodes should be created as the storage class is using an unsupported provisioner
			Expect(nodeList.Items).To(HaveLen(0))
		})
		It("should not launch nodes for pod with bound persistentVolume that uses an unsupported provisioner", func() {
			scheduling.UnsupportedProvisioners = lo.Assign(scheduling.UnsupportedProvisioners, sets.New("other-provider"))

			volumeName := "tmp-ephemeral"
			pod := test.UnschedulablePod()
			// Pod has an ephemeral volume claim that has NO storage class, so it should use the default one
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceStorage: resource.MustParse("1Gi"),
									},
								},
							},
						},
					},
				},
			})
			pv := test.PersistentVolume(test.PersistentVolumeOptions{
				Driver: "other-provider",
			})
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: pod.Namespace,
					Name:      fmt.Sprintf("%s-%s", pod.Name, volumeName),
				},
				VolumeName: pv.Name,
			})
			ExpectApplied(ctx, env.Client, nodePool, pvc, pv, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)

			var nodeList corev1.NodeList
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			// no nodes should be created as the persistent volume is using an unsupported provisioner
			Expect(nodeList.Items).To(HaveLen(0))
		})
		It("should not launch nodes for pod with storageClass that uses an unsupported topology key", func() {
			scheduling.UnsupportedTopologyKeys = lo.Assign(scheduling.UnsupportedTopologyKeys, sets.New("topology.ebs.csi.aws.com/zone"))

			sc := &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default-storage-class",
				},
				Provisioner:       "ebs.csi.eks.amazonaws.com",
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				AllowedTopologies: []corev1.TopologySelectorTerm{
					{
						MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{
							{
								Key:    "topology.ebs.csi.aws.com/zone",
								Values: []string{"us-west-2a", "us-west-2b"},
							},
						},
					},
				},
			}
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "tmp-ephemeral",
				},
				StorageClassName: new(sc.Name),
			})
			pod := test.UnschedulablePod(test.PodOptions{
				PersistentVolumeClaims: []string{pvc.Name},
			})
			ExpectApplied(ctx, env.Client, nodePool, sc, pvc, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should not launch nodes for pod with unbound volume for volumeBindingMode immediate", func() {
			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default-storage-class",
				},
				Provisioner:       new("other-provider"),
				VolumeBindingMode: new(storagev1.VolumeBindingImmediate),
				Zones:             []string{"test-zone-1"}},
			)
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "tmp-ephemeral",
				},
				StorageClassName: new(sc.Name),
			})
			pod := test.UnschedulablePod(test.PodOptions{
				PersistentVolumeClaims: []string{pvc.Name},
			})
			ExpectApplied(ctx, env.Client, nodePool, sc, pvc, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should not launch nodes for pod with deleting persistentVolumeClaim", func() {
			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default-storage-class",
				},
				Provisioner:       new("other-provider"),
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				Zones:             []string{"test-zone-1"}},
			)
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "tmp-ephemeral",
				},
				StorageClassName: new(sc.Name),
			})
			pod := test.UnschedulablePod(test.PodOptions{
				PersistentVolumeClaims: []string{pvc.Name},
			})
			ExpectApplied(ctx, env.Client, nodePool, sc, pvc, pod)
			ExpectDeletionTimestampSet(ctx, env.Client, pvc)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		It("should not launch nodes for pod with bound persistentVolume that is marked for deletion", func() {
			volumeName := "tmp-ephemeral"
			pod := test.UnschedulablePod()
			// Pod has an ephemeral volume claim that has NO storage class, so it should use the default one
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{
					Ephemeral: &corev1.EphemeralVolumeSource{
						VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceStorage: resource.MustParse("1Gi"),
									},
								},
							},
						},
					},
				},
			})
			pv := test.PersistentVolume(test.PersistentVolumeOptions{
				Driver: "other-provider",
			})
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: pod.Namespace,
					Name:      fmt.Sprintf("%s-%s", pod.Name, volumeName),
				},
				VolumeName: pv.Name,
			})
			ExpectApplied(ctx, env.Client, nodePool, pvc, pv, pod)
			ExpectDeletionTimestampSet(ctx, env.Client, pv)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)

			var nodeList corev1.NodeList
			Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
			// no nodes should be created as the persistent volume has a deletion timestamp set
			Expect(nodeList.Items).To(HaveLen(0))
		})
		It("should not launch nodes for pod with Lost persistentVolumeClaim", func() {
			sc := test.StorageClass(test.StorageClassOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "default-storage-class",
				},
				Provisioner:       new("other-provider"),
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
				Zones:             []string{"test-zone-1"}},
			)
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name: "tmp-ephemeral",
				},
				StorageClassName: new(sc.Name),
			})
			pvc.Status.Phase = corev1.ClaimLost
			pod := test.UnschedulablePod(test.PodOptions{
				PersistentVolumeClaims: []string{pvc.Name},
			})
			ExpectApplied(ctx, env.Client, nodePool, sc, pvc, pod)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			ExpectNotScheduled(ctx, env.Client, pod)
		})
		DescribeTable("should handle pods with PVCs with defined volumeName",
			func(isAnnotationPresent bool) {
				sc := test.StorageClass(test.StorageClassOptions{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default-storage-class",
					},
					Provisioner: new("other-provider"),
					// VolumeBindingMode doesn't actually matter when volumeName is defined
					VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
					Zones:             []string{"test-zone-1"}},
				)
				pv := test.PersistentVolume(test.PersistentVolumeOptions{
					Driver: "other-provider",
				})
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					ObjectMeta: metav1.ObjectMeta{
						Name: "tmp-ephemeral",
					},
					VolumeName:       pv.Name,
					StorageClassName: new(sc.Name),
				})
				if !isAnnotationPresent {
					delete(pvc.Annotations, "pv.kubernetes.io/bind-completed")
				}
				pod := test.UnschedulablePod(test.PodOptions{
					PersistentVolumeClaims: []string{pvc.Name},
				})
				ExpectApplied(ctx, env.Client, nodePool, sc, pvc, pv, pod)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				if isAnnotationPresent {
					ExpectScheduled(ctx, env.Client, pod)
				} else {
					ExpectNotScheduled(ctx, env.Client, pod)
				}
			},
			Entry("when pv.kubernetes.io/bind-completed is missing", false),
			Entry("when pv.kubernetes.io/bind-completed is present", true),
		)
		DescribeTable(
			"should launch nodes for pods with ephemeral volume without a storage class when the PVC is bound",
			func(storageClassName string) {
				ExpectApplied(ctx, env.Client, nodePool)
				volumeName := "tmp-ephemeral"
				pod := test.UnschedulablePod()
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
					Name: volumeName,
					VolumeSource: corev1.VolumeSource{
						Ephemeral: &corev1.EphemeralVolumeSource{
							VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
								Spec: corev1.PersistentVolumeClaimSpec{
									StorageClassName: new(storageClassName),
									AccessModes: []corev1.PersistentVolumeAccessMode{
										corev1.ReadWriteOnce,
									},
									Resources: corev1.VolumeResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceStorage: resource.MustParse("1Gi"),
										},
									},
								},
							},
						},
					},
				})
				pvName := "test-pv"
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: pod.Namespace,
						Name:      fmt.Sprintf("%s-%s", pod.Name, volumeName),
					},
					StorageClassName: new(storageClassName),
					VolumeName:       pvName,
				})
				pv := test.PersistentVolume(test.PersistentVolumeOptions{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: pod.Namespace,
						Name:      pvName,
					},
				})
				ExpectApplied(ctx, env.Client, nodePool, pvc, pv)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)

				var nodeList corev1.NodeList
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
				// no nodes should be created as the storage class doesn't eixst
				Expect(nodeList.Items).To(HaveLen(1))
			},
			Entry("non-existent storage class", "non-existent"),
			Entry("explicitly disabled storage class (empty string)", ""),
		)
		DescribeTable(
			"should not launch nodes for pods with ephemeral volume without a storage class when the PVC is unbound",
			func(storageClassName string) {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod()
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
					Name: "tmp-ephemeral",
					VolumeSource: corev1.VolumeSource{
						Ephemeral: &corev1.EphemeralVolumeSource{
							VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
								Spec: corev1.PersistentVolumeClaimSpec{
									StorageClassName: new(storageClassName),
									AccessModes: []corev1.PersistentVolumeAccessMode{
										corev1.ReadWriteOnce,
									},
									Resources: corev1.VolumeResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceStorage: resource.MustParse("1Gi"),
										},
									},
								},
							},
						},
					},
				})
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)

				var nodeList corev1.NodeList
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
				// no nodes should be created as the storage class doesn't eixst
				Expect(nodeList.Items).To(HaveLen(0))
			},
			Entry("non-existent storage class", "non-existent"),
			Entry("explicitly disabled storage class (empty string)", ""),
		)
		Context("CSIMigration", func() {
			It("should launch nodes for pods with non-dynamic PVC using a migrated PVC/PV", func() {
				// We should assume that this PVC/PV is using CSI driver implicitly to limit pod scheduling
				// Launch an initial pod onto a node and register the CSI Node with a volume count limit of 1
				sc := test.StorageClass(test.StorageClassOptions{
					ObjectMeta: metav1.ObjectMeta{
						Name: "in-tree-storage-class",
						Annotations: map[string]string{
							isDefaultStorageClassAnnotation: "true",
						},
					},
					Provisioner:       new(plugins.AWSEBSInTreePluginName),
					VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
					Zones:             []string{"test-zone-1"}})
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					StorageClassName: new(sc.Name),
				})
				ExpectApplied(ctx, env.Client, nodePool, sc, pvc)
				initialPod := test.UnschedulablePod(test.PodOptions{
					PersistentVolumeClaims: []string{pvc.Name},
				})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
				node := ExpectScheduled(ctx, env.Client, initialPod)
				csiNode := &storagev1.CSINode{
					ObjectMeta: metav1.ObjectMeta{
						Name: node.Name,
					},
					Spec: storagev1.CSINodeSpec{
						Drivers: []storagev1.CSINodeDriver{
							{
								Name:   plugins.AWSEBSDriverName,
								NodeID: "fake-node-id",
								Allocatable: &storagev1.VolumeNodeResources{
									Count: new(int32(1)),
								},
							},
						},
					},
				}
				pv := test.PersistentVolume(test.PersistentVolumeOptions{
					ObjectMeta: metav1.ObjectMeta{
						Name: "my-volume",
					},
					Zones:              []string{"test-zone-1"},
					UseAWSInTreeDriver: true,
				})
				ExpectApplied(ctx, env.Client, csiNode, pvc, pv)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

				pvc2 := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					StorageClassName: new(sc.Name),
				})
				pod := test.UnschedulablePod(test.PodOptions{
					PersistentVolumeClaims: []string{pvc2.Name},
				})
				ExpectApplied(ctx, env.Client, pvc2, pod)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node2 := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Name).ToNot(Equal(node2.Name))
			})
			It("should launch nodes for pods with ephemeral volume using a migrated PVC/PV", func() {
				// We should assume that this PVC/PV is using CSI driver implicitly to limit pod scheduling
				// Launch an initial pod onto a node and register the CSI Node with a volume count limit of 1
				sc := test.StorageClass(test.StorageClassOptions{
					ObjectMeta: metav1.ObjectMeta{
						Name: "in-tree-storage-class",
						Annotations: map[string]string{
							isDefaultStorageClassAnnotation: "true",
						},
					},
					Provisioner:       new(plugins.AWSEBSInTreePluginName),
					VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
					Zones:             []string{"test-zone-1"}})

				initialPod := test.UnschedulablePod()
				// Pod has an ephemeral volume claim that references the in-tree storage provider
				volumeName := "tmp-ephemeral"
				initialPod.Spec.Volumes = append(initialPod.Spec.Volumes, corev1.Volume{
					Name: volumeName,
					VolumeSource: corev1.VolumeSource{
						Ephemeral: &corev1.EphemeralVolumeSource{
							VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
								Spec: corev1.PersistentVolumeClaimSpec{
									AccessModes: []corev1.PersistentVolumeAccessMode{
										corev1.ReadWriteOnce,
									},
									Resources: corev1.VolumeResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceStorage: resource.MustParse("1Gi"),
										},
									},
									StorageClassName: new(sc.Name),
								},
							},
						},
					},
				})
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: initialPod.Namespace,
						Name:      fmt.Sprintf("%s-%s", initialPod.Name, volumeName),
					},
				})
				ExpectApplied(ctx, env.Client, nodePool, sc, initialPod, pvc)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, initialPod)
				node := ExpectScheduled(ctx, env.Client, initialPod)
				csiNode := &storagev1.CSINode{
					ObjectMeta: metav1.ObjectMeta{
						Name: node.Name,
					},
					Spec: storagev1.CSINodeSpec{
						Drivers: []storagev1.CSINodeDriver{
							{
								Name:   plugins.AWSEBSDriverName,
								NodeID: "fake-node-id",
								Allocatable: &storagev1.VolumeNodeResources{
									Count: new(int32(1)),
								},
							},
						},
					},
				}
				ExpectApplied(ctx, env.Client, csiNode)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

				pod := test.UnschedulablePod()
				// Pod has an ephemeral volume claim that reference the in-tree storage provider
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
					Name: volumeName,
					VolumeSource: corev1.VolumeSource{
						Ephemeral: &corev1.EphemeralVolumeSource{
							VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
								Spec: corev1.PersistentVolumeClaimSpec{
									AccessModes: []corev1.PersistentVolumeAccessMode{
										corev1.ReadWriteOnce,
									},
									Resources: corev1.VolumeResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceStorage: resource.MustParse("1Gi"),
										},
									},
									StorageClassName: new(sc.Name),
								},
							},
						},
					},
				})
				pvc = test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: pod.Namespace,
						Name:      fmt.Sprintf("%s-%s", pod.Name, volumeName),
					},
				})
				// Pod should not schedule to the first node since we should realize that we have hit our volume limits
				ExpectApplied(ctx, env.Client, pod, pvc)
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				node2 := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Name).ToNot(Equal(node2.Name))
			})
		})
	})

	Describe("Deleting Nodes", func() {
		It("should re-schedule pods from a deleting node when pods are active", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(
				test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("100M"),
					},
				}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))

			// Mark for deletion so that we consider all pods on this node for reschedulability
			cluster.MarkForDeletion(node.Spec.ProviderID)

			// Trigger a provisioning loop and expect another node to get created
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov)

			nodes := ExpectNodes(ctx, env.Client)
			Expect(nodes).To(HaveLen(2))

			// Expect both nodes to be of the same size to schedule the pod once it gets re-created
			for _, n := range nodes {
				Expect(n.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))
			}
		})
		It("should not re-schedule pods from a deleting node when pods are not active", func() {
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(
				test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
					Requests: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceMemory: resource.MustParse("100M"),
					},
				}})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))

			// Mark for deletion so that we consider all pods on this node for reschedulability
			cluster.MarkForDeletion(node.Spec.ProviderID)

			// Trigger an eviction to set the deletion timestamp but not delete the pod
			ExpectEvicted(ctx, env.Client, pod)
			ExpectExists(ctx, env.Client, pod)

			// Trigger a provisioning loop and expect that we don't create more nodes since we don't consider
			// generic terminating pods
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov)

			// We shouldn't create an additional node here because this is a standard pod
			nodes := ExpectNodes(ctx, env.Client)
			Expect(nodes).To(HaveLen(1))
		})
		It("should not re-schedule pods from a deleting node when pods are owned by a DaemonSet", func() {
			ds := test.DaemonSet()
			ExpectApplied(ctx, env.Client, nodePool, ds)

			pod := test.UnschedulablePod(
				test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "DaemonSet",
								Name:               ds.Name,
								UID:                ds.UID,
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceMemory: resource.MustParse("100M"),
						},
					},
				},
			)
			nodeClaim, node := test.NodeClaimAndNode(v1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1.NodePoolLabelKey:            nodePool.Name,
						corev1.LabelInstanceTypeStable: "small-instance-type",
						v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
						corev1.LabelTopologyZone:       "test-zone-1a",
					},
				},
				Status: v1.NodeClaimStatus{
					Allocatable: map[corev1.ResourceName]resource.Quantity{corev1.ResourceCPU: resource.MustParse("32")},
				},
			})
			ExpectApplied(ctx, env.Client, nodeClaim, node, pod)

			ExpectManualBinding(ctx, env.Client, pod, node)

			// Mark for deletion so that we consider all pods on this node for reschedulability
			cluster.MarkForDeletion(node.Spec.ProviderID)

			// Trigger an eviction to set the deletion timestamp but not delete the pod
			ExpectEvicted(ctx, env.Client, pod)
			ExpectExists(ctx, env.Client, pod)

			// Trigger a provisioning loop and expect that we don't create more nodes since we don't consider
			// generic terminating pods
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov)

			// We shouldn't create an additional node here because this is a standard pod
			nodes := ExpectNodes(ctx, env.Client)
			Expect(nodes).To(HaveLen(1))
		})
		It("should not reschedule pods from a deleting node when pods are not active and they are owned by a ReplicaSet", func() {
			rs := test.ReplicaSet()
			ExpectApplied(ctx, env.Client, nodePool, rs)

			pod := test.UnschedulablePod(
				test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "ReplicaSet",
								Name:               rs.Name,
								UID:                rs.UID,
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceMemory: resource.MustParse("100M"),
						},
					},
				},
			)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))

			// Mark for deletion so that we consider all pods on this node for reschedulability
			cluster.MarkForDeletion(node.Spec.ProviderID)

			// Trigger an eviction to set the deletion timestamp but not delete the pod
			ExpectEvicted(ctx, env.Client, pod)
			ExpectExists(ctx, env.Client, pod)

			// Trigger a provisioning loop and expect that we don't create more nodes since we don't consider
			// generic terminating pods
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov)

			// We shouldn't create an additional node here because this is a standard pod
			nodes := ExpectNodes(ctx, env.Client)
			Expect(nodes).To(HaveLen(1))
		})
		It("should reschedule pods from a deleting node when pods are not active and they are owned by a StatefulSet", func() {
			ss := test.StatefulSet()
			ExpectApplied(ctx, env.Client, nodePool, ss)

			pod := test.UnschedulablePod(
				test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "StatefulSet",
								Name:               ss.Name,
								UID:                ss.UID,
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceMemory: resource.MustParse("100M"),
						},
					},
				},
			)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
			node := ExpectScheduled(ctx, env.Client, pod)
			Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))

			// Mark for deletion so that we consider all pods on this node for reschedulability
			cluster.MarkForDeletion(node.Spec.ProviderID)

			// Trigger an eviction to set the deletion timestamp but not delete the pod
			ExpectEvicted(ctx, env.Client, pod)
			ExpectExists(ctx, env.Client, pod)

			// Trigger a provisioning loop and expect another node to get created
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov)

			nodes := ExpectNodes(ctx, env.Client)
			Expect(nodes).To(HaveLen(2))

			// Expect both nodes to be of the same size to schedule the pod once it gets re-created
			for _, n := range nodes {
				Expect(n.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))
			}
		})
		// replacementOrdinal is the ordinal of the pod that is created and bound to the node that stays while Schedule
		// runs, or -1 when no pod is created. Ordinal 0 is the pod that was terminating on the deleting node.
		DescribeTable("should not request capacity for a deleting-node pod that was replaced while scheduling",
			func(preferred bool, replacementOrdinal int, expectedNodeClaims int, bindReplacement bool) {
				labels := map[string]string{"app": "sts"}
				term := corev1.PodAffinityTerm{
					LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
					TopologyKey:   corev1.LabelHostname,
				}
				podOptions := test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
					},
				}
				if preferred {
					podOptions.PodAntiPreferences = []corev1.WeightedPodAffinityTerm{{Weight: 100, PodAffinityTerm: term}}
				} else {
					podOptions.PodAntiRequirements = []corev1.PodAffinityTerm{term}
				}
				ss := test.StatefulSet(test.StatefulSetOptions{Replicas: int32(lo.Max([]int{replacementOrdinal, 0}) + 1), PodOptions: podOptions})
				ExpectApplied(ctx, env.Client, nodePool, ss)

				stsPod := func(ordinal int) *corev1.Pod {
					opts := podOptions
					opts.ObjectMeta = metav1.ObjectMeta{
						Name:      fmt.Sprintf("%s-%d", ss.Name, ordinal),
						Namespace: ss.Namespace,
						Labels:    labels,
						OwnerReferences: []metav1.OwnerReference{{
							APIVersion:         "apps/v1",
							Kind:               "StatefulSet",
							Name:               ss.Name,
							UID:                ss.UID,
							Controller:         new(true),
							BlockOwnerDeletion: new(true),
						}},
					}
					return test.Pod(opts)
				}
				newNode := func() (*v1.NodeClaim, *corev1.Node) {
					capacity := corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
						corev1.ResourcePods:   resource.MustParse("110"),
					}
					nodeClaim, node := test.NodeClaimAndNode(v1.NodeClaim{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{
								v1.NodePoolLabelKey:            nodePool.Name,
								corev1.LabelInstanceTypeStable: "small-instance-type",
								v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
								corev1.LabelTopologyZone:       "test-zone-1a",
							},
						},
						Status: v1.NodeClaimStatus{Capacity: capacity, Allocatable: capacity},
					})
					node.Labels[corev1.LabelHostname] = node.Name
					return nodeClaim, node
				}

				// An empty node that stays, and a node that is being deleted
				nodeClaim, node := newNode()
				deletingNodeClaim, deletingNode := newNode()
				ExpectApplied(ctx, env.Client, nodeClaim, node, deletingNodeClaim, deletingNode)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController,
					[]*corev1.Node{node, deletingNode}, []*v1.NodeClaim{nodeClaim, deletingNodeClaim})
				cluster.MarkForDeletion(deletingNode.Spec.ProviderID)

				// Ordinal 0 is terminating on the deleting node when Schedule lists the pods to reschedule
				old := stsPod(0)
				ExpectApplied(ctx, env.Client, old)
				ExpectManualBinding(ctx, env.Client, old, deletingNode)
				ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(old))
				ExpectEvicted(ctx, env.Client, old)
				old = ExpectExists(ctx, env.Client, old)
				Expect(old.DeletionTimestamp.IsZero()).To(BeFalse())

				// While Schedule runs, ordinal 0 finishes terminating. The StatefulSet controller creates replacementOrdinal
				// and kube-scheduler binds it to the node that stays.
				var replacement *corev1.Pod
				hooked := &hookedCloudProvider{CloudProvider: cloudProvider}
				hooked.hook = func() {
					Expect(env.Client.Delete(ctx, old, client.GracePeriodSeconds(0))).To(Succeed())
					ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(old))
					if replacementOrdinal >= 0 {
						replacement = stsPod(replacementOrdinal)
						ExpectApplied(ctx, env.Client, replacement)
						if bindReplacement {
							ExpectManualBinding(ctx, env.Client, replacement, node)
						}
						ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(replacement))
						Expect(replacement.UID).ToNot(Equal(old.UID))
					}
				}
				racing := provisioning.NewProvisioner(env.Client, events.NewRecorder(&record.FakeRecorder{}), hooked, cluster, env.Clock,
					deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client), predictionStore)

				results, err := racing.Schedule(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(hooked.hook).To(BeNil(), "the hook did not run during Schedule")
				Expect(results.PodErrors).To(BeEmpty())

				claimed := lo.FlatMap(results.NewNodeClaims, func(nc *scheduling.NodeClaim, _ int) []string {
					return lo.Map(nc.Pods, func(p *corev1.Pod, _ int) string { return fmt.Sprintf("%s (uid %s)", p.Name, p.UID) })
				})
				Expect(results.NewNodeClaims).To(HaveLen(expectedNodeClaims),
					"pods on new NodeClaims: %v; terminating pod uid %s; pod bound to %s during Schedule: %v", claimed, old.UID, node.Name,
					lo.Ternary(replacement == nil, "none", fmt.Sprintf("%s (uid %s)", lo.FromPtr(replacement).Name, lo.FromPtr(replacement).UID)))
				if !bindReplacement && replacementOrdinal >= 0 {
					// The replacement is not bound yet, so the old pod must still get a placement this pass
					placed := len(results.ExistingNodeToPodMapping()[nodeClaim.Name]) + lo.Sum(lo.Map(results.NewNodeClaims, func(nc *scheduling.NodeClaim, _ int) int { return len(nc.Pods) }))
					Expect(placed).To(Equal(1))
				}
				if replacementOrdinal < 0 {
					// Ordinal 0 has no replacement yet, so it is placed on the node that stays
					Expect(results.ExistingNodeToPodMapping()[nodeClaim.Name]).To(ConsistOf(HaveField("UID", old.UID)))
				}
			},
			Entry("preferred hostname anti-affinity, ordinal 0 is recreated and bound", true, 0, 0, true),
			Entry("required hostname anti-affinity, ordinal 0 is recreated and bound", false, 0, 0, true),
			Entry("control: ordinal 0 is not recreated", true, -1, 0, true),
			Entry("control: another ordinal is bound to the node that stays", false, 1, 1, true),
			Entry("ordinal 0 is recreated but not bound yet, so the old pod is still placed", false, 0, 0, false),
		)
		DescribeTable("should not reschedule pods from a deleting node when pods are blocked due to fully blocking PDBs",
			func(pdbs ...*policyv1.PodDisruptionBudget) {
				ExpectApplied(ctx, env.Client, nodePool)
				pod := test.UnschedulablePod(
					test.PodOptions{
						ObjectMeta: metav1.ObjectMeta{
							Labels: podLabels,
						},
						ResourceRequirements: corev1.ResourceRequirements{
							Requests: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceMemory: resource.MustParse("100M"),
							},
						}})
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
				lo.ForEach(pdbs, func(pdb *policyv1.PodDisruptionBudget, _ int) { ExpectApplied(ctx, env.Client, pdb) })
				node := ExpectScheduled(ctx, env.Client, pod)
				Expect(node.Labels[corev1.LabelInstanceTypeStable]).To(Equal("small-instance-type"))

				// Mark for deletion so that we consider all pods on this node for reschedulability
				cluster.MarkForDeletion(node.Spec.ProviderID)

				// Trigger a provisioning loop and expect that we don't create more nodes
				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov)

				// We shouldn't create an additional node here because this pod's eviction is blocked due to PDB
				nodes := ExpectNodes(ctx, env.Client)
				Expect(nodes).To(HaveLen(1))
			},
			Entry("0 max unavailable", test.PodDisruptionBudget(test.PDBOptions{
				Labels:         podLabels,
				MaxUnavailable: new(intstr.FromInt(0)),
			})),
			Entry("0% max unavailable", test.PodDisruptionBudget(test.PDBOptions{
				Labels:         podLabels,
				MaxUnavailable: new(intstr.FromString("0%")),
			})),
			Entry("100% min available", test.PodDisruptionBudget(test.PDBOptions{
				Labels:       podLabels,
				MinAvailable: new(intstr.FromString("100%")),
			})),
			Entry("multiple PDBs on the same pod",
				test.PodDisruptionBudget(test.PDBOptions{
					ObjectMeta:   metav1.ObjectMeta{Name: "pdb-1"},
					Labels:       podLabels,
					MinAvailable: new(intstr.FromString("100%")),
				}),
				test.PodDisruptionBudget(test.PDBOptions{
					ObjectMeta:   metav1.ObjectMeta{Name: "pdb-2"},
					Labels:       podLabels,
					MinAvailable: new(intstr.FromString("100%")),
				}),
			),
		)
	})

	Describe("Metrics", func() {
		It("should surface the queueDepth metric while executing the scheduling loop", func() {
			nodePool = test.NodePool()
			ExpectApplied(ctx, env.Client, nodePool)
			// all of these pods have anti-affinity to each other
			labels := map[string]string{
				"app": "nginx",
			}
			pods := test.Pods(1000, test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				PodAntiRequirements: []corev1.PodAffinityTerm{
					{
						LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
						TopologyKey:   corev1.LabelHostname,
					},
				},
			}) // Create 1000 pods which should take long enough to schedule that we should be able to read the queueDepth metric with a value
			s, err := prov.NewScheduler(ctx, pods, nil, nil, scheduling.DisableReservedCapacityFallback)
			Expect(err).To(BeNil())

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				Eventually(func(g Gomega) {
					m, ok := FindMetricWithLabelValues("karpenter_scheduler_queue_depth", map[string]string{"controller": "provisioner"})
					g.Expect(ok).To(BeTrue())
					g.Expect(lo.FromPtr(m.Gauge.Value)).To(BeNumerically(">", 0))
				}, time.Second).Should(Succeed())
			}()
			_, err = s.Solve(injection.WithControllerName(ctx, "provisioner"), pods)
			Expect(err).To(BeNil())

			wg.Wait()
		})
		It("should surface the UnschedulablePodsCount metric while executing the scheduling loop", func() {
			nodePool = test.NodePool(v1.NodePool{
				Spec: v1.NodePoolSpec{
					Template: v1.NodeClaimTemplate{
						Spec: v1.NodeClaimTemplateSpec{
							Requirements: []v1.NodeSelectorRequirementWithMinValues{
								{
									Key:      corev1.LabelInstanceTypeStable,
									Operator: corev1.NodeSelectorOpIn,
									Values: []string{
										"default-instance-type",
									},
								},
							},
						},
					},
				},
			})
			ExpectApplied(ctx, env.Client, nodePool)
			// Creates 15 pods, 5 schedulable and 10 unschedulable
			podsUnschedulable := test.UnschedulablePods(test.PodOptions{NodeSelector: map[string]string{corev1.LabelInstanceTypeStable: "unknown"}}, 10)
			podsSchedulable := test.UnschedulablePods(test.PodOptions{NodeSelector: map[string]string{corev1.LabelInstanceTypeStable: "default-instance-type"}}, 5)
			pods := append(podsUnschedulable, podsSchedulable...)
			ExpectApplied(ctx, env.Client, nodePool)
			//Adds UID to pods for queue in solve. Solve pushes any unschedulable pod back onto the queue and
			//then maps the current length of the queue to the pod using the UID
			for _, i := range pods {
				ExpectApplied(ctx, env.Client, i)
			}
			_, err := prov.Schedule(injection.WithControllerName(ctx, "provisioner"))
			m, ok := FindMetricWithLabelValues("karpenter_scheduler_unschedulable_pods_count", nil)
			Expect(ok).To(BeTrue())
			Expect(lo.FromPtr(m.Gauge.Value)).To(BeNumerically("==", 10))
			Expect(err).To(BeNil())
		})
		It("should reset the UnschedulablePodsCount metric to 0 once all unschedulable pods clear", func() {
			nodePool = test.NodePool(v1.NodePool{
				Spec: v1.NodePoolSpec{
					Template: v1.NodeClaimTemplate{
						Spec: v1.NodeClaimTemplateSpec{
							Requirements: []v1.NodeSelectorRequirementWithMinValues{
								{
									Key:      corev1.LabelInstanceTypeStable,
									Operator: corev1.NodeSelectorOpIn,
									Values: []string{
										"default-instance-type",
									},
								},
							},
						},
					},
				},
			})
			ExpectApplied(ctx, env.Client, nodePool)
			podsUnschedulable := test.UnschedulablePods(test.PodOptions{NodeSelector: map[string]string{corev1.LabelInstanceTypeStable: "unknown"}}, 10)
			for _, i := range podsUnschedulable {
				ExpectApplied(ctx, env.Client, i)
			}
			_, err := prov.Schedule(injection.WithControllerName(ctx, "provisioner"))
			Expect(err).To(BeNil())
			m, ok := FindMetricWithLabelValues("karpenter_scheduler_unschedulable_pods_count", nil)
			Expect(ok).To(BeTrue())
			Expect(lo.FromPtr(m.Gauge.Value)).To(BeNumerically("==", 10))

			// All unschedulable pods clear (deleted) -- there is nothing left pending, so the
			// Schedule() loop exits early before Solve() ever runs.
			ExpectDeleted(ctx, env.Client, lo.Map(podsUnschedulable, func(p *corev1.Pod, _ int) client.Object { return p })...)
			_, err = prov.Schedule(injection.WithControllerName(ctx, "provisioner"))
			Expect(err).To(BeNil())
			m, ok = FindMetricWithLabelValues("karpenter_scheduler_unschedulable_pods_count", nil)
			Expect(ok).To(BeTrue())
			Expect(lo.FromPtr(m.Gauge.Value)).To(BeNumerically("==", 0))
		})
		It("should surface the schedulingDuration metric after executing a scheduling loop", func() {
			nodePool = test.NodePool()
			ExpectApplied(ctx, env.Client, nodePool)
			// all of these pods have anti-affinity to each other
			labels := map[string]string{
				"app": "nginx",
			}
			pods := test.Pods(1000, test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				PodAntiRequirements: []corev1.PodAffinityTerm{
					{
						LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
						TopologyKey:   corev1.LabelHostname,
					},
				},
			}) // Create 1000 pods which should take long enough to schedule that we should be able to read the queueDepth metric with a value
			s, err := prov.NewScheduler(ctx, pods, nil, nil, scheduling.DisableReservedCapacityFallback)
			Expect(err).To(BeNil())
			_, err = s.Solve(injection.WithControllerName(ctx, "provisioner"), pods)
			Expect(err).To(BeNil())

			m, ok := FindMetricWithLabelValues("karpenter_scheduler_scheduling_duration_seconds", map[string]string{"controller": "provisioner"})
			Expect(ok).To(BeTrue())
			Expect(lo.FromPtr(m.Histogram.SampleCount)).To(BeNumerically("==", 1))
			_, ok = lo.Find(m.Histogram.Bucket, func(b *io_prometheus_client.Bucket) bool { return lo.FromPtr(b.CumulativeCount) > 0 })
			Expect(ok).To(BeTrue())
		})
		It("should surface the topologyBuildDuration metric after building a scheduler", func() {
			// Find the starting point since the metric is shared across tests
			m, _ := FindMetricWithLabelValues("karpenter_scheduler_topology_build_duration_seconds", map[string]string{"controller": "provisioner"})
			val := uint64(0)
			if m != nil {
				val = lo.FromPtr(m.Histogram.SampleCount)
			}

			nodePool = test.NodePool()
			ExpectApplied(ctx, env.Client, nodePool)
			pods := test.UnschedulablePods(test.PodOptions{
				TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
					TopologyKey:       corev1.LabelTopologyZone,
					WhenUnsatisfiable: corev1.DoNotSchedule,
					LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"app": "nginx"}},
					MaxSkew:           1,
				}},
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "nginx"}},
			}, 10)
			_, err := prov.NewScheduler(injection.WithControllerName(ctx, "provisioner"), pods, nil, nil, scheduling.DisableReservedCapacityFallback)
			Expect(err).To(BeNil())

			m, ok := FindMetricWithLabelValues("karpenter_scheduler_topology_build_duration_seconds", map[string]string{"controller": "provisioner"})
			Expect(ok).To(BeTrue())
			Expect(lo.FromPtr(m.Histogram.SampleCount)).To(BeNumerically("==", val+1))
		})
		It("should set the PodSchedulerDecisionSeconds metric after a scheduling loop", func() {
			// Find the starting point since the metric is shared across test suites
			m, _ := FindMetricWithLabelValues("karpenter_pods_scheduling_decision_duration_seconds", nil)
			val := uint64(0)
			if m != nil {
				val = lo.FromPtr(m.Histogram.SampleCount)
			}

			nodePool = test.NodePool()
			ExpectApplied(ctx, env.Client, nodePool)
			podsUnschedulable := test.UnschedulablePods(test.PodOptions{}, 3)
			for _, p := range podsUnschedulable {
				ExpectApplied(ctx, env.Client, p)
				_, ok := FindMetricWithLabelValues("karpenter_pods_scheduling_decision_duration_seconds", nil)
				Expect(ok).To(BeFalse())
				ExpectObjectReconciled(ctx, env.Client, podController, p)
			}

			// step the clock so the metric isn't 0
			env.Clock.Step(1 * time.Minute)
			_, err := prov.Schedule(ctx)
			Expect(err).To(BeNil())

			m, ok := FindMetricWithLabelValues("karpenter_pods_scheduling_decision_duration_seconds", nil)
			Expect(ok).To(BeTrue())
			Expect(lo.FromPtr(m.Histogram.SampleCount)).To(BeNumerically("==", val+3))
		})
		Context("Pending Pods by Effective Zone Metric", func() {
			labels := map[string]string{"app": "pod-label"}
			tsc := []corev1.TopologySpreadConstraint{{
				TopologyKey:       corev1.LabelTopologyZone,
				WhenUnsatisfiable: corev1.DoNotSchedule,
				LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
				MaxSkew:           1,
			}}
			pvcName := "pvc-name"
			DescribeTable("should report metric correctly for volume constraints", func(pod *corev1.Pod, scZones []string, expectedZone string) {
				nodePool = test.NodePool()
				sc := test.StorageClass(test.StorageClassOptions{
					ObjectMeta:        metav1.ObjectMeta{Name: "zone-sc"},
					Provisioner:       new(csiProvider),
					VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
					Zones:             scZones,
				})
				pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
					ObjectMeta:       metav1.ObjectMeta{Name: pvcName},
					StorageClassName: new("zone-sc"),
				})
				ExpectApplied(ctx, env.Client, nodePool, sc, pvc)

				ExpectApplied(ctx, env.Client, pod)
				_, err := prov.Schedule(injection.WithControllerName(ctx, "provisioner"))
				Expect(err).To(BeNil())

				m, ok := FindMetricWithLabelValues("karpenter_scheduler_pending_pods_by_effective_zone_count",
					map[string]string{"controller": "provisioner", "zone": expectedZone})
				Expect(ok).To(BeTrue())
				Expect(lo.FromPtr(m.Gauge.Value)).To(BeNumerically("==", 1))
			},
				Entry("when PVC does not restrict pod to a single zone",
					test.UnschedulablePod(test.PodOptions{
						Phase:                  corev1.PodPending,
						PersistentVolumeClaims: []string{pvcName},
					}), []string{"test-zone-1", "test-zone-2"}, "flexible",
				),
				Entry("when PVC restricts pod to a single zone",
					test.UnschedulablePod(test.PodOptions{
						Phase:                  corev1.PodPending,
						PersistentVolumeClaims: []string{pvcName},
					}), []string{"test-zone-1"}, "test-zone-1",
				),
				Entry("when PVC restricts pod to no zone",
					test.UnschedulablePod(test.PodOptions{
						Phase:                  corev1.PodPending,
						NodeSelector:           map[string]string{corev1.LabelTopologyZone: "test-zone-1"},
						PersistentVolumeClaims: []string{pvcName},
					}), []string{"test-zone-2"}, "none",
				),
			)
			DescribeTable("should report zone of pods corectly", func(existingPods []*corev1.Pod, pendingPods []*corev1.Pod, expectedZones map[string]int) {
				nodePool = test.NodePool()
				ExpectApplied(ctx, env.Client, nodePool)

				ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, existingPods...)
				for _, p := range existingPods {
					ExpectScheduled(ctx, env.Client, p)
				}
				var nodeList corev1.NodeList
				Expect(env.Client.List(ctx, &nodeList)).To(Succeed())
				for _, node := range nodeList.Items {
					ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKey{Name: node.Name})
				}

				for _, p := range pendingPods {
					ExpectApplied(ctx, env.Client, p)
				}
				_, err := prov.Schedule(injection.WithControllerName(ctx, "provisioner"))
				Expect(err).To(BeNil())

				for expectedZone, count := range expectedZones {
					m, ok := FindMetricWithLabelValues("karpenter_scheduler_pending_pods_by_effective_zone_count",
						map[string]string{"controller": "provisioner", "zone": expectedZone})
					Expect(ok).To(BeTrue())
					Expect(lo.FromPtr(m.Gauge.Value)).To(BeNumerically("==", count))
				}
			},
				Entry("when pods are flexible to zones", []*corev1.Pod{},
					test.UnschedulablePods(test.PodOptions{
						Phase: corev1.PodPending}, 2),
					map[string]int{"flexible": 2}),
				Entry("when pods are flexible to zones", []*corev1.Pod{},
					test.UnschedulablePods(test.PodOptions{
						Phase:        corev1.PodPending,
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"},
					}, 3), map[string]int{"test-zone-2": 3}),
				Entry("when multiple pods have different zone constraints", []*corev1.Pod{},
					[]*corev1.Pod{
						test.UnschedulablePod(test.PodOptions{
							Phase:        corev1.PodPending,
							NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"},
						}),
						test.UnschedulablePod(test.PodOptions{
							Phase:        corev1.PodPending,
							NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"},
						}),
					}, map[string]int{"test-zone-1": 1, "test-zone-2": 1}),
				Entry("when pod has preffered zone affinity", []*corev1.Pod{},
					[]*corev1.Pod{
						test.UnschedulablePod(test.PodOptions{
							Phase: corev1.PodPending,
							NodePreferences: []corev1.NodeSelectorRequirement{
								{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}},
							},
						}),
					}, map[string]int{"flexible": 1}),
				Entry("when pods have required pod affinity", []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"},
					}),
				}, []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						Phase: corev1.PodPending,
						PodRequirements: []corev1.PodAffinityTerm{{
							TopologyKey:   corev1.LabelTopologyZone,
							LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
						}},
					}),
				}, map[string]int{"test-zone-1": 1}),
				Entry("when pods have required pod anti-affinity", []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"},
					}),
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"},
					}),
				}, []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						Phase: corev1.PodPending,
						PodAntiRequirements: []corev1.PodAffinityTerm{{
							TopologyKey:   corev1.LabelTopologyZone,
							LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
						}},
					}),
				}, map[string]int{"test-zone-3": 1}),
				Entry("when pods have restricting TSCs", []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:                metav1.ObjectMeta{Labels: labels},
						NodeSelector:              map[string]string{corev1.LabelTopologyZone: "test-zone-1"},
						TopologySpreadConstraints: tsc,
					}),
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:                metav1.ObjectMeta{Labels: labels},
						NodeSelector:              map[string]string{corev1.LabelTopologyZone: "test-zone-2"},
						TopologySpreadConstraints: tsc,
					}),
				}, []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						Phase:                     corev1.PodPending,
						ObjectMeta:                metav1.ObjectMeta{Labels: labels},
						TopologySpreadConstraints: tsc,
					}),
				}, map[string]int{"test-zone-3": 1}),
				Entry("when TSC is unsatisfiable", []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"},
					}),
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"},
					}),
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"},
					}),
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"},
					}),
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-3"},
					}),
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-3"},
					}),
				}, []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						Phase: corev1.PodPending,
						TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
							TopologyKey:       corev1.LabelTopologyZone,
							WhenUnsatisfiable: corev1.DoNotSchedule,
							LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
							MaxSkew:           1,
							MinDomains:        new(int32(4)),
						}},
					}),
				}, map[string]int{"none": 1}),
				Entry("when pod affinity is unsatisfiable", []*corev1.Pod{}, []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						Phase: corev1.PodPending,
						PodRequirements: []corev1.PodAffinityTerm{{
							TopologyKey:   corev1.LabelTopologyZone,
							LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"nonexistent": "label"}},
						}},
					}),
				}, map[string]int{"none": 1}),
				Entry("when pod anti-affinity is unsatisfiable", []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"},
					}),
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-2"},
					}),
					test.UnschedulablePod(test.PodOptions{
						ObjectMeta:   metav1.ObjectMeta{Labels: labels},
						NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-3"},
					}),
				}, []*corev1.Pod{
					test.UnschedulablePod(test.PodOptions{
						Phase: corev1.PodPending,
						PodAntiRequirements: []corev1.PodAffinityTerm{{
							TopologyKey:   corev1.LabelTopologyZone,
							LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
						}},
					}),
				}, map[string]int{"none": 1}),
			)
		})
	})

	Describe("Reserved Instance Types", func() {
		BeforeEach(func() {
			cloudProvider.Reset()
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
				fake.NewInstanceType("large-instance-type",
					fake.WithResources(map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("6"),
						corev1.ResourceMemory: resource.MustParse("6Gi"),
					}),
				),
				fake.NewInstanceType("medium-instance-type",
					fake.WithResources(map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("3"),
						corev1.ResourceMemory: resource.MustParse("3Gi"),
					}),
				),
				fake.NewInstanceType("small-instance-type",
					fake.WithResources(map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					}),
				),
			}
			reservedInstanceTypes := []*cloudprovider.InstanceType{cloudProvider.InstanceTypes[1], cloudProvider.InstanceTypes[2]}
			for _, it := range reservedInstanceTypes {
				it.Requirements.Get(v1.CapacityTypeLabelKey).Insert(v1.CapacityTypeReserved)
				it.Offerings = append(it.Offerings, &cloudprovider.Offering{
					ReservationCapacity: 1,
					Available:           true,
					Compatible:          true,
					Requirements: pscheduling.NewLabelRequirements(map[string]string{
						v1.CapacityTypeLabelKey:     v1.CapacityTypeReserved,
						corev1.LabelTopologyZone:    "test-zone-1",
						v1alpha1.LabelReservationID: fmt.Sprintf("r-%s", it.Name),
					}),
					Price: fake.PriceFromResources(it.Capacity) / 100_000.0,
				})
			}
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true)}}))
		})
		It("shouldn't fallback to on-demand or spot when compatible reserved offerings are available", func() {
			// With the pessimistic nature of scheduling reservations, we'll only be able to provision one instance per loop if a
			// nodeclaim is compatible with both instance types
			ExpectApplied(ctx, env.Client, nodePool)

			pods := lo.Times(3, func(_ int) *corev1.Pod {
				return test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							// Ensures that this can fit on both small and medium, but two can't fit on medium
							corev1.ResourceCPU: resource.MustParse("1800m"),
						},
					},
				})
			})

			// All pods won't be able to fit on a single small or medium instance, but we're not going to create a large instance
			// since that would involve falling back to on-demand or spot. Instead, we'll schedule a single pod this loop. We
			// can't schedule all three because we don't know what instance type will be selected in the launch flow, so the
			// single nodeclaim reserves both the small and medium offerings.
			bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node := lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).To(HaveKeyWithValue(cloudprovider.ReservationIDLabel, "r-small-instance-type"))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, v1.CapacityTypeReserved))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "small-instance-type"))

			pods = lo.Filter(pods, func(p *corev1.Pod, _ int) bool {
				return bindings.Get(p) == nil
			})

			// Again, we'll only be able to schedule a single pod
			bindings = ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node = lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).To(HaveKeyWithValue(cloudprovider.ReservationIDLabel, "r-medium-instance-type"))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, v1.CapacityTypeReserved))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "medium-instance-type"))

			pods = lo.Filter(pods, func(p *corev1.Pod, _ int) bool {
				return bindings.Get(p) == nil
			})

			// Finally, we schedule the final pod. Since both capacity reservations are now exhausted and their offerings are
			// marked as unavailable, we will fall back to either OD or spot.
			bindings = ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node = lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).ToNot(HaveKey(cloudprovider.ReservationIDLabel))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, Not(Equal(v1.CapacityTypeReserved))))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "small-instance-type"))
		})
		It("should correctly track reservations shared across nodepools", func() {
			nodePool.Name = "np-1"
			nodePool2 := test.NodePool(*nodePool, v1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "np-2"}})
			ExpectApplied(ctx, env.Client, nodePool, nodePool2)

			pods := lo.Times(2, func(i int) *corev1.Pod {
				return test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"app": "test",
						},
					},
					PodAntiRequirements: []corev1.PodAffinityTerm{{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app": "test",
							},
						},
						TopologyKey: corev1.LabelHostname,
					}},
					NodeRequirements: []corev1.NodeSelectorRequirement{
						{
							Key:      corev1.LabelInstanceTypeStable,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"small-instance-type"},
						},
						{
							Key:      v1.NodePoolLabelKey,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{fmt.Sprintf("np-%d", i+1)},
						},
					},
				})
			})

			// Even though the pods schedule to separate NodePools, those NodePools share a capacity reservation for the
			// selected instance type. Karpenter should successfully provision a reserved instance for one pod, but fail
			// to provision anything for the second since it won't fallback to OD or spot.
			bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node := lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).To(HaveKeyWithValue(cloudprovider.ReservationIDLabel, "r-small-instance-type"))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, v1.CapacityTypeReserved))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "small-instance-type"))

			// We attempt to provision again with the remaining pod. Since there was only a single instance available for the
			// selected instance type, and that offering is now marked unavailable, we should fall back to OD or spot.
			pods = lo.Filter(pods, func(p *corev1.Pod, _ int) bool {
				return bindings.Get(p) == nil
			})
			bindings = ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node = lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).ToNot(HaveKey(cloudprovider.ReservationIDLabel))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, Not(Equal(v1.CapacityTypeReserved))))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "small-instance-type"))
		})
		It("should correctly track reservations for multiple nodepools with distinct reservations for the same instance pool", func() {
			nodePool.Name = "np-1"
			nodePool2 := test.NodePool(*nodePool, v1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "np-2"}})
			ExpectApplied(ctx, env.Client, nodePool, nodePool2)

			// Give the second NodePool the same instance types as the first, except overwrite the reservation ID for the target
			// instance type. This test should verify that the scheduler treats these offerings as though they are drawing from
			// two separate pools.
			//cloudProvider.InstanceTypesForNodePool[nodePool.Name] = append([]*cloudprovider.InstanceType{}, cloudProvider.InstanceTypes...)
			distinctInstanceType := fake.NewInstanceType("small-instance-type",
				fake.WithResources(map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				}),
			)
			distinctInstanceType.Offerings = append(distinctInstanceType.Offerings, &cloudprovider.Offering{
				ReservationCapacity: 1,
				Available:           true,
				Compatible:          true,
				Requirements: pscheduling.NewLabelRequirements(map[string]string{
					v1.CapacityTypeLabelKey:     v1.CapacityTypeReserved,
					corev1.LabelTopologyZone:    "test-zone-1",
					v1alpha1.LabelReservationID: "r-distinct",
				}),
				Price: fake.PriceFromResources(distinctInstanceType.Capacity) / 100_000.0,
			})
			distinctInstanceType.Requirements.Get(v1.CapacityTypeLabelKey).Insert(v1.CapacityTypeReserved)
			cloudProvider.InstanceTypesForNodePool[nodePool2.Name] = []*cloudprovider.InstanceType{distinctInstanceType}

			pods := lo.Times(2, func(i int) *corev1.Pod {
				return test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"app": "test",
						},
					},
					PodAntiRequirements: []corev1.PodAffinityTerm{{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app": "test",
							},
						},
						TopologyKey: corev1.LabelHostname,
					}},
					NodeRequirements: []corev1.NodeSelectorRequirement{
						{
							Key:      corev1.LabelInstanceTypeStable,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{distinctInstanceType.Name},
						},
						{
							Key:      v1.NodePoolLabelKey,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{fmt.Sprintf("np-%d", i+1)},
						},
					},
				})
			})

			// Since each pod can only schedule to one of the NodePools, and each NodePool has a distinct capacity reservation,
			// we should be able to schedule both pods simultaneously despite them selecting on the same instance pool.
			result := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(result.Bindings)).To(Equal(2))
			bindings := lo.Values(result.Bindings)
			for _, binding := range bindings {
				Expect(binding.Node.Labels).To(HaveKey(cloudprovider.ReservationIDLabel))
				Expect(binding.Node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, v1.CapacityTypeReserved))
				Expect(binding.Node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, distinctInstanceType.Name))
			}
			Expect(bindings[0].Node.Labels[cloudprovider.ReservationIDLabel]).ToNot(Equal(bindings[1].Node.Labels[cloudprovider.ReservationIDLabel]))
		})
		It("should correctly track multiple reservations for the same instance pool", func() {
			targetInstanceType := lo.Must(lo.Find(cloudProvider.InstanceTypes, func(it *cloudprovider.InstanceType) bool {
				return it.Name == "small-instance-type"
			}))
			targetInstanceType.Offerings = append(targetInstanceType.Offerings, &cloudprovider.Offering{
				ReservationCapacity: 2,
				Available:           true,
				Compatible:          true,
				Requirements: pscheduling.NewLabelRequirements(map[string]string{
					v1.CapacityTypeLabelKey:     v1.CapacityTypeReserved,
					corev1.LabelTopologyZone:    "test-zone-1",
					v1alpha1.LabelReservationID: fmt.Sprintf("r-%s-2", targetInstanceType.Name),
				}),
				Price: fake.PriceFromResources(targetInstanceType.Capacity) / 100_000.0,
			})

			ExpectApplied(ctx, env.Client, nodePool)

			pods := lo.Times(4, func(_ int) *corev1.Pod {
				return test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"app": "test",
						},
					},
					PodAntiRequirements: []corev1.PodAffinityTerm{{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app": "test",
							},
						},
						TopologyKey: corev1.LabelHostname,
					}},
					NodeRequirements: []corev1.NodeSelectorRequirement{{
						Key:      corev1.LabelInstanceTypeStable,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{targetInstanceType.Name},
					}},
				})
			})

			// Apply the pods expecting two to schedule. No more than two can schedule since they are all compatible with an
			// available reserved offering, and the maximum availability in the compatible offerings is two. This will leave us
			// in one of the following two states:
			// - One instance was launched into each reservation, leaving the original reservation with no capacity and the test
			//   specific reservation with one remaining instance.
			// - Both instances were launched into the new reservation, leaving a single instance available in the original
			//   reservation.
			bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(2))
			for _, binding := range lo.Values(bindings.Bindings) {
				Expect(binding.Node.Labels).To(HaveKey(cloudprovider.ReservationIDLabel))
				Expect(binding.Node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, v1.CapacityTypeReserved))
				Expect(binding.Node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, targetInstanceType.Name))
			}

			pods = lo.Filter(pods, func(p *corev1.Pod, _ int) bool {
				return bindings.Get(p) == nil
			})

			// Applying the remaining pods, we expect to schedule a single pod. There is now only a single instance available in
			// any reserved offering, but due to the pessimistic algorithm, we'll still defer the remaining pod until the next
			// simulataion.
			bindings = ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node := lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).To(HaveKey(cloudprovider.ReservationIDLabel))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, v1.CapacityTypeReserved))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, targetInstanceType.Name))

			pods = lo.Filter(pods, func(p *corev1.Pod, _ int) bool {
				return bindings.Get(p) == nil
			})

			// Finally, schedule the remaining pod. Since there are no more remaining reservations, we should expect to see the
			// pod scheduled to non-reserved capacity.
			bindings = ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node = lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).ToNot(HaveKey(cloudprovider.ReservationIDLabel))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, Not(Equal(v1.CapacityTypeReserved))))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, targetInstanceType.Name))
		})
		It("shouldn't fallback to a lower weight NodePool if a reserved offering is available", func() {
			nodePool.Name = "np-primary"
			nodePool.Spec.Weight = lo.ToPtr[int32](100)
			nodePoolFallback := test.NodePool(*nodePool, v1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "np-fallback"},
				Spec: v1.NodePoolSpec{
					Weight: lo.ToPtr[int32](50),
				},
			})
			ExpectApplied(ctx, env.Client, nodePool, nodePoolFallback)

			// Give the second NodePool the same instance types as the first, except overwrite the reservation ID for the target
			// instance type. This test should verify that the scheduler treats these offerings as though they are drawing from
			// two separate pools.
			//cloudProvider.InstanceTypesForNodePool[nodePool.Name] = append([]*cloudprovider.InstanceType{}, cloudProvider.InstanceTypes...)
			targetInstanceType := fake.NewInstanceType("small-instance-type",
				fake.WithResources(map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				}),
			)
			targetInstanceType.Offerings = append(targetInstanceType.Offerings, &cloudprovider.Offering{
				ReservationCapacity: 1,
				Available:           true,
				Compatible:          true,
				Requirements: pscheduling.NewLabelRequirements(map[string]string{
					v1.CapacityTypeLabelKey:     v1.CapacityTypeReserved,
					corev1.LabelTopologyZone:    "test-zone-1",
					v1alpha1.LabelReservationID: "r-fallback",
				}),
				Price: fake.PriceFromResources(targetInstanceType.Capacity) / 100_000.0,
			})
			cloudProvider.InstanceTypesForNodePool[nodePoolFallback.Name] = []*cloudprovider.InstanceType{targetInstanceType}

			pods := lo.Times(2, func(_ int) *corev1.Pod {
				return test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"app": "test",
						},
					},
					PodAntiRequirements: []corev1.PodAffinityTerm{{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app": "test",
							},
						},
						TopologyKey: corev1.LabelHostname,
					}},
					NodeRequirements: []corev1.NodeSelectorRequirement{
						{
							Key:      corev1.LabelInstanceTypeStable,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{targetInstanceType.Name},
						},
					},
				})
			})

			// We have two NodePools, each with a single reserved instance available for the same instance pool (but with
			// different reservations). We only expect to schedule a single pod during the first scheduling simulation, since
			// NodeClaim creation for the second pod will fail. It should fail because there is a reserved offering available
			// in the higher weight NodePool, but a reservation can't be made in this simulation.
			bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node := lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).To(HaveKey(cloudprovider.ReservationIDLabel))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, v1.CapacityTypeReserved))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, targetInstanceType.Name))
			Expect(node.Labels).To(HaveKeyWithValue(v1.NodePoolLabelKey, nodePool.Name))
			pods = lo.Filter(pods, func(p *corev1.Pod, _ int) bool {
				return bindings.Get(p) == nil
			})

			// After the NodeClaims were launched for the first scheduling simulation, the offering in the higher weight NodePool
			// should have been marked as unavailable. We will now be able to schedule the second pod to the fallback nodepool.
			bindings = ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node = lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).ToNot(HaveKey(cloudprovider.ReservationIDLabel))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, Not(Equal(v1.CapacityTypeReserved))))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, targetInstanceType.Name))
			Expect(node.Labels).To(HaveKeyWithValue(v1.NodePoolLabelKey, nodePool.Name))
		})
		It("shouldn't relax preferences when a pod fails to schedule due to a reserved offering error", func() {
			const targetInstanceTypeName = "small-instance-type"
			// Note: this test relies on the alphabetical tie-breaker used when prioritizing NodePools. This ensures that, if
			// the preferences were to be relaxed, nodePool2 would be prioritized over nodePool resulting in the pod scheduling
			// in the initial simulation. Without this ordering guarantee, this test could produce false negatives.
			nodePool.Name = "np-1"
			nodePool2 := test.NodePool(*nodePool, v1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "np-2"}})

			// Ensure that the offering in the other NodePool uses a different reservation. Otherwise the first pod scheduling
			// via the first NodePool will result in all capacity for compatible offerings on both NodePools being reserved.
			// This would produce false negatives.
			distinctInstanceType := fake.NewInstanceType(targetInstanceTypeName,
				fake.WithResources(map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				}),
			)
			distinctInstanceType.Offerings = append(distinctInstanceType.Offerings, &cloudprovider.Offering{
				ReservationCapacity: 1,
				Available:           true,
				Compatible:          true,
				Requirements: pscheduling.NewLabelRequirements(map[string]string{
					v1.CapacityTypeLabelKey:     v1.CapacityTypeReserved,
					corev1.LabelTopologyZone:    "test-zone-1",
					v1alpha1.LabelReservationID: "r-distinct",
				}),
				Price: fake.PriceFromResources(distinctInstanceType.Capacity) / 100_000.0,
			})
			ExpectApplied(ctx, env.Client, nodePool, nodePool2)

			pods := lo.Times(2, func(_ int) *corev1.Pod {
				return test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"app": "test",
						},
					},
					PodAntiRequirements: []corev1.PodAffinityTerm{{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app": "test",
							},
						},
						TopologyKey: corev1.LabelHostname,
					}},
					NodePreferences: []corev1.NodeSelectorRequirement{{
						Key:      v1.NodePoolLabelKey,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{nodePool.Name},
					}},
					NodeRequirements: []corev1.NodeSelectorRequirement{{
						Key:      corev1.LabelInstanceTypeStable,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{targetInstanceTypeName},
					}},
				})
			})

			// Apply both pods, expecting a single pod to schedule. Both have  preferred affinity for a single nodepool, but are
			// compatible with both, and a reserved offering is available in both. In this first scheduling simulation, we
			// should successfully create a NodeClaim for the first pod, exhausting the reserved capacity for the NodePool. When
			// we attempt to create a NodeClaim for the second pod, we should fail with a reserved capacity error and requeue the
			// pod without relaxing preferences. The end result should be deferring scheduling to the next iteration.
			bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node := lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).To(HaveKey(cloudprovider.ReservationIDLabel))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, v1.CapacityTypeReserved))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, targetInstanceTypeName))
			Expect(node.Labels).To(HaveKeyWithValue(v1.NodePoolLabelKey, nodePool.Name))
			pods = lo.Filter(pods, func(p *corev1.Pod, _ int) bool {
				return bindings.Get(p) == nil
			})

			// Retry with the remaining pod. Since the pod still has a preferred affinity for the original NodePool, we expect it
			// to schedule there even though there is no remaining reserved capacity and there is on the other NodePool.
			bindings = ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(1))
			node = lo.Values(bindings.Bindings)[0].Node
			Expect(node.Labels).ToNot(HaveKey(cloudprovider.ReservationIDLabel))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, Not(Equal(v1.CapacityTypeReserved))))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, targetInstanceTypeName))
			Expect(node.Labels).To(HaveKeyWithValue(v1.NodePoolLabelKey, nodePool.Name))
		})
		It("should handle multiple pods on reserved nodes", func() {
			nodePool.Name = "np-1"
			ExpectApplied(ctx, env.Client, nodePool)
			affLabels := map[string]string{"app": "test"}

			pods := lo.Times(2, func(i int) *corev1.Pod {
				return test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{
						Labels: affLabels,
					},
					NodeRequirements: []corev1.NodeSelectorRequirement{
						{
							Key:      corev1.LabelInstanceTypeStable,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"small-instance-type"},
						},
						{
							Key:      v1.NodePoolLabelKey,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"np-1"},
						},
						{
							Key:      v1.CapacityTypeLabelKey,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{v1.CapacityTypeReserved},
						},
						{
							Key:      corev1.LabelTopologyZone,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"test-zone-1"},
						},
					},
					PodRequirements: []corev1.PodAffinityTerm{
						{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: affLabels,
							},
							TopologyKey: corev1.LabelTopologyZone,
						},
					},
				})
			})

			bindings := ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(len(bindings.Bindings)).To(Equal(2))
			node := lo.Values(bindings.Bindings)[0].Node
			for _, b := range lo.Values(bindings.Bindings) {
				Expect(b.Node.Name).To(Equal(node.Name))
			}
			Expect(node.Labels).To(HaveKeyWithValue(cloudprovider.ReservationIDLabel, "r-small-instance-type"))
			Expect(node.Labels).To(HaveKeyWithValue(v1.CapacityTypeLabelKey, v1.CapacityTypeReserved))
			Expect(node.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, "small-instance-type"))
		})
	})
	Describe("NodePool requirements instance filtering", func() {
		It("should include the NodePool in scheduling errors from nodeclaim templates", func() {
			nodePool = test.NodePool(v1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "tainted-nodepool"},
				Spec: v1.NodePoolSpec{
					Template: v1.NodeClaimTemplate{
						Spec: v1.NodeClaimTemplateSpec{
							Taints: []corev1.Taint{{
								Key:    "example.com/dedicated",
								Value:  "spark",
								Effect: corev1.TaintEffectNoSchedule,
							}},
						},
					},
				},
			})
			ExpectApplied(ctx, env.Client, nodePool)

			pod := test.UnschedulablePod()
			results := ExpectProvisionedResults(ctx, env.Client, cluster, cloudProvider, prov, pod)
			Expect(results.PodErrors).To(HaveLen(1))
			err := lo.Values(results.PodErrors)[0].Error()
			Expect(err).To(ContainSubstring("NodePool=tainted-nodepool"))
			Expect(err).To(ContainSubstring("did not tolerate taint"))
		})
		It("should surface incompatible topology requirements before taints across NodePools", func() {
			tainted := test.NodePool()
			tainted.Spec.Weight = new(int32(100))
			tainted.Spec.Template.Spec.Taints = []corev1.Taint{{Key: "dedicated", Effect: corev1.TaintEffectNoSchedule}}
			ExpectApplied(ctx, env.Client, tainted, nodePool)

			pod := test.UnschedulablePod(test.PodOptions{
				PodRequirements: []corev1.PodAffinityTerm{{
					TopologyKey:   corev1.LabelTopologyZone,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "missing-peer"}},
				}},
			})
			results := ExpectProvisionedResults(ctx, env.Client, cluster, cloudProvider, prov, pod)
			Expect(results.PodErrors).To(HaveLen(1))
			Expect(lo.Values(results.PodErrors)[0]).To(MatchError(MatchRegexp(`unsatisfiable topology constraint.*did not tolerate taint`)))
		})
		It("should surface resource mismatches before taint errors across NodePools", func() {
			resourceNodePool := test.NodePool(v1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "resource-nodepool"},
			})
			taintedNodePool := test.NodePool(v1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "tainted-nodepool"},
				Spec: v1.NodePoolSpec{
					Template: v1.NodeClaimTemplate{
						Spec: v1.NodeClaimTemplateSpec{
							Taints: []corev1.Taint{{
								Key:    "example.com/dedicated",
								Value:  "spark",
								Effect: corev1.TaintEffectNoSchedule,
							}},
						},
					},
				},
			})
			ExpectApplied(ctx, env.Client, taintedNodePool, resourceNodePool)

			pod := test.UnschedulablePod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("2Ti"),
					},
				},
			})
			results := ExpectProvisionedResults(ctx, env.Client, cluster, cloudProvider, prov, pod)
			Expect(results.PodErrors).To(HaveLen(1))

			err := lo.Values(results.PodErrors)[0].Error()
			Expect(err).To(ContainSubstring("no instance type has enough resources"))
			Expect(err).To(ContainSubstring("did not tolerate taint"))
			Expect(err).To(ContainSubstring("NodePool=resource-nodepool"))
			Expect(err).To(ContainSubstring("NodePool=tainted-nodepool"))
			Expect(err).To(MatchRegexp(`no instance type has enough resources.*did not tolerate taint`))
		})
		It("should return appropriate pod error when no available instance types exist", func() {
			// First, verify the nodepool is ready and can schedule pods normally
			ExpectApplied(ctx, env.Client, nodePool)
			normalPod := test.UnschedulablePod()
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, normalPod)
			ExpectScheduled(ctx, env.Client, normalPod)

			// Update nodepool with a requirement for an instance type that does not exist
			nodePool = test.ReplaceRequirements(nodePool,
				v1.NodeSelectorRequirementWithMinValues{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"non-existent-instance-type"},
				},
			)
			ExpectApplied(ctx, env.Client, nodePool)

			// Create a pod that should fail to schedule due to being too large for the previously created node
			// and no available instance types
			pod := test.UnschedulablePod(test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod-filtered",
					Namespace: "default",
				},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("32"),
						corev1.ResourceMemory: resource.MustParse("256Gi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("32"),
						corev1.ResourceMemory: resource.MustParse("256Gi"),
					},
				},
			})

			// Attempt to provision the pod - it should fail
			results := ExpectProvisionedResults(ctx, env.Client, cluster, cloudProvider, prov, pod)
			Expect(results.PodErrors).To(HaveLen(1))
			for _, err := range results.PodErrors {
				fmt.Println(results.PodErrors[pod])
				ExpectNotScheduled(ctx, env.Client, pod)
				Expect(err.Error()).To(ContainSubstring("nodepool requirements filtered out all available instance types"))
			}
		})
		It("should handle multiple pods when requirements filter out all instance types", func() {
			nodePool = test.ReplaceRequirements(nodePool,
				v1.NodeSelectorRequirementWithMinValues{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"non-existent-arch"},
				},
			)
			ExpectApplied(ctx, env.Client, nodePool)

			// Create multiple pods that should all fail to schedule
			pods := []*corev1.Pod{
				test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "default"},
				}),
				test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-2", Namespace: "default"},
				}),
				test.UnschedulablePod(test.PodOptions{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-3", Namespace: "default"},
				}),
			}

			// ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			results := ExpectProvisionedResults(ctx, env.Client, cluster, cloudProvider, prov, pods...)
			Expect(results.PodErrors).To(HaveLen(3))
			for pod, err := range results.PodErrors {
				ExpectNotScheduled(ctx, env.Client, pod)
				Expect(err.Error()).To(ContainSubstring("nodepool requirements filtered out all available instance types"))
			}
		})
		It("should handle conflicting requirements that eliminate all instance types", func() {
			// Create conflicting requirements that no instance type can satisfy
			nodePool = test.ReplaceRequirements(nodePool,
				// Require both amd64 and arm64 architecture (impossible)
				v1.NodeSelectorRequirementWithMinValues{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"amd64"},
				},
				v1.NodeSelectorRequirementWithMinValues{
					Key:      corev1.LabelArchStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"arm64"},
				},
			)
			ExpectApplied(ctx, env.Client, nodePool)

			pod := test.UnschedulablePod(test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "conflicting-requirements-pod",
					Namespace: "default",
				},
			})
			results := ExpectProvisionedResults(ctx, env.Client, cluster, cloudProvider, prov, pod)
			Expect(results.PodErrors).To(HaveLen(1))
			for _, err := range results.PodErrors {
				Expect(err.Error()).To(ContainSubstring("nodepool requirements filtered out all available instance types"))
			}
		})
		It("should handle zone requirements that filter out all instance types", func() {
			// Use a zone requirement that doesn't match any available instance types
			nodePool = test.ReplaceRequirements(nodePool,
				v1.NodeSelectorRequirementWithMinValues{
					Key:      corev1.LabelTopologyZone,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{"non-existent-zone-1", "non-existent-zone-2"},
				},
			)
			ExpectApplied(ctx, env.Client, nodePool)

			pod := test.UnschedulablePod(test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "zone-filtered-pod",
					Namespace: "default",
				},
			})

			results := ExpectProvisionedResults(ctx, env.Client, cluster, cloudProvider, prov, pod)
			Expect(results.PodErrors).To(HaveLen(1))
			for _, err := range results.PodErrors {
				Expect(err.Error()).To(ContainSubstring("nodepool requirements filtered out all available instance types"))
			}
		})
	})

	Describe("Dynamic Resource Allocation (DRA)", func() {
		DescribeTable("should handle DRA pods correctly",
			func(testCase string, podOptions test.PodOptions, expectNodeClaims bool, expectDRAError bool) {
				nodePool = test.NodePool()
				ExpectApplied(ctx, env.Client, nodePool)

				// Create the test pod with specified options
				pod := test.Pod(podOptions)

				scheduler, err := prov.NewScheduler(ctx, []*corev1.Pod{pod}, nil, nil)
				Expect(err).ToNot(HaveOccurred())
				results, err := scheduler.Solve(ctx, []*corev1.Pod{pod})
				Expect(err).ToNot(HaveOccurred())

				if expectNodeClaims {
					// Should create NodeClaims for non-DRA pods
					Expect(results.NewNodeClaims).To(HaveLen(1))
					Expect(results.PodErrors).To(BeEmpty())
				} else {
					// Should not create NodeClaims for DRA pods
					Expect(results.NewNodeClaims).To(BeEmpty())
				}

				if expectDRAError {
					// Verify DRA errors are correctly identified and filtered
					draErrors := results.DRAErrors()
					Expect(draErrors).To(HaveLen(1))
					Expect(draErrors).To(HaveKey(pod))
				} else {
					// Verify no DRA errors for non-DRA pods
					Expect(results.DRAErrors()).To(BeEmpty())
				}
			},
			Entry("container with resource claims", "container-dra", test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dra-container-pod",
					Namespace: "default",
					UID:       "dra-container-pod-uid",
				},
				Image: "nvidia/cuda:latest",
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
				ContainerResourceClaims: []corev1.ResourceClaim{
					{Name: "gpu-claim"},
				},
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse},
				},
				Phase: corev1.PodPending,
			}, false, true),
			Entry("init container with resource claims", "init-container-dra", test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dra-init-container-pod",
					Namespace: "default",
					UID:       "dra-init-container-pod-uid",
				},
				Image: "nginx:latest",
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
				InitContainers: []corev1.Container{
					{
						Image: "nvidia/cuda:latest",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("512Mi"),
							},
						},
					},
				},
				InitContainerResourceClaims: []corev1.ResourceClaim{
					{Name: "gpu-init-claim"},
				},
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse},
				},
				Phase: corev1.PodPending,
			}, false, true),
			Entry("pod with both container and init container resource claims", "both-dra", test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dra-both-pod",
					Namespace: "default",
					UID:       "dra-both-pod-uid",
				},
				Image: "nvidia/cuda:latest",
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
				ContainerResourceClaims: []corev1.ResourceClaim{
					{Name: "gpu-claim"},
				},
				InitContainers: []corev1.Container{
					{
						Image: "busybox:latest",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("250m"),
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							},
						},
					},
				},
				InitContainerResourceClaims: []corev1.ResourceClaim{
					{Name: "storage-init-claim"},
				},
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse},
				},
				Phase: corev1.PodPending,
			}, false, true),
			Entry("non-DRA pod without resource claims", "non-dra", test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "non-dra-pod",
					Namespace: "default",
					UID:       "non-dra-pod-uid",
				},
				Image: "nginx:latest",
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodScheduled, Reason: corev1.PodReasonUnschedulable, Status: corev1.ConditionFalse},
				},
				Phase: corev1.PodPending,
			}, true, false),
		)

		It("should handle DaemonSet pods with DRA requirements based on IgnoreDRARequests flag value", func() {
			nodePool = test.NodePool()
			ExpectApplied(ctx, env.Client, nodePool)

			// DRA daemon pod with larger CPU requirements
			draDaemonPod := test.Pod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")},
				},
				ContainerResourceClaims: []corev1.ResourceClaim{{Name: "gpu-claim"}}, // DRA requirement
			})
			draDaemonPod.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "DaemonSet",
				Name:       "dra-daemon",
			}}

			// application pod to be scheduled
			appPod := test.UnschedulablePod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				},
			})

			// When IgnoreDRARequests = true (default): only appPod counts (1 CPU total)
			ctx1 := options.ToContext(ctx, test.Options(test.OptionsFields{IgnoreDRARequests: new(true)}))
			topology1, err := scheduling.NewTopology(ctx1, env.Client, cluster, nil, []*v1.NodePool{nodePool},
				map[string][]*cloudprovider.InstanceType{nodePool.Name: cloudProvider.InstanceTypes}, []*corev1.Pod{appPod})
			Expect(err).ToNot(HaveOccurred())
			scheduler1 := scheduling.NewScheduler(ctx1, env.Client, []*v1.NodePool{nodePool}, cluster, nil, topology1,
				map[string][]*cloudprovider.InstanceType{nodePool.Name: cloudProvider.InstanceTypes},
				[]*corev1.Pod{draDaemonPod}, events.NewRecorder(&record.FakeRecorder{}), env.Clock, nil, nil, nil, nil)
			results1, err := scheduler1.Solve(ctx1, []*corev1.Pod{appPod})
			Expect(err).ToNot(HaveOccurred())
			Expect(results1.NewNodeClaims).To(HaveLen(1))
			allocatedCPU1 := results1.NewNodeClaims[0].InstanceTypeOptions[0].Capacity[corev1.ResourceCPU]

			// When IgnoreDRARequests = false: both draDaemonPod + appPod count (3+1=4 CPU total)
			ctx2 := options.ToContext(ctx, test.Options(test.OptionsFields{IgnoreDRARequests: new(false)}))
			topology2, err := scheduling.NewTopology(ctx2, env.Client, cluster, nil, []*v1.NodePool{nodePool},
				map[string][]*cloudprovider.InstanceType{nodePool.Name: cloudProvider.InstanceTypes}, []*corev1.Pod{appPod})
			Expect(err).ToNot(HaveOccurred())
			scheduler2 := scheduling.NewScheduler(ctx2, env.Client, []*v1.NodePool{nodePool}, cluster, nil, topology2,
				map[string][]*cloudprovider.InstanceType{nodePool.Name: cloudProvider.InstanceTypes},
				[]*corev1.Pod{draDaemonPod}, events.NewRecorder(&record.FakeRecorder{}), env.Clock, nil, nil, nil, nil)
			results2, err := scheduler2.Solve(ctx2, []*corev1.Pod{appPod})
			Expect(err).ToNot(HaveOccurred())
			Expect(results2.NewNodeClaims).To(HaveLen(1))
			allocatedCPU2 := results2.NewNodeClaims[0].InstanceTypeOptions[0].Capacity[corev1.ResourceCPU]

			// Verify that when DRA is ignored, less CPU is allocated (smaller instance selected) than when DRA is counted
			Expect(allocatedCPU1.Cmp(allocatedCPU2)).To(BeNumerically("<", 0))
		})
	})
	Context("Offering Overrides", func() {
		It("should only select instance types whose offerings have CapacityOverride when pod requests an override resource", func() {
			extendedResource := corev1.ResourceName("test.com/extended-slots")
			// Create instance types with default offerings
			overrideInstanceType := fake.NewInstanceType("override-capable", fake.WithResources(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			}))
			// Append offerings with overrides cloned from existing base offerings
			baseOfferings := make([]*cloudprovider.Offering, len(overrideInstanceType.Offerings))
			copy(baseOfferings, overrideInstanceType.Offerings)
			for _, o := range baseOfferings {
				overrideOffering := &cloudprovider.Offering{
					Available:        o.Available,
					Compatible:       true,
					Requirements:     o.Requirements,
					Price:            o.Price,
					CapacityOverride: corev1.ResourceList{extendedResource: resource.MustParse("4")},
					OverheadOverride: &cloudprovider.InstanceTypeOverhead{
						SystemReserved: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
					},
				}
				overrideInstanceType.Offerings = append(overrideInstanceType.Offerings, overrideOffering)
			}
			normalInstanceType := fake.NewInstanceType("normal", fake.WithResources(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			}))
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{overrideInstanceType, normalInstanceType}
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{extendedResource: resource.MustParse("1")},
					Limits:   corev1.ResourceList{extendedResource: resource.MustParse("1")},
				},
			})
			ExpectApplied(ctx, env.Client, pod)

			results, _ := prov.Schedule(ctx)
			Expect(results.NewNodeClaims).To(HaveLen(1))
			instanceTypeNames := lo.Map(results.NewNodeClaims[0].InstanceTypeOptions, func(it *cloudprovider.InstanceType, _ int) string {
				return it.Name
			})
			Expect(instanceTypeNames).To(ContainElement("override-capable"))
			Expect(instanceTypeNames).ToNot(ContainElement("normal"))
		})
		It("should reject instance type when override allocatable fits but override offerings are unavailable", func() {
			extendedResource := corev1.ResourceName("test.com/extended-slots")
			// Create instance type with default offerings
			overrideInstanceType := fake.NewInstanceType("override-capable", fake.WithResources(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			}))
			// Append override offerings but mark them all as UNAVAILABLE
			baseOfferings := make([]*cloudprovider.Offering, len(overrideInstanceType.Offerings))
			copy(baseOfferings, overrideInstanceType.Offerings)
			for _, o := range baseOfferings {
				overrideInstanceType.Offerings = append(overrideInstanceType.Offerings, &cloudprovider.Offering{
					Available:        false,
					Compatible:       true, // unavailable!
					Requirements:     o.Requirements,
					Price:            o.Price,
					CapacityOverride: corev1.ResourceList{extendedResource: resource.MustParse("4")},
					OverheadOverride: &cloudprovider.InstanceTypeOverhead{
						SystemReserved: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
					},
				})
			}
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{overrideInstanceType}
			ExpectApplied(ctx, env.Client, nodePool)
			pod := test.UnschedulablePod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{extendedResource: resource.MustParse("1")},
					Limits:   corev1.ResourceList{extendedResource: resource.MustParse("1")},
				},
			})
			ExpectApplied(ctx, env.Client, pod)

			results, _ := prov.Schedule(ctx)
			// No NodeClaims should be created — the override allocatable fits but its offerings are unavailable
			Expect(results.NewNodeClaims).To(HaveLen(0))
		})
	})
})

func ExpectMaxSkew(ctx context.Context, c client.Client, namespace string, constraint *corev1.TopologySpreadConstraint) Assertion {
	GinkgoHelper()
	nodes := &corev1.NodeList{}
	Expect(c.List(ctx, nodes)).To(Succeed())
	pods := &corev1.PodList{}
	Expect(c.List(ctx, pods, scheduling.TopologyListOptions(namespace, constraint.LabelSelector))).To(Succeed())
	skew := map[string]int{}

	nodeMap := map[string]*corev1.Node{}
	for i, node := range nodes.Items {
		nodeMap[node.Name] = &nodes.Items[i]
	}

	for i, pod := range pods.Items {
		if scheduling.IgnoredForTopology(&pods.Items[i]) {
			continue
		}
		node := nodeMap[pod.Spec.NodeName]
		if pod.Spec.NodeName == node.Name {
			if constraint.TopologyKey == corev1.LabelHostname {
				skew[node.Name]++ // Check node name since hostname labels aren't applied
			}
			if constraint.TopologyKey == corev1.LabelTopologyZone {
				if key, ok := node.Labels[constraint.TopologyKey]; ok {
					skew[key]++
				}
			}
			if constraint.TopologyKey == v1.CapacityTypeLabelKey {
				if key, ok := node.Labels[constraint.TopologyKey]; ok {
					skew[key]++
				}
			}
		}
	}

	var minCount = math.MaxInt
	var maxCount = math.MinInt
	for _, count := range skew {
		if count < minCount {
			minCount = count
		}
		if count > maxCount {
			maxCount = count
		}
	}
	return Expect(maxCount - minCount)
}

// hookedCloudProvider runs hook on the first GetInstanceTypes call. Provisioner.Schedule makes that call after it has
// listed the pods on deleting nodes and before it builds the topology.
type hookedCloudProvider struct {
	*fake.CloudProvider
	hook func()
}

func (h *hookedCloudProvider) GetInstanceTypes(ctx context.Context, np *v1.NodePool) ([]*cloudprovider.InstanceType, error) {
	if hook := h.hook; hook != nil {
		h.hook = nil
		hook()
	}
	return h.CloudProvider.GetInstanceTypes(ctx, np)
}

func ExpectDeleteAllUnscheduledPods(ctx2 context.Context, c client.Client) {
	var pods corev1.PodList
	Expect(c.List(ctx2, &pods)).To(Succeed())
	for i := range pods.Items {
		if pods.Items[i].Spec.NodeName == "" {
			ExpectDeleted(ctx2, c, &pods.Items[i])
		}
	}
}

// Functions below this line are used for the instance type selection testing
// -----------
func supportedInstanceTypes(nodeClaim *v1.NodeClaim) (res []*cloudprovider.InstanceType) {
	reqs := pscheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)
	return lo.Filter(cloudProvider.InstanceTypes, func(i *cloudprovider.InstanceType, _ int) bool {
		return reqs.Get(corev1.LabelInstanceTypeStable).Has(i.Name)
	})
}

func getInstanceTypeMap(its []*cloudprovider.InstanceType) map[string]*cloudprovider.InstanceType {
	return lo.SliceToMap(its, func(it *cloudprovider.InstanceType) (string, *cloudprovider.InstanceType) {
		return it.Name, it
	})
}

func getMinPrice(its []*cloudprovider.InstanceType) float64 {
	minPrice := math.MaxFloat64
	for _, it := range its {
		for _, of := range it.Offerings {
			minPrice = math.Min(minPrice, of.Price)
		}
	}
	return minPrice
}

func filterInstanceTypes(types []*cloudprovider.InstanceType, pred func(i *cloudprovider.InstanceType) bool) []*cloudprovider.InstanceType {
	var ret []*cloudprovider.InstanceType
	for _, it := range types {
		if pred(it) {
			ret = append(ret, it)
		}
	}
	return ret
}

func ExpectInstancesWithOffering(instanceTypes []*cloudprovider.InstanceType, capacityType string, zone string) {
	for _, it := range instanceTypes {
		matched := false
		for _, offering := range it.Offerings {
			if offering.Requirements.Get(v1.CapacityTypeLabelKey).Any() == capacityType && offering.Requirements.Get(corev1.LabelTopologyZone).Any() == zone {
				matched = true
			}
		}
		Expect(matched).To(BeTrue(), fmt.Sprintf("expected to find zone %s / capacity type %s in an offering", zone, capacityType))
	}
}

func ExpectInstancesWithLabel(instanceTypes []*cloudprovider.InstanceType, label string, value string) {
	for _, it := range instanceTypes {
		switch label {
		case corev1.LabelArchStable:
			Expect(it.Requirements.Get(corev1.LabelArchStable).Has(value)).To(BeTrue(), fmt.Sprintf("expected to find an arch of %s", value))
		case corev1.LabelOSStable:
			Expect(it.Requirements.Get(corev1.LabelOSStable).Has(value)).To(BeTrue(), fmt.Sprintf("expected to find an OS of %s", value))
		case corev1.LabelTopologyZone:
			{
				matched := false
				for _, offering := range it.Offerings {
					if offering.Requirements.Get(corev1.LabelTopologyZone).Any() == value {
						matched = true
						break
					}
				}
				Expect(matched).To(BeTrue(), fmt.Sprintf("expected to find zone %s in an offering", value))
			}
		case v1.CapacityTypeLabelKey:
			{
				matched := false
				for _, offering := range it.Offerings {
					if offering.Requirements.Get(v1.CapacityTypeLabelKey).Any() == value {
						matched = true
						break
					}
				}
				Expect(matched).To(BeTrue(), fmt.Sprintf("expected to find capacity type %s in an offering", value))
			}
		default:
			Fail(fmt.Sprintf("unsupported label %s in test", label))
		}
	}
}
