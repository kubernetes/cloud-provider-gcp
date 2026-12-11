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

package ipam

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	clSetFake "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned/fake"
	networkinformers "github.com/GoogleCloudPlatform/gke-networking-api/client/network/informers/externalversions"
	ntfakeclient "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned/fake"
	"github.com/google/go-cmp/cmp"
	compute "google.golang.org/api/compute/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	clientset "k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/cloud-provider-gcp/pkg/controller/dynamicpodip"
	"k8s.io/cloud-provider-gcp/pkg/controller/testutil"
	utilnode "k8s.io/cloud-provider-gcp/pkg/util/node"
	"k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/utils/ptr"
)

func ipKey(netName string) v1.ResourceName {
	return v1.ResourceName(networkv1.NetworkResourceKeyPrefix + netName + ".IP")
}

func makeTestNet(name, gnpName string, netType networkv1.NetworkType, stack networkv1.StackType, ready, extV4, dhcp4, extV6 bool) *networkv1.Network {
	nw := networkAll(name, gnpName, netType, ready)
	nw.Spec.StackType = stack
	if extV4 {
		nw.Spec.IPAMMode = ptr.To(networkv1.ExternalMode)
	}
	if dhcp4 {
		nw.Spec.ExternalDHCP4 = ptr.To(true)
	}
	if extV6 {
		nw.Spec.IPAMMode6 = ptr.To(networkv1.ExternalMode)
	}
	return nw
}

func newCapacityTestAllocator(
	t *testing.T,
	populateNNC bool,
	store *dynamicpodip.PublishedPodCIDRStore,
	kubeClient clientset.Interface,
	trackerClient *k8sfake.Clientset,
	nws []*networkv1.Network,
	gnps []*networkv1.GKENetworkParamSet,
) (*cloudCIDRAllocator, networkinformers.SharedInformerFactory, informers.SharedInformerFactory) {
	t.Helper()
	nwClient := clSetFake.NewSimpleClientset()
	nwFactory := networkinformers.NewSharedInformerFactory(nwClient, 0)
	for _, nw := range nws {
		nwFactory.Networking().V1().Networks().Informer().GetIndexer().Add(nw)
	}
	for _, gnp := range gnps {
		nwFactory.Networking().V1().GKENetworkParamSets().Informer().GetIndexer().Add(gnp)
	}
	k8sFactory := informers.NewSharedInformerFactory(trackerClient, 0)
	ca, err := NewCloudCIDRAllocator(
		kubeClient, gce.NewFakeGCECloud(gce.DefaultTestClusterValues()),
		nwFactory.Networking().V1().Networks(), nwFactory.Networking().V1().GKENetworkParamSets(),
		ntfakeclient.NewSimpleClientset(), false, true, k8sFactory.Core().V1().Nodes(),
		CIDRAllocatorParams{PopulateNodeNetworkConfig: populateNNC, PublishedCIDRStore: store},
	)
	if err != nil {
		t.Fatalf("NewCloudCIDRAllocator failed: %v", err)
	}
	return ca.(*cloudCIDRAllocator), nwFactory, k8sFactory
}

func TestPerformMultiNetwork_FlagGatingAndParity(t *testing.T) {
	nws := []*networkv1.Network{
		network(networkv1.DefaultPodNetworkName, defaultGKENetworkParamsName, true),
		network(redNetworkName, redGKENetworkParamsName, true),
	}
	gnps := []*networkv1.GKENetworkParamSet{
		gkeNetworkParams(defaultGKENetworkParamsName, defaultVPCName, defaultVPCSubnetName, []string{defaultSecondaryRangeA}),
		gkeNetworkParams(redGKENetworkParamsName, redVPCName, redVPCSubnetName, []string{redSecondaryRangeA}),
	}
	ifaces := []*compute.NetworkInterface{
		{Name: "nic0", Network: defaultVPCName, Subnetwork: defaultVPCSubnetName, NetworkIP: "10.0.0.1",
			AliasIpRanges: []*compute.AliasIpRange{{IpCidrRange: "10.1.0.0/24", SubnetworkRangeName: defaultSecondaryRangeA}}},
		{Name: "nic1", Network: redVPCName, Subnetwork: redVPCSubnetName, NetworkIP: "10.2.0.1",
			AliasIpRanges: []*compute.AliasIpRange{{IpCidrRange: "10.10.0.0/24", SubnetworkRangeName: redSecondaryRangeA}}},
	}
	newNode := func() *v1.Node {
		return &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-0", Annotations: map[string]string{
				networkv1.NodeNetworkAnnotationKey: fmt.Sprintf(`[{"name":%q}]`, redNetworkName),
			}},
			Status: v1.NodeStatus{Capacity: v1.ResourceList{v1.ResourcePods: *resource.NewQuantity(110, resource.DecimalSI)}},
		}
	}

	csOff := k8sfake.NewSimpleClientset()
	caOff, _, _ := newCapacityTestAllocator(t, false, nil, csOff, csOff, nws, gnps)
	nodeOff := newNode()
	if _, err := caOff.performMultiNetworkCIDRAllocation(nodeOff, ifaces, false); err != nil {
		t.Fatalf("flag-off performMultiNetworkCIDRAllocation failed: %v", err)
	}
	if got := nodeOff.Status.Capacity[ipKey(redNetworkName)]; got.Value() != 128 {
		t.Fatalf("flag-off red capacity = %d, want 128", got.Value())
	}

	csOn := k8sfake.NewSimpleClientset()
	caOn, _, _ := newCapacityTestAllocator(t, true, dynamicpodip.NewPublishedPodCIDRStore(), csOn, csOn, nws, gnps)
	nodeOn := newNode()
	if _, err := caOn.performMultiNetworkCIDRAllocation(nodeOn, ifaces, false); err != nil {
		t.Fatalf("flag-on performMultiNetworkCIDRAllocation failed: %v", err)
	}
	if _, exists := nodeOn.Status.Capacity[ipKey(redNetworkName)]; exists {
		t.Fatalf("flag-on performMultiNetworkCIDRAllocation must not write %s directly", ipKey(redNetworkName))
	}
	if nodeOn.Annotations[networkv1.NorthInterfacesAnnotationKey] == "" {
		t.Fatalf("flag-on must still populate %s", networkv1.NorthInterfacesAnnotationKey)
	}
}

func TestPerformMultiNetwork_StrictStackEqualityAndExternalIPAM(t *testing.T) {
	nws := []*networkv1.Network{
		makeTestNet(networkv1.DefaultPodNetworkName, defaultGKENetworkParamsName, networkv1.L3NetworkType, networkv1.IPv4StackType, true, false, false, false),
		makeTestNet("ext-v4", "ext-v4-gnp", networkv1.L3NetworkType, networkv1.IPv4StackType, true, true, false, false),
		makeTestNet("ext-dual", "ext-dual-gnp", networkv1.L3NetworkType, networkv1.DualStackType, true, false, true, true),
		makeTestNet("mismatch-v4", "mismatch-gnp", networkv1.L3NetworkType, networkv1.IPv4StackType, true, false, false, false),
		makeTestNet("dev-v6", "dev-v6-gnp", networkv1.DeviceNetworkType, networkv1.IPv6StackType, true, false, false, false),
	}
	gnps := []*networkv1.GKENetworkParamSet{
		gkeNetworkParams(defaultGKENetworkParamsName, defaultVPCName, defaultVPCSubnetName, []string{defaultSecondaryRangeA}),
		gkeNetworkParams("ext-v4-gnp", "projects/p/global/networks/vpc1", "projects/p/regions/us-central1/subnetworks/sub1", []string{"unused-ext-range"}),
		gkeNetworkParams("ext-dual-gnp", "projects/p/global/networks/vpc2", "projects/p/regions/us-central1/subnetworks/sub2", nil),
		gkeNetworkParams("mismatch-gnp", "projects/p/global/networks/vpc2", "projects/p/regions/us-central1/subnetworks/sub2", []string{"m-range"}),
		{ObjectMeta: metav1.ObjectMeta{Name: "dev-v6-gnp"}, Spec: networkv1.GKENetworkParamSetSpec{
			VPC: "projects/p/global/networks/vpc3", VPCSubnet: "projects/p/regions/us-central1/subnetworks/sub3", DeviceMode: networkv1.NetDevice,
		}},
	}
	ifaces := []*compute.NetworkInterface{
		{Name: "nic0", Network: defaultVPCName, Subnetwork: defaultVPCSubnetName, NetworkIP: "10.0.0.1", Ipv6Address: "2600:1900::1",
			AliasIpRanges: []*compute.AliasIpRange{{IpCidrRange: "10.1.0.0/24", SubnetworkRangeName: defaultSecondaryRangeA}}},
		{Name: "nic1", Network: "projects/p/global/networks/vpc1", Subnetwork: "projects/p/regions/us-central1/subnetworks/sub1", NetworkIP: "10.2.0.1"},
		{Name: "nic2", Network: "projects/p/global/networks/vpc2", Subnetwork: "projects/p/regions/us-central1/subnetworks/sub2", NetworkIP: "10.3.0.1", Ipv6Address: "2600:1900:2::1",
			AliasIpRanges: []*compute.AliasIpRange{{IpCidrRange: "10.20.0.0/24", SubnetworkRangeName: "m-range"}}},
		{Name: "nic3", Network: "projects/p/global/networks/vpc3", Subnetwork: "projects/p/regions/us-central1/subnetworks/sub3", Ipv6Address: "2600:1900:3::1"},
	}

	cs := k8sfake.NewSimpleClientset()
	ca, _, _ := newCapacityTestAllocator(t, true, dynamicpodip.NewPublishedPodCIDRStore(), cs, cs, nws, gnps)
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-0", Annotations: map[string]string{
		networkv1.NodeNetworkAnnotationKey: `[{"name":"dev-v6"}]`,
	}}}

	defCIDRs, err := ca.performMultiNetworkCIDRAllocation(node, ifaces, false)
	if err != nil {
		t.Fatalf("performMultiNetworkCIDRAllocation failed: %v", err)
	}
	if diff := cmp.Diff([]string{"10.1.0.0/24", "2600:1900::/112"}, defCIDRs); diff != "" {
		t.Fatalf("default network CIDRs mismatch (-want +got):\n%s", diff)
	}
	gotNorth, err := networkv1.ParseNorthInterfacesAnnotation(node.Annotations[networkv1.NorthInterfacesAnnotationKey])
	if err != nil {
		t.Fatalf("failed to parse north-interfaces: %v", err)
	}
	wantNorth := networkv1.NorthInterfacesAnnotation{
		{Network: "ext-v4", IpAddress: "10.2.0.1"},
		{Network: "ext-dual", IpAddress: "10.3.0.1", IPv6Address: "2600:1900:2::1"},
		{Network: "dev-v6", IPv6Address: "2600:1900:3::1"},
	}
	if diff := cmp.Diff(wantNorth, gotNorth); diff != "" {
		t.Fatalf("north-interfaces mismatch (-want +got):\n%s", diff)
	}
	var gotNws []networkv1.NodeNetwork
	if err := json.Unmarshal([]byte(node.Annotations[networkv1.MultiNetworkAnnotationKey]), &gotNws); err != nil || len(gotNws) != 0 {
		t.Fatalf("expected empty multi-network annotation for IPv6 device/external IPAM, got %+v (err=%v)", gotNws, err)
	}
}

func TestSyncNodeIPCapacity(t *testing.T) {
	makeNorthAnn := func(nets ...string) string {
		var entries networkv1.NorthInterfacesAnnotation
		for _, n := range nets {
			entries = append(entries, networkv1.NorthInterface{Network: n, IpAddress: "10.0.0.5"})
		}
		raw, _ := networkv1.MarshalNorthInterfacesAnnotation(entries)
		return raw
	}

	testCases := []struct {
		desc         string
		networks     []*networkv1.Network
		gnps         []*networkv1.GKENetworkParamSet
		northNets    []string
		podsCap      int64
		existingCap  v1.ResourceList
		synced       bool
		published    map[string][]string
		wantIPKeys   map[string]int64
		wantPreserve v1.ResourceList
	}{
		{
			desc: "internal IPv4 (/24->128, /27->16), ANEs (1->1, 2->1), IPv6 (/112->32768), default excluded",
			networks: []*networkv1.Network{
				network(networkv1.DefaultPodNetworkName, "def", true),
				network("net-24", "g1", true),
				network("net-27", "g2", true),
				network("net-ane1", "g3", true),
				network("net-ane2", "g4", true),
				makeTestNet("net-v6", "g5", networkv1.L3NetworkType, networkv1.IPv6StackType, true, false, false, false),
			},
			podsCap: 110,
			synced:  true,
			published: map[string][]string{
				networkv1.DefaultPodNetworkName: {"10.0.0.0/24", "2600:1900::/112"},
				"net-24":                        {"10.1.0.0/24"},
				"net-27":                        {"10.2.0.0/27"},
				"net-ane1":                      {"10.3.0.1/32"},
				"net-ane2":                      {"10.4.0.1/32", "10.4.0.2/32"},
				"net-v6":                        {"2600:1900:1::/112"},
			},
			wantIPKeys: map[string]int64{"net-24": 128, "net-27": 16, "net-ane1": 1, "net-ane2": 1, "net-v6": 32768},
		},
		{
			desc: "dual-stack uses min(v4, v6) and omits when either family is missing",
			networks: []*networkv1.Network{
				makeTestNet("dual-ok", "g1", networkv1.L3NetworkType, networkv1.DualStackType, true, false, false, false),
				makeTestNet("dual-missing-v4", "g2", networkv1.L3NetworkType, networkv1.DualStackType, true, false, false, false),
				makeTestNet("dual-missing-v6", "g3", networkv1.L3NetworkType, networkv1.DualStackType, true, false, false, false),
			},
			podsCap: 110,
			synced:  true,
			published: map[string][]string{
				"dual-ok":         {"10.2.0.0/27", "2600:1900:2::/112"},
				"dual-missing-v4": {"2600:1900:3::/112"},
				"dual-missing-v6": {"10.3.0.0/24"},
			},
			wantIPKeys: map[string]int64{"dual-ok": 16},
		},
		{
			desc: "external IPAM modes and mixed external v4 + internal v6",
			networks: []*networkv1.Network{
				makeTestNet("ext-v4", "g1", networkv1.L3NetworkType, networkv1.IPv4StackType, true, true, false, false),
				makeTestNet("ext-dhcp", "g2", networkv1.L3NetworkType, networkv1.IPv4StackType, true, false, true, false),
				makeTestNet("ext-v6", "g3", networkv1.L3NetworkType, networkv1.IPv6StackType, true, false, false, true),
				makeTestNet("ext-unattached", "g4", networkv1.L3NetworkType, networkv1.IPv4StackType, true, true, false, false),
				makeTestNet("mixed-dual", "g5", networkv1.L3NetworkType, networkv1.DualStackType, true, true, false, false),
			},
			northNets:  []string{"ext-v4", "ext-dhcp", "ext-v6", "mixed-dual"},
			podsCap:    110,
			synced:     true,
			published:  map[string][]string{"mixed-dual": {"2600:1900:5::/112"}},
			wantIPKeys: map[string]int64{"ext-v4": 110, "ext-dhcp": 110, "ext-v6": 110, "mixed-dual": 110},
		},
		{
			desc: "device networks (Type=Device and L3+DeviceMode) advertise 1 only when attached & Ready=True",
			networks: []*networkv1.Network{
				networkAll("dev-attached", "dg1", networkv1.DeviceNetworkType, true),
				networkAll("dev-unattached", "dg2", networkv1.DeviceNetworkType, true),
				networkAll("dev-not-ready", "dg3", networkv1.DeviceNetworkType, false),
				network("l3-device-mode", "dg4", true),
			},
			gnps:       []*networkv1.GKENetworkParamSet{{ObjectMeta: metav1.ObjectMeta{Name: "dg4"}, Spec: networkv1.GKENetworkParamSetSpec{DeviceMode: networkv1.DPDKVFIO}}},
			northNets:  []string{"dev-attached", "dev-not-ready", "l3-device-mode"},
			podsCap:    110,
			synced:     true,
			wantIPKeys: map[string]int64{"dev-attached": 1, "l3-device-mode": 1},
		},
		{
			desc:        "not-Ready internal L3 network is withheld and cleared",
			networks:    []*networkv1.Network{network("net-unready", "g1", false)},
			existingCap: v1.ResourceList{ipKey("net-unready"): *resource.NewQuantity(128, resource.DecimalSI)},
			podsCap:     110,
			synced:      true,
			published:   map[string][]string{"net-unready": {"10.1.0.0/24"}},
			wantIPKeys:  map[string]int64{},
		},
		{
			desc: "cold start (!synced) preserves Ready internal L3 capacity while dropping deleted/unready keys and updating External/Device",
			networks: []*networkv1.Network{
				network("ready-internal", "g1", true),
				network("unready-internal", "g2", false),
				makeTestNet("ext-ready", "g3", networkv1.L3NetworkType, networkv1.IPv4StackType, true, true, false, false),
				networkAll("dev-ready", "g4", networkv1.DeviceNetworkType, true),
			},
			northNets: []string{"ext-ready", "dev-ready"},
			podsCap:   64,
			synced:    false,
			existingCap: v1.ResourceList{
				ipKey("ready-internal"):   *resource.NewQuantity(128, resource.DecimalSI),
				ipKey("unready-internal"): *resource.NewQuantity(64, resource.DecimalSI),
				ipKey("deleted-net"):      *resource.NewQuantity(32, resource.DecimalSI),
			},
			wantIPKeys: map[string]int64{"ready-internal": 128, "ext-ready": 64, "dev-ready": 1},
			wantPreserve: v1.ResourceList{
				v1.ResourceCPU:                        *resource.NewQuantity(8, resource.DecimalSI),
				"networking.gke.io.networks/rdma-dev": *resource.NewQuantity(2, resource.DecimalSI),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			store := dynamicpodip.NewPublishedPodCIDRStore()
			if tc.synced {
				store.Update("node-0", tc.published)
			}
			capMap := v1.ResourceList{v1.ResourcePods: *resource.NewQuantity(tc.podsCap, resource.DecimalSI)}
			for k, v := range tc.existingCap {
				capMap[k] = v.DeepCopy()
			}
			for k, v := range tc.wantPreserve {
				capMap[k] = v.DeepCopy()
			}
			node := &v1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node-0", Annotations: map[string]string{
					networkv1.NorthInterfacesAnnotationKey: makeNorthAnn(tc.northNets...),
				}},
				Status: v1.NodeStatus{Capacity: capMap.DeepCopy()},
			}
			cs := k8sfake.NewSimpleClientset()
			handler := &testutil.FakeNodeHandler{Existing: []*v1.Node{node}, Clientset: cs}
			ca, _, k8sFactory := newCapacityTestAllocator(t, true, store, handler, cs, tc.networks, tc.gnps)
			k8sFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node)

			if err := ca.syncNodeIPCapacity("node-0"); err != nil {
				t.Fatalf("syncNodeIPCapacity failed: %v", err)
			}
			gotCap := node.Status.Capacity
			if updated := handler.GetUpdatedNodesCopy(); len(updated) > 0 {
				gotCap = updated[len(updated)-1].Status.Capacity
			}
			gotIPKeys := make(map[string]int64)
			for k, qty := range gotCap {
				if utilnode.IsMultiNetworkIPResource(k) {
					name := k.String()[len(networkv1.NetworkResourceKeyPrefix):]
					gotIPKeys[name[:len(name)-len(".IP")]] = qty.Value()
				}
			}
			if diff := cmp.Diff(tc.wantIPKeys, gotIPKeys); diff != "" {
				t.Fatalf("multi-network .IP capacity mismatch (-want +got):\n%s", diff)
			}
			for k, wantQty := range tc.wantPreserve {
				if gotQty, ok := gotCap[k]; !ok || !gotQty.Equal(wantQty) {
					t.Errorf("non-.IP resource %s = (%v, %v), want %v", k, gotQty, ok, wantQty)
				}
			}
		})
	}
}

func TestNodePredicatesUnderPopulateNNC(t *testing.T) {
	base := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-0", Annotations: map[string]string{
			networkv1.NorthInterfacesAnnotationKey: `[{"network":"net-a","ipAddress":"10.0.0.1"}]`,
		}},
		Status: v1.NodeStatus{Capacity: v1.ResourceList{
			v1.ResourcePods: *resource.NewQuantity(110, resource.DecimalSI),
			ipKey("net-a"):  *resource.NewQuantity(16, resource.DecimalSI),
		}},
	}
	withChangedIP := base.DeepCopy()
	withChangedIP.Status.Capacity[ipKey("net-a")] = *resource.NewQuantity(128, resource.DecimalSI)
	if !nodeNeedsCapacitySync(base, withChangedIP) {
		t.Fatalf("expected *.IP change to trigger nodeNeedsCapacitySync")
	}
	if nodeMultiNetworkChangedForAllocator(base, withChangedIP, true) {
		t.Fatalf("expected *.IP change NOT to trigger allocator queue under populate-node-network-config")
	}
	if !nodeMultiNetworkChangedForAllocator(base, withChangedIP, false) {
		t.Fatalf("expected *.IP change to trigger allocator queue when flag is off")
	}
	withChangedPods := base.DeepCopy()
	withChangedPods.Status.Capacity[v1.ResourcePods] = *resource.NewQuantity(250, resource.DecimalSI)
	if !nodeNeedsCapacitySync(base, withChangedPods) {
		t.Fatalf("expected Pods capacity change to trigger nodeNeedsCapacitySync")
	}
	withChangedCPU := base.DeepCopy()
	withChangedCPU.Status.Capacity[v1.ResourceCPU] = *resource.NewQuantity(16, resource.DecimalSI)
	if nodeNeedsCapacitySync(base, withChangedCPU) {
		t.Fatalf("expected CPU change NOT to trigger nodeNeedsCapacitySync")
	}
}

func TestRun_CapacityQueue_ReactivityAndZeroGCECalls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	store := dynamicpodip.NewPublishedPodCIDRStore()
	store.Update("node-0", map[string][]string{"net-a": {"10.1.0.0/27"}})

	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-0", Annotations: map[string]string{
			networkv1.NorthInterfacesAnnotationKey: `[{"network":"net-b","ipAddress":"10.2.0.1"}]`,
		}},
		Spec: v1.NodeSpec{PodCIDR: "10.0.0.0/24", PodCIDRs: []string{"10.0.0.0/24"}},
		Status: v1.NodeStatus{
			Capacity:   v1.ResourceList{v1.ResourceCPU: *resource.NewQuantity(4, resource.DecimalSI), v1.ResourcePods: *resource.NewQuantity(110, resource.DecimalSI)},
			Conditions: []v1.NodeCondition{{Type: v1.NodeNetworkUnavailable, Status: v1.ConditionFalse}},
		},
	}

	nwA := network("net-a", "gnp-a", true)
	nwB := makeTestNet("net-b", "gnp-b", networkv1.L3NetworkType, networkv1.IPv4StackType, true, true, false, false)

	kubeClient := k8sfake.NewSimpleClientset(node)
	nwClient := clSetFake.NewSimpleClientset(nwA, nwB)
	nwFactory := networkinformers.NewSharedInformerFactory(nwClient, 0)
	k8sFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	caIface, err := NewCloudCIDRAllocator(
		kubeClient, gce.NewFakeGCECloud(gce.DefaultTestClusterValues()),
		nwFactory.Networking().V1().Networks(), nwFactory.Networking().V1().GKENetworkParamSets(),
		ntfakeclient.NewSimpleClientset(), false, true, k8sFactory.Core().V1().Nodes(),
		CIDRAllocatorParams{PopulateNodeNetworkConfig: true, PublishedCIDRStore: store},
	)
	if err != nil {
		t.Fatalf("NewCloudCIDRAllocator failed: %v", err)
	}
	ca := caIface.(*cloudCIDRAllocator)
	k8sFactory.Start(ctx.Done())
	nwFactory.Start(ctx.Done())
	go ca.Run(ctx.Done())

	waitForIPCap := func(wantA, wantB int64) {
		t.Helper()
		err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 2*time.Second, true, func(ctx context.Context) (bool, error) {
			n, err := kubeClient.CoreV1().Nodes().Get(ctx, "node-0", metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			qA, qB, qCPU := n.Status.Capacity[ipKey("net-a")], n.Status.Capacity[ipKey("net-b")], n.Status.Capacity[v1.ResourceCPU]
			return qA.Value() == wantA && qB.Value() == wantB && qCPU.Value() == 4, nil
		})
		if err != nil {
			t.Fatalf("timed out waiting for net-a=%d, net-b=%d: %v", wantA, wantB, err)
		}
	}

	// 1. RegisterListener replay sets net-a=16 and ext net-b=110.
	waitForIPCap(16, 110)

	// 2. Store update to /24 updates net-a=128 without enqueuing GCE queue.
	store.Update("node-0", map[string][]string{"net-a": {"10.1.0.0/24"}})
	waitForIPCap(128, 110)
	if ca.queue.Len() != 0 {
		t.Fatalf("expected GCE queue empty on capacity-only updates, len=%d", ca.queue.Len())
	}

	// 3. Updating Node.Status.Capacity.Pods() updates External IPAM net-b to 250.
	latestNode, _ := kubeClient.CoreV1().Nodes().Get(ctx, "node-0", metav1.GetOptions{})
	updatedNode := latestNode.DeepCopy()
	updatedNode.Status.Capacity[v1.ResourcePods] = *resource.NewQuantity(250, resource.DecimalSI)
	if _, err := kubeClient.CoreV1().Nodes().UpdateStatus(ctx, updatedNode, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("UpdateStatus failed: %v", err)
	}
	waitForIPCap(128, 250)

	// 4. Updating Network.Spec.StackType to DualStack (without IPv6 CIDR) drops net-a via min(128, 0) = 0.
	latestNW, _ := nwClient.NetworkingV1().Networks().Get(ctx, "net-a", metav1.GetOptions{})
	dualNW := latestNW.DeepCopy()
	dualNW.Spec.StackType = networkv1.DualStackType
	if _, err := nwClient.NetworkingV1().Networks().Update(ctx, dualNW, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Update network failed: %v", err)
	}
	waitForIPCap(0, 250)

	// 5. Updating GNP Spec triggers capacity reconciliation (L3 -> DeviceMode sets net-b=1).
	gnpB := &networkv1.GKENetworkParamSet{
		ObjectMeta: metav1.ObjectMeta{Name: "gnp-b"},
		Spec:       networkv1.GKENetworkParamSetSpec{DeviceMode: networkv1.DPDKVFIO},
	}
	if _, err := nwClient.NetworkingV1().GKENetworkParamSets().Create(ctx, gnpB, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Create gnp-b failed: %v", err)
	}
	waitForIPCap(0, 1)
}
