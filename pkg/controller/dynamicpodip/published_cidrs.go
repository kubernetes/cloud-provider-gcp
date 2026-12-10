/*
Copyright 2026 The Kubernetes Authors.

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

package dynamicpodip

import (
	"slices"
	"sync"
)

// PublishedPodCIDRStore caches the latest pod CIDRs published for L3 networks
// (distinguished from Device/L2 networks, which do not carry NNC pod CIDRs) per
// node and per Kubernetes Network by NodeNetworkConfigStatusController, and
// notifies registered in-process listeners (such as cloudCIDRAllocator) on changes.
type PublishedPodCIDRStore struct {
	mu sync.RWMutex
	// byNode maps nodeName -> networkName -> formatted Pod CIDRs (IPv4 and/or
	// IPv6 /112 prefixes) currently published into NNC.Status.PodCIDRs.
	byNode map[string]map[string][]string
	// listeners holds callbacks invoked after Unlock when a node's entry changes.
	listeners []func(nodeName string)
}

// NewPublishedPodCIDRStore constructs an empty PublishedPodCIDRStore.
func NewPublishedPodCIDRStore() *PublishedPodCIDRStore {
	return &PublishedPodCIDRStore{
		byNode: make(map[string]map[string][]string),
	}
}

// Update records the current set of pod CIDRs for L3 networks
// (networkName -> cidrs) for nodeName and notifies listeners if this is the
// first observation for nodeName or if the per-network CIDR set changed.
func (s *PublishedPodCIDRStore) Update(nodeName string, byNetwork map[string][]string) {
	cloned := clonePublishedCIDRs(byNetwork)

	s.mu.Lock()
	prev, wasSynced := s.byNode[nodeName]
	changed := !wasSynced || !equalPublishedCIDRs(prev, cloned)
	s.byNode[nodeName] = cloned
	var listeners []func(string)
	if changed && len(s.listeners) > 0 {
		listeners = slices.Clone(s.listeners)
	}
	s.mu.Unlock()

	for _, fn := range listeners {
		fn(nodeName)
	}
}

// Delete removes nodeName from the store when the Node object is deleted.
func (s *PublishedPodCIDRStore) Delete(nodeName string) {
	s.mu.Lock()
	delete(s.byNode, nodeName)
	s.mu.Unlock()
}

// Get returns a copy of the published pod CIDRs for L3 networks
// (networkName -> cidrs) for nodeName and reports whether the status controller
// has synced nodeName yet.
func (s *PublishedPodCIDRStore) Get(nodeName string) (map[string][]string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	byNet, synced := s.byNode[nodeName]
	if !synced {
		return nil, false
	}
	return clonePublishedCIDRs(byNet), true
}

// RegisterListener subscribes fn to per-node updates and immediately replays
// every nodeName already present in the store so late-starting consumers do not
// miss earlier syncs.
func (s *PublishedPodCIDRStore) RegisterListener(fn func(nodeName string)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	s.listeners = append(s.listeners, fn)
	existing := make([]string, 0, len(s.byNode))
	for nodeName := range s.byNode {
		existing = append(existing, nodeName)
	}
	s.mu.Unlock()

	for _, nodeName := range existing {
		fn(nodeName)
	}
}

func clonePublishedCIDRs(src map[string][]string) map[string][]string {
	dst := make(map[string][]string, len(src))
	for k, cidrs := range src {
		if len(cidrs) == 0 {
			continue
		}
		cp := slices.Clone(cidrs)
		slices.Sort(cp)
		dst[k] = cp
	}
	return dst
}

func equalPublishedCIDRs(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !slices.Equal(av, bv) {
			return false
		}
	}
	return true
}
