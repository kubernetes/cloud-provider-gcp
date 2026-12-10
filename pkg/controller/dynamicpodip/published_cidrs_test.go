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
	"slices"
	"sync"
	"testing"
	"time"

	compute "google.golang.org/api/compute/v0.beta"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	nncfake "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/clientset/versioned/fake"
	nncinformers "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/informers/externalversions"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	clocktesting "k8s.io/utils/clock/testing"
)

func TestPublishedPodCIDRStore(t *testing.T) {
	store := NewPublishedPodCIDRStore()
	if _, synced := store.Get("node-a"); synced {
		t.Fatalf("expected unsynced before first Update")
	}

	var notifications []string
	store.RegisterListener(func(nodeName string) {
		notifications = append(notifications, nodeName)
	})

	// Initial empty update still marks synced and notifies listeners once.
	store.Update("node-a", nil)
	got, synced := store.Get("node-a")
	if !synced || len(got) != 0 {
		t.Fatalf("Get(node-a) = (%v, %v), want (empty, true)", got, synced)
	}
	if len(notifications) != 1 || notifications[0] != "node-a" {
		t.Fatalf("notifications = %v, want [node-a]", notifications)
	}

	// Identical repeat update must not fire listeners again.
	store.Update("node-a", map[string][]string{})
	if len(notifications) != 1 {
		t.Fatalf("expected no notification on unchanged empty update, got %v", notifications)
	}

	// Non-empty update notifies and returns an isolated copy.
	store.Update("node-a", map[string][]string{"net-b": {"10.1.0.0/24"}})
	got, synced = store.Get("node-a")
	if !synced || !slices.Equal(got["net-b"], []string{"10.1.0.0/24"}) {
		t.Fatalf("Get(node-a) = (%v, %v), want net-b=[10.1.0.0/24]", got, synced)
	}
	got["net-b"][0] = "mutated"
	again, _ := store.Get("node-a")
	if again["net-b"][0] != "10.1.0.0/24" {
		t.Fatalf("store was mutated through Get slice: %v", again)
	}
	if len(notifications) != 2 {
		t.Fatalf("expected notification after CIDR change, got %v", notifications)
	}

	// Late-registered listener receives replay of already-synced nodes.
	var replayed []string
	store.RegisterListener(func(nodeName string) {
		replayed = append(replayed, nodeName)
	})
	if !slices.Equal(replayed, []string{"node-a"}) {
		t.Fatalf("replayed = %v, want [node-a]", replayed)
	}

	// Delete removes node-a from the store.
	store.Delete("node-a")
	if _, synced := store.Get("node-a"); synced {
		t.Fatalf("expected unsynced after Delete")
	}

	// Empty slices are omitted and slices are canonicalized by sorting so
	// equivalent sets in different orders do not re-trigger listeners.
	store.Update("node-b", map[string][]string{"net-b": {"10.2.0.0/24", "10.1.0.0/24"}})
	beforeCount := len(notifications)
	store.Update("node-b", map[string][]string{"net-b": {"10.1.0.0/24", "10.2.0.0/24"}, "empty-net": {}})
	if len(notifications) != beforeCount {
		t.Fatalf("expected no notification on reordered/empty-slice update, got notifications=%v", notifications)
	}
	gotB, syncedB := store.Get("node-b")
	if !syncedB || !slices.Equal(gotB["net-b"], []string{"10.1.0.0/24", "10.2.0.0/24"}) {
		t.Fatalf("Get(node-b) = (%v, %v), want sorted net-b CIDRs", gotB, syncedB)
	}
	if _, hasEmpty := gotB["empty-net"]; hasEmpty {
		t.Fatalf("expected empty-net slice to be omitted, got %v", gotB)
	}

	// Clearing all keys matches passing nil or empty slices.
	store.Update("node-b", map[string][]string{})
	if len(notifications) != beforeCount+1 {
		t.Fatalf("expected notification when clearing non-empty store entry, got %v", notifications)
	}
	store.Update("node-b", map[string][]string{"empty-net": nil})
	if len(notifications) != beforeCount+1 {
		t.Fatalf("expected no notification when empty entry stays empty, got %v", notifications)
	}
}

func TestStatusController_ExternalIPAMExcludedAndStoreUpdated(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name         string
		ipamMode     *networkv1.IPAMModeType
		ipamMode6    *networkv1.IPAMModeType
		externalDHCP *bool
		stackType    networkv1.StackType
		nic1IPv4     bool
		nic1IPv6     string
		wantNNC      bool
		wantCIDRs    []string
	}{
		{
			name:      "external IPv4 L3 network neither wants NNC nor publishes alias range",
			ipamMode:  ptr.To(networkv1.ExternalMode),
			stackType: networkv1.IPv4StackType,
			nic1IPv4:  true,
			wantNNC:   false,
		},
		{
			name:         "external DHCPv4 L3 network neither wants NNC nor publishes alias range",
			externalDHCP: ptr.To(true),
			stackType:    networkv1.IPv4StackType,
			nic1IPv4:     true,
			wantNNC:      false,
		},
		{
			name:      "external IPv6 L3 network neither wants NNC nor publishes /112",
			ipamMode6: ptr.To(networkv1.ExternalMode),
			stackType: networkv1.IPv6StackType,
			nic1IPv4:  false,
			nic1IPv6:  testNIC1IPv6,
			wantNNC:   false,
		},
		{
			name:      "dual-stack network with external IPv4 and internal IPv6 publishes only IPv6 /112",
			ipamMode:  ptr.To(networkv1.ExternalMode),
			stackType: networkv1.DualStackType,
			nic1IPv4:  true,
			nic1IPv6:  testNIC1IPv6,
			wantNNC:   true,
			wantCIDRs: []string{cidrKey("default", testDefaultPod), cidrKey(testNetworkB, testNIC1IPv6Pods)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := ipv6Fixture(ctx, t, tc.stackType, true, "", tc.nic1IPv6)
			if !tc.nic1IPv4 {
				inst, err := f.fakeGCE.Compute().Instances().Get(ctx, meta.ZonalKey(testNodeName, testZone))
				if err != nil {
					t.Fatalf("Failed to get fake GCE instance: %v", err)
				}
				inst.NetworkInterfaces[1].AliasIpRanges = nil
			}
			nw := readyL3Network(testNetworkB, testGNPB)
			nw.Spec.StackType = tc.stackType
			nw.Spec.IPAMMode = tc.ipamMode
			nw.Spec.IPAMMode6 = tc.ipamMode6
			nw.Spec.ExternalDHCP4 = tc.externalDHCP
			f.networkResolver.UpsertNetwork(nw)

			if err := f.statusCtrl.syncNode(testNodeName); err != nil {
				t.Fatalf("syncNode failed: %v", err)
			}

			nnc, ok := getNNC(ctx, t, f)
			if ok != tc.wantNNC {
				t.Fatalf("NNC present = %v, want %v", ok, tc.wantNNC)
			}
			if tc.wantNNC {
				if got := publishedCIDRs(nnc); !slices.Equal(got, sortedCopy(tc.wantCIDRs)) {
					t.Fatalf("published CIDRs = %v, want %v", got, sortedCopy(tc.wantCIDRs))
				}
			}

			byNet, synced := f.statusCtrl.PublishedCIDRs().Get(testNodeName)
			if !synced {
				t.Fatalf("expected PublishedCIDRs to be synced after syncNode")
			}
			if !tc.wantNNC && len(byNet[testNetworkB]) != 0 {
				t.Fatalf("expected no published CIDRs for external network %s, got %v", testNetworkB, byNet[testNetworkB])
			}

			if err := f.kubeClient.CoreV1().Nodes().Delete(ctx, testNodeName, metav1.DeleteOptions{}); err != nil {
				t.Fatalf("failed to delete node %q: %v", testNodeName, err)
			}
			if err := f.statusCtrl.syncNode(testNodeName); err != nil {
				t.Fatalf("syncNode after node delete failed: %v", err)
			}
			if _, stillSynced := f.statusCtrl.PublishedCIDRs().Get(testNodeName); stillSynced {
				t.Fatalf("expected PublishedCIDRs to be removed on node delete")
			}
		})
	}
}

func TestNICEffectiveStackType_NetworkIPOnly(t *testing.T) {
	ifaces := toNetworkInterfaces([]*compute.NetworkInterface{
		{Name: "nic1", NetworkIP: "10.0.0.2"},
		{Name: "nic2", Ipv6Address: testNIC1IPv6},
		{Name: "nic3", NetworkIP: "10.0.0.3", Ipv6Address: testNIC1IPv6},
		{Name: "nic4"},
	})
	wants := []struct {
		want networkv1.StackType
		ok   bool
	}{
		{networkv1.IPv4StackType, true},
		{networkv1.IPv6StackType, true},
		{networkv1.DualStackType, true},
		{"", false},
	}
	for i, w := range wants {
		got, ok := ifaces[i].effectiveStackType()
		if got != w.want || ok != w.ok {
			t.Errorf("ifaces[%d].effectiveStackType() = (%q, %v), want (%q, %v)", i, got, ok, w.want, w.ok)
		}
	}
}

// TestStatusController_DeleteSerializedThroughWorkqueue reproduces a Node
// deletion occurring while an in-flight syncNode is blocked in ForceGet and
// verifies the workqueue serializes store deletion after updatePublishedCIDRs
// so the deleted node is never resurrected in PublishedPodCIDRStore.
func TestStatusController_DeleteSerializedThroughWorkqueue(t *testing.T) {
	ctx := context.Background()
	stopCh := make(chan struct{})
	defer close(stopCh)

	kubeClient := k8sfake.NewSimpleClientset()
	nncClient := nncfake.NewSimpleClientset()
	nncInformerFactory := nncinformers.NewSharedInformerFactory(nncClient, 0)
	nodeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	nodeInformer := nodeInformerFactory.Core().V1().Nodes()

	enteredForceGet := make(chan struct{})
	releaseForceGet := make(chan struct{})
	var enterOnce sync.Once
	loader := func(context.Context, string) ([]*networkInterface, error) {
		enterOnce.Do(func() {
			close(enteredForceGet)
			<-releaseForceGet
		})
		return []*networkInterface{{
			Name:          "nic0",
			Network:       testNetworkURL,
			Subnetwork:    "default",
			AliasIPRanges: []aliasIPRange{{IPCIDRRange: testDefaultPod}},
		}}, nil
	}

	store := NewPublishedPodCIDRStore()
	firstUpdate := make(chan struct{})
	var updateOnce sync.Once
	store.RegisterListener(func(nodeName string) {
		if nodeName == testNodeName {
			updateOnce.Do(func() { close(firstUpdate) })
		}
	})

	fakeClock := clocktesting.NewFakeClock(time.Now())
	gceCache := NewGCECache(loader, 10*time.Second, fakeClock)
	ctrl := NewStatusController(
		kubeClient,
		nncClient,
		nncInformerFactory.Networking().V1().NodeNetworkConfigs().Lister(),
		nodeInformer,
		nil,
		gceCache,
		fakeClock,
		nil,
		true,
		store,
	)

	nodeInformerFactory.Start(stopCh)
	nncInformerFactory.Start(stopCh)
	go ctrl.Run(1, stopCh)

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: testNodeName, UID: testNodeUID},
		Spec:       corev1.NodeSpec{ProviderID: testProviderID},
	}
	if _, err := kubeClient.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create node: %v", err)
	}

	// Wait until syncNode is actively in-flight inside ForceGet.
	select {
	case <-enteredForceGet:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight ForceGet")
	}

	// Delete the Node while the first syncNode is paused, and wait for the
	// informer cache to observe deletion (meaning DeleteFunc queued the key).
	if err := kubeClient.CoreV1().Nodes().Delete(ctx, testNodeName, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("failed to delete node: %v", err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		_, err := nodeInformer.Lister().Get(testNodeName)
		return apierrors.IsNotFound(err), nil
	}); err != nil {
		t.Fatalf("timed out waiting for node deletion in lister: %v", err)
	}

	// Unblock the in-flight syncNode: it will call updatePublishedCIDRs first,
	// and the queued delete sync must then run after it to evict testNodeName.
	close(releaseForceGet)
	select {
	case <-firstUpdate:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first syncNode store update")
	}

	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		_, synced := store.Get(testNodeName)
		return !synced && ctrl.queue.Len() == 0, nil
	}); err != nil {
		t.Fatalf("expected deleted node to stay evicted from PublishedPodCIDRStore: %v", err)
	}
}
