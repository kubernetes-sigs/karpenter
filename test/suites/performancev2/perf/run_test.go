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

package perf_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/karpenter/test/suites/performancev2/perf"
)

var (
	ready = func(name string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PodSpec{NodeName: "n"}, Status: corev1.PodStatus{
			Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		}}
	}
	pending = func(name string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.PodStatus{
			Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable"}},
		}}
	}
	notReady = func(name string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PodSpec{NodeName: "n"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	}
	terminating = func(name string) corev1.Pod {
		p := ready(name)
		p.DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)}
		p.Finalizers = []string{"test/finalizer"}
		return p
	}
)

var _ = Describe("UnhealthyPods", func() {
	It("counts unhealthy pods by phase and scheduling reason and skips healthy ones", func() {
		Expect(perf.UnhealthyPods([]corev1.Pod{ready("ready"), pending("a"), pending("b"), notReady("not-ready")})).To(Equal(
			`2 Pending/Unschedulable unbound, 1 Running (e.g. a on "", not-ready on "n")`))
	})
	It("counts a Running and Ready pod that is being deleted as Terminating", func() {
		Expect(perf.UnhealthyPods([]corev1.Pod{terminating("t")})).To(Equal(`1 Terminating (e.g. t on "n")`))
	})
	It("reports none for no pods", func() {
		Expect(perf.UnhealthyPods(nil)).To(Equal("none"))
	})
	It("doesn't depend on the order of the pods", func() {
		pods := []corev1.Pod{pending("a"), pending("b"), notReady("c"), terminating("d"), ready("e")}
		reversed := []corev1.Pod{pods[4], pods[3], pods[2], pods[1], pods[0]}
		Expect(perf.UnhealthyPods(reversed)).To(Equal(perf.UnhealthyPods(pods)))
		Expect(perf.UnhealthyPods(pods)).To(Equal(`2 Pending/Unschedulable unbound, 1 Running, 1 Terminating (e.g. a on "", c on "n", d on "n")`))
	})
})

var _ = Describe("HealthyPods", func() {
	scenarioPod := func(p corev1.Pod, scenario string) client.Object {
		p.Namespace, p.Labels = "default", map[string]string{perf.ScenarioLabel: scenario}
		return &p
	}
	kubeClient := func() client.Client {
		return fake.NewClientBuilder().WithObjects(
			scenarioPod(ready("ready"), "s"),
			scenarioPod(terminating("terminating"), "s"),
			scenarioPod(pending("pending"), "s"),
			scenarioPod(notReady("not-ready"), "s"),
			scenarioPod(ready("other-scenario"), "other"),
		).Build()
	}
	It("counts only the scenario's Running, Ready pods that aren't being deleted", func() {
		Expect(perf.HealthyPods(kubeClient(), "s")).To(Equal(1))
	})
	It("returns once the scenario has exactly n healthy pods", func() {
		Expect(perf.AwaitHealthyPods(kubeClient(), "s", 1, 0)).To(Succeed())
	})
	It("lists the unhealthy pods when it times out", func() {
		Expect(perf.AwaitHealthyPods(kubeClient(), "s", 4, 0)).To(MatchError(
			`timed out after 0s with 1 of 4 s pods healthy; unhealthy: 1 Pending/Unschedulable unbound, 1 Running, 1 Terminating (e.g. not-ready on "n", pending on "", terminating on "n")`))
	})
})
