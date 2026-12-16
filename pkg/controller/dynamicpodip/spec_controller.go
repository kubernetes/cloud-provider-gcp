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
	stderrors "errors"
	"fmt"
	"net"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	nncv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/nodenetworkconfig/v1"
	nncclientset "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/clientset/versioned"
	nncinformers "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/informers/externalversions/nodenetworkconfig/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	gce "k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/klog/v2"
)

const (
	// DefaultSpecControllerWorkers is the default number of worker goroutines
	// for the spec controller.
	//
	// A worker is held for the whole duration of a node's mutation, which for
	// the ANE backend is at least one GCE operation (~5-12s) and often more.
	// With 4 workers a cluster-wide burst was processed at roughly 4 nodes
	// per operation round trip, so at 100 nodes the last node's reconcile
	// would start minutes after its spec changed. Mutations for different
	// nodes are independent; the GCE API quota, not worker count, should be
	// what bounds throughput.
	DefaultSpecControllerWorkers = 32

	specControllerName = "node-network-config-spec-controller"
)

// networkChanges tracks addition CIDR sizes and removal exact CIDRs for a specific network.
type networkChanges struct {
	additions []string
	removals  []string
}

// nodeNetworkChanges is a map of network name to its networkChanges.
type nodeNetworkChanges map[string]networkChanges

// Empty returns true if there are no additions or removals across any network.
func (c nodeNetworkChanges) Empty() bool {
	for _, nc := range c {
		if len(nc.additions) > 0 || len(nc.removals) > 0 {
			return false
		}
	}
	return true
}

// Networks returns a sorted list of network names that have changes.
func (c nodeNetworkChanges) Networks() []string {
	return sets.StringKeySet(c).List()
}

// GetNetwork returns the networkChanges for a specific network.
func (c nodeNetworkChanges) GetNetwork(network string) networkChanges {
	return c[network]
}

// NodeNetworkConfigSpecController ("Write" side / GCE Mutator) evaluates nnc.Spec allocations
// against GCE state and performs GCE VM alias IP mutations.
type NodeNetworkConfigSpecController struct {
	nodeSyncBase

	nncSynced     cache.InformerSynced
	nodeSynced    cache.InformerSynced
	statusTrigger StatusTrigger
	rangeProvider CandidateRangeProvider
	backend       PodIPBackend
	queue         workqueue.TypedRateLimitingInterface[string]
}

// NewSpecController constructs a new NodeNetworkConfigSpecController.
//
// networkResolver may be nil, in which case only the default network is
// supported.
func NewSpecController(
	kubeClient kubernetes.Interface,
	nncClient nncclientset.Interface,
	nncInformer nncinformers.NodeNetworkConfigInformer,
	nodeInformer coreinformers.NodeInformer,
	gceCloud *gce.Cloud,
	gceCache *GCECache,
	statusTrigger StatusTrigger,
	rangeProvider CandidateRangeProvider,
	backend PodIPBackend,
	networkResolver *NetworkResolver,
) *NodeNetworkConfigSpecController {
	if statusTrigger == nil {
		statusTrigger = &NoopStatusTrigger{}
	}
	if rangeProvider == nil {
		rangeProvider = NewStaticRangeProvider(nil)
	}
	if backend == nil {
		backend = NewAliasRangesBackend(gceCloud)
	}

	c := &NodeNetworkConfigSpecController{
		nodeSyncBase: nodeSyncBase{
			name:            specControllerName,
			kubeClient:      kubeClient,
			nncClient:       nncClient,
			nncLister:       nncInformer.Lister(),
			nodeLister:      nodeInformer.Lister(),
			gceCloud:        gceCloud,
			gceCache:        gceCache,
			networkResolver: networkResolver,
		},
		nncSynced:     nncInformer.Informer().HasSynced,
		nodeSynced:    nodeInformer.Informer().HasSynced,
		statusTrigger: statusTrigger,
		rangeProvider: rangeProvider,
		backend:       backend,
		queue:         newNodeWorkqueue("dynamic-pod-ip-spec"),
	}

	nncInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.enqueueNodeNetworkConfig,
		UpdateFunc: c.handleNodeNetworkConfigUpdate,
		DeleteFunc: c.enqueueNodeNetworkConfig,
	})

	return c
}

// handleNodeNetworkConfigUpdate enqueues a NodeNetworkConfig only when its spec actually changed.
//
// Only the spec drives GCE mutations. NodeNetworkConfig declares a status subresource, so the API
// server bumps metadata.Generation only for spec changes -- not for status writes, and not for
// metadata-only changes. Filtering on it therefore drops two sources of redundant work:
//
//   - Watch relists, which redeliver every object as an update with an unchanged ResourceVersion.
//     (Because the informer factory is built with a resync period of 0, client-go's own "treat
//     unchanged ResourceVersion as a resync" filter does not suppress these for this listener.)
//   - The status writes that this controller and the status controller perform themselves, which
//     would otherwise re-enqueue this controller roughly twice for every real spec change.
//
// Each redundant sync is not free: it ends by triggering the status controller, which does an
// uncached GCE instances.get.
func (c *NodeNetworkConfigSpecController) handleNodeNetworkConfigUpdate(old, newObj interface{}) {
	oldNNC, oldOK := old.(*nncv1.NodeNetworkConfig)
	newNNC, newOK := newObj.(*nncv1.NodeNetworkConfig)
	if oldOK && newOK && oldNNC.Generation == newNNC.Generation {
		klog.V(5).Infof("Skipping NodeNetworkConfig %q update: spec generation unchanged (%d)", newNNC.Name, newNNC.Generation)
		return
	}
	// Fall through on an unexpected type so that we fail open rather than dropping an update.
	c.enqueueNodeNetworkConfig(newObj)
}

func (c *NodeNetworkConfigSpecController) enqueueNodeNetworkConfig(obj interface{}) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		runtime.HandleError(err)
		return
	}
	c.queue.Add(key)
}

// EnqueueAllNodes enqueues every existing `NodeNetworkConfig` in `nncLister` so
// changes to `Network` or `GKENetworkParamSet` readiness or definitions re-trigger
// reconciliation without waiting for `NodeNetworkConfig` spec changes or backoff.
// Safe to call on a `nil` controller.
func (c *NodeNetworkConfigSpecController) EnqueueAllNodes() {
	if c == nil || c.queue == nil {
		return
	}
	nncs, err := c.nncLister.List(labels.Everything())
	if err != nil {
		runtime.HandleError(fmt.Errorf("%s: failed to list NodeNetworkConfigs after a network change: %v", c.name, err))
		return
	}
	for _, nnc := range nncs {
		c.queue.Add(nnc.Name)
	}
}

// Run starts the spec controller workers.
func (c *NodeNetworkConfigSpecController) Run(workers int, stopCh <-chan struct{}) {
	syncs := append([]cache.InformerSynced{c.nncSynced, c.nodeSynced}, c.networkResolver.Synced()...)
	runNodeWorkers(c.name, c.queue, workers, stopCh, c.runWorker, syncs...)
}

func (c *NodeNetworkConfigSpecController) runWorker() {
	for c.processNextWorkItem() {
	}
}

func (c *NodeNetworkConfigSpecController) processNextWorkItem() bool {
	return processNextNodeWorkItem(c.name, c.queue, c.syncNode)
}

func (c *NodeNetworkConfigSpecController) syncNode(key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), reconcileTimeout)
	defer cancel()

	nnc, providerID, err := c.resolveNode(ctx, key)
	if err != nil || nnc == nil {
		return err
	}

	return c.reconcile(ctx, nnc, providerID)
}

func (c *NodeNetworkConfigSpecController) reconcile(ctx context.Context, nnc *nncv1.NodeNetworkConfig, providerID string) error {
	// Retrieve GCE actual state via cache
	ifaces, err := c.gceCache.Get(ctx, nnc.Name, providerID)
	if err != nil {
		klog.Errorf("Failed to get GCE state for node %q: %v", nnc.Name, err)
		c.updateStatusError(ctx, nnc.DeepCopy(), string(nncv1.NodeNetworkConfigInvalidParametersReason), fmt.Sprintf("Failed to get GCE instance: %v", err))
		return err
	}

	// Defer mutations and releasable CIDR pruning while any ANE on the node
	// is in a transient (CREATING/DELETING) state so we do not over-allocate
	// duplicate ANEs or prune CIDRs whose deletion has not completed.
	if hasTransientANE(ifaces) {
		c.gceCache.Invalidate(nnc.Name)
		return &transientANEError{nodeName: nnc.Name}
	}

	// Calculate changes needed between Spec and GCE
	changes, err := c.calculateChanges(nnc, ifaces)
	if err != nil {
		klog.Errorf("Failed to calculate changes for node %q: %v", nnc.Name, err)
		c.updateStatusError(ctx, nnc.DeepCopy(), string(nncv1.NodeNetworkConfigInvalidParametersReason), fmt.Sprintf("Invalid status CIDR: %v", err))
		return err
	}

	// If no mutations needed, trigger status populator and return.
	// The prune still runs: entries can reference ranges that are already gone
	// from GCE, either because we crashed before pruning them last time, because
	// the daemon re-added one it has not yet seen released, or because the range
	// was never on this node at all. None of those produce GCE changes.
	if changes.Empty() {
		klog.V(4).Infof("No GCE changes required for node %q", nnc.Name)
		c.statusTrigger.EnqueueNode(nnc.Name)
		return c.pruneReleasableCIDRs(ctx, nnc, c.gceCIDRSet(ifaces), ifaces)
	}

	// Set status condition to Updating before mutating GCE
	if err := c.updateNNCStatus(ctx, nnc, func(target *nncv1.NodeNetworkConfig) {
		setNNCCondition(target, string(nncv1.NodeNetworkConfigConditionReady), metav1.ConditionFalse, nncReasonUpdating, "Updating GCE VM IP alias ranges")
	}); err != nil {
		return fmt.Errorf("failed to update status condition to Updating: %w", err)
	}

	// Execute GCE VM alias IP mutations across all networks rather than
	// returning early on the first failure so one broken network does not starve
	// unrelated networks on the same node.
	var (
		netErrs       []error
		mutatedAny    bool
		succeededNets = sets.NewString()
	)
	for _, network := range changes.Networks() {
		networkURL, err := resolveGCENetworkURL(c.gceCloud, c.networkResolver, network, ifaces)
		if err != nil {
			klog.Errorf("Network %q is not supported for dynamic pod IP on node %q: %v", network, nnc.Name, err)
			netErrs = append(netErrs, fmt.Errorf("network %q is not supported: %w", network, err))
			continue
		}
		netChanges := changes.GetNetwork(network)

		sel, err := c.rangeSelectionFor(network, networkURL, ifaces)
		if err != nil {
			klog.Errorf("Cannot allocate for network %q on node %q: %v", network, nnc.Name, err)
			netErrs = append(netErrs, fmt.Errorf("cannot allocate for network %q: %w", network, err))
			continue
		}

		klog.Infof("Applying GCE mutations for node %q, network %q (URL=%q): additions=%v, removals=%v, range=%q, candidateRanges=%v",
			nnc.Name, network, networkURL, netChanges.additions, netChanges.removals, sel.Range, sel.Candidates)

		if tb, ok := c.backend.(TopUpBackend); ok && len(netChanges.additions) > 0 {
			// Ask for a status sync as additions complete, not only once
			// the whole batch has: with top-ups extending the batch, the
			// Pods whose IPs were created first would otherwise wait for
			// the one created last.
			publishProgress := func() { c.statusTrigger.EnqueueNode(nnc.Name) }
			err = tb.MutateWithTopUp(ctx, providerID, networkURL, netChanges.additions, netChanges.removals, sel,
				c.additionDemandFunc(nnc, network, ifaces), publishProgress)
		} else {
			err = c.backend.Mutate(ctx, providerID, networkURL, netChanges.additions, netChanges.removals, sel)
		}
		// Invalidate the cached GCE observation for this node whenever a
		// mutation is attempted so that subsequent spec reconciles or
		// workqueue retries do not reuse pre-mutation state within the
		// cache TTL window.
		c.gceCache.Invalidate(nnc.Name)
		if err != nil {
			klog.Errorf("GCE mutation failed for node %q network %q: %v", nnc.Name, network, err)
			netErrs = append(netErrs, fmt.Errorf("failed GCE mutation for network %q: %w", network, err))
			continue
		}
		mutatedAny = true
		succeededNets.Insert(network)
	}

	// Trigger status controller if any GCE mutation succeeded, so publishing the
	// new GCE state is never blocked by another network's error or a prune
	// failure.
	if mutatedAny {
		c.statusTrigger.EnqueueNode(nnc.Name)
	}

	// Only subtract removals for networks whose Mutate succeeded; networks that
	// failed retain their entries in ReleasableCIDRs for retry.
	postMutation := c.gceCIDRSet(ifaces)
	for _, network := range changes.Networks() {
		if !succeededNets.Has(network) {
			continue
		}
		for _, removed := range changes.GetNetwork(network).removals {
			postMutation.Delete(cidrKey(network, removed))
		}
	}

	var pruneErr error
	if mutatedAny {
		pruneErr = c.pruneReleasableCIDRs(ctx, nnc, postMutation, ifaces)
	}

	if len(netErrs) > 0 {
		aggNetErr := stderrors.Join(netErrs...)
		c.updateStatusError(ctx, nnc.DeepCopy(), string(nncv1.NodeNetworkConfigInvalidParametersReason), aggNetErr.Error())
		if pruneErr != nil {
			return stderrors.Join(append(netErrs, pruneErr)...)
		}
		return aggNetErr
	}
	return pruneErr
}

// rangeSelectionFor decides which subnet secondary range(s) a new Pod CIDR
// for network may be allocated from on this node. See rangeSelection for why
// the two cases differ.
//
// Additional non-PSC networks are pinned to the single secondary range already
// on the node for that network. The node pool's --additional-pod-network names
// exactly one pod-ipv4-range per network and Cluster Server provisions the
// instance template with it, so the range on the interface *is* the user's
// choice, and it is read from there rather than from the `GKENetworkParamSet`:
// the GNP's `podIPv4Ranges` is a membership set that may legitimately list more
// ranges than this node pool uses, and nothing forces the two to agree. Finding
// no such range, or more than one, means the node is not in the shape the
// template guarantees, and allocation is refused rather than guessed.
//
// PSC additional networks (`NetworkAttachment` set) allocate alias IPs from the
// attachment subnetwork's primary IP range with no `SubnetworkRangeName`, so
// `rangeSelectionFor` returns an empty `rangeSelection` rather than requiring a
// secondary range name on the interface.
//
// The default network takes candidates from the subnet-qualified
// rangeProvider (the cluster's additionalPodRangesConfig, as Cluster Server
// passes it in --multi-secondary-ranges). The default GNP is deliberately not
// used: the GNP controller folds every node pool's gke-np-default-pod-range
// label into it as a flat, cross-subnet union, so on a node outside the
// cluster default subnet it names ranges nic0 cannot allocate from. If the
// provider has nothing, the ranges already in use on the interface -- which
// are in its subnet by construction -- are offered instead; failing that the
// choice is left to GCE, as before multi-networking support.
type drainingAwareRangeProvider interface {
	HasSubnetworkConfig(subnetwork string) bool
	IsRangeDraining(subnetwork, rangeName string) bool
}

// filterNonDraining excludes any range explicitly marked DRAINING for
// subnetwork before falling back to ranges already in use on the interface.
func filterNonDraining(ranges []string, subnetwork string, provider drainingAwareRangeProvider) []string {
	var kept []string
	for _, r := range ranges {
		if !provider.IsRangeDraining(subnetwork, r) {
			kept = append(kept, r)
		}
	}
	return kept
}

func (c *NodeNetworkConfigSpecController) rangeSelectionFor(network, networkURL string, ifaces []*networkInterface) (rangeSelection, error) {
	inUse := c.rangeNamesInUse(network, ifaces)

	if !networkv1.IsDefaultNetwork(network) {
		if c.networkResolver != nil {
			if params, ok := c.networkResolver.LookupNetworkParams(network); ok && params.NetworkAttachment != "" {
				// PSC interfaces allocate alias IPs from the attachment
				// subnetwork's primary IP range and carry no
				// `SubnetworkRangeName`. Return an empty `rangeSelection`
				// instead of failing when `inUse` is empty.
				return rangeSelection{}, nil
			}
		}
		switch len(inUse) {
		case 1:
			return rangeSelection{Range: inUse[0]}, nil
		case 0:
			return rangeSelection{}, fmt.Errorf("no secondary range for network %q is present on the node, so the node pool's range for it cannot be determined", network)
		default:
			return rangeSelection{}, fmt.Errorf("secondary ranges %v for network %q are present on the node; expected exactly one", inUse, network)
		}
	}

	targetSubnet := subnetworkForURL(networkURL, ifaces)
	var fromProvider []string
	if c.rangeProvider != nil {
		if subProvider, ok := c.rangeProvider.(SubnetworkCandidateRangeProvider); ok {
			fromProvider = subProvider.GetCandidateRangesForSubnetwork(targetSubnet)
		} else if ranges, err := c.rangeProvider.GetCandidateRanges(); err != nil {
			klog.Warningf("Failed to retrieve candidate pod secondary ranges for network %q: %v", network, err)
		} else {
			fromProvider = ranges
		}
	}
	if len(fromProvider) > 0 {
		return rangeSelection{Candidates: fromProvider}, nil
	}
	if drainingProvider, ok := c.rangeProvider.(drainingAwareRangeProvider); ok {
		// If the provider explicitly configures ranges for this subnetwork and
		// returned no ACTIVE candidates (e.g. all ranges are DRAINING), do not
		// fall back to inUse.
		if drainingProvider.HasSubnetworkConfig(targetSubnet) {
			return rangeSelection{}, nil
		}
		inUse = filterNonDraining(inUse, targetSubnet, drainingProvider)
	}
	if len(inUse) > 0 {
		return rangeSelection{Candidates: inUse}, nil
	}
	return rangeSelection{}, nil
}

// rangeNamesInUse returns, sorted and without duplicates, the subnet secondary
// range names of the Pod CIDRs (alias IP ranges and AliasNetworkEndpoints) on
// the node that are attributed to network. Pod CIDRs with no range name --
// allocated from a subnet's primary range -- are not counted.
func (c *NodeNetworkConfigSpecController) rangeNamesInUse(network string, ifaces []*networkInterface) []string {
	names := sets.NewString()
	for _, iface := range ifaces {
		if iface == nil {
			continue
		}
		for _, r := range iface.AliasIPRanges {
			if r.SubnetworkRangeName == "" {
				continue
			}
			if n, err := resolveKubernetesNetworkName(c.networkResolver, iface, r.SubnetworkRangeName); err == nil && n == network {
				names.Insert(r.SubnetworkRangeName)
			}
		}
		for _, ane := range iface.ANEs {
			if ane.SubnetworkRangeName == "" {
				continue
			}
			if n, err := resolveKubernetesNetworkName(c.networkResolver, iface, ane.SubnetworkRangeName); err == nil && n == network {
				names.Insert(ane.SubnetworkRangeName)
			}
		}
	}
	return names.List()
}

// subnetworkForURL returns the subnetwork of the interface that
// UpdateInstanceAliasIPRanges will select for networkURL, or "" if none.
func subnetworkForURL(networkURL string, ifaces []*networkInterface) string {
	for _, iface := range ifaces {
		if iface == nil {
			continue
		}
		if gce.EqualResourceURLs(iface.Network, networkURL) || (iface.NetworkAttachment != "" && gce.EqualResourceURLs(iface.NetworkAttachment, networkURL)) {
			return iface.Subnetwork
		}
	}
	return ""
}

func cidrCapacity(cidrStr string) (int, error) {
	_, ipNet, err := net.ParseCIDR(cidrStr)
	if err != nil {
		return 0, err
	}
	ones, bits := ipNet.Mask.Size()
	if bits != 32 {
		return 0, fmt.Errorf("CIDR %q is not IPv4 (bits=%d), only IPv4 is supported", cidrStr, bits)
	}
	return 1 << (32 - ones), nil
}

// releasableCIDRSet returns the cidrKeys the daemon has asked us to release.
// Entries with an empty network are skipped here; calculateChanges rejects them
// explicitly so the error surfaces with a useful message.
func releasableCIDRSet(nnc *nncv1.NodeNetworkConfig) sets.String {
	releasable := sets.NewString()
	for _, rel := range nnc.Spec.ReleasableCIDRs {
		if rel.Network == "" {
			continue
		}
		releasable.Insert(cidrKey(rel.Network, rel.CIDR))
	}
	return releasable
}

// capacityByNetwork returns, per network, the number of Pod IPs the instance
// currently provides that count toward satisfying spec.allocations. Ranges
// listed in spec.releasableCIDRs are not counted; the check below says why.
func (c *NodeNetworkConfigSpecController) capacityByNetwork(nnc *nncv1.NodeNetworkConfig, ifaces []*networkInterface) (map[string]int, error) {
	currentCapacity := make(map[string]int)
	releasable := releasableCIDRSet(nnc)

	var capErr error
	c.forEachPodCIDR(ifaces, func(netName, cidr string) {
		if capErr != nil {
			return
		}
		// A range the daemon has asked us to release must not count toward
		// satisfying demand. The daemon stops using it the moment it adds
		// the entry and reduces its own Allocations[].Pods ask by the same
		// capacity, so counting it here would make a scale-up that
		// coincides with a release under-allocate by exactly that much --
		// and nothing re-enqueues us afterwards to correct it.
		if releasable.Has(cidrKey(netName, cidr)) {
			return
		}
		cap, err := cidrCapacity(cidr)
		if err != nil {
			capErr = fmt.Errorf("failed to parse CIDR %q in GCE: %w", cidr, err)
			return
		}
		currentCapacity[netName] += cap
	})
	if capErr != nil {
		return nil, capErr
	}
	return currentCapacity, nil
}

// desiredPodsByNetwork sums spec.allocations[].pods per network.
func desiredPodsByNetwork(nnc *nncv1.NodeNetworkConfig) map[string]int {
	desired := make(map[string]int, len(nnc.Spec.Allocations))
	for _, alloc := range nnc.Spec.Allocations {
		desired[alloc.Network] += int(alloc.Pods)
	}
	return desired
}

func (c *NodeNetworkConfigSpecController) calculateChanges(nnc *nncv1.NodeNetworkConfig, ifaces []*networkInterface) (nodeNetworkChanges, error) {
	changes := make(nodeNetworkChanges)
	activeCIDRs := c.gceCIDRSet(ifaces)

	currentCapacity, err := c.capacityByNetwork(nnc, ifaces)
	if err != nil {
		return nil, err
	}

	// Additions
	for _, alloc := range nnc.Spec.Allocations {
		network := alloc.Network
		if network == "" {
			return nil, fmt.Errorf("allocation has empty network name")
		}
		currentCap := currentCapacity[network]
		desiredPods := int(alloc.Pods)

		if desiredPods > currentCap {
			neededIPs := desiredPods - currentCap

			entry := changes[network]
			additions := c.backend.CalculateAdditions(network, neededIPs, ifaces)
			entry.additions = append(entry.additions, additions...)
			changes[network] = entry
			klog.V(3).Infof("Node %q network %q needs %d more IPs, requesting allocations: %v", nnc.Name, network, neededIPs, additions)
		}
	}

	// Removals
	for _, rel := range nnc.Spec.ReleasableCIDRs {
		network := rel.Network
		if network == "" {
			return nil, fmt.Errorf("releasable CIDR has empty network name")
		}
		key := cidrKey(network, rel.CIDR)

		if activeCIDRs.Has(key) {
			entry := changes[network]
			entry.removals = append(entry.removals, rel.CIDR)
			changes[network] = entry
			klog.V(3).Infof("Node %q network %q: flagging %q for removal", nnc.Name, network, rel.CIDR)
		}
	}

	return changes, nil
}

// additionDemandFunc returns an AdditionDemandFunc for one network of one
// reconcile. It is consulted by a TopUpBackend while the mutation computed
// from snapshot is in flight, and reports how much the daemon has raised its
// ask for network since then, as backend additions.
//
// The baseline is max(snapshot ask, capacity): the mutation already covers
// everything up to the snapshot ask, and anything below capacity needs no
// additions. Each call hands out only the increment beyond what previous
// calls returned, so the backend can simply create whatever it receives.
//
// The live object comes from the informer cache. That is deliberate: this is
// called at up to 2 Hz for the duration of a mutation, and the daemon's bumps
// reach the cache within milliseconds. A cache miss or a lagging cache just
// means the demand is picked up by the next reconcile, which is the
// pre-top-up behaviour, so errors are reported but never fatal.
func (c *NodeNetworkConfigSpecController) additionDemandFunc(snapshot *nncv1.NodeNetworkConfig, network string, ifaces []*networkInterface) AdditionDemandFunc {
	capacity, err := c.capacityByNetwork(snapshot, ifaces)
	if err != nil {
		// calculateChanges already rejected this case; never top up.
		klog.Warningf("Failed to compute capacity for node %q network %q, leaving any new demand to the next reconcile: %v", snapshot.Name, network, err)
		return func(context.Context) ([]string, error) { return nil, nil }
	}
	baseline := desiredPodsByNetwork(snapshot)[network]
	if cap := capacity[network]; cap > baseline {
		baseline = cap
	}
	// The returned function carries two pieces of state from one call to
	// the next. It is the only code that reads or writes them, and it is
	// called from one goroutine at a time (see AdditionDemandFunc), so
	// neither is synchronized.
	//
	// seenGeneration is the metadata.generation of the last
	// NodeNetworkConfig the function evaluated, starting with the
	// snapshot's. The API server bumps generation whenever the spec changes
	// and never otherwise, so a call that finds it unchanged knows the ask
	// is unchanged and returns no demand. It is only a shortcut: without it
	// the same amounts would be handed out, because of handedOut.
	//
	// handedOut is the number of IPs the function has returned as demand so
	// far, summed over all calls. It never decreases. Each call reports
	// only the part of the live ask above baseline+handedOut, so no IP is
	// requested twice even when the ask drops and rises again: with a
	// baseline of 20, asks of 26, 24 and 30 yield 6, 0 and 4.
	seenGeneration := snapshot.Generation
	handedOut := 0

	return func(ctx context.Context) ([]string, error) {
		live, err := c.nncLister.Get(snapshot.Name)
		if err != nil {
			return nil, err
		}
		if live.Generation == seenGeneration {
			return nil, nil
		}
		seenGeneration = live.Generation

		need := desiredPodsByNetwork(live)[network] - baseline - handedOut
		if need <= 0 {
			return nil, nil
		}
		handedOut += need
		additions := c.backend.CalculateAdditions(network, need, ifaces)
		klog.V(2).Infof("Node %q network %q raised its ask by %d IP(s) (generation %d) during mutation; topping up with %v",
			snapshot.Name, network, need, live.Generation, additions)
		return additions, nil
	}
}

// pruneReleasableCIDRs removes entries from Spec.ReleasableCIDRs whose range is
// no longer attached to the instance.
//
// The Metis daemon owns this field and also removes its own entries, once the
// CIDR disappears from Status.PodCIDRs. We are a second remover, not the only
// one. That is safe because neither side ever needs to add on behalf of the
// other, so a read-modify-write that only ever deletes converges regardless of
// how the two interleave. It is also why Update is used rather than a bare
// merge patch: Update carries resourceVersion, so a concurrent daemon write
// loses cleanly with a conflict instead of silently clobbering an addition and
// dropping a release request on the floor.
//
// The predicate is level-triggered on GCE state rather than edge-triggered on
// "the entry whose range we just deleted". That makes it recover from a crash
// between the GCE mutation and this write, clean up entries naming ranges that
// were never on this node, and tolerate the daemon re-adding an entry it has
// not yet observed as released.
//
// presentInGCE must describe the instance *after* this pass's mutations.
func (c *NodeNetworkConfigSpecController) pruneReleasableCIDRs(ctx context.Context, nnc *nncv1.NodeNetworkConfig, presentInGCE sets.String, ifaces []*networkInterface) error {
	// Decide what is stale from this reconcile's consistent view, and apply only
	// that decision below. Re-deriving staleness from the live object inside the
	// retry would judge entries the daemon added after our GCE snapshot was
	// taken, and prune them on the basis of a read that predates them.
	stale := sets.NewString()
	for _, rel := range nnc.Spec.ReleasableCIDRs {
		// `presentInGCE` omits ranges on Networks that are not Ready, use
		// external IPv4 IPAM, or do not match the stack of their interface,
		// because `forEachAliasRange` cannot attribute them. Absence there
		// says nothing about GCE for such an entry, so leave it until the
		// Network is reconcilable again; pruning it would leak the range.
		if params, ok := c.networkResolver.LookupNetworkParams(rel.Network); ok {
			if !params.Ready || params.ExternalIPv4 {
				continue
			}
			iface := findMatchingInterface(params, ifaces)
			if iface == nil && networkv1.IsDefaultNetwork(rel.Network) {
				iface = defaultInterface(ifaces)
			}
			if iface != nil && !interfaceMatchesNetworkStack(params, iface) {
				continue
			}
		}
		key := cidrKey(rel.Network, rel.CIDR)
		if !presentInGCE.Has(key) {
			stale.Insert(key)
		}
	}
	if stale.Len() == 0 {
		return nil
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Live read: the lister is stale immediately after our own writes, and
		// writing back a stale copy would clobber concurrent Allocations edits.
		live, err := c.nncClient.NetworkingV1().NodeNetworkConfigs().Get(ctx, nnc.Name, metav1.GetOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				return nil
			}
			return err
		}

		kept := make([]nncv1.PodCIDR, 0, len(live.Spec.ReleasableCIDRs))
		var pruned []string
		for _, rel := range live.Spec.ReleasableCIDRs {
			if stale.Has(cidrKey(rel.Network, rel.CIDR)) {
				pruned = append(pruned, rel.CIDR)
				continue
			}
			kept = append(kept, rel)
		}
		if len(pruned) == 0 {
			// Already gone, most likely because the daemon got there first.
			return nil
		}

		updated := live.DeepCopy()
		if len(kept) == 0 {
			updated.Spec.ReleasableCIDRs = nil
		} else {
			updated.Spec.ReleasableCIDRs = kept
		}
		if _, err := c.nncClient.NetworkingV1().NodeNetworkConfigs().Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			return err
		}
		klog.Infof("Pruned released CIDRs from spec.releasableCIDRs for node %q: %v", nnc.Name, pruned)
		return nil
	})
}

func (c *NodeNetworkConfigSpecController) updateStatusError(ctx context.Context, nnc *nncv1.NodeNetworkConfig, reason, message string) error {
	return c.updateNNCStatus(ctx, nnc, func(target *nncv1.NodeNetworkConfig) {
		setNNCCondition(target, string(nncv1.NodeNetworkConfigConditionReady), metav1.ConditionFalse, reason, message)
	})
}
