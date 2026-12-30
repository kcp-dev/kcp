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

package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"sync"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	corev1alpha1 "github.com/kcp-dev/sdk/apis/core/v1alpha1"

	"github.com/kcp-dev/kcp/pkg/network"
)

// adminWorkspacePath is the path of the Admin workspace virtual workspace,
// serving the aggregated view of all Shard objects.
const adminWorkspacePath = "/services/admin"

// localShardsPath is where a shard serves its own Shard object.
const localShardsPath = "/clusters/system:shard/apis/core.kcp.io/v1alpha1/shards"

// maxShardListBytes bounds what is read of the answer to localShardsPath.
const maxShardListBytes = 1 << 20

// peerCooldown is how long a peer is skipped after a transport-level
// failure before it is tried again.
const peerCooldown = 30 * time.Second

// Peers is the failover set of endpoints serving the Admin workspace.
// It consists of two tiers:
//
//   - dynamic peers: the virtual workspace URL of every discovered shard
//     (UpsertShard/RemoveShard). This is the primary tier and follows the
//     observed shards, so decommissioned or moved shards stop receiving traffic.
//   - seed peers: the shards from the peer kubeconfigs. A seed is asked where
//     its Admin workspace is served, it is not asked for it. They bootstrap
//     discovery while no shard has been observed yet, and are a last-resort
//     fallback when every dynamic peer fails (e.g. a fully stale dynamic set
//     after a partition). They are never part of the round-robin ring while
//     dynamic peers exist, so stale seeds do not attract traffic.
type Peers struct {
	cooldown time.Duration
	now      func() time.Time

	mu       sync.Mutex
	seeds    []*url.URL
	dynamic  map[string]*url.URL // shard name -> Admin workspace endpoint
	next     int
	failedAt map[string]time.Time // URL string -> last transport failure
}

func newPeers(seeds []*url.URL, cooldown time.Duration, now func() time.Time) *Peers {
	return &Peers{
		cooldown: cooldown,
		now:      now,
		seeds:    seeds,
		dynamic:  map[string]*url.URL{},
		failedAt: map[string]time.Time{},
	}
}

// UpsertShard adds or replaces the discovered shard's endpoint in the
// dynamic peer set. Endpoints with a path cannot be failover targets - the
// round tripper only swaps scheme and host - and are rejected.
func (p *Peers) UpsertShard(name, endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("invalid endpoint %q for shard %q: %w", endpoint, name, err)
	}
	if u.Path != "" && u.Path != "/" {
		return fmt.Errorf("endpoint %q for shard %q must not have a path", endpoint, name)
	}
	u.Path = ""

	p.mu.Lock()
	defer p.mu.Unlock()
	old, ok := p.dynamic[name]
	p.dynamic[name] = u
	if ok && old.String() != u.String() {
		p.forgetFailureLocked(old)
	}
	return nil
}

// RemoveShard drops the shard's endpoint from the dynamic peer set.
func (p *Peers) RemoveShard(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	old, ok := p.dynamic[name]
	if !ok {
		return
	}
	delete(p.dynamic, name)
	p.forgetFailureLocked(old)
}

// forgetFailureLocked drops the failure record of an endpoint that is no
// longer used by any peer.
func (p *Peers) forgetFailureLocked(u *url.URL) {
	key := u.String()
	for _, d := range p.dynamic {
		if d.String() == key {
			return
		}
	}
	for _, s := range p.seeds {
		if s.String() == key {
			return
		}
	}
	delete(p.failedAt, key)
}

// pickOrder returns the peers to attempt, in order: the primary tier in
// round-robin order starting from the next slot, followed by the seeds as
// fallback. The primary tier is the dynamic peers, or the seeds while no
// shard has been discovered. Within that order, peers inside the cooldown
// window are moved to the back.
func (p *Peers) pickOrder() []*url.URL {
	p.mu.Lock()
	defer p.mu.Unlock()

	seen := map[string]bool{}
	ring := make([]*url.URL, 0, len(p.dynamic))
	for _, name := range slices.Sorted(maps.Keys(p.dynamic)) {
		u := p.dynamic[name]
		if seen[u.String()] {
			continue
		}
		seen[u.String()] = true
		ring = append(ring, u)
	}
	var fallback []*url.URL
	for _, u := range p.seeds {
		if seen[u.String()] {
			continue
		}
		seen[u.String()] = true
		fallback = append(fallback, u)
	}
	if len(ring) == 0 {
		ring, fallback = fallback, nil
	}
	if len(ring) == 0 {
		return nil
	}

	start := p.next % len(ring)
	p.next = (start + 1) % len(ring)

	ordered := make([]*url.URL, 0, len(ring)+len(fallback))
	for i := range ring {
		ordered = append(ordered, ring[(start+i)%len(ring)])
	}
	ordered = append(ordered, fallback...)

	healthy := make([]*url.URL, 0, len(ordered))
	var coolingDown []*url.URL
	for _, u := range ordered {
		if failed, ok := p.failedAt[u.String()]; ok && p.now().Sub(failed) < p.cooldown {
			coolingDown = append(coolingDown, u)
			continue
		}
		healthy = append(healthy, u)
	}
	return append(healthy, coolingDown...)
}

func (p *Peers) markFailed(u *url.URL) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failedAt[u.String()] = p.now()
}

func (p *Peers) markHealthy(u *url.URL) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.failedAt, u.String())
}

// NewPeersConfig loads one or more peer kubeconfigs and returns a
// rest.Config that talks to the Admin workspace (/services/admin) of the
// peer shards, distributing requests round-robin and failing over between
// them, together with the Peers set for extending the peers at runtime with
// discovered shards.
//
// Every named cluster across all kubeconfigs is a seed peer (duplicates by
// URL are collapsed), used until shards are discovered and as a fallback
// afterwards; the first kubeconfig's current context supplies
// credentials and TLS settings, which must be valid for all peers. Because
// all peers serve the identical, cache-backed view in a single
// resourceVersion space, failover is exact: a watch broken by a peer outage
// can resume against another peer with the same resourceVersion.
func NewPeersConfig(kubeconfigPaths []string) (*rest.Config, *Peers, error) {
	var seeds []*url.URL
	seen := map[string]bool{}

	for _, kubeconfigPath := range kubeconfigPaths {
		raw, err := clientcmd.LoadFromFile(kubeconfigPath)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to load shard peer kubeconfig %q: %w", kubeconfigPath, err)
		}

		names := make([]string, 0, len(raw.Clusters))
		for name := range raw.Clusters {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			server := raw.Clusters[name].Server
			u, err := url.Parse(server)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid server URL %q for peer %q in %q: %w", server, name, kubeconfigPath, err)
			}
			if u.Path != "" && u.Path != "/" {
				return nil, nil, fmt.Errorf("peer %q server URL %q in %q must not have a path", name, server, kubeconfigPath)
			}
			u.Path = ""
			if seen[u.String()] {
				continue
			}
			seen[u.String()] = true
			seeds = append(seeds, u)
		}
	}
	if len(seeds) == 0 {
		return nil, nil, fmt.Errorf("shard peer kubeconfigs %v contain no clusters", kubeconfigPaths)
	}

	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfigPaths[0]}, nil).ClientConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build shard peer client config: %w", err)
	}

	peers := newPeers(seeds, peerCooldown, time.Now)

	first := *seeds[0]
	first.Path = path.Join(first.Path, adminWorkspacePath)
	config.Host = first.String()
	config.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &peerFailoverRoundTripper{delegate: rt, peers: peers}
	})
	// Outside of the failover, which would take the error for a failed peer.
	config.Wrap(network.RejectRedirects)
	return config, peers, nil
}

// peerFailoverRoundTripper distributes requests round-robin across the
// discovered peers (or the seeds, before any shard is discovered), skipping peers that failed within the cooldown window, and
// advancing to the next peer on transport-level errors. Only body-less
// requests (informer GETs, WATCHes) are retried against further peers;
// requests with a body get a single attempt.
type peerFailoverRoundTripper struct {
	delegate http.RoundTripper
	peers    *Peers
}

func (rt *peerFailoverRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	order := rt.peers.pickOrder()
	if len(order) == 0 {
		return nil, fmt.Errorf("no shard peers available")
	}
	if req.Body != nil && req.Body != http.NoBody {
		order = order[:1]
	}

	var lastErr error
	for _, u := range order {
		endpoint := u
		if rt.peers.isSeed(u) {
			var err error
			endpoint, err = rt.adminWorkspaceOf(req, u)
			if err != nil {
				rt.peers.markFailed(u)
				lastErr = err
				continue
			}
		}

		r := req.Clone(req.Context())
		r.URL.Scheme = endpoint.Scheme
		r.URL.Host = endpoint.Host
		r.Host = ""

		resp, err := rt.delegate.RoundTrip(r)
		if err == nil {
			rt.peers.markHealthy(u)
			return resp, nil
		}
		rt.peers.markFailed(u)
		lastErr = err
		if req.Context().Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("all %d attempted shard peers failed, last error: %w", len(order), lastErr)
}

// isSeed reports whether u is a shard from the peer kubeconfigs
// and not the endpoint of a discovered shard.
func (p *Peers) isSeed(u *url.URL) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, d := range p.dynamic {
		if d.String() == u.String() {
			return false
		}
	}
	return slices.ContainsFunc(p.seeds, func(seed *url.URL) bool {
		return seed.String() == u.String()
	})
}

// adminWorkspaceOf asks the seed shard where its Admin workspace is served:
// the virtual workspace URL of its own Shard object.
// A shard must never be asked for a virtual workspace it does not serve itself.
//
// The request is made with the credentials of req.
func (rt *peerFailoverRoundTripper) adminWorkspaceOf(req *http.Request, seed *url.URL) (*url.URL, error) {
	lookup, err := http.NewRequestWithContext(req.Context(), http.MethodGet, seed.JoinPath(localShardsPath).String(), http.NoBody)
	if err != nil {
		return nil, err
	}
	lookup.Header.Set("Accept", "application/json")
	if authorization := req.Header.Get("Authorization"); authorization != "" {
		lookup.Header.Set("Authorization", authorization)
	}

	resp, err := rt.delegate.RoundTrip(lookup)
	if err != nil {
		return nil, fmt.Errorf("asking shard %s for its Shard object: %w", seed, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("asking shard %s for its Shard object: %s", seed, resp.Status)
	}

	var shards corev1alpha1.ShardList
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxShardListBytes)).Decode(&shards); err != nil {
		return nil, fmt.Errorf("reading the Shard object of shard %s: %w", seed, err)
	}
	if len(shards.Items) != 1 {
		return nil, fmt.Errorf("shard %s has %d Shard objects of its own, expected one", seed, len(shards.Items))
	}

	endpoint, err := url.Parse(shards.Items[0].Spec.VirtualWorkspaceURL)
	if err != nil {
		return nil, fmt.Errorf("invalid virtual workspace URL of shard %s: %w", seed, err)
	}
	// Only scheme and host of a peer are used.
	if endpoint.Scheme != "https" || endpoint.Host == "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, fmt.Errorf("virtual workspace URL %q of shard %s must be an https URL without a path", endpoint, seed)
	}
	return endpoint, nil
}
