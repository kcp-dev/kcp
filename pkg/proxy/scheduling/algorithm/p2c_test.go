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
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// helper func to have deterministic draws for testing.
func draws(candidates []Candidate, first, second string) func(int) int {
	index := func(shard string) int {
		return slices.IndexFunc(candidates, func(c Candidate) bool { return c.Shard == shard })
	}

	firstIndex, secondIndex := index(first), index(second)
	// Pick draws the second shard among those left without the first
	if secondIndex > firstIndex {
		secondIndex--
	}

	numbers := []int{firstIndex, secondIndex}
	return func(int) int {
		number := numbers[0]
		numbers = numbers[1:]
		return number
	}
}

func TestPick(t *testing.T) {
	t.Parallel()

	candidates := []Candidate{
		{Shard: "most", Load: 30},
		{Shard: "middle", Load: 20},
		{Shard: "least", Load: 10},
	}

	tests := map[string]struct {
		candidates    []Candidate
		first, second string
		want          string
	}{
		"single candidate needs no draw": {
			candidates: candidates[:1],
			want:       "most",
		},
		"second draw has fewer": {
			candidates: candidates,
			first:      "most",
			second:     "least",
			want:       "least",
		},
		"first draw has fewer": {
			candidates: candidates,
			first:      "least",
			second:     "most",
			want:       "least",
		},
		"the least loaded shard is not picked if it is not drawn": {
			candidates: candidates,
			first:      "middle",
			second:     "most",
			want:       "middle",
		},
		"tie goes to the first draw": {
			candidates: []Candidate{{Shard: "alpha", Load: 5}, {Shard: "beta", Load: 5}},
			first:      "beta",
			second:     "alpha",
			want:       "beta",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			algorithm := &p2c{intN: draws(tt.candidates, tt.first, tt.second)}
			require.Equal(t, tt.want, algorithm.Pick(tt.candidates).Shard)
		})
	}
}

// make sure an empty shard gets overproportionally picked.
func TestCatchUp(t *testing.T) {
	t.Parallel()

	const placements = 3000
	// seed the randomness, so we can make assertions later on
	// the distribution.
	algorithm := &p2c{intN: rand.New(rand.NewPCG(1, 2)).IntN}
	candidates := []Candidate{
		{Shard: "old-1", Load: 10000},
		{Shard: "old-2", Load: 10000},
		{Shard: "new", Load: 0},
	}

	placed := map[string]int{}
	for range placements {
		picked := algorithm.Pick(candidates).Shard
		placed[picked]++
		for i := range candidates {
			if candidates[i].Shard == picked {
				candidates[i].Load++
			}
		}
	}

	// The new shard wins every draw it is part of, roughly 2 out of 3.
	const pNew = 2.0 / 3
	// The placements on the new shard are binomially distributed. Allow a
	// deviation of four standard deviations.
	tolerance := 4 * math.Sqrt(placements*pNew*(1-pNew))

	require.InDelta(t, placements*pNew, placed["new"], tolerance)
	// The remaining third is split between the old shards, so each has half
	// the deviation.
	require.InDelta(t, placements*(1-pNew)/2, placed["old-1"], tolerance/2)
	require.InDelta(t, placements*(1-pNew)/2, placed["old-2"], tolerance/2)
	// Both old shards never drift apart more than one placement.
	require.LessOrEqual(t, max(placed["old-1"], placed["old-2"])-min(placed["old-1"], placed["old-2"]), 1)
}
