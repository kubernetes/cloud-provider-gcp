//go:build !providerless
// +build !providerless

/*
Copyright 2017 The Kubernetes Authors.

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

package gce

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	computebeta "google.golang.org/api/compute/v0.beta"
	compute "google.golang.org/api/compute/v1"
	"k8s.io/klog/v2"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/filter"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	cloudprovider "k8s.io/cloud-provider"
	netutils "k8s.io/utils/net"
)

const (
	emptyZone                     = ""
	networkInterfaceIP            = "instance/network-interfaces/%s/ip"
	networkInterfaceIPV6          = "instance/network-interfaces/%s/ipv6s"
	networkInterfaceAccessConfigs = "instance/network-interfaces/%s/access-configs"
	networkInterfaceExternalIP    = "instance/network-interfaces/%s/access-configs/%s/external-ip"
)

func newInstancesMetricContext(request, zone string) *metricContext {
	return newGenericMetricContext("instances", request, unusedMetricLabel, zone, computeV1Version)
}

func splitNodesByZone(nodes []*v1.Node) map[string][]*v1.Node {
	zones := make(map[string][]*v1.Node)
	for _, n := range nodes {
		z := getZone(n)
		if z != emptyZone {
			zones[z] = append(zones[z], n)
		}
	}
	return zones
}

func getZone(node *v1.Node) string {
	zone, ok := node.Labels[v1.LabelTopologyZone]
	if ok {
		return zone
	}
	zone, ok = node.Labels[v1.LabelFailureDomainBetaZone]
	if ok {
		return zone
	}
	if node.Spec.ProviderID != "" {
		_, zone, _, err := splitProviderID(node.Spec.ProviderID)
		if err == nil && zone != "" {
			return zone
		}
	}
	klog.Warningf("Node without zone label or providerID, returning %q as zone. Node name: %v, node labels: %v", emptyZone, node.Name, node.Labels)
	return emptyZone
}

func makeHostURL(projectsAPIEndpoint, projectID, zone, host string) string {
	host = canonicalizeInstanceName(host)
	return projectsAPIEndpoint + strings.Join([]string{projectID, "zones", zone, "instances", host}, "/")
}

// ToInstanceReferences returns instance references by links
func (g *Cloud) ToInstanceReferences(zone string, instanceNames []string) (refs []*compute.InstanceReference) {
	for _, ins := range instanceNames {
		instanceLink := makeHostURL(g.projectsBasePath, g.projectID, zone, ins)
		refs = append(refs, &compute.InstanceReference{Instance: instanceLink})
	}
	return refs
}

// orderAddresses orders node IP addresses:
//   - In single-stack IPv6 clusters IPv6 addresses before the IPv4 addresses.
//   - In other clusters IPv4 addresses before IPv6 addresses.
func (g *Cloud) orderAddresses(addresses []v1.NodeAddress) []v1.NodeAddress {
	preferIPv6 := g.stackType == clusterStackIPV6
	sortedAddresses := make([]v1.NodeAddress, 0, len(addresses))

	// Add the IP addresses with the preferred ip family first.
	for _, address := range addresses {
		ip := net.ParseIP(address.Address)
		// Non IP addresses as hostname will get a nil ip.
		if ip == nil || netutils.IsIPv6(ip) == preferIPv6 {
			sortedAddresses = append(sortedAddresses, address)
		}
	}

	// Add the addresses that are not of the prefered ip family.
	for _, address := range addresses {
		ip := net.ParseIP(address.Address)
		// Non IP addresses as hostname will get a nil ip.
		if ip != nil && netutils.IsIPv6(ip) != preferIPv6 {
			sortedAddresses = append(sortedAddresses, address)
		}
	}

	return sortedAddresses
}

// NodeAddresses is an implementation of Instances.NodeAddresses.
func (g *Cloud) NodeAddresses(ctx context.Context, nodeName types.NodeName) ([]v1.NodeAddress, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, 1*time.Hour)
	defer cancel()

	instanceName := string(nodeName)

	if g.useMetadataServer {

		// Use metadata server if possible
		if g.isCurrentInstance(instanceName) {

			nics, err := metadata.Get("instance/network-interfaces/")
			if err != nil {
				return nil, fmt.Errorf("couldn't get network interfaces: %v", err)
			}

			nicsArr := strings.Split(nics, "/\n")
			nodeAddresses := []v1.NodeAddress{}

			for _, nic := range nicsArr {

				if nic == "" {
					continue
				}

				internalIP, err := metadata.Get(fmt.Sprintf(networkInterfaceIP, nic))
				if err != nil {
					return nil, fmt.Errorf("couldn't get internal IP: %v", err)
				}

				if internalIP == "" {
					klog.Infof("No internal IPv4 address found for node %v.", nodeName)
				} else {
					nodeAddresses = append(nodeAddresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: internalIP})
				}

				// Both internal and external IPv6 addresses are written to this array.
				// The metadata server does not expose the interface's IPv6 access type,
				// so this path cannot tell an internal IPv6 address from an external one
				// and reports whichever it finds as NodeInternalIP. This branch is only
				// reachable when the caller runs on the instance it is asking about
				// (the legacy in-tree kubelet layout); the cloud-controller-manager uses
				// the Compute API path (nodeAddressesFromInstance) instead.
				ipv6s, err := metadata.Get(fmt.Sprintf(networkInterfaceIPV6, nic))
				if err != nil || ipv6s == "" {
					klog.Infof("No internal IPV6 addresses found for node %v: %v.", nodeName, err)
				} else {
					ipv6Arr := strings.Split(ipv6s, "/\n")
					var internalIPV6 string
					for _, ip := range ipv6Arr {
						if ip == "" {
							continue
						}
						internalIPV6 = ip
						break
					}
					if internalIPV6 != "" {
						nodeAddresses = append(nodeAddresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: internalIPV6})
					} else {
						klog.Warningf("Internal IPv6 range is empty for node %v.", nodeName)
					}
				}

				acs, err := metadata.Get(fmt.Sprintf(networkInterfaceAccessConfigs, nic))
				if err != nil {
					return nil, fmt.Errorf("couldn't get access configs: %v", err)
				}

				acsArr := strings.Split(acs, "/\n")

				for _, ac := range acsArr {

					if ac == "" {
						continue
					}

					externalIP, err := metadata.Get(fmt.Sprintf(networkInterfaceExternalIP, nic, ac))
					if err != nil {
						return nil, fmt.Errorf("couldn't get external IP: %v", err)
					}

					if externalIP != "" {
						nodeAddresses = append(nodeAddresses, v1.NodeAddress{Type: v1.NodeExternalIP, Address: externalIP})
					}
				}
			}

			internalDNSFull, err := metadata.Get("instance/hostname")
			if err != nil {
				klog.Warningf("Couldn't get full internal DNS name: %v.", err)
			} else {
				nodeAddresses = append(nodeAddresses,
					v1.NodeAddress{Type: v1.NodeInternalDNS, Address: internalDNSFull},
					v1.NodeAddress{Type: v1.NodeHostName, Address: internalDNSFull},
				)
			}
			return g.orderAddresses(nodeAddresses), nil
		}
	}

	// Use GCE API
	instanceObj, err := g.getInstanceByName(instanceName)
	if err != nil {
		return nil, fmt.Errorf("couldn't get instance details: %v", err)
	}

	instance, err := g.c.Instances().Get(timeoutCtx, meta.ZonalKey(canonicalizeInstanceName(instanceObj.Name), instanceObj.Zone))
	if err != nil {
		return nil, fmt.Errorf("error while querying for instance: %v", err)
	}

	return g.nodeAddressesFromInstance(instance)
}

// NodeAddressesByProviderID will not be called from the node that is requesting this ID.
// i.e. metadata service and other local methods cannot be used here
func (g *Cloud) NodeAddressesByProviderID(ctx context.Context, providerID string) ([]v1.NodeAddress, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, 1*time.Hour)
	defer cancel()

	project, zone, name, err := splitProviderID(providerID)
	if err != nil {
		return []v1.NodeAddress{}, err
	}

	var instance *compute.Instance
	if g.projectFromNodeProviderID {
		instance, err = g.c.Instances().Get(timeoutCtx, meta.ZonalKey(canonicalizeInstanceName(name), zone), cloud.ForceProjectID(project))
	} else {
		instance, err = g.c.Instances().Get(timeoutCtx, meta.ZonalKey(canonicalizeInstanceName(name), zone))
	}

	if err != nil {
		return []v1.NodeAddress{}, fmt.Errorf("error while querying for providerID %q: %v", providerID, err)
	}

	return g.nodeAddressesFromInstance(instance)
}

// instanceByProviderID returns the cloudprovider instance of the node
// with the specified unique providerID
func (g *Cloud) instanceByProviderID(providerID string) (*gceInstance, error) {
	instance, zone, err := g.getComputeInstanceByProviderID(providerID)
	if err != nil {
		if isHTTPErrorCode(err, http.StatusNotFound) {
			return nil, cloudprovider.InstanceNotFound
		}
		return nil, err
	}
	return toGCEInstance(instance, zone), nil
}

// InstanceShutdownByProviderID returns true if the instance is in safe state to detach volumes
func (g *Cloud) InstanceShutdownByProviderID(ctx context.Context, providerID string) (bool, error) {
	return false, cloudprovider.NotImplemented
}

// InstanceShutdown returns true if the instance is in safe state to detach volumes
func (g *Cloud) InstanceShutdown(ctx context.Context, node *v1.Node) (bool, error) {
	return false, cloudprovider.NotImplemented
}

func (g *Cloud) nodeAddressesFromInstance(instance *compute.Instance) ([]v1.NodeAddress, error) {
	if len(instance.NetworkInterfaces) < 1 {
		return nil, fmt.Errorf("could not find network interfaces for instanceID %d", instance.Id)
	}
	nodeAddresses := []v1.NodeAddress{}
	for _, nic := range instance.NetworkInterfaces {
		if nic.NetworkIP != "" {
			nodeAddresses = append(nodeAddresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: nic.NetworkIP})
		}
		for _, config := range nic.AccessConfigs {
			nodeAddresses = append(nodeAddresses, v1.NodeAddress{Type: v1.NodeExternalIP, Address: config.NatIP})
		}
		// The IPv6 address configured on the interface (internal, or external
		// when the interface has no internal IPv6) is always reported as
		// NodeInternalIP: it is assigned directly to the NIC and is the address
		// nodes use to reach each other, and every node is expected to have at
		// least one NodeInternalIP.
		ipv6Addr := getIPV6AddressFromInterface(nic)
		if ipv6Addr != "" {
			nodeAddresses = append(nodeAddresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipv6Addr})
		}
		// An external IPv6 address is additionally reported as NodeExternalIP so
		// that consumers looking for an externally reachable address find it.
		// The same address may therefore appear under both types; the Kubernetes
		// API only forbids duplicate (type, address) pairs.
		if g.reportExternalIPv6NodeAddress {
			for _, ac := range nic.Ipv6AccessConfigs {
				if ac.ExternalIpv6 != "" {
					nodeAddresses = append(nodeAddresses, v1.NodeAddress{Type: v1.NodeExternalIP, Address: ac.ExternalIpv6})
				}
			}
		}
	}

	return g.orderAddresses(nodeAddresses), nil
}

func getIPV6AddressFromInterface(nic *compute.NetworkInterface) string {
	ipv6Addr := nic.Ipv6Address
	if ipv6Addr == "" && nic.Ipv6AccessType == "EXTERNAL" {
		for _, r := range nic.Ipv6AccessConfigs {
			ipv6Addr = r.ExternalIpv6
		}
	}
	return ipv6Addr
}

// InstanceTypeByProviderID returns the cloudprovider instance type of the node
// with the specified unique providerID This method will not be called from the
// node that is requesting this ID. i.e. metadata service and other local
// methods cannot be used here
func (g *Cloud) InstanceTypeByProviderID(ctx context.Context, providerID string) (string, error) {
	instance, err := g.instanceByProviderID(providerID)
	if err != nil {
		return "", err
	}

	return instance.Type, nil
}

// InstanceExistsByProviderID returns true if the instance with the given provider id still exists and is running.
// If false is returned with no error, the instance will be immediately deleted by the cloud controller manager.
func (g *Cloud) InstanceExistsByProviderID(ctx context.Context, providerID string) (bool, error) {
	_, err := g.instanceByProviderID(providerID)
	if err != nil {
		if err == cloudprovider.InstanceNotFound {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

// InstanceExists returns true if the instance with the given provider id still exists and is running.
// If false is returned with no error, the instance will be immediately deleted by the cloud controller manager.
func (g *Cloud) InstanceExists(ctx context.Context, node *v1.Node) (bool, error) {
	providerID := node.Spec.ProviderID
	if providerID == "" {
		// The node has no provider ID yet. One lookup by name answers the
		// question; a second get by the resulting provider ID is redundant.
		_, _, err := g.lookupInstanceByName(mapNodeNameToInstanceName(types.NodeName(node.Name)), nodeZoneHints(node))
		if err != nil {
			if err == cloudprovider.InstanceNotFound {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	return g.InstanceExistsByProviderID(ctx, providerID)
}

// InstanceMetadata returns metadata of the specified instance.
func (g *Cloud) InstanceMetadata(ctx context.Context, node *v1.Node) (*cloudprovider.InstanceMetadata, error) {
	var (
		instance *compute.Instance
		zone     string
		err      error
	)
	providerID := node.Spec.ProviderID
	if providerID == "" {
		// The kubelet registered the node without a provider ID. The lookup
		// by name returns the instance together with its zone, so the
		// provider ID and the instance details come from the same call.
		instance, zone, err = g.lookupInstanceByName(mapNodeNameToInstanceName(types.NodeName(node.Name)), nodeZoneHints(node))
		if err != nil {
			return nil, err
		}
		providerID = ProviderName + "://" + g.projectID + "/" + zone + "/" + instance.Name
	} else {
		instance, zone, err = g.getComputeInstanceByProviderID(providerID)
		if err != nil {
			return nil, fmt.Errorf("error while querying for providerID %q: %v", providerID, err)
		}
	}

	region, err := GetGCERegion(zone)
	if err != nil {
		return nil, err
	}

	addresses, err := g.nodeAddressesFromInstance(instance)
	if err != nil {
		return nil, err
	}

	return &cloudprovider.InstanceMetadata{
		ProviderID:    providerID,
		InstanceType:  lastComponent(instance.MachineType),
		NodeAddresses: addresses,
		Zone:          zone,
		Region:        region,
	}, nil
}

// getComputeInstanceByProviderID gets the instance that the provider ID names
// and returns the full API object with its zone. An instance of the
// controller's own project warms the zone hints for the nodes of the same
// managed instance group that register without a provider ID later.
func (g *Cloud) getComputeInstanceByProviderID(providerID string) (*compute.Instance, string, error) {
	project, zone, name, err := splitProviderID(providerID)
	if err != nil {
		return nil, "", err
	}
	instance, err := g.getComputeInstanceFromProjectInZoneByName(project, zone, name)
	if err != nil {
		return nil, "", err
	}
	if project == g.projectID {
		g.rememberInstanceZone(canonicalizeInstanceName(name), zone)
	}
	return instance, zone, nil
}

// InstanceID returns the cloud provider ID of the node with the specified NodeName.
func (g *Cloud) InstanceID(ctx context.Context, nodeName types.NodeName) (string, error) {
	instanceName := mapNodeNameToInstanceName(nodeName)
	if g.useMetadataServer {
		// Use metadata, if possible, to fetch ID. See issue #12000
		if g.isCurrentInstance(instanceName) {
			projectID, zone, err := getProjectAndZone()
			if err == nil {
				return projectID + "/" + zone + "/" + canonicalizeInstanceName(instanceName), nil
			}
		}
	}
	instance, err := g.getInstanceByName(instanceName)
	if err != nil {
		return "", err
	}
	return g.projectID + "/" + instance.Zone + "/" + instance.Name, nil
}

// InstanceType returns the type of the specified node with the specified NodeName.
func (g *Cloud) InstanceType(ctx context.Context, nodeName types.NodeName) (string, error) {
	instanceName := mapNodeNameToInstanceName(nodeName)
	if g.useMetadataServer {
		// Use metadata, if possible, to fetch ID. See issue #12000
		if g.isCurrentInstance(instanceName) {
			mType, err := getCurrentMachineTypeViaMetadata()
			if err == nil {
				return mType, nil
			}
		}
	}
	instance, err := g.getInstanceByName(instanceName)
	if err != nil {
		return "", err
	}
	return instance.Type, nil
}

// AddSSHKeyToAllInstances adds an SSH public key as a legal identity for all instances
// expected format for the key is standard ssh-keygen format: <protocol> <blob>
func (g *Cloud) AddSSHKeyToAllInstances(ctx context.Context, user string, keyData []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 1*time.Hour)
	defer cancel()

	return wait.Poll(2*time.Second, 30*time.Second, func() (bool, error) {
		project, err := g.c.Projects().Get(ctx, g.projectID)
		if err != nil {
			klog.Errorf("Could not get project: %v", err)
			return false, nil
		}
		keyString := fmt.Sprintf("%s:%s %s@%s", user, strings.TrimSpace(string(keyData)), user, user)
		found := false
		for _, item := range project.CommonInstanceMetadata.Items {
			if item.Key == "sshKeys" {
				if strings.Contains(*item.Value, keyString) {
					// We've already added the key
					klog.Info("SSHKey already in project metadata")
					return true, nil
				}
				value := *item.Value + "\n" + keyString
				item.Value = &value
				found = true
				break
			}
		}
		if !found {
			// This is super unlikely, so log.
			klog.Infof("Failed to find sshKeys metadata, creating a new item")
			project.CommonInstanceMetadata.Items = append(project.CommonInstanceMetadata.Items,
				&compute.MetadataItems{
					Key:   "sshKeys",
					Value: &keyString,
				})
		}

		mc := newInstancesMetricContext("add_ssh_key", "")
		err = g.c.Projects().SetCommonInstanceMetadata(ctx, g.projectID, project.CommonInstanceMetadata)
		mc.Observe(err)

		if err != nil {
			klog.Errorf("Could not Set Metadata: %v", err)
			return false, nil
		}
		klog.Infof("Successfully added sshKey to project metadata")
		return true, nil
	})
}

// GetAllCurrentZones returns all the zones in which k8s nodes are currently running
func (g *Cloud) GetAllCurrentZones() (sets.String, error) {
	if g.nodeInformerSynced == nil {
		klog.Warning("Cloud object does not have informers set, should only happen in E2E binary.")
		return g.GetAllZonesFromCloudProvider()
	}
	g.nodeZonesLock.Lock()
	defer g.nodeZonesLock.Unlock()
	if !g.nodeInformerSynced() {
		return nil, fmt.Errorf("node informer is not synced when trying to GetAllCurrentZones")
	}
	zones := sets.NewString()
	for zone, nodes := range g.nodeZones {
		if len(nodes) > 0 {
			zones.Insert(zone)
		}
	}
	return zones, nil
}

// GetAllZonesFromCloudProvider returns all the zones in which nodes are running
// Only use this in E2E tests to get zones, on real clusters this will
// get all zones with compute instances in them even if not k8s instances!!!
// ex. I have k8s nodes in us-central1-c and us-central1-b. I also have
// a non-k8s compute in us-central1-a. This func will return a,b, and c.
//
// TODO: this should be removed from the cloud provider.
func (g *Cloud) GetAllZonesFromCloudProvider() (sets.String, error) {
	ctx, cancel := cloud.ContextWithCallTimeout()
	defer cancel()

	zones := sets.NewString()
	for _, zone := range g.getManagedZones() {
		instances, err := g.c.Instances().List(ctx, zone, filter.None)
		if err != nil {
			return sets.NewString(), err
		}
		if len(instances) > 0 {
			zones.Insert(zone)
		}
	}
	return zones, nil
}

// InsertInstance creates a new instance on GCP
func (g *Cloud) InsertInstance(project string, zone string, i *compute.Instance) error {
	ctx, cancel := cloud.ContextWithCallTimeout()
	defer cancel()

	mc := newInstancesMetricContext("create", zone)
	return mc.Observe(g.c.Instances().Insert(ctx, meta.ZonalKey(i.Name, zone), i))
}

// ListInstanceNames returns a string of instance names separated by spaces.
// This method should only be used for e2e testing.
// TODO: remove this method.
func (g *Cloud) ListInstanceNames(project, zone string) (string, error) {
	ctx, cancel := cloud.ContextWithCallTimeout()
	defer cancel()

	l, err := g.c.Instances().List(ctx, zone, filter.None)
	if err != nil {
		return "", err
	}
	var names []string
	for _, i := range l {
		names = append(names, i.Name)
	}
	return strings.Join(names, " "), nil
}

// DeleteInstance deletes an instance specified by project, zone, and name
func (g *Cloud) DeleteInstance(project, zone, name string) error {
	ctx, cancel := cloud.ContextWithCallTimeout()
	defer cancel()

	return g.c.Instances().Delete(ctx, meta.ZonalKey(name, zone))
}

// CurrentNodeName returns the name of the node we are currently running on
// On most clouds (e.g. GCE) this is the hostname, so we provide the hostname
func (g *Cloud) CurrentNodeName(ctx context.Context, hostname string) (types.NodeName, error) {
	return types.NodeName(hostname), nil
}

// AliasRangesByProviderID returns a list of CIDR ranges that are assigned to the
// `node` for allocation to pods. Returns a list of the form
// "<ip>/<netmask>".
func (g *Cloud) AliasRangesByProviderID(providerID string) (cidrs []string, err error) {
	ctx, cancel := cloud.ContextWithCallTimeout()
	defer cancel()

	project, zone, name, err := splitProviderID(providerID)
	if err != nil {
		return nil, err
	}

	var res *compute.Instance
	if g.projectFromNodeProviderID {
		res, err = g.c.Instances().Get(ctx, meta.ZonalKey(canonicalizeInstanceName(name), zone), cloud.ForceProjectID(project))
	} else {
		res, err = g.c.Instances().Get(ctx, meta.ZonalKey(canonicalizeInstanceName(name), zone))
	}
	if err != nil {
		return
	}

	for _, networkInterface := range res.NetworkInterfaces {
		for _, r := range networkInterface.AliasIpRanges {
			cidrs = append(cidrs, r.IpCidrRange)
		}
		ipv6Addr := g.GetIPV6Address(networkInterface)
		if ipv6Addr != nil {
			cidrs = append(cidrs, ipv6Addr.String())
		}
	}
	return
}

// GetIPV6Address fetches the IPv6 addressses associated with a network interface.
func (g *Cloud) GetIPV6Address(networkInterface *compute.NetworkInterface) *net.IPNet {
	ipv6Addr := getIPV6AddressFromInterface(networkInterface)
	if ipv6Addr == "" {
		return nil
	}
	addr := net.ParseIP(ipv6Addr)
	// The podCIDR range is the first /112 subrange from the /96 assigned to
	// the node
	mask := net.CIDRMask(112, 128)
	return &net.IPNet{
		IP:   addr.Mask(mask),
		Mask: mask,
	}
}

// InterfaceIPv6Address returns the IPv6 address configured on a network
// interface: the internal address, or the external one when Ipv6AccessType is
// EXTERNAL. It returns "" if the interface has no IPv6 address or the value is
// not a valid IPv6 address.
//
// Unlike GetIPV6Address, which derives the /112 pod range from the address,
// this returns the interface's own address and is suitable for reporting the
// node-side ("north") address of the interface.
func (g *Cloud) InterfaceIPv6Address(networkInterface *compute.NetworkInterface) string {
	ipv6Addr := getIPV6AddressFromInterface(networkInterface)
	if ipv6Addr == "" {
		return ""
	}
	if !netutils.IsIPv6String(ipv6Addr) {
		klog.V(2).InfoS("Ignoring malformed IPv6 address on network interface", "interface", networkInterface.Name, "value", ipv6Addr)
		return ""
	}
	return ipv6Addr
}

// AddAliasToInstanceByProviderID adds an alias to the given instance from the named
// secondary range.
func (g *Cloud) AddAliasToInstanceByProviderID(providerID string, alias *net.IPNet) error {
	ctx, cancel := cloud.ContextWithCallTimeout()
	defer cancel()

	project, zone, name, err := splitProviderID(providerID)
	if err != nil {
		return err
	}

	var instance *computebeta.Instance
	if g.projectFromNodeProviderID {
		instance, err = g.c.BetaInstances().Get(ctx, meta.ZonalKey(canonicalizeInstanceName(name), zone), cloud.ForceProjectID(project))
	} else {
		instance, err = g.c.BetaInstances().Get(ctx, meta.ZonalKey(canonicalizeInstanceName(name), zone))
	}
	if err != nil {
		return err
	}

	switch len(instance.NetworkInterfaces) {
	case 0:
		return fmt.Errorf("instance %q has no network interfaces", providerID)
	case 1:
	default:
		klog.Warningf("Instance %q has more than one network interface, using only the first (%v)",
			providerID, instance.NetworkInterfaces)
	}

	iface := &computebeta.NetworkInterface{}
	iface.Name = instance.NetworkInterfaces[0].Name
	iface.Fingerprint = instance.NetworkInterfaces[0].Fingerprint
	iface.AliasIpRanges = append(iface.AliasIpRanges, &computebeta.AliasIpRange{
		IpCidrRange:         alias.String(),
		SubnetworkRangeName: g.secondaryRangeName,
	})

	mc := newInstancesMetricContext("add_alias", zone)
	if g.projectFromNodeProviderID {
		err = g.c.BetaInstances().UpdateNetworkInterface(ctx, meta.ZonalKey(instance.Name, lastComponent(instance.Zone)), iface.Name, iface, cloud.ForceProjectID(project))
	} else {
		err = g.c.BetaInstances().UpdateNetworkInterface(ctx, meta.ZonalKey(instance.Name, lastComponent(instance.Zone)), iface.Name, iface)
	}
	return mc.Observe(err)
}

// Gets the named instances, returning cloudprovider.InstanceNotFound if any
// instance is not found
func (g *Cloud) getInstancesByNames(names []string) ([]*gceInstance, error) {
	foundInstances, err := g.getFoundInstanceByNames(names)
	if err != nil {
		return nil, err
	}
	if len(foundInstances) != len(names) {
		if len(foundInstances) == 0 {
			// return error so the TargetPool nodecount does not drop to 0 unexpectedly.
			return nil, cloudprovider.InstanceNotFound
		}
		klog.Warningf("getFoundInstanceByNames - input instances %d, found %d. Continuing LoadBalancer Update", len(names), len(foundInstances))
	}
	return foundInstances, nil
}

// Gets the named instances, returning a list of gceInstances it was able to find from the provided
// list of names.
func (g *Cloud) getFoundInstanceByNames(names []string) ([]*gceInstance, error) {
	ctx, cancel := cloud.ContextWithCallTimeout()
	defer cancel()

	found := map[string]*gceInstance{}
	remaining := len(names)

	nodeInstancePrefix := g.nodeInstancePrefix
	for _, name := range names {
		name = canonicalizeInstanceName(name)
		if !strings.HasPrefix(name, g.nodeInstancePrefix) {
			klog.Warningf("Instance %q does not conform to prefix %q, removing filter", name, g.nodeInstancePrefix)
			nodeInstancePrefix = ""
		}
		found[name] = nil
	}

	initialZones := g.getManagedZones()
	for _, zone := range initialZones {
		if remaining == 0 {
			break
		}
		instances, err := g.c.Instances().List(ctx, zone, filter.Regexp("name", nodeInstancePrefix+".*"))
		if err != nil {
			return nil, err
		}
		for _, inst := range instances {
			if remaining == 0 {
				break
			}
			if _, ok := found[inst.Name]; !ok {
				continue
			}
			if found[inst.Name] != nil {
				klog.Errorf("Instance name %q was duplicated (in zone %q and %q)", inst.Name, zone, found[inst.Name].Zone)
				continue
			}
			found[inst.Name] = &gceInstance{
				Zone:  zone,
				Name:  inst.Name,
				ID:    inst.Id,
				Disks: inst.Disks,
				Type:  lastComponent(inst.MachineType),
			}
			remaining--
		}
	}

	if remaining > 0 && g.dynamicZones {
		if err := g.refreshManagedZones(); err != nil {
			klog.Errorf("Failed to refresh GCE managed zones for remaining instances: %v", err)
		} else {
			refreshedZones := g.getManagedZones()
			checkedZones := sets.NewString(initialZones...)
			for _, zone := range refreshedZones {
				if remaining == 0 {
					break
				}
				if checkedZones.Has(zone) {
					continue
				}
				instances, err := g.c.Instances().List(ctx, zone, filter.Regexp("name", nodeInstancePrefix+".*"))
				if err != nil {
					return nil, err
				}
				for _, inst := range instances {
					if remaining == 0 {
						break
					}
					if _, ok := found[inst.Name]; !ok {
						continue
					}
					if found[inst.Name] != nil {
						klog.Errorf("Instance name %q was duplicated (in zone %q and %q)", inst.Name, zone, found[inst.Name].Zone)
						continue
					}
					found[inst.Name] = &gceInstance{
						Zone:  zone,
						Name:  inst.Name,
						ID:    inst.Id,
						Disks: inst.Disks,
						Type:  lastComponent(inst.MachineType),
					}
					remaining--
				}
			}
		}
	}

	var ret []*gceInstance
	var failed []string
	for name, instance := range found {
		if instance != nil {
			ret = append(ret, instance)
		} else {
			failed = append(failed, name)
		}
	}
	if len(failed) > 0 {
		klog.Errorf("Failed to retrieve instances: %v", failed)
	}

	return ret, nil
}

// findInstanceInZones gets the instance from the zones, in order, and stops at
// the first zone that has it. It returns the instance and that zone, or
// (nil, "", nil) when no zone has the instance.
func (g *Cloud) findInstanceInZones(name string, zones []string) (*compute.Instance, string, error) {
	for _, zone := range zones {
		instance, err := g.getComputeInstanceFromProjectInZoneByName(g.projectID, zone, name)
		if err != nil {
			if isHTTPErrorCode(err, http.StatusNotFound) {
				continue
			}
			klog.Errorf("getInstanceByName: failed to get instance %s in zone %s; err: %v", name, zone, err)
			return nil, "", err
		}
		return instance, zone, nil
	}
	return nil, "", nil
}

// Gets the named instance, returning cloudprovider.InstanceNotFound if the instance is not found
func (g *Cloud) getInstanceByName(name string) (*gceInstance, error) {
	instance, zone, err := g.lookupInstanceByName(name, nil)
	if err != nil {
		return nil, err
	}
	return toGCEInstance(instance, zone), nil
}

// maxInstanceZoneHints bounds instanceZoneHints. GKE node names share one
// prefix per managed instance group, so the map stays far below the bound;
// the bound only protects against unbounded growth with other naming schemes.
const maxInstanceZoneHints = 10000

// instanceNamePrefix returns the instance name without its last "-" separated
// component, or "" when the name has no "-". GKE names an instance
// "<managed instance group name>-<4 random characters>", for example
// "gke-cluster-pool-8192bc18-26hg", so the prefix identifies the zonal
// managed instance group of the instance.
func instanceNamePrefix(name string) string {
	i := strings.LastIndex(name, "-")
	if i <= 0 {
		return ""
	}
	return name[:i]
}

// cachedInstanceZone returns the zone in which an instance with the same
// name prefix was last found.
func (g *Cloud) cachedInstanceZone(name string) (string, bool) {
	prefix := instanceNamePrefix(name)
	if prefix == "" {
		return "", false
	}
	g.instanceZoneHintsLock.RLock()
	defer g.instanceZoneHintsLock.RUnlock()
	zone, ok := g.instanceZoneHints[prefix]
	return zone, ok
}

// rememberInstanceZone records the zone of an instance found by name for the
// lookups of instances with the same name prefix.
func (g *Cloud) rememberInstanceZone(name, zone string) {
	prefix := instanceNamePrefix(name)
	if prefix == "" || zone == "" {
		return
	}
	g.instanceZoneHintsLock.Lock()
	defer g.instanceZoneHintsLock.Unlock()
	if g.instanceZoneHints == nil || len(g.instanceZoneHints) >= maxInstanceZoneHints {
		g.instanceZoneHints = make(map[string]string)
	}
	g.instanceZoneHints[prefix] = zone
}

// nodeZoneHints returns the zone the node object itself names, from the
// topology labels. It is empty for a node the kubelet has just registered
// with an external cloud provider.
func nodeZoneHints(node *v1.Node) []string {
	var hints []string
	for _, key := range []string{v1.LabelTopologyZone, v1.LabelFailureDomainBetaZone} {
		if zone := node.Labels[key]; zone != "" {
			hints = append(hints, zone)
		}
	}
	return hints
}

// zonesForLookup orders the zones to probe for an instance: the zone hints
// that are managed zones, then the cached zone of the instance name prefix
// when it is a managed zone, then the remaining managed zones. Every zone
// appears once, and no zone outside the managed zones is probed.
func (g *Cloud) zonesForLookup(name string, zoneHints, managedZones []string) []string {
	ordered := make([]string, 0, len(managedZones))
	seen := sets.New[string]()
	add := func(zone string) {
		if zone == "" || seen.Has(zone) {
			return
		}
		seen.Insert(zone)
		ordered = append(ordered, zone)
	}
	managed := sets.New(managedZones...)
	for _, zone := range zoneHints {
		if managed.Has(zone) {
			add(zone)
		}
	}
	if zone, ok := g.cachedInstanceZone(name); ok && managed.Has(zone) {
		add(zone)
	}
	for _, zone := range managedZones {
		add(zone)
	}
	return ordered
}

// lookupInstanceByName finds the instance with the given name and returns it
// with its zone. It probes the zone hints and the cached zone of the name
// prefix before the other managed zones (zonesForLookup) and, with dynamic
// zones, refreshes the managed zones once when no zone has the instance. It
// returns cloudprovider.InstanceNotFound when the instance does not exist.
func (g *Cloud) lookupInstanceByName(name string, zoneHints []string) (*compute.Instance, string, error) {
	name = canonicalizeInstanceName(name)
	initialZones := g.getManagedZones()
	zones := g.zonesForLookup(name, zoneHints, initialZones)
	klog.Infof("Searching node %s in zones %v (managed zones %v, zone hints %v)", name, zones, initialZones, zoneHints)

	instance, zone, err := g.findInstanceInZones(name, zones)
	if err != nil {
		return nil, "", err
	}
	if instance == nil && g.dynamicZones {
		klog.Infof("Node %s not found in zones %v; attempting dynamic zone refresh", name, zones)
		if err := g.refreshManagedZones(); err != nil {
			klog.Errorf("Failed to refresh GCE managed zones: %v", err)
		} else {
			refreshedZones := g.getManagedZones()
			newZones := sets.NewString(refreshedZones...).Difference(sets.NewString(zones...)).List()
			if len(newZones) > 0 {
				klog.Infof("Searching node %s in newly discovered zones %v", name, newZones)
				instance, zone, err = g.findInstanceInZones(name, newZones)
				if err != nil {
					return nil, "", err
				}
			}
		}
	}
	if instance == nil {
		return nil, "", cloudprovider.InstanceNotFound
	}
	g.rememberInstanceZone(name, zone)
	return instance, zone, nil
}

func toGCEInstance(res *compute.Instance, zone string) *gceInstance {
	if zone == "" {
		zone = lastComponent(res.Zone)
	}
	return &gceInstance{
		Zone:  zone,
		Name:  res.Name,
		ID:    res.Id,
		Disks: res.Disks,
		Type:  lastComponent(res.MachineType),
	}
}

// getComputeInstanceFromProjectInZoneByName gets the instance from the
// Compute API and returns the full API object.
func (g *Cloud) getComputeInstanceFromProjectInZoneByName(project, zone, name string) (*compute.Instance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	name = canonicalizeInstanceName(name)
	mc := newInstancesMetricContext("get", zone)
	var res *compute.Instance
	var err error
	if g.projectFromNodeProviderID {
		res, err = g.c.Instances().Get(ctx, meta.ZonalKey(name, zone), cloud.ForceProjectID(project))
	} else {
		res, err = g.c.Instances().Get(ctx, meta.ZonalKey(name, zone))
	}
	mc.Observe(err)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func getInstanceIDViaMetadata() (string, error) {
	result, err := metadata.Get("instance/hostname")
	if err != nil {
		return "", err
	}
	parts := strings.Split(result, ".")
	if len(parts) == 0 {
		return "", fmt.Errorf("unexpected response: %s", result)
	}
	return parts[0], nil
}

func getCurrentMachineTypeViaMetadata() (string, error) {
	mType, err := metadata.Get("instance/machine-type")
	if err != nil {
		return "", fmt.Errorf("couldn't get machine type: %v", err)
	}
	parts := strings.Split(mType, "/")
	if len(parts) != 4 {
		return "", fmt.Errorf("unexpected response for machine type: %s", mType)
	}

	return parts[3], nil
}

// isCurrentInstance uses metadata server to check if specified
// instanceID matches current machine's instanceID
func (g *Cloud) isCurrentInstance(instanceID string) bool {
	currentInstanceID, err := getInstanceIDViaMetadata()
	if err != nil {
		// Log and swallow error
		klog.Errorf("Failed to fetch instanceID via Metadata: %v", err)
		return false
	}

	return currentInstanceID == canonicalizeInstanceName(instanceID)
}

// ComputeHostTags grabs all tags from all instances being added to the pool.
// * The longest tag that is a prefix of the instance name is used
// * If any instance has no matching prefix tag, return error
// Invoking this method to get host tags is risky since it depends on the
// format of the host names in the cluster. Only use it as a fallback if
// gce.nodeTags is unspecified
func (g *Cloud) computeHostTags(hosts []*gceInstance) ([]string, error) {
	ctx, cancel := cloud.ContextWithCallTimeout()
	defer cancel()

	// TODO: We could store the tags in gceInstance, so we could have already fetched it
	hostNamesByZone := make(map[string]map[string]bool) // map of zones -> map of names -> bool (for easy lookup)
	nodeInstancePrefix := g.nodeInstancePrefix
	for _, host := range hosts {
		if !strings.HasPrefix(host.Name, g.nodeInstancePrefix) {
			klog.Warningf("instance %v does not conform to prefix '%s', ignoring filter", host, g.nodeInstancePrefix)
			nodeInstancePrefix = ""
		}

		z, ok := hostNamesByZone[host.Zone]
		if !ok {
			z = make(map[string]bool)
			hostNamesByZone[host.Zone] = z
		}
		z[host.Name] = true
	}

	tags := sets.NewString()

	filt := filter.None
	if nodeInstancePrefix != "" {
		filt = filter.Regexp("name", nodeInstancePrefix+".*")
	}
	for zone, hostNames := range hostNamesByZone {
		instances, err := g.c.Instances().List(ctx, zone, filt)
		if err != nil {
			return nil, err
		}
		for _, instance := range instances {
			if !hostNames[instance.Name] {
				continue
			}
			longestTag := ""
			for _, tag := range instance.Tags.Items {
				if strings.HasPrefix(instance.Name, tag) && len(tag) > len(longestTag) {
					longestTag = tag
				}
			}
			if len(longestTag) > 0 {
				tags.Insert(longestTag)
			} else {
				return nil, fmt.Errorf("could not find any tag that is a prefix of instance name for instance %s", instance.Name)
			}
		}
	}
	if len(tags) == 0 {
		return nil, fmt.Errorf("no instances found")
	}
	return tags.List(), nil
}

// GetNodeTags will first try returning the list of tags specified in GCE cloud Configuration.
// If they weren't provided, it'll compute the host tags with the given hostnames. If the list
// of hostnames has not changed, a cached set of nodetags are returned.
func (g *Cloud) GetNodeTags(nodeNames []string) ([]string, error) {
	// If nodeTags were specified through configuration, use them
	if len(g.nodeTags) > 0 {
		return g.nodeTags, nil
	}

	g.computeNodeTagLock.Lock()
	defer g.computeNodeTagLock.Unlock()

	// Early return if hosts have not changed
	hosts := sets.NewString(nodeNames...)
	if hosts.Equal(g.lastKnownNodeNames) {
		return g.lastComputedNodeTags, nil
	}

	// Get GCE instance data by hostname
	instances, err := g.getInstancesByNames(nodeNames)
	if err != nil {
		return nil, err
	}

	// Determine list of host tags
	tags, err := g.computeHostTags(instances)
	if err != nil {
		return nil, err
	}

	// Save the list of tags
	g.lastKnownNodeNames = hosts
	g.lastComputedNodeTags = tags
	return tags, nil
}

// NodeNetworkInterfacesByProviderID returns a list of node interfaces that exist on the node.
func (g *Cloud) InstanceByProviderID(providerID string) (res *compute.Instance, err error) {
	ctx, cancel := cloud.ContextWithCallTimeout()
	defer cancel()

	project, zone, name, err := splitProviderID(providerID)
	if err != nil {
		return nil, err
	}
	if g.projectFromNodeProviderID {
		res, err = g.c.Instances().Get(ctx, meta.ZonalKey(canonicalizeInstanceName(name), zone), cloud.ForceProjectID(project))
	} else {
		res, err = g.c.Instances().Get(ctx, meta.ZonalKey(canonicalizeInstanceName(name), zone))
	}

	if err != nil {
		return nil, err
	}
	return res, nil
}

// UpdateInstanceAliasIPRanges updates the alias IP ranges for a specific network interface of an instance.
// It takes the providerID, the target network URL, and the additions/removals.
// It returns an error if the mutation fails.
//
// Additions and removals are applied as two separate updateNetworkInterface
// calls. GCE rejects a single call that tries to do both, with
// "Cannot simultaneously add and remove alias IP ranges", so batching them into
// one request is not an option.
//
// Removals go first. The caller decides how much to add after discounting the
// ranges it is about to release, so the additions it asks for already assume
// the removals have happened; adding first would hold both sets at once and can
// fail on a subnet with little headroom. Either order is safe to interrupt --
// reconciliation is level-triggered, so a partially applied change is
// recomputed on the next pass -- but this order keeps peak consumption at the
// steady-state value.
func (g *Cloud) UpdateInstanceAliasIPRanges(
	ctx context.Context,
	providerID string,
	networkURL string,
	additions []string, // e.g. ["/28"]
	removals []string, // e.g. ["10.100.0.0/28"]
	subnetworkRangeName string, // e.g. "pod-range-1"; pins additions to one range
	candidateSubnetworkRangeNames []string, // e.g. ["pod-range-1", "pod-range-2"]; lets GCE choose
) error {
	if subnetworkRangeName != "" && len(candidateSubnetworkRangeNames) > 0 {
		return fmt.Errorf("subnetworkRangeName %q and candidateSubnetworkRangeNames %v are mutually exclusive", subnetworkRangeName, candidateSubnetworkRangeNames)
	}
	klog.V(2).Infof("UpdateInstanceAliasIPRanges: providerID=%q, networkURL=%q, additions=%v, removals=%v, subnetworkRangeName=%q, candidateSubnetworkRangeNames=%v", providerID, networkURL, additions, removals, subnetworkRangeName, candidateSubnetworkRangeNames)

	if len(removals) > 0 {
		removalSet := sets.NewString(removals...)
		err := g.mutateAliasIPRanges(ctx, providerID, networkURL, func(ifaceName string, current []*computebeta.AliasIpRange) []*computebeta.AliasIpRange {
			kept := []*computebeta.AliasIpRange{}
			for _, r := range current {
				if removalSet.Has(r.IpCidrRange) {
					klog.V(4).Infof("Removing alias IP range %q from interface %q", r.IpCidrRange, ifaceName)
					continue
				}
				kept = append(kept, r)
			}
			return kept
		})
		if err != nil {
			return fmt.Errorf("failed to remove alias IP ranges %v: %w", removals, err)
		}
	}

	if len(additions) > 0 {
		err := g.mutateAliasIPRanges(ctx, providerID, networkURL, func(ifaceName string, current []*computebeta.AliasIpRange) []*computebeta.AliasIpRange {
			next := append([]*computebeta.AliasIpRange{}, current...)
			for _, add := range additions {
				klog.V(4).Infof("Adding alias IP range size %q to interface %q", add, ifaceName)
				aliasRange := &computebeta.AliasIpRange{
					IpCidrRange: add,
				}
				if subnetworkRangeName != "" {
					aliasRange.SubnetworkRangeName = subnetworkRangeName
				} else if len(candidateSubnetworkRangeNames) > 0 {
					aliasRange.CandidateSubnetworkRangeNames = candidateSubnetworkRangeNames
				}
				next = append(next, aliasRange)
			}
			return next
		})
		if err != nil {
			return fmt.Errorf("failed to add alias IP ranges %v: %w", additions, err)
		}
	}

	return nil
}

// mutateAliasIPRanges performs a single read-modify-write of one network
// interface's alias IP ranges. mutate receives the interface's current ranges
// and returns the complete desired list.
//
// The read is part of the write, not a caching opportunity:
// updateNetworkInterface is guarded by the interface fingerprint, and every
// successful update changes it. Two updates in sequence must therefore re-read
// in between rather than reusing the first fingerprint.
func (g *Cloud) mutateAliasIPRanges(
	ctx context.Context,
	providerID string,
	networkURL string,
	mutate func(ifaceName string, current []*computebeta.AliasIpRange) []*computebeta.AliasIpRange,
) error {
	project, zone, name, err := splitProviderID(providerID)
	if err != nil {
		return err
	}
	name = canonicalizeInstanceName(name)

	// Get the GCE Instance to get current interfaces and fingerprints
	var instance *computebeta.Instance
	if g.projectFromNodeProviderID {
		// TODO: Use v1 API once the client SDK starts generating it.
		instance, err = g.c.BetaInstances().Get(ctx, meta.ZonalKey(name, zone), cloud.ForceProjectID(project))
	} else {
		instance, err = g.c.BetaInstances().Get(ctx, meta.ZonalKey(name, zone))
	}
	if err != nil {
		return fmt.Errorf("failed to get GCE instance %q in zone %q: %w", name, zone, err)
	}

	// Find the target network interface by Network URL or NetworkAttachment URL
	var targetIface *computebeta.NetworkInterface
	for _, iface := range instance.NetworkInterfaces {
		if equalResourceURLs(iface.Network, networkURL) || (iface.NetworkAttachment != "" && equalResourceURLs(iface.NetworkAttachment, networkURL)) {
			targetIface = iface
			break
		}
	}

	if targetIface == nil {
		return fmt.Errorf("network interface for network %q not found on instance %q", networkURL, name)
	}

	newRanges := mutate(targetIface.Name, targetIface.AliasIpRanges)
	if newRanges == nil {
		newRanges = []*computebeta.AliasIpRange{}
	}

	// Prepare the update body
	ifaceUpdate := &computebeta.NetworkInterface{
		Name:          targetIface.Name,
		Fingerprint:   targetIface.Fingerprint,
		AliasIpRanges: newRanges,
	}

	// Call UpdateNetworkInterface (blocks until LRO completes)
	mc := newInstancesMetricContext("update_instance_alias_ip_ranges", zone)
	if g.projectFromNodeProviderID {
		err = g.c.BetaInstances().UpdateNetworkInterface(ctx, meta.ZonalKey(name, zone), targetIface.Name, ifaceUpdate, cloud.ForceProjectID(project))
	} else {
		err = g.c.BetaInstances().UpdateNetworkInterface(ctx, meta.ZonalKey(name, zone), targetIface.Name, ifaceUpdate)
	}
	if err = mc.Observe(err); err != nil {
		return fmt.Errorf("failed to update network interface %q on instance %q: %w", targetIface.Name, name, err)
	}

	return nil
}

// GetInstanceNetworkInterfaces retrieves the network interfaces for a given instance.
// It is used by the controller's loading cache to fetch fresh GCE state.
func (g *Cloud) GetInstanceNetworkInterfaces(ctx context.Context, providerID string) ([]*computebeta.NetworkInterface, error) {
	project, zone, name, err := splitProviderID(providerID)
	if err != nil {
		return nil, err
	}
	name = canonicalizeInstanceName(name)

	var instance *computebeta.Instance
	if g.projectFromNodeProviderID {
		instance, err = g.c.BetaInstances().Get(ctx, meta.ZonalKey(name, zone), cloud.ForceProjectID(project))
	} else {
		instance, err = g.c.BetaInstances().Get(ctx, meta.ZonalKey(name, zone))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get GCE instance %q in zone %q: %w", name, zone, err)
	}

	return instance.NetworkInterfaces, nil
}

// EqualResourceURLs checks if two GCP resource URLs refer to the same resource,
// taking into account URL formatting differences (e.g. API versions or domains).
func EqualResourceURLs(url1, url2 string) bool {
	return equalResourceURLs(url1, url2)
}

// equalResourceURLs checks if two GCP resource URLs refer to the same resource,
// taking into account URL formatting differences (e.g. API versions, domains,
// or project ID vs numeric project number in resource references).
func equalResourceURLs(url1, url2 string) bool {
	if url1 == url2 {
		return true
	}
	r1, err1 := cloud.ParseResourceURL(url1)
	r2, err2 := cloud.ParseResourceURL(url2)
	if err1 == nil && err2 == nil {
		if r1.Equal(r2) {
			return true
		}
		// If one URL is a relative path without an API group (e.g.
		// projects/.../global/networks/...), or mixes project ID with
		// project number (e.g. ANE host.instance/subnetwork fields),
		// compare project, resource type, and key directly.
		//
		// TODO(https://github.com/kubernetes/cloud-provider-gcp/issues/1399):
		// Once the GCE ANE API returns project IDs per AIP-122, remove
		// projectsMatch and replace with r1.ProjectID == r2.ProjectID.
		if (r1.APIGroup == "" || r2.APIGroup == "" || r1.APIGroup == r2.APIGroup) &&
			projectsMatch(r1.ProjectID, r2.ProjectID) &&
			r1.Resource == r2.Resource &&
			r1.Key != nil && r2.Key != nil && *r1.Key == *r2.Key {
			return true
		}
	}
	return false
}

// projectsMatch reports whether two GCP project identifiers can refer to the
// same project. It returns true for identical values or when comparing a
// numeric project number (returned by GCE ANE) against an alphanumeric project
// ID. Caller (equalResourceURLs) guarantees safety by additionally matching
// resource type, zone, and name within the cluster's scoped project.
func projectsMatch(p1, p2 string) bool {
	if p1 == p2 {
		return true
	}
	if p1 == "" || p2 == "" {
		return false
	}
	return isProjectNumber(p1) != isProjectNumber(p2)
}
