/*
Copyright 2015 The Kubernetes Authors.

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

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	coreinformers "k8s.io/client-go/informers/core/v1"
	clientset "k8s.io/client-go/kubernetes"
	v1lister "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

// Labels definitions.
const (
	// NodePoolPodRangeLabelPrefix is the prefix for the default Pod range
	// name for the node and it can be different with cluster Pod range
	NodePoolPodRangeLabelPrefix = "cloud.google.com/gke-np-default-pod-range"
	// DefaultSubnetLabelPrefix is the prefix for the default subnet name for the node
	DefaultSubnetLabelPrefix = "cloud.google.com/gke-np-default-subnet"
	// NodePoolSubnetLabelPrefix is the prefix for the subnet name for this node
	NodePoolSubnetLabelPrefix = "cloud.google.com/gke-node-pool-subnet"
	// GKEUnmanagedNodeLabelKey is the label key used to identify nodes that should be ignored by GKE controllers.
	GKEUnmanagedNodeLabelKey = "components.gke.io/gke-unmanaged-node"
	// GKEUnmanagedNodeLabelValue is the label value used to identify nodes that should be ignored by GKE controllers.
	GKEUnmanagedNodeLabelValue = "true"
	// DPv2UnifiedCNILabelKey is the node label whose underscore-delimited value
	// lists enabled Dataplane V2 unified CNI feature tokens on the node.
	DPv2UnifiedCNILabelKey = "cloud.google.com/gke-dpv2-unified-cni"
	// DPv2UnifiedCNIMNIPv6Token indicates that the node's datapath supports
	// multi-network IPv6 and dual-stack pod connectivity (including IPv6Address
	// in north-interfaces and IPv6/dual-stack *.IP capacity).
	DPv2UnifiedCNIMNIPv6Token = "mn-ipv6"
)

// GKEFilteringNodeInformer wraps a NodeInformer to filter out unmanaged nodes from the lister.
type GKEFilteringNodeInformer struct {
	coreinformers.NodeInformer
}

// Lister returns a GKEFilteringNodeLister.
func (i *GKEFilteringNodeInformer) Lister() v1lister.NodeLister {
	return &GKEFilteringNodeLister{i.NodeInformer.Lister()}
}

// Informer returns the wrapped Informer.
func (i *GKEFilteringNodeInformer) Informer() cache.SharedIndexInformer {
	return &GKEFilteringSharedIndexInformer{i.NodeInformer.Informer()}
}

// GKEFilteringSharedIndexInformer wraps a SharedIndexInformer to filter out unmanaged nodes from the event stream.
type GKEFilteringSharedIndexInformer struct {
	cache.SharedIndexInformer
}

// AddEventHandler adds an event handler to the shared informer with filtering.
func (f *GKEFilteringSharedIndexInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return f.SharedIndexInformer.AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: func(obj interface{}) bool {
			node, ok := obj.(*v1.Node)
			return ok && !IsUnmanagedNode(node)
		},
		Handler: handler,
	})
}

// AddEventHandlerWithResyncPeriod adds an event handler to the shared informer with a custom resync period and filtering.
func (f *GKEFilteringSharedIndexInformer) AddEventHandlerWithResyncPeriod(handler cache.ResourceEventHandler, resyncPeriod time.Duration) (cache.ResourceEventHandlerRegistration, error) {
	return f.SharedIndexInformer.AddEventHandlerWithResyncPeriod(cache.FilteringResourceEventHandler{
		FilterFunc: func(obj interface{}) bool {
			node, ok := obj.(*v1.Node)
			return ok && !IsUnmanagedNode(node)
		},
		Handler: handler,
	}, resyncPeriod)
}

// IsUnmanagedNode returns true if the node has the unmanaged label.
func IsUnmanagedNode(node *v1.Node) bool {
	if node == nil {
		return false
	}
	val, ok := node.Labels[GKEUnmanagedNodeLabelKey]
	return ok && val == GKEUnmanagedNodeLabelValue
}

// GKEFilteringNodeLister wraps a NodeLister to filter out nodes with the unmanaged label.
type GKEFilteringNodeLister struct {
	v1lister.NodeLister
}

// List lists all Nodes in the indexer, filtering out unmanaged nodes.
func (l *GKEFilteringNodeLister) List(selector labels.Selector) (ret []*v1.Node, err error) {
	nodes, err := l.NodeLister.List(selector)
	if err != nil {
		return nil, err
	}
	var filtered []*v1.Node
	for _, n := range nodes {
		if IsUnmanagedNode(n) {
			continue
		}
		filtered = append(filtered, n)
	}
	return filtered, nil
}

// Get retrieves a Node by name from the indexer, returning a ErrNodeUnmanaged error if the node is unmanaged.
func (l *GKEFilteringNodeLister) Get(name string) (*v1.Node, error) {
	node, err := l.NodeLister.Get(name)
	if err != nil {
		return nil, err
	}
	if IsUnmanagedNode(node) {
		return nil, &ErrNodeUnmanagedByGKE{Name: name}
	}
	return node, nil
}

// ErrNodeUnmanagedByGKE is returned when a node is found but marked as unmanaged.
type ErrNodeUnmanagedByGKE struct {
	Name string
}

func (e *ErrNodeUnmanagedByGKE) Error() string {
	return fmt.Sprintf("node %q is unmanaged by GKE", e.Name)
}

// Status allows this error to be recognized by apierrors.IsNotFound()
// so that standard controllers ignore it instead of retrying forever.
func (e *ErrNodeUnmanagedByGKE) Status() metav1.Status {
	return metav1.Status{
		Reason:  metav1.StatusReasonNotFound,
		Message: e.Error(),
	}
}

// IsUnmanagedNodeError checks if an error is an ErrNodeUnmanaged.
func IsUnmanagedNodeError(err error) bool {
	if err == nil {
		return false
	}
	_, ok := err.(*ErrNodeUnmanagedByGKE)
	return ok
}

type nodeForConditionPatch struct {
	Status nodeStatusForPatch `json:"status"`
}

type nodeStatusForPatch struct {
	Conditions []v1.NodeCondition `json:"conditions"`
}

// SetNodeCondition updates specific node condition with patch operation.
func SetNodeCondition(c clientset.Interface, node types.NodeName, condition v1.NodeCondition) error {
	generatePatch := func(condition v1.NodeCondition) ([]byte, error) {
		patch := nodeForConditionPatch{
			Status: nodeStatusForPatch{
				Conditions: []v1.NodeCondition{
					condition,
				},
			},
		}
		patchBytes, err := json.Marshal(&patch)
		if err != nil {
			return nil, err
		}
		return patchBytes, nil
	}
	condition.LastHeartbeatTime = metav1.NewTime(time.Now())
	patch, err := generatePatch(condition)
	if err != nil {
		return nil
	}
	_, err = c.CoreV1().Nodes().PatchStatus(context.TODO(), string(node), patch)
	return err
}

type nodeForCIDRMergePatch struct {
	Spec nodeSpecForMergePatch `json:"spec"`
}

type nodeSpecForMergePatch struct {
	PodCIDR  string   `json:"podCIDR"`
	PodCIDRs []string `json:"podCIDRs,omitempty"`
}

// PatchNodeCIDRs patches the specified node.CIDR=cidrs[0] and node.CIDRs to the given value.
func PatchNodeCIDRs(c clientset.Interface, node types.NodeName, cidrs []string) error {
	// set the pod cidrs list and set the old pod cidr field
	patch := nodeForCIDRMergePatch{
		Spec: nodeSpecForMergePatch{
			PodCIDR:  cidrs[0],
			PodCIDRs: cidrs,
		},
	}

	patchBytes, err := json.Marshal(&patch)
	if err != nil {
		return fmt.Errorf("failed to json.Marshal CIDR: %v", err)
	}
	klog.V(4).Infof("cidrs patch bytes are:%s", string(patchBytes))
	if _, err := c.CoreV1().Nodes().Patch(context.TODO(), string(node), types.StrategicMergePatchType, patchBytes, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("failed to patch node CIDR: %v", err)
	}
	return nil
}

// IsMultiNetworkIPResource reports whether name is a per-network extended IP
// resource key managed for multi-networking (networking.gke.io.networks/<net>.IP).
func IsMultiNetworkIPResource(name v1.ResourceName) bool {
	s := name.String()
	return strings.HasPrefix(s, networkv1.NetworkResourceKeyPrefix) && strings.HasSuffix(s, ".IP")
}

// HasDPv2UnifiedCNIToken reports whether node carries token in the
// underscore-delimited cloud.google.com/gke-dpv2-unified-cni label value.
// Used to gate multi-network IPv6 features on node dataplane readiness.
func HasDPv2UnifiedCNIToken(node *v1.Node, token string) bool {
	if node == nil || token == "" {
		return false
	}
	val := node.Labels[DPv2UnifiedCNILabelKey]
	if val == "" {
		return false
	}
	for _, entry := range strings.Split(val, "_") {
		if entry == token {
			return true
		}
	}
	return false
}

// PatchNodeMultiNetworkAnnotations patches only the Node's multi-network
// annotations (north-interfaces and networks).
func PatchNodeMultiNetworkAnnotations(c clientset.Interface, node *v1.Node) error {
	annotation := make(map[string]string)
	if val, ok := node.Annotations[networkv1.NorthInterfacesAnnotationKey]; ok {
		annotation[networkv1.NorthInterfacesAnnotationKey] = val
	}
	if val, ok := node.Annotations[networkv1.MultiNetworkAnnotationKey]; ok {
		annotation[networkv1.MultiNetworkAnnotationKey] = val
	}
	if len(annotation) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 10*time.Minute)
	defer cancel()

	raw, err := json.Marshal(annotation)
	if err != nil {
		return fmt.Errorf("failed to build patch bytes for multi-networking: %w", err)
	}
	if _, err := c.CoreV1().Nodes().Patch(ctx, node.Name, types.StrategicMergePatchType, []byte(fmt.Sprintf(`{"metadata":{"annotations":%s}}`, raw)), metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("unable to apply patch for multi-network annotation: %v", err)
	}
	klog.V(4).Infof("Patched multi-network annotation of node %q to %s", node.Name, raw)
	return nil
}

// PatchNodeMultiNetworkIPCapacity patches only the networking.gke.io.networks/*.IP
// extended resource keys in node.status.capacity via StrategicMergePatch, leaving all
// other capacity keys (e.g. cpu, memory, pods, device resources) untouched.
func PatchNodeMultiNetworkIPCapacity(c clientset.Interface, nodeName string, oldCapacity, newCapacity v1.ResourceList) error {
	capacityPatch := make(map[string]*resource.Quantity)
	for k, oldQty := range oldCapacity {
		if !IsMultiNetworkIPResource(k) {
			continue
		}
		desiredQty, exists := newCapacity[k]
		if !exists {
			// nil serializes to JSON null, removing only this key in StrategicMergePatch.
			capacityPatch[k.String()] = nil
		} else if !oldQty.Equal(desiredQty) {
			q := desiredQty.DeepCopy()
			capacityPatch[k.String()] = &q
		}
	}
	for k, desiredQty := range newCapacity {
		if !IsMultiNetworkIPResource(k) {
			continue
		}
		if _, exists := oldCapacity[k]; !exists {
			q := desiredQty.DeepCopy()
			capacityPatch[k.String()] = &q
		}
	}
	if len(capacityPatch) == 0 {
		return nil
	}

	patchBytes, err := json.Marshal(map[string]any{
		"status": map[string]any{
			"capacity": capacityPatch,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to build capacity patch bytes for multi-networking: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 10*time.Minute)
	defer cancel()

	if _, err = c.CoreV1().Nodes().Patch(ctx, nodeName, types.StrategicMergePatchType, patchBytes, metav1.PatchOptions{}, "status"); err != nil {
		return fmt.Errorf("failed to patch IP capacity for node %q: %w", nodeName, err)
	}
	klog.V(4).Infof("Patched IP capacity of node %q to %s", nodeName, patchBytes)
	return nil
}

// PatchNodeMultiNetwork patches the Node's annotations and capacity for MN.
func PatchNodeMultiNetwork(c clientset.Interface, node *v1.Node) error {
	if err := PatchNodeMultiNetworkAnnotations(c, node); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.TODO(), 10*time.Minute)
	defer cancel()

	// Prepare patch bytes for the node update.
	patchBytes, err := json.Marshal([]interface{}{
		map[string]interface{}{
			"op":    "add",
			"path":  "/status/capacity",
			"value": node.Status.Capacity,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to build patch bytes for multi-networking: %w", err)
	}
	// Since dynamic network addition/deletion is a use case to be supported, we aspire to build these annotations and IP capacities every time from scratch.
	// Hence, we are using a JSON patch merge strategy instead of strategic merge strategy on the node during update.
	if _, err = c.CoreV1().Nodes().Patch(ctx, node.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{}, "status"); err != nil {
		return fmt.Errorf("failed to patch node for multi-networking: %w", err)
	}
	klog.V(4).Infof("Patched capacity of node %q to %s", node.Name, patchBytes)
	return nil
}
