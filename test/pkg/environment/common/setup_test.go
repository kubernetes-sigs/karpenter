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

package common

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("ExpectTestingFinalizerAdded", func() {
	It("keeps a concurrent writer's changes when the cached node is stale", func() {
		ctx := context.Background()
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
		raced := false
		race := func(ctx context.Context, c client.WithWatch) {
			if raced {
				return
			}
			raced = true
			current := &corev1.Node{}
			Expect(c.Get(ctx, client.ObjectKeyFromObject(node), current)).To(Succeed())
			current.Labels = map[string]string{"other": "writer"}
			current.Finalizers = append(current.Finalizers, "other/finalizer")
			Expect(c.Update(ctx, current)).To(Succeed())
		}
		kubeClient := fake.NewClientBuilder().WithObjects(node.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				race(ctx, c)
				return c.Patch(ctx, obj, patch, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				race(ctx, c)
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
		env := &Environment{Context: ctx, Client: kubeClient}

		env.ExpectTestingFinalizerAdded(node)

		Expect(raced).To(BeTrue())
		stored := &corev1.Node{}
		Expect(kubeClient.Get(ctx, client.ObjectKeyFromObject(node), stored)).To(Succeed())
		Expect(stored.Labels).To(HaveKeyWithValue("other", "writer"))
		Expect(stored.Finalizers).To(ConsistOf("other/finalizer", TestingFinalizer))
	})
})
