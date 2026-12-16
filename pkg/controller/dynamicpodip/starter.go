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
	"sync"
	"time"

	networkclientset "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned"
	networkinformers "github.com/GoogleCloudPlatform/gke-networking-api/client/network/informers/externalversions"
	nncclientset "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/clientset/versioned"
	nncinformers "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/informers/externalversions"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	gce "k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/controller-manager/controller"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
)

var (
	globalStatusTriggerMu sync.RWMutex
	globalStatusTrigger   StatusTrigger = &NoopStatusTrigger{}
)

// GetStatusTrigger returns the active StatusTrigger (or NoopStatusTrigger if not initialized).
func GetStatusTrigger() StatusTrigger {
	globalStatusTriggerMu.RLock()
	defer globalStatusTriggerMu.RUnlock()
	return globalStatusTrigger
}

// SetStatusTrigger sets the active StatusTrigger.
func SetStatusTrigger(st StatusTrigger) {
	globalStatusTriggerMu.Lock()
	defer globalStatusTriggerMu.Unlock()
	if st == nil {
		globalStatusTrigger = &NoopStatusTrigger{}
	} else {
		globalStatusTrigger = st
	}
}

// Options holds activation flags for the NodeNetworkConfig controllers.
type Options struct {
	// PopulateNodeNetworkConfig activates the "read" side (NodeNetworkConfigStatusController).
	PopulateNodeNetworkConfig bool
	// EnableDynamicPodIPController activates the "write" side (NodeNetworkConfigSpecController).
	// Enabling this implicitly forces PopulateNodeNetworkConfig to true.
	EnableDynamicPodIPController bool
	// MultiSecondaryRanges provides secondary range names with optional
	// subnetwork qualification and lifecycle statuses (e.g.
	// "[subnetwork/]range1=ACTIVE,range2=DRAINING"). When provided, Container
	// API discovery and periodic background refresh are bypassed.
	MultiSecondaryRanges []string
	// ClusterName is the name of the Kubernetes cluster (used to query
	// Container API for candidate secondary ranges).
	ClusterName string
	// PodIPBackend selects the Pod IP allocation backend ("alias-ranges" or
	// "ane"). Defaults to BackendTypeAliasRanges when empty.
	PodIPBackend BackendType
	// NetworkClient enables multi-network support: when set, Network and
	// GKENetworkParamSet are watched to resolve additional networks. When nil,
	// no informers for those CRDs are created and only the default network on
	// nic0 is managed.
	NetworkClient networkclientset.Interface
	// PublishedCIDRStore, when non-nil, overrides the default store created by
	// NodeNetworkConfigStatusController so callers (such as nodeipam) can share
	// the same in-process store via dependency injection.
	PublishedCIDRStore *PublishedPodCIDRStore
}

// StartControllers initializes and starts the status and/or spec controllers
// based on the provided options. Returns the status trigger interface (which
// can be passed to Node IPAM or other callers), whether any controller was
// started, and any error.
func StartControllers(
	ctx context.Context,
	opts Options,
	kubeClient kubernetes.Interface,
	nncClient nncclientset.Interface,
	nodeInformer coreinformers.NodeInformer,
	gceCloud *gce.Cloud,
) (StatusTrigger, controller.Interface, bool, error) {
	// --enable-dynamic-pod-ip-controller implies --populate-node-network-config=true
	if opts.EnableDynamicPodIPController {
		opts.PopulateNodeNetworkConfig = true
	}

	if !opts.EnableDynamicPodIPController && opts.PodIPBackend != "" {
		return GetStatusTrigger(), nil, false, fmt.Errorf("dynamic-pod-ip-backend %q requires --enable-dynamic-pod-ip-controller to be true", opts.PodIPBackend)
	}

	if !opts.PopulateNodeNetworkConfig && !opts.EnableDynamicPodIPController {
		klog.Info("Neither --populate-node-network-config nor --enable-dynamic-pod-ip-controller is set; dynamic pod IP controllers will not be started")
		return GetStatusTrigger(), nil, false, nil
	}

	backend, err := newPodIPBackend(opts, gceCloud)
	if err != nil {
		return GetStatusTrigger(), nil, false, err
	}

	nncInformerFactory := nncinformers.NewSharedInformerFactory(nncClient, 0)
	nncInformer := nncInformerFactory.Networking().V1().NodeNetworkConfigs()

	var networkInformerFactory networkinformers.SharedInformerFactory
	var networkResolver *NetworkResolver
	// Declared ahead of the resolver so that its onChange function can refer
	// to the controllers before they exist. `EnqueueAllNodes` is `nil`-safe, and
	// the informers that drive `onChange` are not started until after the
	// controllers have been assigned below.
	var statusCtrl *NodeNetworkConfigStatusController
	var specCtrl *NodeNetworkConfigSpecController
	if opts.NetworkClient != nil {
		networkInformerFactory = networkinformers.NewSharedInformerFactory(opts.NetworkClient, 0)
		networkResolver = NewNetworkResolver(
			networkInformerFactory.Networking().V1().Networks(),
			networkInformerFactory.Networking().V1().GKENetworkParamSets(),
			func() {
				statusCtrl.EnqueueAllNodes()
				specCtrl.EnqueueAllNodes()
			},
		)
	}

	loader := func(ctx context.Context, providerID string) ([]*networkInterface, error) {
		return backend.GetNetworkInterfaces(ctx, providerID)
	}

	gceCache := NewGCECache(loader, 10*time.Second, clock.RealClock{})

	var statusTrigger StatusTrigger = &NoopStatusTrigger{}

	if opts.PopulateNodeNetworkConfig {
		klog.Info("Initializing NodeNetworkConfig Status Controller")
		statusCtrl = NewStatusController(
			kubeClient,
			nncClient,
			nncInformer.Lister(),
			nodeInformer,
			gceCloud,
			gceCache,
			clock.RealClock{},
			networkResolver,
			// With the spec controller on, Metis is present and needs a
			// `NodeNetworkConfig` on every node.
			opts.EnableDynamicPodIPController,
			opts.PublishedCIDRStore,
		)
		statusTrigger = statusCtrl
		SetStatusTrigger(statusTrigger)
	}

	if opts.EnableDynamicPodIPController {
		klog.Info("Initializing NodeNetworkConfig Spec Controller")
		var rangeProvider CandidateRangeProvider
		if len(ParseSecondaryRangeConfigs(opts.MultiSecondaryRanges)) > 0 {
			// Mode 1: Static configuration via --multi-secondary-ranges flag.
			// Used when ranges and their lifecycle statuses are explicitly
			// configured by GKE Cluster Server or OSS users. Container API
			// dynamic discovery and periodic background refresh are bypassed.
			klog.Infof("Using configured multi secondary ranges: %v", opts.MultiSecondaryRanges)
			defaultSubnet := ""
			if gceCloud != nil {
				defaultSubnet = gceCloud.SubnetworkURL()
			}
			rangeProvider = NewStaticRangeProviderWithDefaultSubnet(opts.MultiSecondaryRanges, defaultSubnet)
		} else {
			// Mode 2: Dynamic discovery via GKE Container API refresher.
			// Used as a stop-gap when --multi-secondary-ranges is omitted.
			// Periodically queries the Container API for candidate secondary
			// ranges and listens for on-demand cache invalidation triggers.
			klog.Info("Initializing dynamic candidate pod secondary range refresher")
			refresher := NewPodRangeRefresher(gceCloud, opts.ClusterName, DefaultPodRangeRefreshInterval, clock.RealClock{})
			go refresher.Run(ctx.Done())
			rangeProvider = refresher
		}

		specCtrl = NewSpecController(
			kubeClient,
			nncClient,
			nncInformer,
			nodeInformer,
			gceCloud,
			gceCache,
			statusTrigger,
			rangeProvider,
			backend,
			networkResolver,
		)
		go specCtrl.Run(DefaultSpecControllerWorkers, ctx.Done())
	}

	if statusCtrl != nil {
		go statusCtrl.Run(DefaultStatusControllerWorkers, ctx.Done())
	}

	go nncInformerFactory.Start(ctx.Done())
	if networkInformerFactory != nil {
		go networkInformerFactory.Start(ctx.Done())
	}

	return statusTrigger, statusCtrl, true, nil
}

// StartDynamicPodIPController is a backwards-compatible helper that starts
// both controllers with --enable-dynamic-pod-ip-controller=true.
func StartDynamicPodIPController(
	ctx context.Context,
	kubeClient kubernetes.Interface,
	nncClient nncclientset.Interface,
	nodeInformer coreinformers.NodeInformer,
	gceCloud *gce.Cloud,
) (controller.Interface, bool, error) {
	_, ctrl, started, err := StartControllers(
		ctx,
		Options{
			EnableDynamicPodIPController: true,
		},
		kubeClient,
		nncClient,
		nodeInformer,
		gceCloud,
	)
	return ctrl, started, err
}
