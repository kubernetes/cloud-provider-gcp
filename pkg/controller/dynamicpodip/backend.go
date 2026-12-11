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
	"context"
	"fmt"

	gce "k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/klog/v2"
)

// BackendType identifies the Pod IP allocation backend strategy.
// Additional modes (such as a hybrid strategy that switches from ANEs to
// alias IP ranges once a per-node threshold is reached) can be added here
// and implemented as a composite PodIPBackend.
type BackendType string

const (
	// BackendTypeAliasRanges allocates Pod IPs via GCE VM alias IP ranges.
	BackendTypeAliasRanges BackendType = "alias-ranges"
	// BackendTypeANE allocates Pod IPs using GCE Alias Network Endpoints.
	BackendTypeANE BackendType = "ane"
)

// rangeSelection says which subnet secondary range(s) GCE may allocate a new
// Pod CIDR from on an interface. At most one field is set; the zero value
// leaves the choice to GCE.
//
// The two forms are not interchangeable, because they encode different user
// intent:
//
//   - Range pins the allocation to one named range
//     (AliasIpRange.subnetworkRangeName). This is what additional networks
//     use. A node pool's --additional-pod-network names exactly one
//     pod-ipv4-range for the network, Cluster Server puts that range on the
//     interface in the instance template, and the CCM must allocate from the
//     same range and no other. (Letting the user omit the range, and so opt
//     into several, would be a new node pool API; today its omission is
//     rejected.)
//   - Candidates lets GCE choose among several
//     (AliasIpRange.candidateSubnetworkRangeNames). This is what the default
//     network uses under Adaptive Cluster IPAM, where the cluster-level
//     additionalPodRangesConfig is the user's statement that any of those
//     ranges may be used, and Cluster Server itself provisions the template
//     with candidates rather than a single range.
type rangeSelection struct {
	Range      string
	Candidates []string
}

// names returns the selection as a list, for APIs that only take a list.
func (s rangeSelection) names() []string {
	if s.Range != "" {
		return []string{s.Range}
	}
	return s.Candidates
}

// PodIPBackend abstracts the cloud IP allocation operations (such as GCE Alias
// IP ranges, Alias Network Endpoints, or a hybrid combination of both).
type PodIPBackend interface {
	// GetNetworkInterfaces returns the network interfaces with allocated
	// Pod CIDRs.
	GetNetworkInterfaces(ctx context.Context, providerID string) ([]*networkInterface, error)
	// Mutate applies additions and removals of Pod IPs on the cloud
	// provider. New allocations are drawn from the ranges in sel.
	Mutate(ctx context.Context, providerID, networkURL string, additions []string, removals []string, sel rangeSelection) error
	// CalculateAdditions determines the CIDR allocations needed to satisfy
	// the demand for neededIPs given the current interface allocations.
	CalculateAdditions(network string, neededIPs int, currentIfaces []*networkInterface) []string
}

// AdditionDemandFunc reports additions that have become necessary since a
// Mutate call began -- typically because the node daemon raised
// spec.allocations while the backend was still creating the original batch.
//
// Each entry of the result is one more allocation for the backend to make,
// in the same form as the additions passed to Mutate and returned by
// CalculateAdditions: the size of the block to allocate, written as a prefix
// length, not an address -- the cloud provider chooses the address. For the
// ANE backend every entry is "/32", one endpoint carrying one Pod IP, so an
// ask that grew by three IPs is reported as
//
//	[]string{"/32", "/32", "/32"}
//
// and the backend creates three more endpoints.
//
// Each call returns only the increment not previously returned; the
// implementation tracks what it has already handed out. A nil, nil result
// means there is no new demand.
//
// An implementation may keep unsynchronized state between calls, so a
// backend must not call it from more than one goroutine at a time.
type AdditionDemandFunc func(ctx context.Context) ([]string, error)

// ProgressFunc is called by a TopUpBackend while a mutation is in flight,
// when some of its additions have completed and others are still being
// created. It lets the caller publish the Pod IPs that are already usable
// instead of holding all of them until the slowest operation has finished.
//
// It takes no arguments on purpose: the cloud provider stays the source of
// truth for what exists, and the call is only a hint to go and look. The
// backend debounces the calls, makes them from the goroutine that drives the
// mutation, and expects them not to block. The end of a mutation is not
// reported this way; the caller learns of it when the call returns.
type ProgressFunc func()

// TopUpBackend is implemented by backends whose additions are independent
// units of work (one cloud operation each) and can therefore absorb new
// demand into an in-flight batch instead of leaving it to a follow-up
// reconcile.
//
// Without this, a spec bump that lands during a mutation waits for the whole
// batch to finish and for the status to be republished, then pays a full
// extra round of cloud operation latency on its own. With it, the extra
// additions start as soon as a concurrency slot frees up.
//
// The same independence is what makes it meaningful to report additions as
// they complete rather than only once the whole batch has: see ProgressFunc.
type TopUpBackend interface {
	PodIPBackend
	// MutateWithTopUp behaves like Mutate, additionally consulting more
	// while additions are in flight and creating whatever it returns, and
	// calling onProgress as additions complete while others are still in
	// flight. Either may be nil; with both nil it is equivalent to Mutate.
	MutateWithTopUp(ctx context.Context, providerID, networkURL string, additions []string, removals []string, sel rangeSelection, more AdditionDemandFunc, onProgress ProgressFunc) error
}

// newPodIPBackend constructs the PodIPBackend corresponding to
// opts.PodIPBackend. Future modes (such as a hybrid switchover mode) can be
// added here by composing NewAliasRangesBackend and NewANEBackend.
func newPodIPBackend(opts Options, gceCloud *gce.Cloud) (PodIPBackend, error) {
	switch opts.PodIPBackend {
	case "", BackendTypeAliasRanges:
		return NewAliasRangesBackend(gceCloud), nil
	case BackendTypeANE:
		klog.Info("Using AliasNetworkEndpoint (ANE) backend for dynamic Pod IP controller")
		return NewANEBackend(gceCloud), nil
	default:
		return nil, fmt.Errorf("unsupported dynamic pod IP backend %q (supported: %q, %q)",
			opts.PodIPBackend, BackendTypeAliasRanges, BackendTypeANE)
	}
}
