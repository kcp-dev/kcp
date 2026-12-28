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

package contextmanager

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// testKey is a minimal fmt.Stringer key for exercising the Manager.
type testKey string

func (k testKey) String() string { return string(k) }

// TestContextForCancelledKeyIsCancelledSynchronously guards against handing
// out a live context for a key that is already cancelled. The cancellation
// must not depend on a goroutine being scheduled: request filters check
// ctx.Err() right after obtaining the context to decide whether to run the
// handler at all.
func TestContextForCancelledKeyIsCancelledSynchronously(t *testing.T) {
	t.Parallel()

	mgr := New[testKey](t.Context())
	key := testKey("cancelled")
	reason := errors.New("logical cluster is being migrated")
	mgr.Cancel(key, reason)

	// Repeat to make a scheduling-dependent implementation fail reliably.
	for range 1000 {
		ctx, cleanup := mgr.Context(context.Background(), key)
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.ErrorIs(t, context.Cause(ctx), reason)
		cleanup()
	}
}

func TestContextCancelledWhileInUse(t *testing.T) {
	t.Parallel()

	mgr := New[testKey](t.Context())
	key := testKey("live")
	reason := errors.New("gone")

	ctx, cleanup := mgr.Context(context.Background(), key)
	t.Cleanup(cleanup)
	require.NoError(t, ctx.Err())

	mgr.Cancel(key, reason)
	<-ctx.Done()
	require.ErrorIs(t, context.Cause(ctx), reason)

	// Deleting the entry gives later callers a fresh, live context.
	mgr.Delete(key, reason)
	fresh, cleanupFresh := mgr.Context(context.Background(), key)
	t.Cleanup(cleanupFresh)
	require.NoError(t, fresh.Err())

	// The fresh context must be wired to the recreated key entry.
	freshReason := errors.New("gone again")
	mgr.Cancel(key, freshReason)
	<-fresh.Done()
	require.ErrorIs(t, context.Cause(fresh), freshReason)
}
