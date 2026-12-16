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

// Package algorithm holds the algorithms a scheduler picks a shard with.
package algorithm

// Candidate is a shard that can take a new LogicalCluster.
type Candidate struct {
	Shard string
	// Load is what the algorithm compares candidates by, lower is better.
	Load int
}

// Algorithm picks one of the candidates, of which there is at least one.
type Algorithm interface {
	Pick(candidates []Candidate) Candidate
}
