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

package state_test

import (
	"context"
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/controllers/state/informer"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/state/cost"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

// slowGetClient slows reconciles below the rate of updates, as contention does while cluster state is unsynced
type slowGetClient struct {
	client.Client
	delay time.Duration
}

func (c slowGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	time.Sleep(c.delay)
	return c.Client.Get(ctx, key, obj, opts...)
}

var _ = Describe("Cluster State Sync on Startup", func() {
	const reconcileDelay = 50 * time.Millisecond
	var startupCluster *state.Cluster
	var mgr manager.Manager
	var registerCtx context.Context

	BeforeEach(func() {
		startupCluster = state.NewCluster(env.Clock, env.Client, cloudProvider)
		mgr = lo.Must(manager.New(env.Config, manager.Options{
			Scheme:     env.Scheme,
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: ctrlconfig.Controller{SkipNameValidation: new(true)},
		}))
		// 1 CPU gives the minimum of 10 concurrent reconciles, so the updates below outpace the controller
		registerCtx = options.ToContext(ctx, test.Options(test.OptionsFields{CPURequests: new(int64(1000))}))
	})

	// expectSyncedWhileUpdating starts the manager while the hot objects are updated faster than they're reconciled,
	// and expects every quiet object, which never changes, to still reach cluster state
	expectSyncedWhileUpdating := func(quiet, hot []client.Object) {
		ExpectApplied(ctx, env.Client, append(quiet, hot...)...)

		updateCtx, stopUpdates := context.WithCancel(ctx)
		var updates sync.WaitGroup
		for _, obj := range hot {
			updates.Go(func() {
				defer GinkgoRecover()
				for i := 0; updateCtx.Err() == nil; i++ {
					patch := client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"annotations":{"test.karpenter.sh/update":"%d"}}}`, i))
					if err := env.Client.Patch(updateCtx, obj, patch); updateCtx.Err() == nil && !errors.IsNotFound(err) {
						Expect(err).ToNot(HaveOccurred())
					}
					time.Sleep(20 * time.Millisecond)
				}
			})
		}
		mgrCtx, stopMgr := context.WithCancel(ctx)
		mgrDone := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(mgrDone)
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()
		defer func() {
			stopUpdates()
			updates.Wait()
			stopMgr()
			<-mgrDone
		}()

		Eventually(func() bool { return startupCluster.Synced(ctx) }).WithTimeout(30 * time.Second).Should(BeTrue())
	}

	It("should sync NodeClaims that never change while other NodeClaims are updated faster than they're reconciled", func() {
		controller := informer.NewNodeClaimController(slowGetClient{Client: mgr.GetClient(), delay: reconcileDelay}, cloudProvider, startupCluster, cost.NewClusterCost(ctx, cloudProvider, env.Client))
		Expect(controller.Register(registerCtx, mgr)).To(Succeed())
		nodeClaims := func(n int) []client.Object { return lo.Times(n, func(int) client.Object { return test.NodeClaim() }) }
		expectSyncedWhileUpdating(nodeClaims(20), nodeClaims(30))
	})
	It("should sync Nodes that never change while other Nodes are updated faster than they're reconciled", func() {
		controller := informer.NewNodeController(slowGetClient{Client: mgr.GetClient(), delay: reconcileDelay}, startupCluster)
		Expect(controller.Register(registerCtx, mgr)).To(Succeed())
		nodes := func(n int) []client.Object {
			return lo.Times(n, func(int) client.Object { return test.Node(test.NodeOptions{ProviderID: test.RandomProviderID()}) })
		}
		expectSyncedWhileUpdating(nodes(20), nodes(30))
	})
})
