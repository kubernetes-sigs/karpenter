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

package fake

import (
	"context"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/awslabs/operatorpkg/serrors"
	"github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

func init() {
	v1.WellKnownLabels = v1.WellKnownLabels.Insert(v1alpha1.LabelReservationID)
	cloudprovider.ReservationIDLabel = v1alpha1.LabelReservationID
	cloudprovider.ReservedCapacityLabels.Insert(v1alpha1.LabelReservationID)
}

var _ cloudprovider.CloudProvider = (*CloudProvider)(nil)

type CloudProvider struct {
	InstanceTypes            []*cloudprovider.InstanceType
	InstanceTypesForNodePool map[string][]*cloudprovider.InstanceType
	ErrorsForNodePool        map[string]error

	mu sync.RWMutex
	// CreateCalls contains the arguments for every create call that was made since it was cleared
	CreateCalls        []*v1.NodeClaim
	AllowedCreateCalls int
	NextCreateErr      error
	NextGetErr         error
	NextDeleteErr      error
	NextRebootErr      error
	DeleteCalls        []*v1.NodeClaim
	RebootCalls        []*v1.NodeClaim
	RebootOperationIDs []string
	// RebootReasons holds the reason passed to every successful reboot call, in the same order as RebootCalls.
	RebootReasons []v1.DisruptionReason
	GetCalls      []string

	CreatedNodeClaims map[string]*v1.NodeClaim
	Drifted           cloudprovider.DriftReason
	// DriftAction is returned with Drifted, defaulting to ReplaceNode.
	DriftAction cloudprovider.DisruptionAction
	// DriftStatuses and DriftStatusErrors override Drifted and DriftAction per NodeClaim name.
	DriftStatuses     map[string]cloudprovider.DriftStatus
	DriftStatusErrors map[string]error
	// DriftOperationsInProgress names NodeClaims that get a *DriftOperationInProgressError, ahead of the fields above.
	DriftOperationsInProgress sets.Set[string]
	GetDriftStatusCalls       []string
	NodeClassGroupVersionKind []schema.GroupVersionKind
	RepairPolicy              []cloudprovider.RepairPolicy
}

func NewCloudProvider() *CloudProvider {
	return &CloudProvider{
		AllowedCreateCalls:        math.MaxInt,
		CreatedNodeClaims:         map[string]*v1.NodeClaim{},
		InstanceTypesForNodePool:  map[string][]*cloudprovider.InstanceType{},
		ErrorsForNodePool:         map[string]error{},
		DriftStatuses:             map[string]cloudprovider.DriftStatus{},
		DriftStatusErrors:         map[string]error{},
		DriftOperationsInProgress: sets.New[string](),
	}
}

// Reset is for BeforeEach calls in testing to reset the tracking of CreateCalls
func (c *CloudProvider) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.CreateCalls = nil
	c.CreatedNodeClaims = map[string]*v1.NodeClaim{}
	c.InstanceTypes = nil
	c.InstanceTypesForNodePool = map[string][]*cloudprovider.InstanceType{}
	c.ErrorsForNodePool = map[string]error{}
	c.AllowedCreateCalls = math.MaxInt
	c.NextCreateErr = nil
	c.NextDeleteErr = nil
	c.NextRebootErr = nil
	c.NextGetErr = nil
	c.DeleteCalls = []*v1.NodeClaim{}
	c.RebootCalls = nil
	c.RebootOperationIDs = nil
	c.RebootReasons = nil
	c.GetCalls = nil
	c.Drifted = ""
	c.DriftAction = ""
	c.DriftStatuses = map[string]cloudprovider.DriftStatus{}
	c.DriftStatusErrors = map[string]error{}
	c.DriftOperationsInProgress = sets.New[string]()
	c.GetDriftStatusCalls = nil
	c.NodeClassGroupVersionKind = []schema.GroupVersionKind{
		{
			Group:   "",
			Version: "",
			Kind:    "",
		},
	}
	c.RepairPolicy = []cloudprovider.RepairPolicy{
		{
			ConditionType:          "BadNode",
			ConditionStatus:        corev1.ConditionFalse,
			TolerationDuration:     30 * time.Minute,
			TerminationGracePeriod: new(time.Duration(0)),
			Action:                 cloudprovider.ReplaceNode,
		},
	}
}

func (c *CloudProvider) Reboot(_ context.Context, nodeClaim *v1.NodeClaim, operationID string, reason v1.DisruptionReason) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.NextRebootErr != nil {
		temp := c.NextRebootErr
		c.NextRebootErr = nil
		return temp
	}
	c.RebootCalls = append(c.RebootCalls, nodeClaim)
	c.RebootOperationIDs = append(c.RebootOperationIDs, operationID)
	c.RebootReasons = append(c.RebootReasons, reason)
	return nil
}

func (c *CloudProvider) Create(ctx context.Context, nodeClaim *v1.NodeClaim) (*v1.NodeClaim, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.NextCreateErr != nil {
		temp := c.NextCreateErr
		c.NextCreateErr = nil
		return nil, temp
	}

	c.CreateCalls = append(c.CreateCalls, nodeClaim)
	if len(c.CreateCalls) > c.AllowedCreateCalls {
		return &v1.NodeClaim{}, fmt.Errorf("erroring as number of AllowedCreateCalls has been exceeded")
	}
	reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)
	np := &v1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: nodeClaim.Labels[v1.NodePoolLabelKey]}}
	instanceTypes := lo.Filter(lo.Must(c.GetInstanceTypes(ctx, np)), func(i *cloudprovider.InstanceType, _ int) bool {
		if !reqs.IsCompatible(i.Requirements, scheduling.AllowUndefinedWellKnownLabels) {
			return false
		}
		return len(fittingOfferings(i, reqs, nodeClaim.Spec.Resources.Requests)) != 0
	})
	// Order instance types so that we get the cheapest instance types of the available offerings
	sort.Slice(instanceTypes, func(i, j int) bool {
		iOfferings := fittingOfferings(instanceTypes[i], reqs, nodeClaim.Spec.Resources.Requests)
		jOfferings := fittingOfferings(instanceTypes[j], reqs, nodeClaim.Spec.Resources.Requests)
		return iOfferings.Cheapest().Price < jOfferings.Cheapest().Price
	})
	instanceType := instanceTypes[0]
	// Labels
	labels := map[string]string{}
	for key, requirement := range instanceType.Requirements {
		if requirement.Operator() == corev1.NodeSelectorOpIn {
			labels[key] = requirement.Values()[0]
		}
	}
	// Find offering, prioritizing reserved instances
	var offering *cloudprovider.Offering
	offerings := fittingOfferings(instanceType, reqs, nodeClaim.Spec.Resources.Requests)
	lo.Must0(len(offerings) != 0, "created nodeclaim with no available offerings")
	for _, o := range offerings {
		// Only launch into a reserved offering that still has capacity. A full reservation stays Available (health) but
		// is not launchable — matching the real provider, where reservation capacity and offering availability are
		// independent axes (a full-but-healthy reservation is Available=true with ReservationCapacity=0). We do NOT
		// flip Available on exhaustion; downstream scheduling/pricing already treats a zero-capacity reserved offering
		// as non-launchable (see Offering.Launchable / offeringsToReserve).
		if o.CapacityType() == v1.CapacityTypeReserved && o.ReservationCapacity > 0 {
			o.ReservationCapacity -= 1
			offering = o
			break
		}
	}
	if offering == nil {
		offering = offerings[0]
	}
	// Propagate labels dictated by offering requirements - e.g. zone, capacity-type, and reservation-id
	for _, req := range offering.Requirements {
		labels[req.Key] = req.Any()
	}

	created := &v1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        nodeClaim.Name,
			Labels:      lo.Assign(labels, nodeClaim.Labels),
			Annotations: nodeClaim.Annotations,
		},
		Spec: *nodeClaim.Spec.DeepCopy(),
		Status: v1.NodeClaimStatus{
			ProviderID:  test.RandomProviderID(),
			Capacity:    lo.PickBy(instanceType.Capacity, func(_ corev1.ResourceName, v resource.Quantity) bool { return !resources.IsZero(v) }),
			Allocatable: lo.PickBy(instanceType.Allocatable(), func(_ corev1.ResourceName, v resource.Quantity) bool { return !resources.IsZero(v) }),
		},
	}
	c.CreatedNodeClaims[created.Status.ProviderID] = created
	return created, nil
}

// fittingOfferings returns the instance type's available offerings that are compatible with the requirements and
// belong to an allocatable group the requests fit in. Offerings with a CapacityOverride or OverheadOverride form their
// own groups, so the offering a NodeClaim launches into must be chosen by its group's allocatable, not the base one.
func fittingOfferings(instanceType *cloudprovider.InstanceType, reqs scheduling.Requirements, requests corev1.ResourceList) cloudprovider.Offerings {
	var offerings cloudprovider.Offerings
	for _, group := range instanceType.AllocatableOfferingsList() {
		if !resources.Fits(requests, group.Allocatable) {
			continue
		}
		offerings = append(offerings, group.Offerings.Compatible(reqs)...)
	}
	return offerings
}

func (c *CloudProvider) Get(_ context.Context, id string) (*v1.NodeClaim, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.NextGetErr != nil {
		tempError := c.NextGetErr
		c.NextGetErr = nil
		return nil, tempError
	}
	c.GetCalls = append(c.GetCalls, id)
	if nodeClaim, ok := c.CreatedNodeClaims[id]; ok {
		return nodeClaim.DeepCopy(), nil
	}
	return nil, cloudprovider.NewNodeClaimNotFoundError(serrors.Wrap(fmt.Errorf("no nodeclaim exists with id"), "id", id))
}

func (c *CloudProvider) List(_ context.Context) ([]*v1.NodeClaim, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return lo.Map(lo.Values(c.CreatedNodeClaims), func(nc *v1.NodeClaim, _ int) *v1.NodeClaim {
		return nc.DeepCopy()
	}), nil
}

func (c *CloudProvider) GetInstanceTypes(_ context.Context, np *v1.NodePool) ([]*cloudprovider.InstanceType, error) {
	if np != nil {
		if err, ok := c.ErrorsForNodePool[np.Name]; ok {
			return nil, err
		}

		if v, ok := c.InstanceTypesForNodePool[np.Name]; ok {
			return v, nil
		}
	}
	if c.InstanceTypes != nil {
		return c.InstanceTypes, nil
	}
	return []*cloudprovider.InstanceType{
		NewInstanceType("default-instance-type"),
		NewInstanceType("small-instance-type",
			WithResources(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("2Gi"),
			}),
		),
		NewInstanceType("gpu-vendor-instance-type",
			WithResources(corev1.ResourceList{
				ResourceGPUVendorA: resource.MustParse("2"),
			}),
		),
		NewInstanceType("gpu-vendor-b-instance-type",
			WithResources(corev1.ResourceList{
				ResourceGPUVendorB: resource.MustParse("2"),
			}),
		),
		NewInstanceType("arm-instance-type",
			WithArchitecture("arm64"),
			WithOperatingSystems("ios", string(corev1.Linux), string(corev1.Windows), "darwin"),
			WithResources(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("16"),
				corev1.ResourceMemory: resource.MustParse("128Gi"),
			}),
		),
		NewInstanceType("single-pod-instance-type",
			WithResources(corev1.ResourceList{
				corev1.ResourcePods: resource.MustParse("1"),
			}),
		),
	}, nil
}

func (c *CloudProvider) Delete(_ context.Context, nc *v1.NodeClaim) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.NextDeleteErr != nil {
		tempError := c.NextDeleteErr
		c.NextDeleteErr = nil
		return tempError
	}

	c.DeleteCalls = append(c.DeleteCalls, nc)
	if _, ok := c.CreatedNodeClaims[nc.Status.ProviderID]; ok {
		delete(c.CreatedNodeClaims, nc.Status.ProviderID)
		return nil
	}
	return cloudprovider.NewNodeClaimNotFoundError(serrors.Wrap(fmt.Errorf("no nodeclaim exists with provider id"), "provider-id", nc.Status.ProviderID))
}

func (c *CloudProvider) GetDriftStatus(_ context.Context, nodeClaim *v1.NodeClaim) (cloudprovider.DriftStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.GetDriftStatusCalls = append(c.GetDriftStatusCalls, nodeClaim.Name)
	if c.DriftOperationsInProgress.Has(nodeClaim.Name) {
		return cloudprovider.DriftStatus{}, cloudprovider.NewDriftOperationInProgressError(fmt.Errorf("in-place drift operation for %s is unconfirmed", nodeClaim.Name))
	}
	if err, ok := c.DriftStatusErrors[nodeClaim.Name]; ok {
		return cloudprovider.DriftStatus{}, err
	}
	if s, ok := c.DriftStatuses[nodeClaim.Name]; ok {
		return s, nil
	}
	if c.Drifted == "" {
		return cloudprovider.NotDrifted, nil
	}
	return cloudprovider.DriftStatus{Action: lo.Ternary(c.DriftAction == "", cloudprovider.ReplaceNode, c.DriftAction), Reason: c.Drifted}, nil
}

func (c *CloudProvider) RepairPolicies() []cloudprovider.RepairPolicy {
	return c.RepairPolicy
}

// Name returns the CloudProvider implementation name.
func (c *CloudProvider) Name() string {
	return "fake"
}

func (c *CloudProvider) GetSupportedNodeClasses() []status.Object {
	return []status.Object{&v1alpha1.TestNodeClass{}}
}
