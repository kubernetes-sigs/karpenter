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

package env_test

import (
	"os"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"sigs.k8s.io/karpenter/pkg/utils/env"
)

func TestEnv(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Env")
}

const key = "KARPENTER_ENV_TEST_VALUE"

var _ = Describe("Env", func() {
	AfterEach(func() {
		Expect(os.Unsetenv(key)).To(Succeed())
	})

	Context("LookupInt", func() {
		It("should return the default when unset", func() {
			Expect(env.LookupInt(key, 8080)).To(Equal(8080))
		})
		It("should return the parsed value when valid", func() {
			Expect(os.Setenv(key, "9090")).To(Succeed())
			Expect(env.LookupInt(key, 8080)).To(Equal(9090))
		})
		It("should return the default and an error when invalid", func() {
			Expect(os.Setenv(key, "80800x")).To(Succeed())
			val, err := env.LookupInt(key, 8080)
			Expect(val).To(Equal(8080))
			Expect(err).To(MatchError(And(ContainSubstring(key), ContainSubstring(`"80800x"`))))
		})
	})

	Context("LookupInt64", func() {
		It("should return the default when unset", func() {
			Expect(env.LookupInt64(key, -1)).To(BeNumerically("==", -1))
		})
		It("should return the parsed value when valid", func() {
			Expect(os.Setenv(key, "1073741824")).To(Succeed())
			Expect(env.LookupInt64(key, -1)).To(BeNumerically("==", 1073741824))
		})
		It("should return the default and an error when invalid", func() {
			Expect(os.Setenv(key, "1Gi")).To(Succeed())
			val, err := env.LookupInt64(key, -1)
			Expect(val).To(BeNumerically("==", -1))
			Expect(err).To(MatchError(And(ContainSubstring(key), ContainSubstring(`"1Gi"`))))
		})
	})

	Context("LookupBool", func() {
		It("should return the default when unset", func() {
			Expect(env.LookupBool(key, true)).To(BeTrue())
		})
		It("should return the parsed value when valid", func() {
			Expect(os.Setenv(key, "false")).To(Succeed())
			Expect(env.LookupBool(key, true)).To(BeFalse())
		})
		It("should return the default and an error when invalid", func() {
			Expect(os.Setenv(key, "yes")).To(Succeed())
			val, err := env.LookupBool(key, true)
			Expect(val).To(BeTrue())
			Expect(err).To(MatchError(And(ContainSubstring(key), ContainSubstring(`"yes"`))))
		})
	})

	Context("LookupDuration", func() {
		It("should return the default when unset", func() {
			Expect(env.LookupDuration(key, 10*time.Second)).To(Equal(10 * time.Second))
		})
		It("should return the parsed value when valid", func() {
			Expect(os.Setenv(key, "30s")).To(Succeed())
			Expect(env.LookupDuration(key, 10*time.Second)).To(Equal(30 * time.Second))
		})
		It("should return the default and an error when invalid", func() {
			Expect(os.Setenv(key, "30")).To(Succeed())
			val, err := env.LookupDuration(key, 10*time.Second)
			Expect(val).To(Equal(10 * time.Second))
			Expect(err).To(MatchError(And(ContainSubstring(key), ContainSubstring(`"30"`), ContainSubstring("missing unit"))))
		})
	})

	Context("Empty values", func() {
		BeforeEach(func() {
			Expect(os.Setenv(key, "")).To(Succeed())
		})
		It("should treat an empty int as unset", func() {
			Expect(env.LookupInt(key, 8080)).To(Equal(8080))
		})
		It("should treat an empty int64 as unset", func() {
			Expect(env.LookupInt64(key, -1)).To(BeNumerically("==", -1))
		})
		It("should treat an empty bool as unset", func() {
			Expect(env.LookupBool(key, true)).To(BeTrue())
		})
		It("should treat an empty duration as unset", func() {
			Expect(env.LookupDuration(key, 10*time.Second)).To(Equal(10 * time.Second))
		})
	})
})
