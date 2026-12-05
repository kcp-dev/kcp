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

package logicalclustermigration

import (
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kcp-dev/logicalcluster/v3"
)

const finishedSuppressionTTL = 5 * time.Minute

type finishedEntry struct {
	cutoffRevision int64
	recordedAt     time.Time
}

// MigratingLogicalClusters tracks which logical clusters are in migration.
type MigratingLogicalClusters struct {
	clusters sync.Map // logicalcluster.Name → string (migration object path)
	finished sync.Map // logicalcluster.Name → finishedEntry
	count    atomic.Int64
	finCount atomic.Int64
}

func NewMigratingLogicalClusters() *MigratingLogicalClusters {
	return &MigratingLogicalClusters{}
}

// Set marks a logical cluster as migrating.
// The migrationPath is the path to the LogicalClusterMigration that triggered
// the migration in the form <workspace path>:<migration name>.
func (m *MigratingLogicalClusters) Set(name logicalcluster.Name, migrationPath string) error {
	cur, loaded := m.clusters.LoadOrStore(name, migrationPath)
	if loaded {
		if cur != migrationPath {
			return fmt.Errorf("tried to register logical cluster %s as migrating that was already in migration from a different path: existing=%s new=%s", name, cur, migrationPath)
		}
		return nil
	}
	if _, hadFinished := m.finished.LoadAndDelete(name); hadFinished {
		m.finCount.Add(-1)
	}
	m.count.Add(1)
	return nil
}

// Remove marks a logical cluster as no longer migrating.
func (m *MigratingLogicalClusters) Remove(name logicalcluster.Name) {
	if _, loaded := m.clusters.LoadAndDelete(name); loaded {
		m.count.Add(-1)
	}
}

// Finish unmarks name as migrating while suppressing wildcard watch events with
// resourceVersion <= cutoffRevision so late cacher events do not leak.
func (m *MigratingLogicalClusters) Finish(name logicalcluster.Name, cutoffRevision int64) {
	if cutoffRevision > 0 {
		_, existed := m.finished.Swap(name, finishedEntry{
			cutoffRevision: cutoffRevision,
			recordedAt:     time.Now(),
		})
		if !existed {
			m.finCount.Add(1)
		}
	}
	m.Remove(name)
}

func (m *MigratingLogicalClusters) HasAny() bool {
	return m.count.Load() > 0
}

func (m *MigratingLogicalClusters) HasActiveWatchFilter() bool {
	return m.count.Load() > 0 || m.finCount.Load() > 0
}

// ShouldSuppressWatchEvent reports whether a wildcard watch event for name at
// resourceVersion should be suppressed.
func (m *MigratingLogicalClusters) ShouldSuppressWatchEvent(name logicalcluster.Name, resourceVersion string) bool {
	if m.IsMigrating(name) {
		return true
	}
	v, ok := m.finished.Load(name)
	if !ok {
		return false
	}
	entry := v.(finishedEntry)
	if time.Since(entry.recordedAt) > finishedSuppressionTTL {
		if m.finished.CompareAndDelete(name, entry) {
			m.finCount.Add(-1)
		}
		return false
	}
	rv, err := strconv.ParseInt(resourceVersion, 10, 64)
	if err != nil {
		return false
	}
	return rv <= entry.cutoffRevision
}

// Get returns the migration object path for a migrating logical cluster.
func (m *MigratingLogicalClusters) Get(name logicalcluster.Name) (string, bool) {
	v, ok := m.clusters.Load(name)
	if !ok {
		return "", false
	}
	return v.(string), true
}

// IsMigrating returns whether the logical cluster is currently being migrated.
func (m *MigratingLogicalClusters) IsMigrating(name logicalcluster.Name) bool {
	_, ok := m.clusters.Load(name)
	return ok
}
