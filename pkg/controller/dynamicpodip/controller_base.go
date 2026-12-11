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

// This file holds the machinery shared by the spec and status controllers.
//
// The two remain separate controllers with separate workqueues on purpose: they
// are enabled independently (multi-networking clusters populate status only;
// Adaptive Cluster IPAM clusters also mutate GCE from spec), they have
// different triggers, and a stuck GCE mutation must not block status
// publication. What they do share is the plumbing -- how a key becomes a
// (NodeNetworkConfig, providerID) pair, how failures are requeued, and how
// status is written back -- and that is what lives here.

import (
	"context"
	"fmt"
	"time"

	nncv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/nodenetworkconfig/v1"
	nncclientset "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/clientset/versioned"
	nnclisters "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/listers/nodenetworkconfig/v1"
	"golang.org/x/time/rate"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	gce "k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/klog/v2"
)

const (
	// workqueueBaseDelay starts retries at 1s rather than client-go's 5ms
	// default so a node waiting on GCE (e.g. a transient ANE) does not burn
	// ~8 uncached GCE reads in the first ~1.3s before backoff reaches 1s.
	workqueueBaseDelay = 1 * time.Second
	workqueueMaxDelay  = 1000 * time.Second
	workqueueQPS       = 10
	workqueueBurst     = 100
)

// nncReasonUpdating is the reason on the Ready=False condition while GCE
// operations for a node are in flight; the API defines no constant for it.
// It is shared because both controllers depend on the exact string: the spec
// controller sets it before it mutates GCE, and the status controller looks
// for it to tell a condition it should clear once the node has settled from
// an error that it should leave in place.
const nncReasonUpdating = "Updating"

// newNodeWorkqueue builds the rate-limited workqueue both controllers use.
//
// name is the workqueue metrics name, which is deliberately distinct from the
// controller name: it is part of the exported metric series, so the two should
// not be accidentally unified.
func newNodeWorkqueue(name string) workqueue.TypedRateLimitingInterface[string] {
	rateLimiter := workqueue.NewTypedMaxOfRateLimiter[string](
		workqueue.NewTypedItemExponentialFailureRateLimiter[string](workqueueBaseDelay, workqueueMaxDelay),
		&workqueue.TypedBucketRateLimiter[string]{Limiter: rate.NewLimiter(rate.Limit(workqueueQPS), workqueueBurst)},
	)
	return workqueue.NewTypedRateLimitingQueueWithConfig[string](
		rateLimiter,
		workqueue.TypedRateLimitingQueueConfig[string]{Name: name},
	)
}

// nodeSyncBase carries the state both controllers need to turn a workqueue key
// into something reconcilable, and to write the result back. It is embedded, so
// its fields and methods are promoted onto each controller.
type nodeSyncBase struct {
	// name identifies the controller in logs and requeue messages.
	name string

	kubeClient      kubernetes.Interface
	nncClient       nncclientset.Interface
	nncLister       nnclisters.NodeNetworkConfigLister
	nodeLister      corelisters.NodeLister
	gceCloud        *gce.Cloud
	gceCache        *GCECache
	networkResolver *NetworkResolver
}

// Name returns the name of the controller.
func (b *nodeSyncBase) Name() string {
	return b.name
}

// resolveNode turns a workqueue key into the NodeNetworkConfig to reconcile and
// the provider ID of its backing Node.
//
// A nil NodeNetworkConfig with a nil error means the object is gone and the key
// should be dropped. A *nodeNotReadyError means the Node has not registered yet
// or has not finished bootstrapping and the key should be requeued with backoff
// (necessary because the spec controller does not watch Nodes).
//
// The returned object is a deep copy, so callers may mutate it freely without
// corrupting the informer cache.
func (b *nodeSyncBase) resolveNode(ctx context.Context, key string) (*nncv1.NodeNetworkConfig, string, error) {
	nnc, err := b.getNodeNetworkConfig(ctx, key)
	if err != nil || nnc == nil {
		return nil, "", err
	}
	node, err := b.getReadyNode(ctx, key)
	if err != nil {
		return nil, "", err
	}
	if node == nil {
		return nil, "", &nodeNotReadyError{nodeName: key, reason: "node not found"}
	}
	return nnc, node.Spec.ProviderID, nil
}

// getNodeNetworkConfig returns a deep copy of the named NodeNetworkConfig, or
// nil with a nil error if it does not exist.
//
// The lister is consulted first with a fall back to a live read, because a key
// can be enqueued before the informer has caught up -- most often by the spec
// controller triggering the status controller immediately after its own write,
// or by the status controller having just created the object itself.
func (b *nodeSyncBase) getNodeNetworkConfig(ctx context.Context, name string) (*nncv1.NodeNetworkConfig, error) {
	nnc, err := b.nncLister.Get(name)
	if err == nil {
		return nnc.DeepCopy(), nil
	}
	if !errors.IsNotFound(err) {
		return nil, err
	}
	klog.V(4).Infof("%s: NodeNetworkConfig %q not in informer cache (%v), falling back to a live read", b.name, name, err)
	nnc, err = b.nncClient.NetworkingV1().NodeNetworkConfigs().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			klog.V(4).Infof("%s: NodeNetworkConfig %q not found", b.name, name)
			return nil, nil
		}
		return nil, err
	}
	return nnc.DeepCopy(), nil
}

// getReadyNode returns the named Node once it is far enough through bootstrap
// to be reconciled, i.e. it exists and has a ProviderID. If the Node does not
// exist, it returns (nil, nil); if the Node exists with an empty
// Spec.ProviderID, it returns a *nodeNotReadyError so the caller requeues with
// backoff.
//
// As with getNodeNetworkConfig, the lister is tried first and a live read
// second.
func (b *nodeSyncBase) getReadyNode(ctx context.Context, name string) (*v1.Node, error) {
	node, err := b.nodeLister.Get(name)
	if err != nil {
		if errors.IsNotFound(err) && b.kubeClient != nil {
			node, err = b.kubeClient.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		}
		if err != nil {
			if errors.IsNotFound(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("failed to get node %q: %w", name, err)
		}
	}
	if node.Spec.ProviderID == "" {
		return nil, &nodeNotReadyError{nodeName: name, reason: "node has empty Spec.ProviderID"}
	}
	return node, nil
}

// updateNNCStatus writes the status subresource, retrying on 409 Conflict by
// re-fetching the latest NodeNetworkConfig and re-applying mutate to its status.
func (b *nodeSyncBase) updateNNCStatus(ctx context.Context, nnc *nncv1.NodeNetworkConfig, mutate func(*nncv1.NodeNetworkConfig)) error {
	firstAttempt := true
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var target *nncv1.NodeNetworkConfig
		if firstAttempt {
			firstAttempt = false
			target = nnc.DeepCopy()
		} else {
			live, err := b.nncClient.NetworkingV1().NodeNetworkConfigs().Get(ctx, nnc.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			target = live.DeepCopy()
		}
		if mutate != nil {
			mutate(target)
		}
		_, err := b.nncClient.NetworkingV1().NodeNetworkConfigs().UpdateStatus(ctx, target, metav1.UpdateOptions{})
		return err
	})
}

// runNodeWorkers is the Run body shared by both controllers. cacheSyncs may be
// empty for a controller that is purely trigger-driven and therefore has no
// informer of its own to wait on.
func runNodeWorkers(
	name string,
	queue workqueue.TypedRateLimitingInterface[string],
	workers int,
	stopCh <-chan struct{},
	worker func(),
	cacheSyncs ...cache.InformerSynced,
) {
	defer runtime.HandleCrash()
	defer queue.ShutDown()

	klog.Infof("Starting %s workers", name)

	if len(cacheSyncs) > 0 && !cache.WaitForNamedCacheSync(name, stopCh, cacheSyncs...) {
		return
	}

	for i := 0; i < workers; i++ {
		go wait.Until(worker, time.Second, stopCh)
	}

	<-stopCh
	klog.Infof("Stopping %s workers", name)
}

// processNextNodeWorkItem pops one key and dispatches it to syncNode, applying
// the requeue policy shared by both controllers.
//
// A nodeNotReadyError is requeued with backoff but not reported as a controller
// error: it is the expected state while a node bootstraps (for instance, before
// a controller that does not watch Nodes observes it register, or before
// Spec.ProviderID is populated). A transientANEError is handled the same way while GCE finishes creating or
// deleting an AliasNetworkEndpoint, as are transient 409 Conflict errors if a
// retry loop still exhausts its attempts under heavy contention.
func processNextNodeWorkItem(
	name string,
	queue workqueue.TypedRateLimitingInterface[string],
	syncNode func(key string) error,
) bool {
	key, shutdown := queue.Get()
	if shutdown {
		return false
	}
	defer queue.Done(key)

	err := syncNode(key)
	if err == nil {
		queue.Forget(key)
		return true
	}

	// TODO: Use distinct retry strategies per error class instead of sharing
	// one exponential backoff across all failures (e.g., fixed/capped AddAfter
	// for transientANEError so slow ANEs neither burst GCE nor back off to
	// 1000s, while keeping exponential backoff for GCE/K8s API errors and
	// nodeNotReadyError).
	switch err.(type) {
	case *nodeNotReadyError, *transientANEError:
		klog.V(4).Infof("%s: deferring sync for %q: %v", name, key, err)
		queue.AddRateLimited(key)
		return true
	}
	if errors.IsConflict(err) {
		klog.V(4).Infof("%s: conflict syncing %q, will retry: %v", name, key, err)
		queue.AddRateLimited(key)
		return true
	}

	runtime.HandleError(fmt.Errorf("%s: error syncing node %q: %v", name, key, err))
	queue.AddRateLimited(key)
	return true
}

// setNNCCondition upserts a condition by type, returning whether anything
// changed.
//
// This delegates to the upstream helper rather than hand-rolling the upsert so
// that LastTransitionTime follows the API convention: it moves only when Status
// actually transitions, not when the Reason or Message is reworded. Consumers
// treat that field as "how long have we been in this state", so restamping it
// on a message change silently resets any alert watching for a node stuck
// not-ready.
func setNNCCondition(nnc *nncv1.NodeNetworkConfig, cType string, status metav1.ConditionStatus, reason, message string) bool {
	return apimeta.SetStatusCondition(&nnc.Status.Conditions, metav1.Condition{
		Type:    cType,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
}

// cidrKey is the canonical identity for an alias IP range within a node: the
// network it belongs to plus the range itself. Used to join GCE state against
// Spec.ReleasableCIDRs and Status.PodCIDRs.
func cidrKey(network, cidr string) string {
	return fmt.Sprintf("%s/%s", network, cidr)
}

// forEachPodCIDR invokes fn for every (network name, CIDR) pair attached to
// the instance, across both VM alias IP ranges and AliasNetworkEndpoints.
//
// Pod CIDRs that cannot be attributed to a Kubernetes network are skipped with
// a warning.
func (b *nodeSyncBase) forEachPodCIDR(ifaces []*networkInterface, fn func(network, cidr string)) {
	b.forEachPodCIDREntry(ifaces, func(network, _, cidr string, _ nncv1.PodCIDRType) {
		fn(network, cidr)
	})
}

// forEachPodCIDREntry invokes fn for every Pod CIDR attached to the instance,
// providing its Kubernetes network name, PodCIDR ID (the CIDR itself for VM
// alias IP ranges, or the ANE resource name for AliasNetworkEndpoints), CIDR
// string, and reuse policy.
//
// The reuse policy says only what kind of GCE resource backs the CIDR: alias
// IP ranges are Reusable, AliasNetworkEndpoints are NonReusable. Alias ranges
// and ANEs are attributed to Kubernetes networks the same way, through the
// subnet secondary range each came from (see resolveKubernetesNetworkName).
func (b *nodeSyncBase) forEachPodCIDREntry(ifaces []*networkInterface, fn func(network, id, cidr string, reusePolicy nncv1.PodCIDRType)) {
	for _, iface := range ifaces {
		if iface == nil {
			continue
		}
		for _, r := range iface.AliasIPRanges {
			netName, err := resolveKubernetesNetworkName(b.networkResolver, iface, r.SubnetworkRangeName)
			if err != nil {
				klog.Warningf("Skipping alias range %q (subnetworkRangeName=%q) on interface %q: %v", r.IPCIDRRange, r.SubnetworkRangeName, iface.Name, err)
				continue
			}
			fn(netName, r.IPCIDRRange, r.IPCIDRRange, nncv1.PodCIDRTypeReusable)
		}
		for _, ane := range iface.ANEs {
			netName, err := resolveKubernetesNetworkName(b.networkResolver, iface, ane.SubnetworkRangeName)
			if err != nil {
				klog.Warningf("Skipping AliasNetworkEndpoint %q (%s, subnetworkRangeName=%q) on interface %q: %v", ane.Name, ane.IPCIDRRange, ane.SubnetworkRangeName, iface.Name, err)
				continue
			}
			id := ane.Name
			if id == "" {
				id = ane.IPCIDRRange
			}
			fn(netName, id, ane.IPCIDRRange, nncv1.PodCIDRTypeNonReusable)
		}
	}
}

// hasTransientANE reports whether any interface on the instance observed an
// AliasNetworkEndpoint in a transient (non-ACTIVE) state.
func hasTransientANE(ifaces []*networkInterface) bool {
	for _, iface := range ifaces {
		if iface != nil && iface.HasTransientANE {
			return true
		}
	}
	return false
}

// gceCIDRSet returns the cidrKeys of every Pod CIDR attached to the instance.
func (b *nodeSyncBase) gceCIDRSet(ifaces []*networkInterface) sets.String {
	active := sets.NewString()
	b.forEachPodCIDR(ifaces, func(network, cidr string) {
		active.Insert(cidrKey(network, cidr))
	})
	return active
}

// statusCIDRSet returns the cidrKeys currently published in Status.PodCIDRs.
func statusCIDRSet(nnc *nncv1.NodeNetworkConfig) sets.String {
	published := sets.NewString()
	for _, pc := range nnc.Status.PodCIDRs {
		published.Insert(cidrKey(pc.Network, pc.CIDR))
	}
	return published
}
