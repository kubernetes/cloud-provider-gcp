/*
Copyright 2023 The Kubernetes Authors.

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
	"testing"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	"github.com/google/go-cmp/cmp"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/cloud-provider-gcp/pkg/controller/testutil"
)

func TestPatchNodeMultiNetwork(t *testing.T) {
	testCases := []struct {
		desc            string
		fakeNodeHandler *testutil.FakeNodeHandler
		nodeChanges     func(node *v1.Node)
		wantNode        *v1.Node
		expectErr       bool
	}{
		{
			desc: "Update empty node",
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
					},
				},
				Clientset: fake.NewSimpleClientset(),
			},
			nodeChanges: func(node *v1.Node) {
				node.Annotations = map[string]string{
					networkv1.NorthInterfacesAnnotationKey: "[{\"network\":\"test\",\"ipAddress\":\"10.1.1.1\"}]",
					networkv1.MultiNetworkAnnotationKey:    "[{\"name\":\"test\",\"cidrs\":[\"172.11.1.0/32\"],\"scope\":\"host-local\"}]",
				}
				node.Status.Capacity = map[v1.ResourceName]resource.Quantity{
					"networking.gke.io.networks/test.IP": *resource.NewQuantity(1, resource.DecimalSI),
				}
			},
		},
		{
			desc: "Add to annotations",
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
							Annotations: map[string]string{
								"test": "abc",
							},
						},
					},
				},
				Clientset: fake.NewSimpleClientset(),
			},
			nodeChanges: func(node *v1.Node) {
				node.Annotations[networkv1.NorthInterfacesAnnotationKey] = "[{\"network\":\"test\",\"ipAddress\":\"10.1.1.1\"}]"
				node.Annotations[networkv1.MultiNetworkAnnotationKey] = "[{\"name\":\"test\",\"cidrs\":[\"172.11.1.0/32\"],\"scope\":\"host-local\"}]"
				node.Status.Capacity = map[v1.ResourceName]resource.Quantity{
					"networking.gke.io.networks/test.IP": *resource.NewQuantity(1, resource.DecimalSI),
				}
			},
		},
		{
			desc: "Add to capacity",
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Status: v1.NodeStatus{
							Capacity: map[v1.ResourceName]resource.Quantity{
								"CPU": *resource.NewQuantity(10, resource.DecimalSI),
							},
						},
					},
				},
				Clientset: fake.NewSimpleClientset(),
			},
			nodeChanges: func(node *v1.Node) {
				node.Annotations = map[string]string{
					networkv1.NorthInterfacesAnnotationKey: "[{\"network\":\"test\",\"ipAddress\":\"10.1.1.1\"}]",
					networkv1.MultiNetworkAnnotationKey:    "[{\"name\":\"test\",\"cidrs\":[\"172.11.1.0/32\"],\"scope\":\"host-local\"}]",
				}
				node.Status.Capacity["networking.gke.io.networks/test.IP"] = *resource.NewQuantity(1, resource.DecimalSI)
			},
		},
		{
			desc: "[invalid] update node spec",
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
					},
				},
				Clientset: fake.NewSimpleClientset(),
			},
			nodeChanges: func(node *v1.Node) {
				node.Spec.PodCIDR = "1.1.1.0/24"
			},
			expectErr: true,
		},
		{
			desc: "remove capacity",
			fakeNodeHandler: &testutil.FakeNodeHandler{
				Existing: []*v1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node0",
						},
						Status: v1.NodeStatus{
							Capacity: map[v1.ResourceName]resource.Quantity{
								"CPU":                                *resource.NewQuantity(10, resource.DecimalSI),
								"networking.gke.io.networks/test.IP": *resource.NewQuantity(1, resource.DecimalSI),
							},
						},
					},
				},
				Clientset: fake.NewSimpleClientset(),
			},
			nodeChanges: func(node *v1.Node) {
				delete(node.Status.Capacity, "networking.gke.io.networks/test.IP")
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			// setup
			newNode := tc.fakeNodeHandler.Existing[0].DeepCopy()
			tc.nodeChanges(newNode)

			// test
			err := PatchNodeMultiNetwork(tc.fakeNodeHandler, newNode)
			if err != nil {
				t.Fatalf("unexpected error %v", err)
			}
			gotNode := tc.fakeNodeHandler.GetUpdatedNodesCopy()[0]
			diff := cmp.Diff(newNode, gotNode)
			if diff != "" && !tc.expectErr {
				t.Fatalf("PatchNodeMultiNetwork() node not updated (-want +got) = %s", diff)
			} else if diff == "" && tc.expectErr {
				t.Fatalf("PatchNodeMultiNetwork() expected error but got pass")
			}
		})
	}
}

func TestPatchNodeMultiNetworkIPCapacity(t *testing.T) {
	ipA := v1.ResourceName("networking.gke.io.networks/net-a.IP")
	ipB := v1.ResourceName("networking.gke.io.networks/net-b.IP")
	dev := v1.ResourceName("networking.gke.io.networks/dpdk-dev")
	qty := func(v int64) resource.Quantity { return *resource.NewQuantity(v, resource.DecimalSI) }

	testCases := []struct {
		desc        string
		existingCap v1.ResourceList
		desiredCap  v1.ResourceList
		wantCap     v1.ResourceList
		wantPatches int
	}{
		{
			desc:        "add and update .IP capacity while preserving non-.IP resources",
			existingCap: v1.ResourceList{v1.ResourceCPU: qty(4), v1.ResourcePods: qty(110), dev: qty(1), ipA: qty(16)},
			desiredCap:  v1.ResourceList{ipA: qty(128), ipB: qty(32768)},
			wantCap:     v1.ResourceList{v1.ResourceCPU: qty(4), v1.ResourcePods: qty(110), dev: qty(1), ipA: qty(128), ipB: qty(32768)},
			wantPatches: 1,
		},
		{
			desc:        "delete stale .IP keys with null without touching device keys",
			existingCap: v1.ResourceList{v1.ResourceCPU: qty(4), dev: qty(1), ipA: qty(128), ipB: qty(32768)},
			desiredCap:  v1.ResourceList{ipA: qty(128)},
			wantCap:     v1.ResourceList{v1.ResourceCPU: qty(4), dev: qty(1), ipA: qty(128)},
			wantPatches: 1,
		},
		{
			desc:        "noop when desired .IP keys match existing",
			existingCap: v1.ResourceList{v1.ResourceCPU: qty(4), ipA: qty(128)},
			desiredCap:  v1.ResourceList{ipA: qty(128)},
			wantCap:     v1.ResourceList{v1.ResourceCPU: qty(4), ipA: qty(128)},
			wantPatches: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			handler := &testutil.FakeNodeHandler{
				Existing:  []*v1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node0"}, Status: v1.NodeStatus{Capacity: tc.existingCap.DeepCopy()}}},
				Clientset: fake.NewSimpleClientset(),
			}
			if err := PatchNodeMultiNetworkIPCapacity(handler, "node0", tc.existingCap, tc.desiredCap); err != nil {
				t.Fatalf("PatchNodeMultiNetworkIPCapacity() unexpected error: %v", err)
			}
			if handler.RequestCount != tc.wantPatches {
				t.Fatalf("patch requests = %d, want %d", handler.RequestCount, tc.wantPatches)
			}
			if tc.wantPatches > 0 {
				if diff := cmp.Diff(tc.wantCap, handler.GetUpdatedNodesCopy()[0].Status.Capacity); diff != "" {
					t.Fatalf("capacity mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}
}

func TestHasDPv2UnifiedCNIToken(t *testing.T) {
	testCases := []struct {
		desc  string
		node  *v1.Node
		token string
		want  bool
	}{
		{
			desc:  "nil node",
			node:  nil,
			token: DPv2UnifiedCNIMNIPv6Token,
			want:  false,
		},
		{
			desc:  "empty token",
			node:  &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{DPv2UnifiedCNILabelKey: "mn-ipv6"}}},
			token: "",
			want:  false,
		},
		{
			desc:  "missing labels map",
			node:  &v1.Node{},
			token: DPv2UnifiedCNIMNIPv6Token,
			want:  false,
		},
		{
			desc:  "missing label key",
			node:  &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"other": "mn-ipv6"}}},
			token: DPv2UnifiedCNIMNIPv6Token,
			want:  false,
		},
		{
			desc:  "empty label value",
			node:  &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{DPv2UnifiedCNILabelKey: ""}}},
			token: DPv2UnifiedCNIMNIPv6Token,
			want:  false,
		},
		{
			desc:  "exact single token",
			node:  &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{DPv2UnifiedCNILabelKey: "mn-ipv6"}}},
			token: DPv2UnifiedCNIMNIPv6Token,
			want:  true,
		},
		{
			desc:  "underscore delimited list containing token",
			node:  &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{DPv2UnifiedCNILabelKey: "cni-migration_mn-migration_mn-ipv6"}}},
			token: DPv2UnifiedCNIMNIPv6Token,
			want:  true,
		},
		{
			desc:  "underscore delimited list without token",
			node:  &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{DPv2UnifiedCNILabelKey: "cni-migration_mn-migration"}}},
			token: DPv2UnifiedCNIMNIPv6Token,
			want:  false,
		},
		{
			desc:  "partial substring does not match",
			node:  &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{DPv2UnifiedCNILabelKey: "mn-ipv6-v2_ipv6"}}},
			token: DPv2UnifiedCNIMNIPv6Token,
			want:  false,
		},
		{
			desc:  "comma delimiter does not match",
			node:  &v1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{DPv2UnifiedCNILabelKey: "cni-migration,mn-ipv6"}}},
			token: DPv2UnifiedCNIMNIPv6Token,
			want:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := HasDPv2UnifiedCNIToken(tc.node, tc.token); got != tc.want {
				t.Fatalf("HasDPv2UnifiedCNIToken() = %v, want %v", got, tc.want)
			}
		})
	}
}
