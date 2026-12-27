/*
Copyright 2022 The kcp Authors.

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

package metrics

import (
	"context"
)

type shardHolderKey struct{}

// shardHolder carries the shard a request is routed to from the handler that
// resolves it to the metrics around that handler. They only see the context of
// the request as it came in, so the name is put into a holder they share.
type shardHolder struct {
	name string
}

// withShardHolder returns a context with a shardHolder, the one of ctx if it has one,
// so that nested metrics observe the same shard.
func withShardHolder(ctx context.Context) (context.Context, *shardHolder) {
	if holder, ok := ctx.Value(shardHolderKey{}).(*shardHolder); ok {
		return ctx, holder
	}
	holder := &shardHolder{}
	return context.WithValue(ctx, shardHolderKey{}, holder), holder
}

// SetShard tells the metrics around a handler which shard its request is routed to.
func SetShard(ctx context.Context, shard string) {
	if holder, ok := ctx.Value(shardHolderKey{}).(*shardHolder); ok {
		holder.name = shard
	}
}
