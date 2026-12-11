//go:build !providerless
// +build !providerless

/*
Copyright 2020 The Kubernetes Authors.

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
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	computebeta "google.golang.org/api/compute/v0.beta"
	ga "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	types "k8s.io/apimachinery/pkg/types"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/utils/ptr"
)

func TestInstanceExists(t *testing.T) {
	gce, err := fakeGCECloud(DefaultTestClusterValues())
	require.NoError(t, err)

	nodeNames := []string{"test-node-1"}
	_, err = createAndInsertNodes(gce, nodeNames, vals.ZoneName)
	require.NoError(t, err)

	testcases := []struct {
		name        string
		nodeName    string
		exist       bool
		expectedErr error
	}{
		{
			name:        "node exist",
			nodeName:    "test-node-1",
			exist:       true,
			expectedErr: nil,
		},
		{
			name:        "node not exist",
			nodeName:    "test-node-2",
			exist:       false,
			expectedErr: nil,
		},
	}

	for _, test := range testcases {
		t.Run(test.name, func(t *testing.T) {
			node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: test.nodeName}}
			exist, err := gce.InstanceExists(context.TODO(), node)
			assert.Equal(t, test.expectedErr, err, test.name)
			assert.Equal(t, test.exist, exist, test.name)
		})
	}
}

func TestNodeAddresses(t *testing.T) {
	gce, err := fakeGCECloud(DefaultTestClusterValues())
	require.NoError(t, err)

	instanceMap := make(map[string]*ga.Instance)
	// n1 is dual stack instance with internal IPv6 address
	instance := &ga.Instance{
		Name: "n1",
		Zone: "us-central1-b",
		NetworkInterfaces: []*ga.NetworkInterface{
			{
				NetworkIP:   "10.1.1.1",
				StackType:   "IPV4_IPV6",
				Ipv6Address: "2001:2d00::0:1",
			},
		},
	}
	instanceMap["n1"] = instance

	// n2 is dual stack instance with external IPv6 address
	instance = &ga.Instance{
		Name: "n2",
		Zone: "us-central1-b",
		NetworkInterfaces: []*ga.NetworkInterface{
			{
				NetworkIP:      "10.1.1.2",
				StackType:      "IPV4_IPV6",
				Ipv6AccessType: "EXTERNAL",
				Ipv6AccessConfigs: []*ga.AccessConfig{
					{ExternalIpv6: "2001:1900::0:2"},
				},
				AccessConfigs: []*ga.AccessConfig{
					{NatIP: "20.1.1.2"},
				},
			},
		},
	}
	instanceMap["n2"] = instance

	// n4 is instance with invalid network interfaces
	instance = &ga.Instance{
		Name: "n4",
		Zone: "us-central1-b",
	}
	instanceMap["n4"] = instance

	// n5 is a single stack IPv4 instance
	instance = &ga.Instance{
		Name: "n5",
		Zone: "us-central1-b",
		NetworkInterfaces: []*ga.NetworkInterface{
			{
				NetworkIP: "10.1.1.5",
				StackType: "IPV4",
				AccessConfigs: []*ga.AccessConfig{
					{NatIP: "20.1.1.5"},
				},
			},
		},
	}
	instanceMap["n5"] = instance

	// n6 is a single stack IPv6 instance with internal IPv6 address
	instance = &ga.Instance{
		Name: "n6",
		Zone: "us-central1-b",
		NetworkInterfaces: []*ga.NetworkInterface{
			{
				StackType:   "IPV6",
				Ipv6Address: "2001:2d00::0:1",
			},
		},
	}
	instanceMap["n6"] = instance

	// n7 is single stack IPv6 instance with external IPv6 address
	instance = &ga.Instance{
		Name: "n7",
		Zone: "us-central1-b",
		NetworkInterfaces: []*ga.NetworkInterface{
			{
				StackType:      "IPV6",
				Ipv6AccessType: "EXTERNAL",
				Ipv6AccessConfigs: []*ga.AccessConfig{
					{ExternalIpv6: "2001:1900::0:2"},
				},
			},
		},
	}
	instanceMap["n7"] = instance

	// n8 is a dual stack instance that carries both an internal IPv6 address and
	// an external IPv6 access config. GCE does not produce this today (a NIC
	// has a single IPv6 access type, derived from its subnet) but the API
	// shape allows it, so make sure both addresses are reported.
	instance = &ga.Instance{
		Name: "n8",
		Zone: "us-central1-b",
		NetworkInterfaces: []*ga.NetworkInterface{
			{
				NetworkIP:      "10.1.1.8",
				StackType:      "IPV4_IPV6",
				Ipv6Address:    "2001:2d00::0:8",
				Ipv6AccessType: "EXTERNAL",
				Ipv6AccessConfigs: []*ga.AccessConfig{
					{ExternalIpv6: "2001:1900::0:8"},
				},
			},
		},
	}
	instanceMap["n8"] = instance

	mockGCE := gce.c.(*cloud.MockGCE)
	mi := mockGCE.Instances().(*cloud.MockInstances)
	mi.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockInstances, options ...cloud.Option) (bool, *ga.Instance, error) {
		ret, ok := instanceMap[key.Name]
		if !ok {
			return true, nil, fmt.Errorf("instance not found")
		}
		return true, ret, nil
	}

	testcases := []struct {
		name      string
		nodeName  string
		stackType StackType
		// reportExternalIPv6 controls the reportExternalIPv6NodeAddress option;
		// nil means enabled.
		reportExternalIPv6 *bool
		wantErr            string
		wantAddrs          []v1.NodeAddress
	}{
		{
			name:      "internal dual stack instance with cluster stack type IPv4",
			nodeName:  "n1",
			stackType: clusterStackIPV4,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.1.1.1"},
				{Type: v1.NodeInternalIP, Address: "2001:2d00::0:1"},
			},
		},
		{
			name:      "internal dual stack instance with cluster stack type dual",
			nodeName:  "n1",
			stackType: clusterStackDualStack,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.1.1.1"},
				{Type: v1.NodeInternalIP, Address: "2001:2d00::0:1"},
			},
		},
		{
			name:      "internal dual stack instance with cluster stack type IPv6",
			nodeName:  "n1",
			stackType: clusterStackIPV6,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "2001:2d00::0:1"},
				{Type: v1.NodeInternalIP, Address: "10.1.1.1"},
			},
		},
		{
			name:      "external dual stack instance with cluster stack type IPv4",
			nodeName:  "n2",
			stackType: clusterStackIPV4,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.1.1.2"},
				{Type: v1.NodeExternalIP, Address: "20.1.1.2"},
				{Type: v1.NodeInternalIP, Address: "2001:1900::0:2"},
				{Type: v1.NodeExternalIP, Address: "2001:1900::0:2"},
			},
		},
		{
			name:      "external dual stack instance with cluster stack type dual",
			nodeName:  "n2",
			stackType: clusterStackDualStack,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.1.1.2"},
				{Type: v1.NodeExternalIP, Address: "20.1.1.2"},
				{Type: v1.NodeInternalIP, Address: "2001:1900::0:2"},
				{Type: v1.NodeExternalIP, Address: "2001:1900::0:2"},
			},
		},
		{
			name:      "external dual stack instance with cluster stack type IPv6",
			nodeName:  "n2",
			stackType: clusterStackIPV6,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "2001:1900::0:2"},
				{Type: v1.NodeExternalIP, Address: "2001:1900::0:2"},
				{Type: v1.NodeInternalIP, Address: "10.1.1.2"},
				{Type: v1.NodeExternalIP, Address: "20.1.1.2"},
			},
		},
		{
			name:      "instance not found with cluster stack type IPv4",
			nodeName:  "x1",
			stackType: clusterStackIPV4,
			wantErr:   "instance not found",
		},
		{
			name:      "instance not found with cluster stack type dual",
			nodeName:  "x1",
			stackType: clusterStackDualStack,
			wantErr:   "instance not found",
		},
		{
			name:      "instance not found with cluster stack type IPv6",
			nodeName:  "x1",
			stackType: clusterStackIPV6,
			wantErr:   "instance not found",
		},
		{
			name:      "network interface not found with cluster stack type IPv4",
			nodeName:  "n4",
			stackType: clusterStackIPV4,
			wantErr:   "could not find network interface",
		},
		{
			name:      "network interface not found with cluster stack type dual",
			nodeName:  "n4",
			stackType: clusterStackDualStack,
			wantErr:   "could not find network interface",
		},
		{
			name:      "network interface not found with cluster stack type IPv6",
			nodeName:  "n4",
			stackType: clusterStackIPV6,
			wantErr:   "could not find network interface",
		},
		{
			name:      "single stack instance with cluster stack type IPv4",
			nodeName:  "n5",
			stackType: clusterStackIPV4,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.1.1.5"},
				{Type: v1.NodeExternalIP, Address: "20.1.1.5"},
			},
		},
		{
			name:      "single stack IPv6 instance with internal IPv6 address and cluster stack type IPv6",
			nodeName:  "n6",
			stackType: clusterStackIPV6,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "2001:2d00::0:1"},
			},
		},
		{
			name:      "single stack IPv6 instance with external IPv6 address and cluster stack type IPv6",
			nodeName:  "n7",
			stackType: clusterStackIPV6,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "2001:1900::0:2"},
				{Type: v1.NodeExternalIP, Address: "2001:1900::0:2"},
			},
		},
		{
			name:      "dual stack instance with both internal and external IPv6 addresses and cluster stack type dual",
			nodeName:  "n8",
			stackType: clusterStackDualStack,
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.1.1.8"},
				{Type: v1.NodeInternalIP, Address: "2001:2d00::0:8"},
				{Type: v1.NodeExternalIP, Address: "2001:1900::0:8"},
			},
		},
		{
			name:               "external dual stack instance with external IPv6 node address reporting disabled",
			nodeName:           "n2",
			stackType:          clusterStackDualStack,
			reportExternalIPv6: ptr.To(false),
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.1.1.2"},
				{Type: v1.NodeExternalIP, Address: "20.1.1.2"},
				{Type: v1.NodeInternalIP, Address: "2001:1900::0:2"},
			},
		},
		{
			name:               "single stack IPv6 instance with external IPv6 node address reporting disabled",
			nodeName:           "n7",
			stackType:          clusterStackIPV6,
			reportExternalIPv6: ptr.To(false),
			wantAddrs: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "2001:1900::0:2"},
			},
		},
	}

	for _, test := range testcases {
		t.Run(test.name, func(t *testing.T) {
			SetFakeStackType(gce, test.stackType)
			gce.SetReportExternalIPv6NodeAddress(test.reportExternalIPv6 == nil || *test.reportExternalIPv6)

			gotAddrs, err := gce.NodeAddresses(context.Background(), types.NodeName(test.nodeName))
			if err != nil && (test.wantErr == "" || !strings.Contains(err.Error(), test.wantErr)) {
				t.Errorf("gce.NodeAddresses. Want err: %v, got: %v", test.wantErr, err)
				return
			} else if err == nil && test.wantErr != "" {
				t.Errorf("gce.NodeAddresses. Want err: %v, got: %v", test.wantErr, err)
			}
			assert.Equal(t, test.wantAddrs, gotAddrs)
		})
	}
}

func TestAliasRangesByProviderID(t *testing.T) {
	gce, err := fakeGCECloud(DefaultTestClusterValues())
	require.NoError(t, err)

	instanceMap := make(map[string]*ga.Instance)
	// n1 is instance with internal IPv6 address
	instance := &ga.Instance{
		Name: "n1",
		Zone: "us-central1-b",
		NetworkInterfaces: []*ga.NetworkInterface{
			{
				AliasIpRanges: []*ga.AliasIpRange{
					{IpCidrRange: "10.11.1.0/24"},
				},
				NetworkIP:   "10.1.1.1",
				StackType:   "IPV4_IPV6",
				Ipv6Address: "2001:2d00::1:0:0",
			},
		},
	}
	instanceMap["n1"] = instance

	// n2 is instance with external IPv6 address
	instance = &ga.Instance{
		Name: "n2",
		Zone: "us-central1-b",
		NetworkInterfaces: []*ga.NetworkInterface{
			{
				AliasIpRanges: []*ga.AliasIpRange{
					{IpCidrRange: "10.11.2.0/24"},
				},
				NetworkIP:      "10.1.1.2",
				StackType:      "IPV4_IPV6",
				Ipv6AccessType: "EXTERNAL",
				Ipv6AccessConfigs: []*ga.AccessConfig{
					{ExternalIpv6: "2001:1900::2:0:0"},
				},
				AccessConfigs: []*ga.AccessConfig{
					{NatIP: "20.1.1.2"},
				},
			},
		},
	}
	instanceMap["n2"] = instance

	// n4 is instance with invalid network interfaces
	instance = &ga.Instance{
		Name: "n4",
		Zone: "us-central1-b",
	}
	instanceMap["n4"] = instance

	// n5 is a single stack instance
	instance = &ga.Instance{
		Name: "n5",
		Zone: "us-central1-b",
		NetworkInterfaces: []*ga.NetworkInterface{
			{
				AliasIpRanges: []*ga.AliasIpRange{
					{IpCidrRange: "10.11.5.0/24"},
				},
				NetworkIP: "10.1.1.5",
				StackType: "IPV4",
				AccessConfigs: []*ga.AccessConfig{
					{NatIP: "20.1.1.5"},
				},
			},
		},
	}
	instanceMap["n5"] = instance

	mockGCE := gce.c.(*cloud.MockGCE)
	mai := mockGCE.Instances().(*cloud.MockInstances)
	mai.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockInstances, options ...cloud.Option) (bool, *ga.Instance, error) {
		ret, ok := instanceMap[key.Name]
		if !ok {
			return true, nil, fmt.Errorf("instance not found")
		}
		return true, ret, nil
	}

	testcases := []struct {
		name       string
		providerId string
		wantErr    string
		wantCIDRs  []string
	}{
		{
			name:       "internal single stack instance",
			providerId: "gce://p1/us-central1-b/n1",
			wantCIDRs: []string{
				"10.11.1.0/24",
				"2001:2d00::1:0:0/112",
			},
		},
		{
			name:       "instance not found",
			providerId: "gce://p1/us-central1-b/x1",
			wantErr:    "instance not found",
		},
		{
			name:       "internal single stack instance",
			providerId: "gce://p1/us-central1-b/n2",
			wantCIDRs: []string{
				"10.11.2.0/24",
				"2001:1900::2:0:0/112",
			},
		},
		{
			name:       "network interface not found",
			providerId: "gce://p1/us-central1-b/n4",
			wantErr:    "",
		},
	}

	for _, test := range testcases {
		t.Run(test.name, func(t *testing.T) {
			gotCIDRs, err := gce.AliasRangesByProviderID(test.providerId)
			if err != nil && (test.wantErr == "" || !strings.Contains(err.Error(), test.wantErr)) {
				t.Errorf("gce.AliasRangesByProviderID. Want err: %v, got: %v", test.wantErr, err)
			} else if err == nil && test.wantErr != "" {
				t.Errorf("gce.AliasRangesByProviderID. Want err: %v, got: %v, gotCIDRs: %v", test.wantErr, err, gotCIDRs)
			}
			assert.Equal(t, test.wantCIDRs, gotCIDRs)
		})
	}
}

func TestInstanceByProviderID(t *testing.T) {
	gce, err := fakeGCECloud(DefaultTestClusterValues())
	require.NoError(t, err)

	instanceMap := make(map[string]*ga.Instance)
	interfaces := []*ga.NetworkInterface{
		{
			AliasIpRanges: []*ga.AliasIpRange{
				{IpCidrRange: "10.11.1.0/24", SubnetworkRangeName: "range-A"},
			},
			NetworkIP:  "10.1.1.1",
			Network:    "network-A",
			Subnetwork: "subnetwork-A",
		},
		{
			AliasIpRanges: []*ga.AliasIpRange{
				{IpCidrRange: "20.11.1.0/24", SubnetworkRangeName: "range-B"},
			},
			NetworkIP:  "20.1.1.1",
			Network:    "network-B",
			Subnetwork: "subnetwork-B",
		},
	}
	// n1 is instance with 2 network interfaces
	instance := &ga.Instance{
		Name:              "n1",
		Zone:              "us-central1-b",
		NetworkInterfaces: interfaces,
	}
	instanceMap["n1"] = instance

	mockGCE := gce.c.(*cloud.MockGCE)
	mai := mockGCE.Instances().(*cloud.MockInstances)
	mai.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockInstances, options ...cloud.Option) (bool, *ga.Instance, error) {
		ret, ok := instanceMap[key.Name]
		if !ok {
			return true, nil, fmt.Errorf("instance not found")
		}
		return true, ret, nil
	}

	testcases := []struct {
		name         string
		providerId   string
		wantErr      string
		wantInstance *ga.Instance
	}{
		{
			name:       "invalid provider id",
			providerId: "gce://p1/x1",
			wantErr:    "error splitting providerID",
		},
		{
			name:       "instance not found",
			providerId: "gce://p1/us-central1-b/x1",
			wantErr:    "instance not found",
		},
		{
			name:         "instance with multiple interfaces",
			providerId:   "gce://p1/us-central1-b/n1",
			wantInstance: instance,
		},
	}

	for _, test := range testcases {
		t.Run(test.name, func(t *testing.T) {
			gotInstance, err := gce.InstanceByProviderID(test.providerId)
			if err != nil && (test.wantErr == "" || !strings.Contains(err.Error(), test.wantErr)) {
				t.Errorf("gce.InstanceByProviderID. Want err: %v, got: %v", test.wantErr, err)
			} else if err == nil && test.wantErr != "" {
				t.Errorf("gce.InstanceByProviderID. Want err: %v, got: %v, gotInstances: %v", test.wantErr, err, gotInstance)
			}
			assert.Equal(t, test.wantInstance, gotInstance)
		})
	}
}

func TestGetZone(t *testing.T) {
	testCases := []struct {
		nodeLabels   map[string]string
		expectedZone string
	}{
		{
			nodeLabels:   nil,
			expectedZone: emptyZone,
		},
		{
			nodeLabels:   map[string]string{v1.LabelTopologyZone: "zone-a"},
			expectedZone: "zone-a",
		},
		{
			nodeLabels:   map[string]string{v1.LabelFailureDomainBetaZone: "zone-b"},
			expectedZone: "zone-b",
		},
		{
			nodeLabels:   map[string]string{v1.LabelTopologyRegion: "us-central1"},
			expectedZone: emptyZone,
		},
	}
	for _, tc := range testCases {
		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Labels: tc.nodeLabels,
			},
		}

		gotZone := getZone(node)
		if gotZone != tc.expectedZone {
			t.Errorf("Wrong labels from node labels: %v, got: %v, want: %v", tc.nodeLabels, gotZone, tc.expectedZone)
		}
	}
}

// TestProjectFromNodeProviderID verifies the behaviour of various functions under the
// influence of projectFromNodeProviderID option.
//
// Test setup involves creating two instances which have the same name and are
// in the same zone but differ in their projects. A K8s Node is created with the
// providerID pointing to the non-default project.
//   - When projectFromNodeProviderID is not enabled, the instance from the
//     default project should be returned (since the project from providerID
//     should be ignored.)
//   - When projectFromNodeProviderID is enabled, the instance from the
//     non-default project should be returned (since the project from providerID
//     would be considered.)
func TestProjectFromNodeProviderID(t *testing.T) {
	defaultValues := DefaultTestClusterValues()
	gce, err := fakeGCECloud(defaultValues)
	require.NoError(t, err)

	// instanceMap maps the instance's selfLink to the instance.
	instanceMap := map[string]*ga.Instance{}

	// Instance in the default project.
	instanceFromDefaultProject := &ga.Instance{
		SelfLink: fmt.Sprintf("projects/%v/zones/us-central1-c/instances/instance-1", defaultValues.ProjectID),
		Id:       1,
		NetworkInterfaces: []*ga.NetworkInterface{{
			NetworkIP: "1.1.1.1",
			StackType: "IPV4",
			AliasIpRanges: []*ga.AliasIpRange{
				{IpCidrRange: "10.10.10.10/24"},
			},
		}},
	}
	instanceMap[instanceFromDefaultProject.SelfLink] = instanceFromDefaultProject

	// Instance in a different project.
	nonDefaultProject := "non-default-project"
	instanceFromNonDefaultProject := &ga.Instance{
		SelfLink: fmt.Sprintf("projects/%v/zones/us-central1-c/instances/instance-1", nonDefaultProject),
		Id:       2,
		NetworkInterfaces: []*ga.NetworkInterface{{
			NetworkIP: "2.2.2.2",
			StackType: "IPV4",
			AliasIpRanges: []*ga.AliasIpRange{
				{IpCidrRange: "20.20.20.20/24"},
			},
		}},
	}
	instanceMap[instanceFromNonDefaultProject.SelfLink] = instanceFromNonDefaultProject

	// Setup mock response.
	mockGCE := gce.c.(*cloud.MockGCE)
	mi := mockGCE.Instances().(*cloud.MockInstances)
	mi.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockInstances, options ...cloud.Option) (bool, *ga.Instance, error) {
		projectID := defaultValues.ProjectID
		if len(options) == 1 && gce.projectFromNodeProviderID {
			projectID = nonDefaultProject
		}
		selfLink := fmt.Sprintf("projects/%v/zones/%v/instances/%v", projectID, key.Zone, key.Name)
		ret, ok := instanceMap[selfLink]
		if !ok {
			return true, nil, fmt.Errorf("instance not found")
		}
		return true, ret, nil
	}

	node := &v1.Node{
		Spec: v1.NodeSpec{
			ProviderID: fmt.Sprintf("gce://%v/us-central1-c/instance-1", nonDefaultProject),
		},
	}

	// Invoke functions under test

	testCases := []struct {
		projectFromNodeProviderID bool
		wantInstance              *ga.Instance
	}{
		{
			projectFromNodeProviderID: false,
			wantInstance:              instanceFromDefaultProject,
		},
		{
			projectFromNodeProviderID: true,
			wantInstance:              instanceFromNonDefaultProject,
		},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("instanceByProviderID() when projectFromNodeProviderID=%v", tc.projectFromNodeProviderID), func(t *testing.T) {
			gce.projectFromNodeProviderID = tc.projectFromNodeProviderID
			gotGCEInstance, err := gce.instanceByProviderID(node.Spec.ProviderID)
			if err != nil {
				t.Fatalf("instanceByProviderID(%v) = %v; want nil", node.Spec.ProviderID, err)
			}
			if gotGCEInstance.ID != tc.wantInstance.Id {
				t.Errorf("instanceByProviderID(%v) returned instance with ID = %v; want instance with ID = %v", node.Spec.ProviderID, gotGCEInstance.ID, instanceFromDefaultProject.Id)
			}
		})

		t.Run(fmt.Sprintf("InstanceMetadata() when projectFromNodeProviderID=%v", tc.projectFromNodeProviderID), func(t *testing.T) {
			gce.projectFromNodeProviderID = tc.projectFromNodeProviderID
			gotInstanceMetadata, err := gce.InstanceMetadata(context.TODO(), node)
			if err != nil {
				t.Fatalf("InstanceMetadata(%v) = %v; want nil", node.Spec.ProviderID, err)
			}
			gotAddress := gotInstanceMetadata.NodeAddresses[0].Address
			wantAddress := tc.wantInstance.NetworkInterfaces[0].NetworkIP
			if gotAddress != wantAddress {
				t.Errorf("InstanceMetadata(%v) returned instance with IP address = %v; want instance with IP address = %v", node.Spec.ProviderID, gotAddress, wantAddress)
			}
		})

		t.Run(fmt.Sprintf("AliasRangesByProviderID() when projectFromNodeProviderID=%v", tc.projectFromNodeProviderID), func(t *testing.T) {
			gce.projectFromNodeProviderID = tc.projectFromNodeProviderID
			gotAliasRanges, err := gce.AliasRangesByProviderID(node.Spec.ProviderID)
			if err != nil {
				t.Fatalf("AliasRangesByProviderID(%v) = %v; want nil", node.Spec.ProviderID, err)
			}
			if len(gotAliasRanges) != 1 {
				t.Fatalf("AliasRangesByProviderID(%v) returned %d ranges; want only 1", node.Spec.ProviderID, len(gotAliasRanges))
			}
			gotAliasRange := gotAliasRanges[0]
			wantAliasRange := tc.wantInstance.NetworkInterfaces[0].AliasIpRanges[0].IpCidrRange
			if gotAliasRange != wantAliasRange {
				t.Errorf("AliasRangesByProviderID(%v) returned instance with alias IP range = %v; want instance with alias IP range = %v", node.Spec.ProviderID, gotAliasRange, wantAliasRange)
			}
		})
	}
}

func TestUpdateNodeZonesDynamicRefresh(t *testing.T) {
	vals := DefaultTestClusterValues()
	gce, err := fakeGCECloud(vals)
	require.NoError(t, err)
	gce.dynamicZones = true

	// Initial managed zones should only contain the default zone
	assert.Equal(t, []string{"us-central1-b"}, gce.getManagedZones())

	mockGCE := gce.c.(*cloud.MockGCE)

	// Mock GCE zones.List call via MockZones to return us-central1-c in addition to the default us-central1-b
	keyC := meta.GlobalKey("key-c")
	mockGCE.MockZones.Objects[*keyC] = &cloud.MockZonesObj{
		Obj: &ga.Zone{Name: "us-central1-c", Region: gce.getRegionLink("us-central1")},
	}

	// Create a node registering in "us-central1-c"
	nodeInNewZone := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-in-c",
			Labels: map[string]string{
				v1.LabelTopologyZone: "us-central1-c",
			},
		},
	}

	// Trigger node informer addition event
	gce.updateNodeZones(nil, nodeInNewZone)

	// Verify that managedZones has dynamically updated to include both zones
	expectedZones := []string{"us-central1-b", "us-central1-c"}
	assert.ElementsMatch(t, expectedZones, gce.getManagedZones())
}

func TestGetInstanceByNameDynamicRefresh(t *testing.T) {
	vals := DefaultTestClusterValues()
	gce, err := fakeGCECloud(vals)
	require.NoError(t, err)
	gce.dynamicZones = true

	// Initial managed zones only contain us-central1-b
	assert.Equal(t, []string{"us-central1-b"}, gce.getManagedZones())

	mockGCE := gce.c.(*cloud.MockGCE)

	// Mock GCE zones.List call to return us-central1-c in addition to us-central1-b
	keyC := meta.GlobalKey("key-c")
	mockGCE.MockZones.Objects[*keyC] = &cloud.MockZonesObj{
		Obj: &ga.Zone{Name: "us-central1-c", Region: gce.getRegionLink("us-central1")},
	}

	// Insert instance into us-central1-c in GCE
	err = gce.InsertInstance(
		gce.ProjectID(),
		"us-central1-c",
		&ga.Instance{
			Name: "node-in-c",
			Zone: "us-central1-c",
		},
	)
	require.NoError(t, err)

	// Lookup instance by name without prior node registration or label
	inst, err := gce.getInstanceByName("node-in-c")
	require.NoError(t, err)
	require.NotNil(t, inst)
	assert.Equal(t, "node-in-c", inst.Name)
	assert.Equal(t, "us-central1-c", inst.Zone)

	// Managed zones should have refreshed to include both zones
	expectedZones := []string{"us-central1-b", "us-central1-c"}
	assert.ElementsMatch(t, expectedZones, gce.getManagedZones())
}

func TestInstanceMetadataUninitializedNodeDynamicRefresh(t *testing.T) {
	vals := DefaultTestClusterValues()
	gce, err := fakeGCECloud(vals)
	require.NoError(t, err)
	gce.dynamicZones = true

	// Initial managed zones only contain us-central1-b
	assert.Equal(t, []string{"us-central1-b"}, gce.getManagedZones())

	mockGCE := gce.c.(*cloud.MockGCE)

	// Mock GCE zones.List call to return us-central1-c in addition to us-central1-b
	keyC := meta.GlobalKey("key-c")
	mockGCE.MockZones.Objects[*keyC] = &cloud.MockZonesObj{
		Obj: &ga.Zone{Name: "us-central1-c", Region: gce.getRegionLink("us-central1")},
	}

	// Insert instance into us-central1-c in GCE
	err = gce.InsertInstance(
		gce.ProjectID(),
		"us-central1-c",
		&ga.Instance{
			Name: "node-in-c",
			Zone: "us-central1-c",
			NetworkInterfaces: []*ga.NetworkInterface{
				{
					NetworkIP: "10.0.0.2",
				},
			},
		},
	)
	require.NoError(t, err)

	// Uninitialized node as registered by kubelet with external cloud provider:
	// No zone labels, no providerID.
	uninitializedNode := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-in-c",
		},
		Spec: v1.NodeSpec{},
	}

	metadata, err := gce.InstanceMetadata(context.Background(), uninitializedNode)
	require.NoError(t, err)
	require.NotNil(t, metadata)
	assert.Equal(t, "us-central1-c", metadata.Zone)
	assert.Equal(t, "us-central1", metadata.Region)
	assert.Equal(t, "gce://"+gce.ProjectID()+"/us-central1-c/node-in-c", metadata.ProviderID)

	expectedZones := []string{"us-central1-b", "us-central1-c"}
	assert.ElementsMatch(t, expectedZones, gce.getManagedZones())
}

// TestInstanceMetadataExternalIPv6 exercises the InstancesV2 path used by the
// cloud-node controller and checks that an external IPv6 address is reported
// both as NodeInternalIP (unchanged behaviour) and as NodeExternalIP.
func TestInstanceMetadataExternalIPv6(t *testing.T) {
	gce, err := fakeGCECloud(DefaultTestClusterValues())
	require.NoError(t, err)
	SetFakeStackType(gce, clusterStackDualStack)
	gce.SetReportExternalIPv6NodeAddress(true)

	err = gce.InsertInstance(
		gce.ProjectID(),
		"us-central1-b",
		&ga.Instance{
			Name:        "dual-stack-external",
			Zone:        "us-central1-b",
			MachineType: "zones/us-central1-b/machineTypes/e2-medium",
			NetworkInterfaces: []*ga.NetworkInterface{
				{
					NetworkIP:      "10.168.0.7",
					StackType:      "IPV4_IPV6",
					Ipv6AccessType: "EXTERNAL",
					Ipv6AccessConfigs: []*ga.AccessConfig{
						{ExternalIpv6: "2600:1900:4000:5587:0:4::"},
					},
					AccessConfigs: []*ga.AccessConfig{
						{NatIP: "34.72.106.72"},
					},
				},
			},
		},
	)
	require.NoError(t, err)

	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "dual-stack-external"},
		Spec: v1.NodeSpec{
			ProviderID: "gce://" + gce.ProjectID() + "/us-central1-b/dual-stack-external",
		},
	}

	metadata, err := gce.InstanceMetadata(context.Background(), node)
	require.NoError(t, err)
	require.NotNil(t, metadata)
	assert.Equal(t, []v1.NodeAddress{
		{Type: v1.NodeInternalIP, Address: "10.168.0.7"},
		{Type: v1.NodeExternalIP, Address: "34.72.106.72"},
		{Type: v1.NodeInternalIP, Address: "2600:1900:4000:5587:0:4::"},
		{Type: v1.NodeExternalIP, Address: "2600:1900:4000:5587:0:4::"},
	}, metadata.NodeAddresses)
}

func TestGetZoneProviderIDFallback(t *testing.T) {
	nodeWithProviderID := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-in-c",
		},
		Spec: v1.NodeSpec{
			ProviderID: "gce://my-project/us-central1-c/node-in-c",
		},
	}

	zone := getZone(nodeWithProviderID)
	assert.Equal(t, "us-central1-c", zone)

	nodeWithoutZone := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "uninitialized-node",
		},
	}
	assert.Equal(t, emptyZone, getZone(nodeWithoutZone))
}

func TestInstanceNamePrefix(t *testing.T) {
	for name, want := range map[string]string{
		"gke-nap-ccc-host-por-nap-e2-medium-1e-8192bc18-26hg": "gke-nap-ccc-host-por-nap-e2-medium-1e-8192bc18",
		"gke-pool-8192bc18-26hg":                              "gke-pool-8192bc18",
		"a-b":                                                 "a",
		"node":                                                "",
		"-x":                                                  "",
		"":                                                    "",
	} {
		assert.Equal(t, want, instanceNamePrefix(name), "instanceNamePrefix(%q)", name)
	}
}

// countInstanceGets counts the Instances().Get calls of the fake cloud per
// zone. The returned function reports the counts since the previous report
// and resets them.
func countInstanceGets(gce *Cloud) func() map[string]int {
	mi := gce.c.(*cloud.MockGCE).Instances().(*cloud.MockInstances)
	var mu sync.Mutex
	calls := map[string]int{}
	mi.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockInstances, options ...cloud.Option) (bool, *ga.Instance, error) {
		mu.Lock()
		defer mu.Unlock()
		calls[key.Zone]++
		return false, nil, nil
	}
	return func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		got := calls
		calls = map[string]int{}
		return got
	}
}

// TestLookupByNameZoneHints covers the lookups of nodes that register without
// a provider ID (VIA_KUBELET registration) in a multi-zone cluster: the zone
// hints from the node labels and from the instance name prefix cache replace
// the sequential probe of every managed zone, and InstanceMetadata and
// InstanceExists issue no second instances.get for the instance they found.
//
// The subtests run in order and share one Cloud, so each subtest sees the
// prefix cache the previous subtests left behind; subtests that depend on a
// cache entry set it explicitly with rememberInstanceZone.
func TestLookupByNameZoneHints(t *testing.T) {
	gce, err := fakeGCECloud(DefaultTestClusterValues())
	require.NoError(t, err)
	gce.managedZones = []string{"us-central1-c", "us-central1-a", "us-central1-f", "us-central1-b", "us-central1-d"}

	insert := func(zone, name string) {
		t.Helper()
		require.NoError(t, gce.InsertInstance(gce.ProjectID(), zone, &ga.Instance{
			Name:              name,
			MachineType:       "zones/" + zone + "/machineTypes/e2-medium",
			NetworkInterfaces: []*ga.NetworkInterface{{NetworkIP: "10.0.0.2"}},
		}))
	}
	insert("us-central1-b", "gke-pool-8192bc18-aaaa")
	insert("us-central1-b", "gke-pool-8192bc18-bbbb")
	insert("us-central1-f", "gke-pool-5e6f7a8b-cccc")
	insert("us-central1-a", "gke-pool-1234abcd-dddd")
	gets := countInstanceGets(gce)

	t.Run("first instance of a group probes the managed zones in order", func(t *testing.T) {
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gke-pool-8192bc18-aaaa"}}
		metadata, err := gce.InstanceMetadata(context.Background(), node)
		require.NoError(t, err)
		assert.Equal(t, "gce://"+gce.ProjectID()+"/us-central1-b/gke-pool-8192bc18-aaaa", metadata.ProviderID)
		assert.Equal(t, "us-central1-b", metadata.Zone)
		assert.Equal(t, "us-central1", metadata.Region)
		assert.Equal(t, "e2-medium", metadata.InstanceType)
		assert.Equal(t, []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "10.0.0.2"}}, metadata.NodeAddresses)
		// 3 misses (c, a, f) and 1 hit (b); no second get of the found instance.
		assert.Equal(t, map[string]int{"us-central1-c": 1, "us-central1-a": 1, "us-central1-f": 1, "us-central1-b": 1}, gets())
		zone, ok := gce.cachedInstanceZone("gke-pool-8192bc18-bbbb")
		assert.True(t, ok)
		assert.Equal(t, "us-central1-b", zone)
	})

	t.Run("next instance of the group uses the cached zone", func(t *testing.T) {
		gce.rememberInstanceZone("gke-pool-8192bc18-aaaa", "us-central1-b")
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gke-pool-8192bc18-bbbb"}}
		metadata, err := gce.InstanceMetadata(context.Background(), node)
		require.NoError(t, err)
		assert.Equal(t, "gce://"+gce.ProjectID()+"/us-central1-b/gke-pool-8192bc18-bbbb", metadata.ProviderID)
		assert.Equal(t, map[string]int{"us-central1-b": 1}, gets())
	})

	t.Run("zone label of the node wins over the probe order", func(t *testing.T) {
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "gke-pool-5e6f7a8b-cccc",
			Labels: map[string]string{v1.LabelTopologyZone: "us-central1-f"},
		}}
		metadata, err := gce.InstanceMetadata(context.Background(), node)
		require.NoError(t, err)
		assert.Equal(t, "us-central1-f", metadata.Zone)
		assert.Equal(t, map[string]int{"us-central1-f": 1}, gets())
	})

	t.Run("zone label outside the managed zones is ignored", func(t *testing.T) {
		gce.rememberInstanceZone("gke-pool-5e6f7a8b-cccc", "us-central1-f")
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "gke-pool-5e6f7a8b-cccc",
			Labels: map[string]string{v1.LabelFailureDomainBetaZone: "europe-west1-b"},
		}}
		metadata, err := gce.InstanceMetadata(context.Background(), node)
		require.NoError(t, err)
		assert.Equal(t, "us-central1-f", metadata.Zone)
		// The cached zone of the prefix answers the lookup.
		assert.Equal(t, map[string]int{"us-central1-f": 1}, gets())
	})

	t.Run("InstanceExists needs one get for a node without provider ID", func(t *testing.T) {
		gce.rememberInstanceZone("gke-pool-8192bc18-aaaa", "us-central1-b")
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gke-pool-8192bc18-aaaa"}}
		exists, err := gce.InstanceExists(context.Background(), node)
		require.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, map[string]int{"us-central1-b": 1}, gets())
	})

	t.Run("missing instance probes every zone once", func(t *testing.T) {
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gke-pool-8192bc18-gone"}}
		exists, err := gce.InstanceExists(context.Background(), node)
		require.NoError(t, err)
		assert.False(t, exists)
		assert.Equal(t, map[string]int{"us-central1-c": 1, "us-central1-a": 1, "us-central1-f": 1, "us-central1-b": 1, "us-central1-d": 1}, gets())

		_, err = gce.InstanceMetadata(context.Background(), node)
		assert.Equal(t, cloudprovider.InstanceNotFound, err)
		assert.Equal(t, map[string]int{"us-central1-c": 1, "us-central1-a": 1, "us-central1-f": 1, "us-central1-b": 1, "us-central1-d": 1}, gets())
	})

	t.Run("stale cached zone falls back to the other zones without a repeat", func(t *testing.T) {
		// Same prefix as the instances in us-central1-b, but placed in us-central1-a.
		insert("us-central1-a", "gke-pool-8192bc18-eeee")
		gce.rememberInstanceZone("gke-pool-8192bc18-aaaa", "us-central1-b")
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gke-pool-8192bc18-eeee"}}
		metadata, err := gce.InstanceMetadata(context.Background(), node)
		require.NoError(t, err)
		assert.Equal(t, "us-central1-a", metadata.Zone)
		assert.Equal(t, map[string]int{"us-central1-b": 1, "us-central1-c": 1, "us-central1-a": 1}, gets())
		zone, ok := gce.cachedInstanceZone("gke-pool-8192bc18-ffff")
		assert.True(t, ok)
		assert.Equal(t, "us-central1-a", zone)
	})

	t.Run("InstanceMetadata by provider ID warms the cache", func(t *testing.T) {
		withProviderID := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "gke-pool-1234abcd-dddd"},
			Spec:       v1.NodeSpec{ProviderID: "gce://" + gce.ProjectID() + "/us-central1-a/gke-pool-1234abcd-dddd"},
		}
		_, err := gce.InstanceMetadata(context.Background(), withProviderID)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"us-central1-a": 1}, gets())

		insert("us-central1-a", "gke-pool-1234abcd-ffff")
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gke-pool-1234abcd-ffff"}}
		metadata, err := gce.InstanceMetadata(context.Background(), node)
		require.NoError(t, err)
		assert.Equal(t, "us-central1-a", metadata.Zone)
		assert.Equal(t, map[string]int{"us-central1-a": 1}, gets())
	})

	t.Run("getInstanceByName reports the zone of the probe that found the instance", func(t *testing.T) {
		gce.rememberInstanceZone("gke-pool-8192bc18-eeee", "us-central1-a")
		instance, err := gce.getInstanceByName("gke-pool-8192bc18-bbbb.c.test-project.internal")
		require.NoError(t, err)
		assert.Equal(t, "gke-pool-8192bc18-bbbb", instance.Name)
		assert.Equal(t, "us-central1-b", instance.Zone)
		// The stale cache entry (us-central1-a) is tried first and misses.
		assert.Equal(t, map[string]int{"us-central1-a": 1, "us-central1-c": 1, "us-central1-f": 1, "us-central1-b": 1}, gets())
	})

	t.Run("cached zone outside the managed zones is ignored", func(t *testing.T) {
		insert("us-central1-d", "gke-pool-9999ffff-aaaa")
		// A node of the group was seen by provider ID in a zone that is not
		// a managed zone, for example after the managed zones changed.
		gce.rememberInstanceZone("gke-pool-9999ffff-zzzz", "europe-west1-b")
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gke-pool-9999ffff-aaaa"}}
		metadata, err := gce.InstanceMetadata(context.Background(), node)
		require.NoError(t, err)
		assert.Equal(t, "us-central1-d", metadata.Zone)
		// Only the managed zones are probed, in their order.
		assert.Equal(t, map[string]int{"us-central1-c": 1, "us-central1-a": 1, "us-central1-f": 1, "us-central1-b": 1, "us-central1-d": 1}, gets())
		zone, ok := gce.cachedInstanceZone("gke-pool-9999ffff-zzzz")
		assert.True(t, ok)
		assert.Equal(t, "us-central1-d", zone)
	})

	t.Run("an error other than not found from the hinted zone is returned after one get", func(t *testing.T) {
		mi := gce.c.(*cloud.MockGCE).Instances().(*cloud.MockInstances)
		counting := mi.GetHook
		defer func() { mi.GetHook = counting }()
		mi.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockInstances, options ...cloud.Option) (bool, *ga.Instance, error) {
			counting(ctx, key, m, options...)
			if key.Zone == "us-central1-b" {
				return true, nil, &googleapi.Error{Code: http.StatusInternalServerError, Message: "backend error"}
			}
			return false, nil, nil
		}
		gce.rememberInstanceZone("gke-pool-8192bc18-aaaa", "us-central1-b")
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gke-pool-8192bc18-bbbb"}}

		_, err := gce.InstanceMetadata(context.Background(), node)
		require.Error(t, err)
		assert.True(t, isHTTPErrorCode(err, http.StatusInternalServerError), "err = %v", err)
		assert.Equal(t, map[string]int{"us-central1-b": 1}, gets())

		exists, err := gce.InstanceExists(context.Background(), node)
		require.Error(t, err)
		assert.True(t, isHTTPErrorCode(err, http.StatusInternalServerError), "err = %v", err)
		assert.False(t, exists)
		assert.Equal(t, map[string]int{"us-central1-b": 1}, gets())
	})
}

func TestRememberInstanceZoneBound(t *testing.T) {
	gce, err := fakeGCECloud(DefaultTestClusterValues())
	require.NoError(t, err)
	for i := 0; i < maxInstanceZoneHints; i++ {
		gce.rememberInstanceZone(fmt.Sprintf("prefix-%d-abcd", i), "us-central1-b")
	}
	assert.Len(t, gce.instanceZoneHints, maxInstanceZoneHints)
	gce.rememberInstanceZone("one-more-abcd", "us-central1-c")
	assert.Len(t, gce.instanceZoneHints, 1)
	zone, ok := gce.cachedInstanceZone("one-more-wxyz")
	assert.True(t, ok)
	assert.Equal(t, "us-central1-c", zone)
	_, ok = gce.cachedInstanceZone("noprefix")
	assert.False(t, ok)
}

func TestGetFoundInstanceByNamesDynamicRefresh(t *testing.T) {
	vals := DefaultTestClusterValues()
	gce, err := fakeGCECloud(vals)
	require.NoError(t, err)
	gce.dynamicZones = true

	mockGCE := gce.c.(*cloud.MockGCE)
	keyC := meta.GlobalKey("key-c")
	mockGCE.MockZones.Objects[*keyC] = &cloud.MockZonesObj{
		Obj: &ga.Zone{Name: "us-central1-c", Region: gce.getRegionLink("us-central1")},
	}

	// Insert instance in default zone us-central1-b
	err = gce.InsertInstance(
		gce.ProjectID(),
		"us-central1-b",
		&ga.Instance{
			Name: "node-in-b",
			Zone: "us-central1-b",
		},
	)
	require.NoError(t, err)

	// Insert instance in new zone us-central1-c
	err = gce.InsertInstance(
		gce.ProjectID(),
		"us-central1-c",
		&ga.Instance{
			Name: "node-in-c",
			Zone: "us-central1-c",
		},
	)
	require.NoError(t, err)

	instances, err := gce.getFoundInstanceByNames([]string{"node-in-b", "node-in-c"})
	require.NoError(t, err)
	require.Len(t, instances, 2)

	foundZones := []string{instances[0].Zone, instances[1].Zone}
	assert.ElementsMatch(t, []string{"us-central1-b", "us-central1-c"}, foundZones)
	assert.ElementsMatch(t, []string{"us-central1-b", "us-central1-c"}, gce.getManagedZones())
}

// TestUpdateInstanceAliasIPRanges_NetworkURLMatching verifies that
// UpdateInstanceAliasIPRanges matches the target network interface using
// canonical resource URL comparison (e.g. matching an instance interface
// created with a Compute /beta/ URL when invoked with a Compute /v1/ URL)
// and rejects calls specifying an unrelated network URL.
func TestUpdateInstanceAliasIPRanges_NetworkURLMatching(t *testing.T) {
	vals := DefaultTestClusterValues()
	gce, err := fakeGCECloud(vals)
	require.NoError(t, err)

	nodeName := "test-node-url-matching"
	zone := vals.ZoneName
	providerID := fmt.Sprintf("gce://%s/%s/%s", gce.ProjectID(), zone, nodeName)

	// Create instance with Beta network URL format (e.g. /beta/)
	betaNetworkURL := fmt.Sprintf("https://www.googleapis.com/compute/beta/projects/%s/global/networks/my-vpc", gce.ProjectID())
	err = gce.InsertInstance(
		gce.ProjectID(),
		zone,
		&ga.Instance{
			Name: nodeName,
			Zone: zone,
			NetworkInterfaces: []*ga.NetworkInterface{
				{
					Name:    "nic0",
					Network: betaNetworkURL,
				},
			},
		},
	)
	require.NoError(t, err)

	// Call UpdateInstanceAliasIPRanges using a GA /v1/ network URL.
	// It should match the interface via canonical resource URL matching (equalResourceURLs).
	gaNetworkURL := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/global/networks/my-vpc", gce.ProjectID())
	err = gce.UpdateInstanceAliasIPRanges(context.Background(), providerID, gaNetworkURL, []string{"10.96.0.0/28"}, nil, "", nil)
	require.NoError(t, err)

	// Calling with an unrelated network URL must fail with an error.
	mismatchedNetworkURL := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/global/networks/other-vpc", gce.ProjectID())
	err = gce.UpdateInstanceAliasIPRanges(context.Background(), providerID, mismatchedNetworkURL, []string{"10.96.0.0/28"}, nil, "", nil)
	require.Error(t, err)
}

// TestEqualResourceURLs verifies the canonical GCP resource URL equality helper,
// covering identical full URLs, version differences (v1 vs beta), domain differences
// (compute.googleapis.com vs www.googleapis.com), relative path vs full URL resolution,
// cross-project isolation (same VPC name in different projects), and malformed inputs.
func TestEqualResourceURLs(t *testing.T) {
	tests := []struct {
		name     string
		url1     string
		url2     string
		expected bool
	}{
		{
			name:     "identical full URLs",
			url1:     "https://www.googleapis.com/compute/v1/projects/my-proj/global/networks/my-vpc",
			url2:     "https://www.googleapis.com/compute/v1/projects/my-proj/global/networks/my-vpc",
			expected: true,
		},
		{
			name:     "v1 vs beta version difference",
			url1:     "https://www.googleapis.com/compute/v1/projects/my-proj/global/networks/my-vpc",
			url2:     "https://www.googleapis.com/compute/beta/projects/my-proj/global/networks/my-vpc",
			expected: true,
		},
		{
			name:     "different domains (compute.googleapis.com vs www.googleapis.com)",
			url1:     "https://compute.googleapis.com/compute/v1/projects/my-proj/global/networks/my-vpc",
			url2:     "https://www.googleapis.com/compute/v1/projects/my-proj/global/networks/my-vpc",
			expected: true,
		},
		{
			name:     "relative path vs full URL",
			url1:     "projects/my-proj/global/networks/my-vpc",
			url2:     "https://www.googleapis.com/compute/v1/projects/my-proj/global/networks/my-vpc",
			expected: true,
		},
		{
			name:     "different network names",
			url1:     "https://www.googleapis.com/compute/v1/projects/my-proj/global/networks/my-vpc",
			url2:     "https://www.googleapis.com/compute/v1/projects/my-proj/global/networks/other-vpc",
			expected: false,
		},
		{
			name:     "same network name in different projects (cross-project / Shared VPC safety)",
			url1:     "https://www.googleapis.com/compute/v1/projects/project-a/global/networks/my-vpc",
			url2:     "https://www.googleapis.com/compute/v1/projects/project-b/global/networks/my-vpc",
			expected: false,
		},
		{
			name:     "numeric project number vs project ID in relative instance URLs (ANE host.instance)",
			url1:     "projects/231279945827/zones/asia-east1-andromedath/instances/gke-node-1",
			url2:     "projects/arvindbright-gke-dev/zones/asia-east1-andromedath/instances/gke-node-1",
			expected: true,
		},
		{
			name:     "numeric project number in relative subnetwork URL vs staging_beta full URL (ANE subnetwork)",
			url1:     "projects/231279945827/regions/asia-east1/subnetworks/ane-cluster-subnet",
			url2:     "https://www.googleapis.com/compute/staging_beta/projects/arvindbright-gke-dev/regions/asia-east1/subnetworks/ane-cluster-subnet",
			expected: true,
		},
		{
			name:     "different numeric project numbers",
			url1:     "projects/111111111111/zones/us-central1-a/instances/gke-node-1",
			url2:     "projects/222222222222/zones/us-central1-a/instances/gke-node-1",
			expected: false,
		},
		{
			name:     "both empty",
			url1:     "",
			url2:     "",
			expected: true,
		},
		{
			name:     "one empty",
			url1:     "https://www.googleapis.com/compute/v1/projects/my-proj/global/networks/my-vpc",
			url2:     "",
			expected: false,
		},
		{
			name:     "malformed URL",
			url1:     "not-a-valid-gcp-url",
			url2:     "https://www.googleapis.com/compute/v1/projects/my-proj/global/networks/my-vpc",
			expected: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := equalResourceURLs(tc.url1, tc.url2)
			if got != tc.expected {
				t.Errorf("equalResourceURLs(%q, %q) = %v, want %v", tc.url1, tc.url2, got, tc.expected)
			}
			// Commutative check: equalResourceURLs(a, b) == equalResourceURLs(b, a)
			gotRev := equalResourceURLs(tc.url2, tc.url1)
			if gotRev != tc.expected {
				t.Errorf("equalResourceURLs(%q, %q) reversed = %v, want %v", tc.url2, tc.url1, gotRev, tc.expected)
			}
		})
	}
}

// TestUpdateInstanceAliasIPRanges_MultiInterfaceTargeting verifies that on a multi-NIC VM,
// UpdateInstanceAliasIPRanges correctly resolves and mutates alias IP ranges on the specific
// interface matching the provided network URL (e.g. mutating nic1 when targeting netB),
// without modifying or clobbering alias IP ranges on other interfaces (e.g. nic0 on netA).
func TestUpdateInstanceAliasIPRanges_MultiInterfaceTargeting(t *testing.T) {
	vals := DefaultTestClusterValues()
	gce, err := fakeGCECloud(vals)
	require.NoError(t, err)

	nodeName := "test-node-multi-nic"
	zone := vals.ZoneName
	providerID := fmt.Sprintf("gce://%s/%s/%s", gce.ProjectID(), zone, nodeName)

	netA := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/global/networks/net-a", gce.ProjectID())
	netB := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/global/networks/net-b", gce.ProjectID())

	err = gce.InsertInstance(
		gce.ProjectID(),
		zone,
		&ga.Instance{
			Name: nodeName,
			Zone: zone,
			NetworkInterfaces: []*ga.NetworkInterface{
				{
					Name:    "nic0",
					Network: netA,
				},
				{
					Name:    "nic1",
					Network: netB,
				},
			},
		},
	)
	require.NoError(t, err)

	mockInstances := gce.c.BetaInstances().(*cloud.MockBetaInstances)
	mockInstances.UpdateNetworkInterfaceHook = func(
		ctx context.Context,
		key *meta.Key,
		ifaceName string,
		iface *computebeta.NetworkInterface,
		m *cloud.MockBetaInstances,
		options ...cloud.Option,
	) error {
		m.Lock.Lock()
		defer m.Lock.Unlock()
		obj, ok := m.Objects[*key]
		if !ok {
			return fmt.Errorf("instance %v not found", key)
		}
		inst := obj.ToBeta()
		for _, ni := range inst.NetworkInterfaces {
			if ni.Name == ifaceName {
				ni.AliasIpRanges = iface.AliasIpRanges
				break
			}
		}
		m.Objects[*key] = &cloud.MockInstancesObj{Obj: inst}
		return nil
	}

	// Mutate netB: should only affect nic1
	err = gce.UpdateInstanceAliasIPRanges(context.Background(), providerID, netB, []string{"10.20.0.0/28"}, nil, "", nil)
	require.NoError(t, err)

	ifaces, err := gce.GetInstanceNetworkInterfaces(context.Background(), providerID)
	require.NoError(t, err)
	require.Len(t, ifaces, 2)
	assert.Empty(t, ifaces[0].AliasIpRanges, "nic0 should be untouched")
	require.Len(t, ifaces[1].AliasIpRanges, 1, "nic1 should have the new range")
	assert.Equal(t, "10.20.0.0/28", ifaces[1].AliasIpRanges[0].IpCidrRange)

	// Mutate netA: should only affect nic0
	err = gce.UpdateInstanceAliasIPRanges(context.Background(), providerID, netA, []string{"10.10.0.0/28"}, nil, "", nil)
	require.NoError(t, err)

	ifaces, err = gce.GetInstanceNetworkInterfaces(context.Background(), providerID)
	require.NoError(t, err)
	require.Len(t, ifaces, 2)
	assert.Equal(t, "10.10.0.0/28", ifaces[0].AliasIpRanges[0].IpCidrRange)
	require.Len(t, ifaces[1].AliasIpRanges, 1, "nic1 should still have its range")
}

// TestUpdateInstanceAliasIPRanges_CrossProjectSafety verifies that in Shared VPC or
// multi-tenant topologies, UpdateInstanceAliasIPRanges will not match an interface
// if the project in the network URL does not match the interface's network project,
// even if the VPC network name is identical.
func TestUpdateInstanceAliasIPRanges_CrossProjectSafety(t *testing.T) {
	vals := DefaultTestClusterValues()
	gce, err := fakeGCECloud(vals)
	require.NoError(t, err)

	nodeName := "test-node-cross-project"
	zone := vals.ZoneName
	providerID := fmt.Sprintf("gce://%s/%s/%s", gce.ProjectID(), zone, nodeName)

	hostProjectURL := "https://www.googleapis.com/compute/v1/projects/host-network-project/global/networks/my-vpc"
	serviceProjectURL := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/global/networks/my-vpc", gce.ProjectID())

	err = gce.InsertInstance(
		gce.ProjectID(),
		zone,
		&ga.Instance{
			Name: nodeName,
			Zone: zone,
			NetworkInterfaces: []*ga.NetworkInterface{
				{
					Name:    "nic0",
					Network: hostProjectURL,
				},
			},
		},
	)
	require.NoError(t, err)

	// Calling with same VPC name but wrong project ID must fail and not match nic0
	err = gce.UpdateInstanceAliasIPRanges(context.Background(), providerID, serviceProjectURL, []string{"10.96.0.0/28"}, nil, "", nil)
	require.Error(t, err)

	// Calling with the correct host project URL must succeed
	err = gce.UpdateInstanceAliasIPRanges(context.Background(), providerID, hostProjectURL, []string{"10.96.0.0/28"}, nil, "", nil)
	require.NoError(t, err)
}

func TestInterfaceIPv6Address(t *testing.T) {
	gce, err := fakeGCECloud(DefaultTestClusterValues())
	require.NoError(t, err)

	testcases := []struct {
		name string
		nic  *ga.NetworkInterface
		want string
	}{
		{
			name: "internal IPv6 address",
			nic: &ga.NetworkInterface{
				NetworkIP:   "10.1.1.1",
				StackType:   "IPV4_IPV6",
				Ipv6Address: "2001:2d00::0:1",
			},
			want: "2001:2d00::0:1",
		},
		{
			name: "external IPv6 address from access config",
			nic: &ga.NetworkInterface{
				NetworkIP:      "10.1.1.2",
				StackType:      "IPV4_IPV6",
				Ipv6AccessType: "EXTERNAL",
				Ipv6AccessConfigs: []*ga.AccessConfig{
					{ExternalIpv6: "2001:1900::0:2"},
				},
			},
			want: "2001:1900::0:2",
		},
		{
			name: "internal address takes precedence over access config",
			nic: &ga.NetworkInterface{
				Ipv6Address:    "2001:2d00::0:1",
				Ipv6AccessType: "EXTERNAL",
				Ipv6AccessConfigs: []*ga.AccessConfig{
					{ExternalIpv6: "2001:1900::0:2"},
				},
			},
			want: "2001:2d00::0:1",
		},
		{
			name: "access config ignored when access type is not EXTERNAL",
			nic: &ga.NetworkInterface{
				Ipv6AccessType: "INTERNAL",
				Ipv6AccessConfigs: []*ga.AccessConfig{
					{ExternalIpv6: "2001:1900::0:2"},
				},
			},
			want: "",
		},
		{
			name: "IPv4-only interface",
			nic: &ga.NetworkInterface{
				NetworkIP: "10.1.1.5",
				StackType: "IPV4",
			},
			want: "",
		},
		{
			name: "CIDR in the address slot is rejected",
			nic: &ga.NetworkInterface{
				Ipv6Address: "2001:db9::/96",
			},
			want: "",
		},
		{
			name: "IPv4 address in the IPv6 slot is rejected",
			nic: &ga.NetworkInterface{
				Ipv6Address: "10.1.1.1",
			},
			want: "",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, gce.InterfaceIPv6Address(tc.nic))
		})
	}

	// The bare address must not be confused with the /112 pod range that
	// GetIPV6Address derives from the same interface.
	nic := &ga.NetworkInterface{Ipv6Address: "2001:db9::110"}
	assert.Equal(t, "2001:db9::110", gce.InterfaceIPv6Address(nic))
	assert.Equal(t, "2001:db9::/112", gce.GetIPV6Address(nic).String())
}
