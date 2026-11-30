package ipam

import (
	"fmt"
	"net"
	"strings"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	compute "google.golang.org/api/compute/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	utilnode "k8s.io/cloud-provider-gcp/pkg/util/node"
	"k8s.io/klog/v2"
	netutils "k8s.io/utils/net"
)

// performMultiNetworkCIDRAllocation receives the existing Node object and its
// GCE interfaces, and is updated with the corresponding annotations for
// MultiNetwork and NorthInterfaces and the capacity for the additional networks.
// It also returns calculated cidrs for default Network if there're no node labels.
//
// NorthInterfacesAnnotationKey is modified on Network Ready condition changes.
// MultiNetworkAnnotationKey is modified on Node's NodeNetworkAnnotationKey changes.
//
// Each north-interfaces entry carries the interface's primary IPv4 address and,
// if the interface has one, its IPv6 address (see northInterfaceFor).
func (ca *cloudCIDRAllocator) performMultiNetworkCIDRAllocation(node *v1.Node, interfaces []*compute.NetworkInterface, hasNodeLabels bool) (defaultNwCIDRs []string, err error) {
	northInterfaces := networkv1.NorthInterfacesAnnotation{}
	additionalNodeNetworks := networkv1.MultiNetworkAnnotation{}

	k8sNetworksList, err := ca.networksLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("node=%s error fetching networks: %v", node.Name, err)
	}

	// get networks from Node's network-status annotation
	upStatusNetworks, err := getUpNetworks(node)
	if err != nil {
		return nil, err
	}

	// networks is list of networks that are Ready
	networks := make([]*networkv1.Network, 0)
	// filter networks based only on Ready condition
	// we do not filter Networks with DeletionTimestamp set, because we
	// count on the Network "delete event" for cleanup
	for _, network := range k8sNetworksList {
		if meta.IsStatusConditionTrue(network.Status.Conditions, string(networkv1.NetworkConditionStatusReady)) || ca.isDefaultNetwork(network.Name) {
			networks = append(networks, network)
		}
	}

	processedNetworks := make(map[string]struct{})
	// Fetch the GKENetworkParams for every k8s-network object.
	// Match the fetched GKENetworkParams object with the interfaces on the node
	// to build the per-network north-interface and node-network annotations useful for IPAM.
	for _, inf := range interfaces {
		rangeNameAliasIPMap := map[string]*compute.AliasIpRange{}
		for _, ipRange := range inf.AliasIpRanges {
			// If this interface is a PSC interface (has a network attachment),
			// map attachment name to the first encountered alias range.
			if inf.NetworkAttachment != "" {
				// We always use the first alias range, if there are multiple.
				// With GKE, there will always be exactly one alias range.
				if _, exists := rangeNameAliasIPMap[inf.NetworkAttachment]; !exists {
					rangeNameAliasIPMap[inf.NetworkAttachment] = ipRange
				}
			} else {
				// Non-network attachment interfaces have named alias ranges.
				rangeNameAliasIPMap[ipRange.SubnetworkRangeName] = ipRange
			}
		}
		for _, network := range networks {
			if _, ok := processedNetworks[network.Name]; ok {
				// skip networks that are already matched with an interface
				continue
			}
			if network.Spec.ParametersRef == nil {
				continue
			}

			klog.V(4).InfoS("allotting pod CIDRs", "nodeName", node.Name, "networkName", network.Name, "networkInterface", inf.Name)
			gnp, err := ca.gnpLister.Get(network.Spec.ParametersRef.Name)
			if err != nil {
				return nil, err
			}

			// Network object must match GNP on network attachment OR on
			// (VPC + subnet). Otherwise, proceed to next network.
			matchVPC := resourceName(inf.Network) == resourceName(gnp.Spec.VPC)
			matchSubnet := resourceName(inf.Subnetwork) == resourceName(gnp.Spec.VPCSubnet)
			// Don't match empty network attachment names.
			matchNetworkAttachment := inf.NetworkAttachment != "" && resourceName(inf.NetworkAttachment) == resourceName(gnp.Spec.NetworkAttachment)
			match := matchNetworkAttachment || (matchVPC && matchSubnet)
			if !match {
				continue
			}
			if ca.populateNodeNetworkConfig && !ca.isDefaultNetwork(network.Name) && !ca.interfaceMatchesNetworkStack(network, inf) {
				continue
			}
			klog.V(2).InfoS("interface matched, proceeding to find a pod range", "nodeName", node.Name, "networkInterface", inf.Name)

			if network.Spec.Type == networkv1.DeviceNetworkType {
				processedNetworks[network.Name] = struct{}{}
				northInterfaces = ca.appendNorthInterface(northInterfaces, node, network, inf)
				if inf.NetworkIP != "" {
					if _, ok := upStatusNetworks[network.Name]; ok {
						additionalNodeNetworks = append(additionalNodeNetworks, networkv1.NodeNetwork{Name: network.Name, Scope: "host-local", Cidrs: []string{inf.NetworkIP + "/32"}})
					} else {
						klog.V(2).Infof("skipping network %s on node %s in networking.gke.io/networks annotation due to missing network-status", network.Name, node.Name)
					}
				}
				continue
			}

			var podRangeNames []string
			if gnp.Spec.PodIPv4Ranges != nil {
				podRangeNames = gnp.Spec.PodIPv4Ranges.RangeNames
			}
			// GNP with NetworkAttachment set will not have PodIPv4Ranges.
			// Instead, the attachment name is the key for rangeNameAliasIPMap.
			netAttachment := gnp.Spec.NetworkAttachment
			if netAttachment != "" {
				podRangeNames = []string{inf.NetworkAttachment}
			}

			// Each secondary range in a subnet corresponds to a pod-network. AliasIPRanges list on a node interface consists of IP ranges that belong to multiple secondary ranges (pod-networks).
			// Match the secondary range names of interface and GKENetworkParams and set the right IpCidrRange for current network.
			for _, podRangeName := range podRangeNames {
				ipRange, ok := rangeNameAliasIPMap[podRangeName]
				if !ok {
					continue
				}
				klog.V(2).InfoS("found an allocatable alias range for the interface on network", "nodeName", node.Name, "networkName", network.Name, "rangeName", podRangeName, "aliasRange", ipRange.IpCidrRange)
				processedNetworks[network.Name] = struct{}{}
				// for defaultNwCIDRs, if there're no NodeLabels keep this,
				// otherwise get the CIDR with labels
				if ca.isDefaultNetwork(network.Name) && !hasNodeLabels {
					klog.V(2).Infof("Default network %s found for node %s with CIDR %s", network.Name, node.Name, ipRange.IpCidrRange)
					defaultNwCIDRs = append(defaultNwCIDRs, ipRange.IpCidrRange)
				}
				if !ca.isDefaultNetwork(network.Name) {
					northInterfaces = ca.appendNorthInterface(northInterfaces, node, network, inf)
					if _, ok := upStatusNetworks[network.Name]; ok {
						additionalNodeNetworks = append(additionalNodeNetworks, networkv1.NodeNetwork{Name: network.Name, Scope: "host-local", Cidrs: []string{ipRange.IpCidrRange}})
					} else {
						klog.V(2).Infof("skipping network %s on node %s in networking.gke.io/networks annotation due to missing network-status", network.Name, node.Name)
					}
				}
				break
			}
			// IPv6-only L3 additional network: the GNP has no secondary ranges and
			// the interface has no IPv4 address, so the alias-range loop above
			// never matched. Publish the interface in north-interfaces so that
			// consumers such as the L4 LB controller can find the node's address
			// on this network. The network's Pod range is intentionally not
			// published in the networks annotation: for IPv6 multi-networking
			// that is owned by the NodeNetworkConfig status controller.
			if _, ok := processedNetworks[network.Name]; !ok && !ca.isDefaultNetwork(network.Name) {
				if ca.populateNodeNetworkConfig {
					extV4, _ := externalIPAMModes(network)
					stack := effectiveNetworkStackType(network)
					if stack == networkv1.IPv6StackType || extV4 {
						klog.V(2).InfoS("emitting north-interface without alias IPv4 range", "nodeName", node.Name, "networkName", network.Name, "stackType", stack, "externalIPv4", extV4)
						processedNetworks[network.Name] = struct{}{}
						northInterfaces = ca.appendNorthInterface(northInterfaces, node, network, inf)
					}
				} else if len(podRangeNames) == 0 && inf.NetworkIP == "" {
					if ipv6Addr := ca.cloud.InterfaceIPv6Address(inf); ipv6Addr != "" {
						klog.V(2).InfoS("found an IPv6-only interface on network", "nodeName", node.Name, "networkName", network.Name, "ipv6Address", ipv6Addr)
						processedNetworks[network.Name] = struct{}{}
						northInterfaces = ca.appendNorthInterface(northInterfaces, node, network, inf)
					}
				}
			}
			if ca.isDefaultNetwork(network.Name) && !hasNodeLabels {
				ipv6Addr := ca.cloud.GetIPV6Address(inf)
				if ipv6Addr != nil {
					defaultNwCIDRs = append(defaultNwCIDRs, ipv6Addr.String())
					processedNetworks[network.Name] = struct{}{}
				}
			}
		}
	}
	if err = ca.updateAnnotations(node, northInterfaces, additionalNodeNetworks); err != nil {
		return nil, err
	}
	return defaultNwCIDRs, nil
}

// getNodeDefaultLabels returns true if the node has labels for subnet and Pod range
func getNodeDefaultLabels(node *v1.Node) (bool, string, string) {
	defaultSubnet, foundSubnet := node.Labels[utilnode.DefaultSubnetLabelPrefix]
	defaultPodRange, foundRange := node.Labels[utilnode.NodePoolPodRangeLabelPrefix]
	if !foundSubnet || defaultSubnet == "" || !foundRange || defaultPodRange == "" {
		return false, "", ""
	}
	return true, defaultSubnet, defaultPodRange
}

// extractDefaultNwCIDRs returns the Pod CIDRs for default Network.
// Different subnet can have the same secondary range name, here uses the subnet and range name
// to find the matching CIDR(s)
func (ca *cloudCIDRAllocator) extractDefaultNwCIDRs(interfaces []*compute.NetworkInterface, defaultSubnet, defaultPodRange string) (defaultNwCIDRs []string) {
out:
	for _, inf := range interfaces {
		// extra the subnetwork name from the URL
		parts := strings.Split(inf.Subnetwork, "/subnetworks/")
		if len(parts) < 2 || parts[1] != defaultSubnet {
			continue
		}
		for _, ipRange := range inf.AliasIpRanges {
			if ipRange.SubnetworkRangeName != defaultPodRange {
				continue
			}
			defaultNwCIDRs = append(defaultNwCIDRs, ipRange.IpCidrRange)
			ipv6Addr := ca.cloud.GetIPV6Address(inf)
			if ipv6Addr != nil {
				defaultNwCIDRs = append(defaultNwCIDRs, ipv6Addr.String())
			}
			break out
		}
	}
	return defaultNwCIDRs
}

// northInterfaceFor builds the north-interfaces annotation entry for a Network
// matched to a GCE interface on the node. IpAddress is the interface's primary
// internal IPv4 address and IPv6Address is the interface's IPv6 address; each
// is populated only if the interface has one, and an empty value is omitted
// from the serialized annotation.
//
// IPv6Address is deliberately not gated on the cluster's stack type
// (ca.stackType). That value describes the default network's service range;
// an additional network's stack type follows its own subnet, so an IPv4
// cluster can legitimately have an IPv6 or dual-stack NIC. The interface is
// the sole authority on which addresses it has, as in nodeAddressesFromInstance.
//
// IPv6Address is gated on the node carrying the mn-ipv6 token in its
// cloud.google.com/gke-dpv2-unified-cni label, preventing older node dataplane
// components from seeing unexpected IPv6 addresses.
func (ca *cloudCIDRAllocator) northInterfaceFor(node *v1.Node, network *networkv1.Network, inf *compute.NetworkInterface) networkv1.NorthInterface {
	var ipv6Address string
	if utilnode.HasDPv2UnifiedCNIToken(node, utilnode.DPv2UnifiedCNIMNIPv6Token) {
		ipv6Address = ca.cloud.InterfaceIPv6Address(inf)
	}
	return networkv1.NorthInterface{
		Network:     network.Name,
		IpAddress:   inf.NetworkIP,
		IPv6Address: ipv6Address,
	}
}

// appendNorthInterface appends northInterfaceFor(node, network, inf) only when
// the resulting entry carries at least one IP address. Without this guard, an
// IPv6-only interface on a node without the mn-ipv6 token would emit an empty
// NorthInterface entry.
func (ca *cloudCIDRAllocator) appendNorthInterface(out []networkv1.NorthInterface, node *v1.Node, network *networkv1.Network, inf *compute.NetworkInterface) []networkv1.NorthInterface {
	ni := ca.northInterfaceFor(node, network, inf)
	if ni.IpAddress == "" && ni.IPv6Address == "" {
		return out
	}
	return append(out, ni)
}

func (ca *cloudCIDRAllocator) updateAnnotations(node *v1.Node, northInterfaces networkv1.NorthInterfacesAnnotation, additionalNodeNetworks networkv1.MultiNetworkAnnotation) error {
	northInterfaceAnn, err := networkv1.MarshalNorthInterfacesAnnotation(northInterfaces)
	if err != nil {
		klog.ErrorS(err, "Failed to marshal the north interfaces annotation for multi-networking", "nodeName", node.Name)
		return err
	}
	additionalNodeNwAnn, err := networkv1.MarshalAnnotation(additionalNodeNetworks)
	if err != nil {
		klog.ErrorS(err, "Failed to marshal the additional node networks annotation for multi-networking", "nodeName", node.Name)
		return err
	}
	if node.Annotations == nil {
		node.Annotations = make(map[string]string)
	}
	node.Annotations[networkv1.NorthInterfacesAnnotationKey] = northInterfaceAnn
	if !ca.populateNodeNetworkConfig {
		capacity, err := allocateIPCapacity(node, additionalNodeNetworks)
		if err != nil {
			return err
		}
		node.Status.Capacity = capacity
	}
	node.Annotations[networkv1.MultiNetworkAnnotationKey] = additionalNodeNwAnn
	return nil
}

// allocateIPCapacity updates the extended IP resource capacity for every non-default network on the node.
func allocateIPCapacity(node *v1.Node, nodeNetworks networkv1.MultiNetworkAnnotation) (v1.ResourceList, error) {
	resourceList := node.Status.Capacity
	if resourceList == nil {
		resourceList = make(v1.ResourceList)
	}
	// Rebuild the IP capacity for all the networks on the node by deleting the existing IP capacities first.
	for name := range resourceList {
		if utilnode.IsMultiNetworkIPResource(name) {
			delete(resourceList, name)
		}
	}
	for _, nw := range nodeNetworks {
		ipCount, err := getNodeCapacity(nw)
		if err != nil {
			return nil, err
		}
		resourceList[v1.ResourceName(networkv1.NetworkResourceKeyPrefix+nw.Name+".IP")] = *resource.NewQuantity(ipCount, resource.DecimalSI)
	}
	return resourceList, nil
}

func resourceName(name string) string {
	parts := strings.Split(name, "/")
	return parts[len(parts)-1]
}

// overprovisionedCapacity returns the schedulable multi-network IP count from
// raw address count: 1 -> 1 (single-IP ANE or host-local), >1 -> raw >> 1.
func overprovisionedCapacity(raw int64) int64 {
	if raw <= 0 {
		return 0
	}
	if raw == 1 {
		return 1
	}
	return raw >> 1
}

func getNodeCapacity(nw networkv1.NodeNetwork) (int64, error) {
	if len(nw.Cidrs) < 1 {
		return -1, fmt.Errorf("network %s is missing CIDRs", nw.Name)
	}
	_, ipNet, err := net.ParseCIDR(nw.Cidrs[0])
	if err != nil {
		return -1, err
	}
	return overprovisionedCapacity(netutils.RangeSize(ipNet)), nil
}

func getUpNetworks(node *v1.Node) (map[string]struct{}, error) {
	m := make(map[string]struct{})
	if node.Annotations == nil {
		return m, nil
	}
	ann, ok := node.Annotations[networkv1.NodeNetworkAnnotationKey]
	if !ok {
		return m, nil
	}
	nodeNws, err := networkv1.ParseNodeNetworkAnnotation(ann)
	if err != nil {
		return nil, fmt.Errorf("invalid format for multi-network annotation: %v", err)
	}
	for _, n := range nodeNws {
		m[n.Name] = struct{}{}
	}
	return m, nil
}

func (ca *cloudCIDRAllocator) NetworkToNodes(network *networkv1.Network) error {
	k8sNodesList, err := ca.nodeLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("error fetching nodes: %v", err)
	}
	// Need to reschedule all Nodes, since we do not know which one holds the
	// new Network.
	for _, node := range k8sNodesList {
		if network != nil {
			// filter out nodes that are not part of network
			if node.Annotations == nil {
				// skip node w/o any annotation, not possible for it to have any MN
				continue
			}
			northIntfAnn, ok := node.Annotations[networkv1.NorthInterfacesAnnotationKey]
			if !ok {
				// skip node w/o "north-interfaces" annotation, no MN
				continue
			}
			northIntf, err := networkv1.ParseNorthInterfacesAnnotation(northIntfAnn)
			// if err!=nil means there is some format issue with the annotation, lets
			// re-generate it for that node
			if err == nil {
				found := false
				for _, ele := range northIntf {
					if ele.Network == network.Name {
						found = true
						break
					}
				}
				if !found {
					// node is not part of this network
					continue
				}
			}
		}
		_ = ca.AllocateOrOccupyCIDR(node)
	}
	return nil
}

func (ca *cloudCIDRAllocator) enqueueAllNodesCapacity() {
	if ca.capacityQueue == nil {
		return
	}
	nodes, err := ca.nodeLister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Failed to list nodes for multi-network capacity reconciliation")
		return
	}
	for _, node := range nodes {
		ca.enqueueCapacity(node.Name)
	}
}

// syncNodeIPCapacity recomputes and patches only networking.gke.io.networks/*.IP
// extended resources on nodeName without calling the GCE API.
func (ca *cloudCIDRAllocator) syncNodeIPCapacity(nodeName string) error {
	node, err := ca.nodeLister.Get(nodeName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	networks, err := ca.networksLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list networks for node %q capacity sync: %w", nodeName, err)
	}

	var (
		publishedByNet map[string][]string
		synced         bool
	)
	if ca.cidrStore != nil {
		publishedByNet, synced = ca.cidrStore.Get(nodeName)
	}
	northNetworks, err := parseNorthNetworkSet(node)
	if err != nil {
		return err
	}
	podsCap := node.Status.Capacity.Pods().Value()
	supportsMNIPv6 := utilnode.HasDPv2UnifiedCNIToken(node, utilnode.DPv2UnifiedCNIMNIPv6Token)

	desiredIPCapacity := make(v1.ResourceList)
	for _, nw := range networks {
		if ca.isDefaultNetwork(nw.Name) {
			continue
		}
		if !meta.IsStatusConditionTrue(nw.Status.Conditions, string(networkv1.NetworkConditionStatusReady)) {
			continue
		}

		stack := effectiveNetworkStackType(nw)
		// Gate IPv6 and dual-stack .IP capacity on the node's mn-ipv6 token so
		// unupgraded nodes cannot schedule pods expecting multi-network IPv6.
		if !supportsMNIPv6 && (stack == networkv1.IPv6StackType || stack == networkv1.DualStackType) {
			continue
		}

		resKey := v1.ResourceName(networkv1.NetworkResourceKeyPrefix + nw.Name + ".IP")
		_, attached := northNetworks[nw.Name]

		if ca.isDeviceNetwork(nw) {
			if attached {
				desiredIPCapacity[resKey] = *resource.NewQuantity(1, resource.DecimalSI)
			}
			continue
		}
		if nw.Spec.Type != networkv1.L3NetworkType {
			continue
		}

		extV4, extV6 := externalIPAMModes(nw)
		needsInternal := ((stack == networkv1.IPv4StackType || stack == networkv1.DualStackType) && !extV4) ||
			((stack == networkv1.IPv6StackType || stack == networkv1.DualStackType) && !extV6)
		if needsInternal && !synced {
			// Preserve existing *.IP keys across controller restarts until the status
			// controller completes its initial GCE sync for this node.
			if existingQty, ok := node.Status.Capacity[resKey]; ok {
				desiredIPCapacity[resKey] = existingQty.DeepCopy()
			}
			continue
		}

		ipCap := computeL3NetworkCapacity(nw, publishedByNet[nw.Name], attached, podsCap)
		if ipCap > 0 {
			desiredIPCapacity[resKey] = *resource.NewQuantity(ipCap, resource.DecimalSI)
		}
	}

	return utilnode.PatchNodeMultiNetworkIPCapacity(ca.client, node.Name, node.Status.Capacity, desiredIPCapacity)
}

// isDeviceNetwork reports whether network is a Device-mode network either by
// Network.Spec.Type or by GKENetworkParamSet.Spec.DeviceMode.
func (ca *cloudCIDRAllocator) isDeviceNetwork(network *networkv1.Network) bool {
	if network.Spec.Type == networkv1.DeviceNetworkType {
		return true
	}
	if network.Spec.ParametersRef == nil {
		return false
	}
	gnp, err := ca.gnpLister.Get(network.Spec.ParametersRef.Name)
	return err == nil && gnp != nil && gnp.Spec.DeviceMode != ""
}

// interfaceMatchesNetworkStack enforces strict equality between inf's effective
// GCE IP stack (derived from NetworkIP/AliasIpRanges and IPv6 addresses) and
// network's effective StackType for additional multi-network attachments.
func (ca *cloudCIDRAllocator) interfaceMatchesNetworkStack(network *networkv1.Network, inf *compute.NetworkInterface) bool {
	if inf == nil {
		return false
	}
	hasIPv4 := inf.NetworkIP != "" || len(inf.AliasIpRanges) > 0
	hasIPv6 := ca.cloud.InterfaceIPv6Address(inf) != ""
	var nicStack networkv1.StackType
	switch {
	case hasIPv4 && hasIPv6:
		nicStack = networkv1.DualStackType
	case hasIPv4:
		nicStack = networkv1.IPv4StackType
	case hasIPv6:
		nicStack = networkv1.IPv6StackType
	default:
		return false
	}
	return nicStack == effectiveNetworkStackType(network)
}

// effectiveNetworkStackType returns network's StackType, defaulting empty to ipv4.
func effectiveNetworkStackType(network *networkv1.Network) networkv1.StackType {
	if network == nil || network.Spec.StackType == "" {
		return networkv1.IPv4StackType
	}
	return network.Spec.StackType
}

// externalIPAMModes reports whether network uses external IPAM for IPv4
// (IPAMMode=External or ExternalDHCP4=true) and for IPv6 (IPAMMode6=External).
func externalIPAMModes(network *networkv1.Network) (extV4, extV6 bool) {
	if network == nil {
		return false, false
	}
	extV4 = (network.Spec.IPAMMode != nil && *network.Spec.IPAMMode == networkv1.ExternalMode) ||
		(network.Spec.ExternalDHCP4 != nil && *network.Spec.ExternalDHCP4)
	extV6 = network.Spec.IPAMMode6 != nil && *network.Spec.IPAMMode6 == networkv1.ExternalMode
	return extV4, extV6
}

// parseNorthNetworkSet returns the set of Network names present in node's
// `north-interfaces` annotation, or an error if the annotation cannot be parsed.
func parseNorthNetworkSet(node *v1.Node) (map[string]struct{}, error) {
	set := make(map[string]struct{})
	if node == nil || node.Annotations == nil {
		return set, nil
	}
	ann, ok := node.Annotations[networkv1.NorthInterfacesAnnotationKey]
	if !ok {
		return set, nil
	}
	northIfaces, err := networkv1.ParseNorthInterfacesAnnotation(ann)
	if err != nil {
		return nil, fmt.Errorf("failed to parse north-interfaces annotation on node %q: %w", node.Name, err)
	}
	for _, ni := range northIfaces {
		set[ni.Network] = struct{}{}
	}
	return set, nil
}

// computeL3NetworkCapacity computes the schedulable IP capacity for an L3
// network on one node. Internal IP families use half-overprovisioned address
// counts from cidrs (via overprovisionedCapacity); External IPAM families use
// podsCap when the node carries the network in north-interfaces (and 0
// otherwise). Dual-stack networks take min(v4Cap, v6Cap).
func computeL3NetworkCapacity(network *networkv1.Network, cidrs []string, attached bool, podsCap int64) int64 {
	var rawV4, rawV6 int64
	for _, cidrStr := range cidrs {
		_, ipNet, err := net.ParseCIDR(cidrStr)
		if err != nil {
			klog.Warningf("Skipping unparseable CIDR %q for network %q: %v", cidrStr, network.Name, err)
			continue
		}
		if isIP6(ipNet) {
			rawV6 += netutils.RangeSize(ipNet)
		} else {
			rawV4 += netutils.RangeSize(ipNet)
		}
	}

	extV4, extV6 := externalIPAMModes(network)
	v4Cap := overprovisionedCapacity(rawV4)
	if extV4 {
		if attached {
			v4Cap = podsCap
		} else {
			v4Cap = 0
		}
	}
	v6Cap := overprovisionedCapacity(rawV6)
	if extV6 {
		if attached {
			v6Cap = podsCap
		} else {
			v6Cap = 0
		}
	}

	switch effectiveNetworkStackType(network) {
	case networkv1.IPv6StackType:
		return v6Cap
	case networkv1.DualStackType:
		if v4Cap < v6Cap {
			return v4Cap
		}
		return v6Cap
	default:
		return v4Cap
	}
}
