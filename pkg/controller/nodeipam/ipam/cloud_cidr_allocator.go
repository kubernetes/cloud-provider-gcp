//go:build !providerless
// +build !providerless

/*
Copyright 2016 The Kubernetes Authors.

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

package ipam

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"time"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	"golang.org/x/time/rate"
	"google.golang.org/api/compute/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	networkinformer "github.com/GoogleCloudPlatform/gke-networking-api/client/network/informers/externalversions/network/v1"
	networklister "github.com/GoogleCloudPlatform/gke-networking-api/client/network/listers/network/v1"
	nodetopologyclientset "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	informers "k8s.io/client-go/informers/core/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	v1core "k8s.io/client-go/kubernetes/typed/core/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	cloudprovider "k8s.io/cloud-provider"
	dynamicpodip "k8s.io/cloud-provider-gcp/pkg/controller/dynamicpodip"
	"k8s.io/cloud-provider-gcp/pkg/controllermetrics"
	nodeutil "k8s.io/cloud-provider-gcp/pkg/util"
	utilnode "k8s.io/cloud-provider-gcp/pkg/util/node"
	utiltaints "k8s.io/cloud-provider-gcp/pkg/util/taints"
	"k8s.io/cloud-provider-gcp/providers/gce"
	v1nodeutil "k8s.io/component-helpers/node/util"
	netutils "k8s.io/utils/net"
)

const workqueueName = "cloudCIDRAllocator"

// clusterStackType represents the cluster's IP family as per
// https://kubernetes.io/docs/concepts/cluster-administration/networking/#cluster-network-ipfamilies
type clusterStackType string

const (
	stackIPv4     clusterStackType = "IPv4"
	stackIPv4IPv6 clusterStackType = "IPv4_IPv6"
	stackIPv6IPv4 clusterStackType = "IPv6_IPv4"
	stackIPv6     clusterStackType = "IPv6"
)

// enableNodeTopology is bound to a command-line flag. When true, it enables
// generating nodeTopology custom resource based on node's subnetwork configuration,
// which is represented by a node label. Enabling this feature also assumes that a
// nodeTopology CR named 'default' is already installed.
var enableNodeTopology bool

// cloudCIDRAllocator allocates node CIDRs according to IP address aliases
// assigned by the cloud provider. In this case, the allocation and
// deallocation is delegated to the external provider, and the controller
// merely takes the assignment and updates the node spec.
type cloudCIDRAllocator struct {
	client clientset.Interface
	cloud  *gce.Cloud
	// networksLister is able to list/get networks and is populated by the shared network informer passed to
	// NewCloudCIDRAllocator.
	networksLister networklister.NetworkLister
	// gnpLister is able to list/get GKENetworkParamSet and is populated by the shared GKENewtorkParamSet informer passed to
	// NewCloudCIDRAllocator.
	gnpLister networklister.GKENetworkParamSetLister
	// nodeLister is able to list/get nodes and is populated by the shared informer passed to
	// NewCloudCIDRAllocator.
	nodeLister corelisters.NodeLister
	// nodesSynced returns true if the node shared informer has been synced at least once.
	nodesSynced    cache.InformerSynced
	networksSynced cache.InformerSynced
	gnpsSynced     cache.InformerSynced

	recorder record.EventRecorder
	queue    workqueue.RateLimitingInterface
	// capacityQueue reconciles node networking.gke.io.networks/*.IP extended
	// resources independently of GCE instance reconciliation when
	// populateNodeNetworkConfig is enabled.
	capacityQueue     workqueue.RateLimitingInterface
	nodeTopologyQueue *TaskQueue

	stackType             clusterStackType
	enableMultiNetworking bool
	// populateNodeNetworkConfig delegates L3 network pod CIDR discovery and NNC
	// publication to dynamicpodip while nodeipam reconciles .IP node capacity.
	populateNodeNetworkConfig bool
	defaultNetworkName        string
	// cidrStore caches pod CIDRs published for L3 networks by dynamicpodip and
	// triggers capacityQueue reconciliation when a node's published CIDRs change.
	cidrStore *dynamicpodip.PublishedPodCIDRStore
}

var _ CIDRAllocator = (*cloudCIDRAllocator)(nil)

// NewCloudCIDRAllocator creates a new cloud CIDR allocator.
func NewCloudCIDRAllocator(client clientset.Interface, cloud cloudprovider.Interface, nwInformer networkinformer.NetworkInformer, gnpInformer networkinformer.GKENetworkParamSetInformer, nodeTopologyClient nodetopologyclientset.Interface, enableMultiSubnetCluster bool, enableMultiNetworking bool, nodeInformer informers.NodeInformer, allocatorParams CIDRAllocatorParams) (CIDRAllocator, error) {
	if client == nil {
		klog.Fatalf("kubeClient is nil when starting NodeController")
	}

	eventBroadcaster := record.NewBroadcaster()
	recorder := eventBroadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: "cidrAllocator"})
	eventBroadcaster.StartStructuredLogging(0)
	klog.V(0).Infof("Sending events to api server.")
	eventBroadcaster.StartRecordingToSink(&v1core.EventSinkImpl{Interface: client.CoreV1().Events("")})

	gceCloud, ok := cloud.(*gce.Cloud)
	if !ok {
		err := fmt.Errorf("cloudCIDRAllocator does not support %v provider", cloud.ProviderName())
		return nil, err
	}

	// Default value for deployments where the primary service CIDR is not defined.
	stackType := stackIPv4

	// Based on validation performed in startNodeIpamController(), if there are 2 service CIDRs provided,
	// they are of different family types.

	if isIP4(allocatorParams.ServiceCIDR) && isIP6(allocatorParams.SecondaryServiceCIDR) {
		stackType = stackIPv4IPv6
	} else if isIP6(allocatorParams.ServiceCIDR) && isIP4(allocatorParams.SecondaryServiceCIDR) {
		stackType = stackIPv6IPv4
	} else if isIP6(allocatorParams.ServiceCIDR) && allocatorParams.SecondaryServiceCIDR == nil {
		stackType = stackIPv6
	}

	ca := &cloudCIDRAllocator{
		client:         client,
		cloud:          gceCloud,
		networksLister: nwInformer.Lister(),
		gnpLister:      gnpInformer.Lister(),
		nodeLister:     nodeInformer.Lister(),
		nodesSynced:    nodeInformer.Informer().HasSynced,
		networksSynced: nwInformer.Informer().HasSynced,
		gnpsSynced:     gnpInformer.Informer().HasSynced,
		recorder:       recorder,
		queue: workqueue.NewRateLimitingQueueWithConfig(
			workqueue.NewMaxOfRateLimiter(
				workqueue.NewItemExponentialFailureRateLimiter(updateRetryTimeout, maxUpdateRetryTimeout),
				// This is the default BucketRatelimiter used by DefaultControllerRateLimiter.
				&workqueue.BucketRateLimiter{Limiter: rate.NewLimiter(rate.Limit(10), 100)},
			),
			workqueue.RateLimitingQueueConfig{Name: workqueueName},
		),
		stackType:                 stackType,
		enableMultiNetworking:     enableMultiNetworking,
		populateNodeNetworkConfig: allocatorParams.PopulateNodeNetworkConfig,
		defaultNetworkName:        allocatorParams.DefaultNetworkName,
		cidrStore:                 allocatorParams.PublishedCIDRStore,
	}
	if ca.usesNNCCapacity() {
		if ca.cidrStore == nil {
			ca.cidrStore = dynamicpodip.NewPublishedPodCIDRStore()
		}
		ca.capacityQueue = workqueue.NewRateLimitingQueueWithConfig(
			workqueue.NewMaxOfRateLimiter(
				workqueue.NewItemExponentialFailureRateLimiter(updateRetryTimeout, maxUpdateRetryTimeout),
				&workqueue.BucketRateLimiter{Limiter: rate.NewLimiter(rate.Limit(10), 100)},
			),
			workqueue.RateLimitingQueueConfig{Name: "cidrallocator_capacity"},
		)
	}

	nodeInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: nodeutil.CreateAddNodeHandler(func(node *v1.Node) error {
			if ca.usesNNCCapacity() {
				ca.enqueueCapacity(node.Name)
			}
			return ca.AllocateOrOccupyCIDR(node)
		}),
		UpdateFunc: nodeutil.CreateUpdateNodeHandler(func(oldNode, newNode *v1.Node) error {
			if ca.usesNNCCapacity() && nodeNeedsCapacitySync(oldNode, newNode) {
				ca.enqueueCapacity(newNode.Name)
			}
			if newNode.Spec.PodCIDR == "" {
				return ca.AllocateOrOccupyCIDR(newNode)
			}
			// Even if PodCIDR is assigned, but NetworkUnavailable condition is
			// set to true, we need to process the node to set the condition.
			networkUnavailableTaint := &v1.Taint{Key: v1.TaintNodeNetworkUnavailable, Effect: v1.TaintEffectNoSchedule}
			_, cond := nodeutil.GetNodeCondition(&newNode.Status, v1.NodeNetworkUnavailable)
			if cond == nil || cond.Status != v1.ConditionFalse || utiltaints.TaintExists(newNode.Spec.Taints, networkUnavailableTaint) {
				return ca.AllocateOrOccupyCIDR(newNode)
			}

			// Process Node if multi-network related information changed
			if ca.enableMultiNetworking && nodeMultiNetworkChangedForAllocator(oldNode, newNode, ca.usesNNCCapacity()) {
				return ca.AllocateOrOccupyCIDR(newNode)
			}

			return nil
		}),
		DeleteFunc: nodeutil.CreateDeleteNodeHandler(ca.ReleaseCIDR),
	})

	enableNodeTopology = enableMultiSubnetCluster
	if enableNodeTopology {
		nodeTopologySyncer := &NodeTopologySyncer{
			nodeTopologyClient: nodeTopologyClient,
			cloud:              gceCloud,
			nodeLister:         nodeInformer.Lister(),
		}
		nodetopologyQueue := NewTaskQueue("nodetopologyTaskQueue", "nodetopologyCRD", nodeTopologyWorkers, nodeTopologyKeyFun, nodeTopologySyncer.sync)
		ca.nodeTopologyQueue = nodetopologyQueue

		nodeInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: nodeutil.CreateAddNodeHandler(func(node *v1.Node) error {
				ca.nodeTopologyQueue.Enqueue(node)
				return nil
			}),
			UpdateFunc: nodeutil.CreateUpdateNodeHandler(ca.updateUniqueNode),
			DeleteFunc: nodeutil.CreateDeleteNodeHandler(func(node *v1.Node) error {
				nodetopologyQueue.Enqueue(node)
				return nil
			}),
		})
	}

	nwInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(originalObj interface{}) {
			nw, isNetwork := originalObj.(*networkv1.Network)
			if !isNetwork {
				klog.Errorf("Received unexpected object: %v", originalObj)
				return
			}
			if !meta.IsStatusConditionTrue(nw.Status.Conditions, string(networkv1.NetworkConditionStatusReady)) {
				// ignore non-Ready Networks
				klog.V(5).Infof("Ignoring non-Ready Network (%s) create event", nw.Name)
				return
			}
			klog.V(0).Infof("Received Network (%s) create event", nw.Name)
			ca.requeueNodesForMultiNetwork(nil)
		},
		UpdateFunc: func(origOldObj, origNewObj interface{}) {
			oldNet := origOldObj.(*networkv1.Network)
			newNet := origNewObj.(*networkv1.Network)
			readyCond := string(networkv1.NetworkConditionStatusReady)
			newStatus := meta.IsStatusConditionTrue(newNet.Status.Conditions, readyCond)
			if meta.IsStatusConditionTrue(oldNet.Status.Conditions, readyCond) != newStatus {
				klog.V(0).Infof("Received Network (%s) update event", newNet.Name)
				var target *networkv1.Network
				if !newStatus {
					target = newNet
				}
				ca.requeueNodesForMultiNetwork(target)
				return
			}
			if ca.usesNNCCapacity() && newStatus && !ca.isDefaultNetwork(newNet.Name) && networkSpecAffectsMultiNetwork(oldNet, newNet) {
				klog.V(2).Infof("Received Network (%s) spec update affecting capacity/interfaces", newNet.Name)
				ca.requeueNodesForMultiNetwork(nil)
			}
		},
		DeleteFunc: func(originalObj interface{}) {
			network, ok := originalObj.(*networkv1.Network)
			if !ok {
				tombstone, ok := originalObj.(cache.DeletedFinalStateUnknown)
				if !ok {
					utilruntime.HandleError(fmt.Errorf("couldn't get object from tombstone %#v", originalObj))
					return
				}
				network, ok = tombstone.Obj.(*networkv1.Network)
				if !ok {
					utilruntime.HandleError(fmt.Errorf("tombstone contained object that is not a Network %#v", originalObj))
					return
				}
			}
			klog.V(0).Infof("Received Network (%s) delete event", network.Name)
			ca.requeueNodesForMultiNetwork(network)
		},
	})

	if ca.usesNNCCapacity() && gnpInformer != nil {
		gnpInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj interface{}) { ca.enqueueNodesForGNP(obj) },
			UpdateFunc: func(origOldObj, origNewObj interface{}) {
				oldGNP, oldOK := origOldObj.(*networkv1.GKENetworkParamSet)
				newGNP, newOK := origNewObj.(*networkv1.GKENetworkParamSet)
				if oldOK && newOK && reflect.DeepEqual(oldGNP.Spec, newGNP.Spec) {
					return
				}
				ca.enqueueNodesForGNP(newGNP)
			},
			DeleteFunc: func(obj interface{}) { ca.enqueueNodesForGNP(obj) },
		})
	}

	// register Cloud CIDR Allocator metrics
	registerCloudCidrAllocatorMetrics()

	klog.V(0).Infof("Using cloud CIDR allocator (provider: %v)", cloud.ProviderName())
	return ca, nil
}

func (ca *cloudCIDRAllocator) updateUniqueNode(oldNode, newNode *v1.Node) error {
	_, oldNodeLabel := getNodeSubnetLabel(oldNode)
	_, newNodeLabel := getNodeSubnetLabel(newNode)
	if oldNodeLabel != newNodeLabel {
		ca.nodeTopologyQueue.Enqueue(newNode)
	} else {
		klog.InfoS("Node subnet label does not change, skip enqueue item, label key: cloud.google.com/gke-node-pool-subnet", "node", newNode.GetName(), "oldlabel", oldNodeLabel, "newlabel", newNodeLabel)
	}
	return nil
}

func (ca *cloudCIDRAllocator) Run(stopCh <-chan struct{}) {
	defer utilruntime.HandleCrash()

	ctx, cancelFn := context.WithCancel(context.Background())
	defer cancelFn()
	defer ca.queue.ShutDown()
	if ca.capacityQueue != nil {
		defer ca.capacityQueue.ShutDown()
	}
	klog.Infof("Starting cloud CIDR allocator")
	defer klog.Infof("Shutting down cloud CIDR allocator")

	syncFuncs := []cache.InformerSynced{ca.nodesSynced}
	if ca.enableMultiNetworking {
		syncFuncs = append(syncFuncs, ca.networksSynced, ca.gnpsSynced)
	}

	if !cache.WaitForNamedCacheSync("cidrallocator", stopCh, syncFuncs...) {
		return
	}

	for i := 0; i < cidrUpdateWorkers; i++ {
		go wait.UntilWithContext(ctx, ca.runWorker, time.Second)
	}
	if ca.usesNNCCapacity() && ca.capacityQueue != nil {
		if ca.cidrStore != nil {
			ca.cidrStore.RegisterListener(ca.enqueueCapacity)
		}
		for i := 0; i < cidrUpdateWorkers; i++ {
			go wait.UntilWithContext(ctx, ca.runCapacityWorker, time.Second)
		}
		ca.enqueueAllNodesCapacity()
	}

	if enableNodeTopology {
		if ca.nodeTopologyQueue != nil {
			defer ca.nodeTopologyQueue.Shutdown()
			ca.nodeTopologyQueue.Run()
		}
		go func() {
			time.Sleep(nodeTopologyReconcileInterval)
			wait.Until(
				func() {
					if ca.nodeTopologyQueue != nil {
						// nodeTopologyReconcileFakeNode triggers reconciliation. Node_topology_syncer
						// will not find the fake node in nodeInformer cache, forcing a full reconciliation
						// of the nodeTopology custom resource.
						ca.nodeTopologyQueue.Enqueue(nodeTopologyReconcileFakeNode)
					}
				},
				nodeTopologyReconcileInterval, stopCh)
		}()
	}

	<-stopCh
}

func (ca *cloudCIDRAllocator) AllocateOrOccupyCIDR(node *v1.Node) error {
	klog.V(4).Infof("Putting node %s into the work queue", node.Name)
	ca.queue.Add(node.Name)
	return nil
}

// enqueueCapacity queues nodeName for asynchronous multi-network .IP capacity
// reconciliation without triggering GCE API calls.
func (ca *cloudCIDRAllocator) enqueueCapacity(nodeName string) {
	if ca.capacityQueue != nil {
		ca.capacityQueue.Add(nodeName)
	}
}

// usesNNCCapacity reports whether `NodeNetworkConfig`-driven multi-network
// `.IP` capacity reconciliation is active. Requiring `enableMultiNetworking`
// prevents single-network Adaptive Cluster IPAM clusters from starting capacity
// workers or watching multi-network CRDs.
func (ca *cloudCIDRAllocator) usesNNCCapacity() bool {
	return ca.enableMultiNetworking && ca.populateNodeNetworkConfig
}

// enqueueNodesForGNP requeues nodes only when `obj` is a `GKENetworkParamSet`
// referenced by at least one `Ready` non-default `Network`.
func (ca *cloudCIDRAllocator) enqueueNodesForGNP(obj interface{}) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	gnp, ok := obj.(*networkv1.GKENetworkParamSet)
	if !ok || gnp == nil {
		return
	}
	if !ca.isGNPReferencedByReadyAdditionalNetwork(gnp.Name) {
		return
	}
	ca.requeueNodesForMultiNetwork(nil)
}

func (ca *cloudCIDRAllocator) isGNPReferencedByReadyAdditionalNetwork(gnpName string) bool {
	networks, err := ca.networksLister.List(labels.Everything())
	if err != nil {
		klog.Warningf("Failed to list networks for GKENetworkParamSet %q event, requeueing nodes: %v", gnpName, err)
		return true
	}
	for _, nw := range networks {
		if ca.isDefaultNetwork(nw.Name) {
			continue
		}
		if !meta.IsStatusConditionTrue(nw.Status.Conditions, string(networkv1.NetworkConditionStatusReady)) {
			continue
		}
		ref := nw.Spec.ParametersRef
		if ref != nil && ref.Name == gnpName {
			return true
		}
	}
	return false
}

// requeueNodesForMultiNetwork re-enqueues affected nodes onto ca.queue for GCE
// annotation/interface reconciliation and, when usesNNCCapacity holds,
// enqueues all nodes onto ca.capacityQueue to refresh .IP capacity.
func (ca *cloudCIDRAllocator) requeueNodesForMultiNetwork(network *networkv1.Network) {
	if err := ca.NetworkToNodes(network); err != nil {
		utilruntime.HandleError(fmt.Errorf("error while adding Nodes to queue: %v", err))
	}
	if ca.usesNNCCapacity() {
		ca.enqueueAllNodesCapacity()
	}
}

func (ca *cloudCIDRAllocator) runCapacityWorker(ctx context.Context) {
	for ca.processNextCapacityItem(ctx) {
	}
}

func (ca *cloudCIDRAllocator) processNextCapacityItem(_ context.Context) bool {
	key, quit := ca.capacityQueue.Get()
	if quit {
		return false
	}
	defer ca.capacityQueue.Done(key)

	nodeName, ok := key.(string)
	if !ok {
		return true
	}
	if err := ca.syncNodeIPCapacity(nodeName); err != nil {
		if ca.capacityQueue.NumRequeues(key) < updateMaxRetries {
			klog.Warningf("Error syncing multi-network IP capacity for node %q, retrying: %v", nodeName, err)
			ca.capacityQueue.AddRateLimited(key)
			return true
		}
		klog.Errorf("Dropping capacity sync for node %q after max retries: %v", nodeName, err)
		ca.capacityQueue.Forget(key)
		utilruntime.HandleError(err)
		return true
	}
	ca.capacityQueue.Forget(key)
	return true
}

func (ca *cloudCIDRAllocator) runWorker(ctx context.Context) {
	for ca.processNextItem(ctx) {
	}
}

func (ca *cloudCIDRAllocator) processNextItem(ctx context.Context) bool {
	key, quit := ca.queue.Get()
	if quit {
		return false
	}

	defer ca.queue.Done(key)

	klog.V(3).Infof("Processing %s", key)
	//TODO: properly enable and pass ctx to updateCIDRAllocation
	err := ca.updateCIDRAllocation(key.(string))
	ca.handleErr(err, key)
	return true
}

// handleErr checks if an error happened and makes sure we will retry later.
func (ca *cloudCIDRAllocator) handleErr(err error, key interface{}) {
	if err == nil {
		// Forget about the #AddRateLimited history of the key on every successful synchronization.
		// This ensures that future processing of updates for this key is not delayed because of
		// an outdated error history.
		ca.queue.Forget(key)
		klog.V(3).Infof("Updated CIDR for %q", key)
		if nodeName, ok := key.(string); ok {
			dynamicpodip.GetStatusTrigger().EnqueueNode(nodeName)
		}
		return
	}
	klog.Errorf("Error updating CIDR for %q: %v", key, err)

	// This controller retries updateMaxRetries times if something goes wrong. After that, it stops trying.
	if ca.queue.NumRequeues(key) < updateMaxRetries {
		klog.Warningf("Error while updating Node object, retrying %q: %v", key, err)

		// Re-enqueue the key rate limited. Based on the rate limiter on the
		// queue and the re-enqueue history, the key will be processed later again.
		ca.queue.AddRateLimited(key)
		return
	}

	ca.queue.Forget(key)
	// Report to an external entity that, even after several retries, we could not successfully process this key
	utilruntime.HandleError(err)
	klog.Errorf("Exceeded retry count for %q, dropping from queue", key)
	controllermetrics.WorkqueueDroppedObjects.WithLabelValues(workqueueName).Inc()

}

// updateCIDRAllocation assigns CIDR to Node and sends an update to the API server.
// Operate on the `node` object if any changes have to be done to it in the API.
func (ca *cloudCIDRAllocator) updateCIDRAllocation(nodeName string) error {
	oldNode, err := ca.nodeLister.Get(nodeName)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil // node no longer available, skip processing
		}
		klog.ErrorS(err, "Failed while getting the node for updating Node.Spec.PodCIDR", "nodeName", nodeName)
		return err
	}
	node := oldNode.DeepCopy()

	if node.Spec.ProviderID == "" {
		return fmt.Errorf("node %s doesn't have providerID", nodeName)
	}
	instance, err := ca.cloud.InstanceByProviderID(node.Spec.ProviderID)
	if err != nil {
		nodeutil.RecordNodeStatusChange(ca.recorder, node, "CIDRNotAvailable")
		return fmt.Errorf("failed to get instance from provider: %v", err)
	}

	cidrStrings := make([]string, 0)

	// No Pod CIDRs can be allocated to a node, if there are no network interfaces;
	// or if there is one network interface, but it has neither an IP alias nor an IPv6 address.
	if len(instance.NetworkInterfaces) == 0 ||
		(len(instance.NetworkInterfaces) == 1 &&
			len(instance.NetworkInterfaces[0].AliasIpRanges) == 0 &&
			ca.cloud.GetIPV6Address(instance.NetworkInterfaces[0]) == nil) {

		nodeutil.RecordNodeStatusChange(ca.recorder, node, "CIDRNotAvailable")
		return fmt.Errorf("failed to allocate cidr: Node %v has no ranges from which CIDRs can be allocated", node.Name)
	}

	// Sets the v1.NodeNetworkUnavailable condition to False.
	ca.setNetworkCondition(node)

	// Retrieve the default network interface of the node.
	// According to https://cloud.google.com/compute/docs/reference/rest/v1/instances/get
	// "The default interface value is nic0" for the NIC name.
	var defaultNetworkInterface *compute.NetworkInterface
	for _, nic := range instance.NetworkInterfaces {
		if nic.Name == "nic0" {
			defaultNetworkInterface = nic
			break
		}
	}
	if defaultNetworkInterface == nil {
		klog.V(5).Infof("cannot find nic0 in node %v, pick the first NIC as default NIC", node.Name)
		defaultNetworkInterface = instance.NetworkInterfaces[0]
	}

	// For multi-NIC nodes with "multi-networking" disabled, IPAM only executes the normal
	// logic on the default network interface and ignores any additional network interfaces.
	if !ca.enableMultiNetworking {
		ipv4CIDR := ""
		if len(defaultNetworkInterface.AliasIpRanges) > 0 {
			ipv4CIDR = defaultNetworkInterface.AliasIpRanges[0].IpCidrRange
		}

		ipv6CIDR := ""
		if addr := ca.cloud.GetIPV6Address(defaultNetworkInterface); addr != nil {
			ipv6CIDR = addr.String()
		}

		switch {
		case ca.stackType == stackIPv4 && ipv4CIDR != "":
			cidrStrings = []string{ipv4CIDR}
		case ca.stackType == stackIPv4IPv6 && ipv4CIDR != "" && ipv6CIDR != "":
			cidrStrings = []string{ipv4CIDR, ipv6CIDR}
		case ca.stackType == stackIPv6IPv4 && ipv4CIDR != "" && ipv6CIDR != "":
			cidrStrings = []string{ipv6CIDR, ipv4CIDR}
		case ca.stackType == stackIPv6 && ipv6CIDR != "":
			cidrStrings = []string{ipv6CIDR}
		default:
			return fmt.Errorf("failed to allocate cidr: Node %v has no ranges from which CIDRs can be allocated for the cluster stack family %s", node.Name, ca.stackType)
		}
	} else {
		// multi-networking enabled clusters
		hasNodeLabels, defaultSubnet, defaultPodRange := getNodeDefaultLabels(node)
		// if there's no node label get the cidrStrings with the old way by comparing the default Network and GNP
		cidrStrings, err = ca.performMultiNetworkCIDRAllocation(node, instance.NetworkInterfaces, hasNodeLabels)
		if err != nil {
			nodeutil.RecordNodeStatusChange(ca.recorder, node, "AnnotationsNotAvailable")
			return fmt.Errorf("failed to perform node annotations for multi-networking: %v", err)
		}
		if hasNodeLabels {
			cidrStrings = ca.extractDefaultNwCIDRs(instance.NetworkInterfaces, defaultSubnet, defaultPodRange)
		}
	}

	// update Node.Spec.PodCIDR(s)
	if err = ca.updateNodePodCIDRWithCidrStrings(oldNode, node, cidrStrings); err != nil {
		return err
	}

	annotationsChanged := !reflect.DeepEqual(node.Annotations, oldNode.Annotations)
	capacityChanged := !ca.usesNNCCapacity() && !reflect.DeepEqual(node.Status.Capacity, oldNode.Status.Capacity)
	if annotationsChanged || capacityChanged {
		// retain old north interfaces annotation
		var oldNorthInterfacesAnnotation networkv1.NorthInterfacesAnnotation
		if ann, exists := oldNode.Annotations[networkv1.NorthInterfacesAnnotationKey]; exists {
			oldNorthInterfacesAnnotation, err = networkv1.ParseNorthInterfacesAnnotation(ann)
			if err != nil {
				klog.ErrorS(err, "Failed to parse north interfaces annotation for multi-networking", "nodeName", oldNode.Name)
			}
		}

		if ca.usesNNCCapacity() {
			err = utilnode.PatchNodeMultiNetworkAnnotations(ca.client, node)
		} else {
			err = utilnode.PatchNodeMultiNetwork(ca.client, node)
		}
		if err != nil {
			nodeutil.RecordNodeStatusChange(ca.recorder, node, "CIDRAssignmentFailed")
			klog.ErrorS(err, "Failed to update the node annotations and capacity for multi-networking", "nodeName", node.Name)
			return err
		}

		// calculate updates to multinetwork node count metric based on new north interfaces annotation
		if ann, exists := node.Annotations[networkv1.NorthInterfacesAnnotationKey]; exists {
			newNorthInterfacesAnnotation, err := networkv1.ParseNorthInterfacesAnnotation(ann)
			if err != nil {
				klog.ErrorS(err, "Failed to parse north interfaces annotation for multi-networking", "nodeName", node.Name)
			}

			for _, ni := range oldNorthInterfacesAnnotation {
				multiNetworkNodes.WithLabelValues(ni.Network).Dec()
			}
			for _, ni := range newNorthInterfacesAnnotation {
				multiNetworkNodes.WithLabelValues(ni.Network).Inc()
			}
		}
	}

	return err
}

// updateNodePodCIDRWithCidrStrings update the Node object with Spec.PodCIDR(s),
// returns error if cidrStrings is not valid or fails to update the Node object
func (ca *cloudCIDRAllocator) updateNodePodCIDRWithCidrStrings(oldNode *v1.Node, node *v1.Node, cidrStrings []string) error {
	if len(cidrStrings) == 0 {
		nodeutil.RecordNodeStatusChange(ca.recorder, node, "CIDRNotAvailable")
		return fmt.Errorf("failed to allocate cidr: Node %v has no CIDRs", node.Name)
	}
	// Can have at most 2 ips (one for v4 and one for v6)
	if len(cidrStrings) > 2 {
		klog.InfoS("Got more than 2 ips, truncating to 2", "cidrStrings", cidrStrings)
		cidrStrings = cidrStrings[:2]
	}

	cidrs, err := netutils.ParseCIDRs(cidrStrings)
	if err != nil {
		return fmt.Errorf("failed to parse strings %v as CIDRs: %v", cidrStrings, err)
	}
	if len(cidrs) > 1 {
		if dualStack, _ := netutils.IsDualStackCIDRs(cidrs); !dualStack {
			return fmt.Errorf("err: IPs are not dual stack, CIDRS: %v", cidrStrings)
		}
	}
	node.Spec.PodCIDR = cidrStrings[0]
	node.Spec.PodCIDRs = cidrStrings

	return ca.updateNodeCIDR(node, oldNode)
}

func (ca *cloudCIDRAllocator) setNetworkCondition(node *v1.Node) {
	cond := v1.NodeCondition{
		Type:               v1.NodeNetworkUnavailable,
		Status:             v1.ConditionFalse,
		Reason:             "RouteCreated",
		Message:            "NodeController create implicit route",
		LastTransitionTime: metav1.Now(),
	}
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == v1.NodeNetworkUnavailable {
			// we do not update Times so that we do not trigger unnecessary updates
			node.Status.Conditions[i].Status = cond.Status
			node.Status.Conditions[i].Reason = cond.Reason
			node.Status.Conditions[i].Message = cond.Message
			return
		}
	}
	// NodeNetworkUnavailable condition not found, lets add it
	node.Status.Conditions = append(node.Status.Conditions, cond)
}

func (ca *cloudCIDRAllocator) updateNodeCIDR(node, oldNode *v1.Node) error {
	var err error

	// update Spec.podCIDR
	if !reflect.DeepEqual(node.Spec, oldNode.Spec) {
		err = utilnode.PatchNodeCIDRs(ca.client, types.NodeName(node.Name), node.Spec.PodCIDRs)
		if err != nil {
			nodeutil.RecordNodeStatusChange(ca.recorder, node, "CIDRAssignmentFailed")
			klog.ErrorS(err, "Failed to update the node PodCIDR after multiple attempts", "nodeName", node.Name, "cidrStrings", node.Spec.PodCIDRs)
			return err
		}
		klog.InfoS("Set the node PodCIDRs", "nodeName", node.Name, "cidrStrings", node.Spec.PodCIDRs)
	}

	// Update Conditions
	if !reflect.DeepEqual(node.Status.Conditions, oldNode.Status.Conditions) {
		_, cond := v1nodeutil.GetNodeCondition(&node.Status, v1.NodeNetworkUnavailable)
		if cond == nil {
			// this should not happen
			return fmt.Errorf("unable to find %s condition in node %s", v1.NodeNetworkUnavailable, node.Name)
		}
		err = utilnode.SetNodeCondition(ca.client, types.NodeName(node.Name), *cond)
		if err != nil {
			klog.ErrorS(err, "Error setting route status for the node", "nodeName", node.Name)
		}
	}
	return err
}

func (ca *cloudCIDRAllocator) ReleaseCIDR(node *v1.Node) error {
	klog.V(2).Infof("Node %v PodCIDR (%v) will be released by external cloud provider (not managed by controller)",
		node.Name, node.Spec.PodCIDR)
	return nil
}

// isIP4 returns true if `ipnet` is not nil and holds a non-nil IPv4 IP address, false otherwise.
func isIP4(ipnet *net.IPNet) bool {
	if ipnet == nil || ipnet.IP == nil {
		return false
	}
	return ipnet.IP.To4() != nil
}

// isIP6 returns true if `ipnet` is not nil and holds a non-nil IPv6 IP address not representable as an IPv4 address, false otherwise.
func isIP6(ipnet *net.IPNet) bool {
	if ipnet == nil || ipnet.IP == nil {
		return false
	}
	return ipnet.IP.To4() == nil && ipnet.IP.To16() != nil
}

// filterMultiNetworkAnnotations filters a node annotation with all multi-network annotations that is watched/updated by CCM
func filterMultiNetworkAnnotations(annotations map[string]string) map[string]string {
	if annotations == nil {
		return nil
	}
	filtered := map[string]string{}
	if val, ok := annotations[networkv1.NodeNetworkAnnotationKey]; ok {
		filtered[networkv1.NodeNetworkAnnotationKey] = val
	}
	if val, ok := annotations[networkv1.MultiNetworkAnnotationKey]; ok {
		filtered[networkv1.MultiNetworkAnnotationKey] = val
	}
	if val, ok := annotations[networkv1.NorthInterfacesAnnotationKey]; ok {
		filtered[networkv1.NorthInterfacesAnnotationKey] = val
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

// filterMultiNetworkCapacity filters a node capacity with all multi-network IP resources
func filterMultiNetworkCapacity(capacity v1.ResourceList) v1.ResourceList {
	if capacity == nil {
		return nil
	}
	filtered := v1.ResourceList{}
	for k, v := range capacity {
		if utilnode.IsMultiNetworkIPResource(k) {
			filtered[k] = v.DeepCopy()
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func nodeMultiNetworkChanged(oldNode *v1.Node, newNode *v1.Node) bool {
	return nodeMultiNetworkChangedForAllocator(oldNode, newNode, false)
}

// nodeMultiNetworkChangedForAllocator reports whether Node updates require GCE
// multi-network reconciliation on ca.queue. Under populateNodeNetworkConfig,
// *.IP capacity changes are excluded because capacityQueue owns capacity and
// otherwise its own patches would loop back into GCE instance fetches.
func nodeMultiNetworkChangedForAllocator(oldNode, newNode *v1.Node, populateNodeNetworkConfig bool) bool {
	if !reflect.DeepEqual(filterMultiNetworkAnnotations(oldNode.GetAnnotations()), filterMultiNetworkAnnotations(newNode.GetAnnotations())) {
		return true
	}
	if utilnode.HasDPv2UnifiedCNIToken(oldNode, utilnode.DPv2UnifiedCNIMNIPv6Token) != utilnode.HasDPv2UnifiedCNIToken(newNode, utilnode.DPv2UnifiedCNIMNIPv6Token) {
		return true
	}
	if !populateNodeNetworkConfig && !reflect.DeepEqual(filterMultiNetworkCapacity(oldNode.Status.Capacity), filterMultiNetworkCapacity(newNode.Status.Capacity)) {
		return true
	}
	return false
}

// nodeNeedsCapacitySync reports whether a Node update changed inputs consumed by
// syncNodeIPCapacity: north-interfaces membership, node Pods capacity (used for
// External IPAM networks), the mn-ipv6 unified CNI label token, or drifted *.IP
// capacity values.
func nodeNeedsCapacitySync(oldNode, newNode *v1.Node) bool {
	if oldNode.GetAnnotations()[networkv1.NorthInterfacesAnnotationKey] != newNode.GetAnnotations()[networkv1.NorthInterfacesAnnotationKey] {
		return true
	}
	if utilnode.HasDPv2UnifiedCNIToken(oldNode, utilnode.DPv2UnifiedCNIMNIPv6Token) != utilnode.HasDPv2UnifiedCNIToken(newNode, utilnode.DPv2UnifiedCNIMNIPv6Token) {
		return true
	}
	if !oldNode.Status.Capacity.Pods().Equal(*newNode.Status.Capacity.Pods()) {
		return true
	}
	return !reflect.DeepEqual(filterMultiNetworkCapacity(oldNode.Status.Capacity), filterMultiNetworkCapacity(newNode.Status.Capacity))
}

// networkSpecAffectsMultiNetwork reports whether mutable fields on Network.Spec
// that drive interface matching or capacity (type, stackType, IPAM modes, DHCP,
// or parametersRef) changed between oldNet and newNet.
func networkSpecAffectsMultiNetwork(oldNet, newNet *networkv1.Network) bool {
	return oldNet.Spec.Type != newNet.Spec.Type ||
		oldNet.Spec.StackType != newNet.Spec.StackType ||
		!reflect.DeepEqual(oldNet.Spec.IPAMMode, newNet.Spec.IPAMMode) ||
		!reflect.DeepEqual(oldNet.Spec.IPAMMode6, newNet.Spec.IPAMMode6) ||
		!reflect.DeepEqual(oldNet.Spec.ExternalDHCP4, newNet.Spec.ExternalDHCP4) ||
		!reflect.DeepEqual(oldNet.Spec.ParametersRef, newNet.Spec.ParametersRef)
}

// isDefaultNetwork checks if the network name corresponds to the default network for this allocator.
// Under GKE Multi-Tenancy, the condition ca.defaultNetworkName != "" is a perfect proxy
// for identifying whether the controller is executing within a tenant context.
func (ca *cloudCIDRAllocator) isDefaultNetwork(name string) bool {
	if ca.defaultNetworkName != "" {
		return name == ca.defaultNetworkName
	}
	return networkv1.IsDefaultNetwork(name)
}
