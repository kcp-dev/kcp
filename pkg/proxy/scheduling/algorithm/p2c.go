/*
Copyright 2026 The kcp Authors.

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

package algorithm

import (
	"math/rand/v2"
)

// p2c draws two distinct candidates at random and picks the one with the
// lower load.
type p2c struct {
	// pass in rand func, so we can control it for testing
	intN func(n int) int
}

// NewP2C returns the Power of Two Choices algorithm.
func NewP2C() Algorithm {
	return &p2c{intN: rand.IntN}
}

func (a *p2c) Pick(candidates []Candidate) Candidate {
	if len(candidates) == 1 {
		return candidates[0]
	}

	first := a.intN(len(candidates))
	// draw the second among the remaining candidates
	second := a.intN(len(candidates) - 1)
	if second >= first {
		second++
	}

	if candidates[second].Load < candidates[first].Load {
		return candidates[second]
	}
	return candidates[first]
}
