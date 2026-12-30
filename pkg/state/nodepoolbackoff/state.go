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

package nodepoolbackoff

import (
	"maps"
	"math/rand"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

const (
	// Allow two five-minute drift reconciliation intervals after queue completion.
	replacementObservationWindow = 10 * time.Minute
	// driftBackoffBaseDelay is the first back-off window applied to a NodePool after its
	// first unrecoverable drift replacement failure. Subsequent failures grow the window
	// exponentially up to driftBackoffMaxDelay.
	driftBackoffBaseDelay = 1 * time.Minute
	// driftBackoffMaxDelay is the absolute ceiling on the (pre-jitter) back-off window.
	driftBackoffMaxDelay = 10 * time.Minute
)

// State tracks per-NodePool drift replacement back-off.
//
// A NodePool with persistently failing drift replacements is skipped during drift candidate
// selection while it is backed off, so it stops monopolizing the single per-pass drift command
// and stops burning wasted launch attempts. Once the window elapses the pool becomes eligible
// again; a successful replacement resets it and a failure grows the window exponentially (with
// jitter, capped at driftBackoffMaxDelay). See designs/drift-per-nodepool-backoff.md for details.
type State struct {
	sync.Mutex
	clock    clock.Clock
	rand     *rand.Rand
	base     time.Duration
	max      time.Duration
	maxLevel int
	state    map[string]*backoffEntry
	recent   []replacementOutcome
}

// A completed command is kept only long enough for asynchronous drift reconciliation.
type replacementOutcome struct {
	poolName         string
	poolUID          types.UID
	generation       int64
	claims           []types.UID
	started, expires time.Time
	priorLevel       int
}

type backoffEntry struct {
	uid         types.UID
	level       int
	until       time.Time
	lastFailure time.Time
}

// Option configures State.
type Option func(*State)

// WithRand injects a deterministic random source so that jitter is reproducible in tests.
func WithRand(r *rand.Rand) Option {
	return func(s *State) {
		s.rand = r
	}
}

// WithDelays overrides the base and max back-off windows. Intended for tests.
func WithDelays(base, max time.Duration) Option {
	return func(s *State) {
		s.base = base
		s.max = max
	}
}

// NewState constructs per-NodePool drift back-off state.
func NewState(clk clock.Clock, opts ...Option) *State {
	s := &State{
		clock: clk,
		rand:  rand.New(rand.NewSource(time.Now().UnixNano())), //nolint:gosec // jitter does not need a cryptographic source
		base:  driftBackoffBaseDelay,
		max:   driftBackoffMaxDelay,
		state: map[string]*backoffEntry{},
	}
	for _, opt := range opts {
		opt(s)
	}
	s.maxLevel = saturationLevel(s.base, s.max)
	return s
}

// Fail records an unrecoverable drift replacement failure for a NodePool and arms or escalates
// its back-off window. Failures from attempts started before the last effective failure are
// ignored, even if they complete after the resulting window expires.
func (s *State) Fail(nodePool *v1.NodePool, attemptStartedAt time.Time) bool {
	s.Lock()
	defer s.Unlock()

	return s.fail(nodePool, attemptStartedAt, 0)
}

func (s *State) fail(nodePool *v1.NodePool, attemptStartedAt time.Time, priorLevel int) bool {
	now := s.clock.Now()
	e, ok := s.state[nodePool.Name]
	if !ok || e.uid != nodePool.UID {
		e = &backoffEntry{uid: nodePool.UID}
		s.state[nodePool.Name] = e
	}
	if !e.lastFailure.IsZero() && !attemptStartedAt.After(e.lastFailure) {
		return false
	}
	if e.level > 0 && now.Before(e.until) {
		return false
	}
	e.level = min(max(e.level, priorLevel)+1, s.maxLevel)
	e.until = now.Add(s.jitteredWindow(e.level))
	e.lastFailure = now
	return true
}

// Reset returns a NodePool to healthy after a successful drift replacement or NodePool deletion.
func (s *State) Reset(nodePoolName string) {
	s.Lock()
	defer s.Unlock()
	delete(s.state, nodePoolName)
	s.recent = slices.DeleteFunc(s.recent, func(o replacementOutcome) bool { return o.poolName == nodePoolName })
}

// ReplacementSucceeded resets back-off immediately. For same-pool replacements, keep
// the attempt's previous level so a retry that also produces drift can escalate.
func (s *State) ReplacementSucceeded(pool *v1.NodePool, started time.Time, claims []types.UID) {
	s.Lock()
	defer s.Unlock()
	priorLevel := 0
	if e := s.state[pool.Name]; e != nil {
		if e.uid != pool.UID || started.Before(e.lastFailure) {
			return
		}
		priorLevel = e.level
	}
	delete(s.state, pool.Name)
	if len(claims) > 0 {
		s.recent = append(s.recent, replacementOutcome{
			poolName: pool.Name, poolUID: pool.UID, generation: pool.Generation,
			claims: claims, started: started, expires: s.clock.Now().Add(replacementObservationWindow), priorLevel: priorLevel,
		})
	}
}

// PoolsToCheck limits cache reads to pools with potentially drifted replacements.
// The caller reads the current NodePools outside the back-off lock.
func (s *State) PoolsToCheck(drifted map[types.UID]*v1.NodeClaim) sets.Set[string] {
	s.Lock()
	defer s.Unlock()
	names := sets.New[string]()
	for _, o := range s.recent {
		if drifted[o.claims[0]] != nil {
			names.Insert(o.poolName)
		}
	}
	return names
}

// ObserveDriftedReplacements consumes completed commands whose replacements are all
// currently drifted. Return claims only for effective back-off transitions.
func (s *State) ObserveDriftedReplacements(drifted map[types.UID]*v1.NodeClaim, pools map[string]*v1.NodePool) [][]*v1.NodeClaim {
	s.Lock()
	defer s.Unlock()
	var failures [][]*v1.NodeClaim
	now := s.clock.Now()
	s.recent = slices.DeleteFunc(s.recent, func(o replacementOutcome) bool {
		if !now.Before(o.expires) {
			return true
		}
		pool := pools[o.poolName]
		if pool == nil {
			return false
		}
		// A new rollout or a recreated pool invalidates this command's observation.
		if pool.UID != o.poolUID || pool.Generation != o.generation {
			return true
		}
		for _, uid := range o.claims {
			if nc := drifted[uid]; nc == nil || nc.Labels[v1.NodePoolLabelKey] != o.poolName {
				return false
			}
		}
		if e := s.state[o.poolName]; (e == nil || e.uid == o.poolUID) && s.fail(pool, o.started, o.priorLevel) {
			group := make([]*v1.NodeClaim, 0, len(o.claims))
			for _, uid := range o.claims {
				group = append(group, drifted[uid])
			}
			failures = append(failures, group)
		}
		return true
	})
	return failures
}

// ResetUndrifted removes back-off state for any NodePool not in driftedNodePools.
func (s *State) ResetUndrifted(driftedNodePools sets.Set[string]) {
	s.Lock()
	defer s.Unlock()
	maps.DeleteFunc(s.state, func(nodePoolName string, _ *backoffEntry) bool {
		return !driftedNodePools.Has(nodePoolName)
	})
}

// IsBackedOff reports whether a NodePool is currently backed off and should be skipped during
// drift candidate selection.
func (s *State) IsBackedOff(nodePool *v1.NodePool) bool {
	_, _, backedOff := s.GetBackoff(nodePool)
	return backedOff
}

// GetBackoff returns the current back-off level, window expiry, and whether the NodePool is
// currently backed off, all read atomically. level == 0 means the pool is healthy.
func (s *State) GetBackoff(nodePool *v1.NodePool) (level int, until time.Time, backedOff bool) {
	s.Lock()
	defer s.Unlock()
	e, ok := s.state[nodePool.Name]
	if !ok || e.uid != nodePool.UID {
		return 0, time.Time{}, false
	}
	return e.level, e.until, e.level > 0 && s.clock.Now().Before(e.until)
}

// Remaining returns the time remaining in the current back-off window, or zero when the NodePool
// is eligible for drift disruption.
func (s *State) Remaining(nodePool *v1.NodePool) time.Duration {
	s.Lock()
	defer s.Unlock()
	e, ok := s.state[nodePool.Name]
	if !ok || e.uid != nodePool.UID {
		return 0
	}
	return max(e.until.Sub(s.clock.Now()), 0)
}

// window returns the exponential back-off window for a given level, clamped to max. It is
// overflow-safe: once the shift would exceed max (or wrap), it returns max.
func (s *State) window(level int) time.Duration {
	shift := max(level-1, 0)
	if shift >= 63 {
		return s.max
	}
	scaled := s.base << shift
	if scaled <= 0 || scaled >= s.max {
		return s.max
	}
	return scaled
}

// jitteredWindow applies equal jitter to the window for a level: the result is uniformly
// distributed in [w/2, w), keeping a floor of half the window while de-synchronizing pools
// that fail at the same instant.
func (s *State) jitteredWindow(level int) time.Duration {
	w := s.window(level)
	half := w / 2
	if half <= 0 {
		return w
	}
	return half + time.Duration(s.rand.Int63n(int64(half)))
}

// saturationLevel returns the smallest level (>=1) whose pre-jitter window reaches max, so that
// level stops growing once it saturates.
func saturationLevel(base, max time.Duration) int {
	level := 1
	for base > 0 && level < 63 {
		if base<<(level-1) >= max {
			break
		}
		level++
	}
	return level
}
