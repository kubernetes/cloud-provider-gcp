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
	"regexp"
	"strings"
	"testing"
	"time"

	nncv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/nodenetworkconfig/v1"
	nncfake "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/clientset/versioned/fake"
	nncinformers "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/informers/externalversions"
	gcloud "github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	computebeta "google.golang.org/api/compute/v0.beta"
	computepreview "google.golang.org/api/compute/v1.preview"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	gce "k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/utils/clock"
)

func TestNewPodIPBackendSelection(t *testing.T) {
	b1, err := newPodIPBackend(Options{}, nil)
	if err != nil {
		t.Fatalf("unexpected error for empty backend: %v", err)
	}
	if _, ok := b1.(*aliasRangesBackend); !ok {
		t.Fatalf("expected *aliasRangesBackend for empty backend, got %T", b1)
	}

	b2, err := newPodIPBackend(Options{PodIPBackend: BackendTypeAliasRanges}, nil)
	if err != nil {
		t.Fatalf("unexpected error for %q backend: %v", BackendTypeAliasRanges, err)
	}
	if _, ok := b2.(*aliasRangesBackend); !ok {
		t.Fatalf("expected *aliasRangesBackend for %q, got %T", BackendTypeAliasRanges, b2)
	}

	b3, err := newPodIPBackend(Options{PodIPBackend: BackendTypeANE}, nil)
	if err != nil {
		t.Fatalf("unexpected error for %q backend: %v", BackendTypeANE, err)
	}
	if _, ok := b3.(*aneBackend); !ok {
		t.Fatalf("expected *aneBackend for %q, got %T", BackendTypeANE, b3)
	}

	if _, err := newPodIPBackend(Options{PodIPBackend: "invalid-mode"}, nil); err == nil {
		t.Fatalf("expected error for unsupported backend type, got nil")
	}
}

func newFakeGCEWithDefaultInstance(t *testing.T, initialCIDRs ...string) *gce.Cloud {
	t.Helper()
	testSubnetworkURL := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/us-central1/subnetworks/default", testProject)
	testClusterValues := gce.DefaultTestClusterValues()
	testClusterValues.ProjectID = testProject
	testClusterValues.ZoneName = testZone
	testClusterValues.NetworkURL = testNetworkURL
	testClusterValues.SubnetworkURL = testSubnetworkURL
	fakeGCE := gce.NewFakeGCECloud(testClusterValues)

	var aliasRanges []*computebeta.AliasIpRange
	for _, cidr := range initialCIDRs {
		aliasRanges = append(aliasRanges, &computebeta.AliasIpRange{IpCidrRange: cidr})
	}

	mockInstances, ok := fakeGCE.Compute().BetaInstances().(*gcloud.MockBetaInstances)
	if !ok {
		t.Fatalf("Failed to cast BetaInstances to MockBetaInstances")
	}
	instanceKey := meta.ZonalKey(testNodeName, testZone)
	mockInstances.Objects[*instanceKey] = &gcloud.MockInstancesObj{
		Obj: &computebeta.Instance{
			Name: testNodeName,
			Zone: testZone,
			NetworkInterfaces: []*computebeta.NetworkInterface{
				{
					Name:          "nic0",
					Network:       testNetworkURL,
					Subnetwork:    fakeGCE.SubnetworkURL(),
					AliasIpRanges: aliasRanges,
				},
			},
		},
	}
	return fakeGCE
}

func TestANEBackendGetNetworkInterfaces(t *testing.T) {
	ctx := context.Background()

	// Verify that if GetInstanceNetworkInterfaces fails (e.g. VM not
	// found), GetNetworkInterfaces returns the error instead of falling
	// back to an empty synthetic interface.
	emptyFakeGCE := gce.NewFakeGCECloud(gce.DefaultTestClusterValues())
	if _, err := NewANEBackend(emptyFakeGCE).GetNetworkInterfaces(ctx, testProviderID); err == nil {
		t.Fatalf("expected error when VM instance does not exist, got nil")
	}

	fakeGCE := newFakeGCEWithDefaultInstance(t)
	backend := NewANEBackend(fakeGCE)

	// Add an active ANE
	err := fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:       "ane-active-1",
		Subnetwork: fakeGCE.SubnetworkURL(),
		Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			DefaultANEAliasNameIPv4: {
				EffectiveIpAddress: "10.128.0.10",
			},
		},
	})
	if err != nil {
		t.Fatalf("Create active ANE: %v", err)
	}

	// Add a creating/inactive ANE (should be skipped)
	err = fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:       "ane-creating-2",
		Subnetwork: fakeGCE.SubnetworkURL(),
		Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateCreating},
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			DefaultANEAliasNameIPv4: {
				EffectiveIpAddress: "10.128.0.20",
			},
		},
	})
	if err != nil {
		t.Fatalf("Create inactive ANE: %v", err)
	}

	// Add an active ANE with a non-matching Subnetwork (should be skipped
	// and not silently attributed to nic0).
	err = fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:       "ane-unmatched-subnet-3",
		Subnetwork: "https://www.googleapis.com/compute/v1/projects/test-project/regions/us-central1/subnetworks/other-subnet",
		Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			DefaultANEAliasNameIPv4: {
				EffectiveIpAddress: "10.128.0.30",
			},
		},
	})
	if err != nil {
		t.Fatalf("Create unmatched-subnet ANE: %v", err)
	}

	ifaces, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces: %v", err)
	}

	if len(ifaces) != 1 {
		t.Fatalf("expected 1 interface, got %d", len(ifaces))
	}
	if len(aneCIDRs(ifaces[0])) != 1 {
		t.Fatalf("expected 1 ANE CIDR, got %d: %v", len(aneCIDRs(ifaces[0])), aneCIDRs(ifaces[0]))
	}
	expectedCIDR := "10.128.0.10/32"
	if aneCIDRs(ifaces[0])[0] != expectedCIDR {
		t.Fatalf("expected %q, got %q", expectedCIDR, aneCIDRs(ifaces[0])[0])
	}
	if aneName(ifaces[0], expectedCIDR) != "ane-active-1" {
		t.Fatalf("expected ANENames[%q] = %q, got %q", expectedCIDR, "ane-active-1", aneName(ifaces[0], expectedCIDR))
	}
	if !ifaces[0].HasTransientANE {
		t.Fatalf("expected HasTransientANE to be true when CREATING ANE is present")
	}

	// Verify that an initial allocation on the VM's aliasIpRanges is
	// preserved in AliasIPRanges alongside subsequent ANEs in ANEs,
	// including when GCE normalizes Host.Instance and Subnetwork on the ANE
	// to use a numeric project number (e.g. "projects/231279945827/...").
	fakeGCEWithInitial := newFakeGCEWithDefaultInstance(t, "10.100.0.0/28")
	if err := fakeGCEWithInitial.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name: "ane-active-1",
		Host: &computepreview.AliasNetworkEndpointHost{
			Instance: fmt.Sprintf("projects/231279945827/zones/%s/instances/%s", testZone, testNodeName),
		},
		Subnetwork: "projects/231279945827/regions/us-central1/subnetworks/default",
		Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			DefaultANEAliasNameIPv4: {
				EffectiveIpAddress: "10.128.0.10",
			},
		},
	}); err != nil {
		t.Fatalf("Create active ANE: %v", err)
	}

	ifacesWithInitial, err := NewANEBackend(fakeGCEWithInitial).GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces with initial alias IP range: %v", err)
	}
	if len(ifacesWithInitial) != 1 {
		t.Fatalf("expected 1 interface, got %d", len(ifacesWithInitial))
	}
	if len(ifacesWithInitial[0].AliasIPRanges) != 1 || ifacesWithInitial[0].AliasIPRanges[0].IPCIDRRange != "10.100.0.0/28" {
		t.Fatalf("expected initial VM AliasIPRanges [10.100.0.0/28], got %v", ifacesWithInitial[0].AliasIPRanges)
	}
	if len(aneCIDRs(ifacesWithInitial[0])) != 1 || aneCIDRs(ifacesWithInitial[0])[0] != "10.128.0.10/32" {
		t.Fatalf("expected ANECIDRs [10.128.0.10/32], got %v", aneCIDRs(ifacesWithInitial[0]))
	}
}

func TestANEBackendMutateAdditionsAndRemovals(t *testing.T) {
	ctx := context.Background()
	fakeGCE := newFakeGCEWithDefaultInstance(t)

	backend := NewANEBackend(fakeGCE)

	// Mutate: Add 2 ANEs
	err := backend.Mutate(ctx, testProviderID, testNetworkURL, []string{"/32", "/32"}, nil, rangeSelection{})
	if err != nil {
		t.Fatalf("Mutate additions: %v", err)
	}

	anes, err := fakeGCE.ListAliasNetworkEndpoints(ctx, testProviderID)
	if err != nil {
		t.Fatalf("ListAliasNetworkEndpoints: %v", err)
	}
	if len(anes) != 2 {
		t.Fatalf("expected 2 endpoints in fakeGCE, got %d", len(anes))
	}
	for _, ep := range anes {
		if ep.Description != DefaultANEDescription {
			t.Errorf("expected Description %q, got %q", DefaultANEDescription, ep.Description)
		}
		if _, ok := ep.Aliases[DefaultANEAliasNameIPv4]; !ok {
			t.Errorf("expected alias key %q in %v", DefaultANEAliasNameIPv4, ep.Aliases)
		}
	}

	ifaces, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces: %v", err)
	}
	if len(aneCIDRs(ifaces[0])) != 2 {
		t.Fatalf("expected 2 ANE CIDRs, got %d", len(aneCIDRs(ifaces[0])))
	}

	// Mutate: Remove 1 ANE
	toRemove := aneCIDRs(ifaces[0])[0]
	err = backend.Mutate(ctx, testProviderID, testNetworkURL, nil, []string{toRemove}, rangeSelection{})
	if err != nil {
		t.Fatalf("Mutate removals: %v", err)
	}

	ifacesAfter, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces after removal: %v", err)
	}
	if len(aneCIDRs(ifacesAfter[0])) != 1 {
		t.Fatalf("expected 1 ANE CIDR remaining, got %d", len(aneCIDRs(ifacesAfter[0])))
	}
	if aneCIDRs(ifacesAfter[0])[0] == toRemove {
		t.Fatalf("expected CIDR %q to be removed", toRemove)
	}
}

func TestANEControllerReconcileFlow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	kubeClient := k8sfake.NewSimpleClientset()
	nncClient := nncfake.NewSimpleClientset()

	nodeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	nodeInformer := nodeInformerFactory.Core().V1().Nodes()

	nncInformerFactory := nncinformers.NewSharedInformerFactory(nncClient, 0)
	nncInformer := nncInformerFactory.Networking().V1().NodeNetworkConfigs()

	fakeGCE := newFakeGCEWithDefaultInstance(t)
	backend := NewANEBackend(fakeGCE)

	loader := func(ctx context.Context, providerID string) ([]*networkInterface, error) {
		return backend.GetNetworkInterfaces(ctx, providerID)
	}
	gceCache := NewGCECache(loader, 10*time.Second, clock.RealClock{})

	statusCtrl := NewStatusController(
		kubeClient,
		nncClient,
		nncInformer.Lister(),
		nodeInformer,
		fakeGCE,
		gceCache,
		clock.RealClock{},
		nil,  // no multi-networking: nic0 is the default network
		true, // ANEs imply the spec controller, so every node wants an NNC
		nil,
	)

	specCtrl := NewSpecController(
		kubeClient,
		nncClient,
		nncInformer,
		nodeInformer,
		fakeGCE,
		gceCache,
		statusCtrl,
		nil,
		backend,
		nil,
	)

	// Create Node
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
		Spec: corev1.NodeSpec{
			ProviderID: testProviderID,
		},
	}
	if _, err := kubeClient.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Create Node: %v", err)
	}
	if err := nodeInformer.Informer().GetStore().Add(node); err != nil {
		t.Fatalf("Add Node to cache: %v", err)
	}

	// Create NNC requesting 2 Pod IPs
	nnc := &nncv1.NodeNetworkConfig{
		ObjectMeta: metav1.ObjectMeta{Name: testNodeName},
		Spec: nncv1.NodeNetworkConfigSpec{
			Allocations: []nncv1.Allocation{
				{Network: "default", Pods: 2},
			},
		},
	}
	if _, err := nncClient.NetworkingV1().NodeNetworkConfigs().Create(ctx, nnc, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Create NNC: %v", err)
	}
	if err := nncInformer.Informer().GetStore().Add(nnc); err != nil {
		t.Fatalf("Add NNC to cache: %v", err)
	}

	// Run spec controller sync
	if err := specCtrl.syncNode(testNodeName); err != nil {
		t.Fatalf("SpecCtrl.syncNode: %v", err)
	}

	// Verify 2 ANEs were created
	anes, err := fakeGCE.ListAliasNetworkEndpoints(ctx, testProviderID)
	if err != nil {
		t.Fatalf("ListAliasNetworkEndpoints: %v", err)
	}
	if len(anes) != 2 {
		t.Fatalf("expected 2 ANEs created in fakeGCE, got %d", len(anes))
	}

	// Run status controller sync
	if err := statusCtrl.syncNode(testNodeName); err != nil {
		t.Fatalf("StatusCtrl.syncNode: %v", err)
	}

	// Check NNC Status
	updatedNNC, err := nncClient.NetworkingV1().NodeNetworkConfigs().Get(ctx, testNodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get NNC: %v", err)
	}
	if len(updatedNNC.Status.PodCIDRs) != 2 {
		t.Fatalf("expected 2 PodCIDRs in status, got %d: %v", len(updatedNNC.Status.PodCIDRs), updatedNNC.Status.PodCIDRs)
	}

	for _, cidr := range updatedNNC.Status.PodCIDRs {
		if cidr.Condition == nil || cidr.Condition.Status != metav1.ConditionTrue {
			t.Errorf("expected PodCIDR %q condition to be True, got %v", cidr.CIDR, cidr.Condition)
		}
		if cidr.ReusePolicy != nncv1.PodCIDRTypeNonReusable {
			t.Errorf("expected PodCIDR %q ReusePolicy %q, got %q", cidr.CIDR, nncv1.PodCIDRTypeNonReusable, cidr.ReusePolicy)
		}
		if !strings.HasPrefix(cidr.Id, "ane-") {
			t.Errorf("expected PodCIDR %q Id to be ANE resource name (ane-...), got %q", cidr.CIDR, cidr.Id)
		}
	}

	// Verify transient ANE handling in status and spec controllers:
	// 1. If an ANE is in CREATING/DELETING state, statusCtrl.syncNode still
	//    publishes the ANEs that are ACTIVE, and returns *transientANEError
	//    so that the node is requeued for the rest (see ane_progress_test.go).
	// 2. specCtrl.syncNode also returns *transientANEError, invalidates
	//    gceCache, and does not allocate duplicate ANEs.
	if err := fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:       "ane-transient-creating",
		Subnetwork: fakeGCE.SubnetworkURL(),
		Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateCreating},
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			DefaultANEAliasNameIPv4: {
				EffectiveIpAddress: "10.128.0.99",
			},
		},
	}); err != nil {
		t.Fatalf("Create transient ANE: %v", err)
	}
	statusErr := statusCtrl.syncNode(testNodeName)
	if statusErr == nil {
		t.Fatalf("expected statusCtrl.syncNode to return error for transient CREATING ANE, got nil")
	}
	if _, ok := statusErr.(*transientANEError); !ok {
		t.Fatalf("expected *transientANEError from statusCtrl.syncNode, got %T: %v", statusErr, statusErr)
	}
	nncDuringTransient, err := nncClient.NetworkingV1().NodeNetworkConfigs().Get(ctx, testNodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get NNC during transient: %v", err)
	}
	if len(nncDuringTransient.Status.PodCIDRs) != 2 {
		t.Fatalf("expected the 2 ACTIVE PodCIDRs to stay published while another ANE is CREATING, got %d: %v", len(nncDuringTransient.Status.PodCIDRs), nncDuringTransient.Status.PodCIDRs)
	}
	specErr := specCtrl.syncNode(testNodeName)
	if specErr == nil {
		t.Fatalf("expected specCtrl.syncNode to return error for transient CREATING ANE, got nil")
	}
	if _, ok := specErr.(*transientANEError); !ok {
		t.Fatalf("expected *transientANEError from specCtrl.syncNode, got %T: %v", specErr, specErr)
	}
	// Ensure specCtrl did not allocate any additional ANEs while transient ANE was present
	anesDuringTransient, err := fakeGCE.ListAliasNetworkEndpoints(ctx, testProviderID)
	if err != nil {
		t.Fatalf("ListAliasNetworkEndpoints during transient: %v", err)
	}
	if len(anesDuringTransient) != 3 { // 2 active + 1 transient
		t.Fatalf("expected 3 ANEs (2 active + 1 transient), got %d", len(anesDuringTransient))
	}
	if err := fakeGCE.DeleteAliasNetworkEndpoint(ctx, testProviderID, "ane-transient-creating"); err != nil {
		t.Fatalf("Delete transient ANE: %v", err)
	}

	// Now release 1 Pod IP: Pods requested goes down to 1, and 1 CIDR is
	// put in ReleasableCIDRs.
	releasableCIDR := updatedNNC.Status.PodCIDRs[0].CIDR
	updatedNNC.Spec.Allocations[0].Pods = 1
	updatedNNC.Spec.ReleasableCIDRs = []nncv1.PodCIDR{
		{Network: "default", CIDR: releasableCIDR},
	}
	if _, err := nncClient.NetworkingV1().NodeNetworkConfigs().Update(ctx, updatedNNC, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Update NNC with ReleasableCIDRs: %v", err)
	}
	if err := nncInformer.Informer().GetStore().Update(updatedNNC); err != nil {
		t.Fatalf("Update NNC in cache: %v", err)
	}

	// Sync spec controller
	if err := specCtrl.syncNode(testNodeName); err != nil {
		t.Fatalf("SpecCtrl.syncNode release: %v", err)
	}

	// Verify 1 ANE remains in fakeGCE
	anesAfter, err := fakeGCE.ListAliasNetworkEndpoints(ctx, testProviderID)
	if err != nil {
		t.Fatalf("ListAliasNetworkEndpoints after release: %v", err)
	}
	if len(anesAfter) != 1 {
		t.Fatalf("expected 1 ANE remaining in fakeGCE, got %d", len(anesAfter))
	}

	// Sync status controller
	if err := statusCtrl.syncNode(testNodeName); err != nil {
		t.Fatalf("StatusCtrl.syncNode release: %v", err)
	}

	// Check NNC Status has 1 CIDR left
	finalNNC, err := nncClient.NetworkingV1().NodeNetworkConfigs().Get(ctx, testNodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get final NNC: %v", err)
	}
	if len(finalNNC.Status.PodCIDRs) != 1 {
		t.Fatalf("expected 1 PodCIDR in final status, got %d: %v", len(finalNNC.Status.PodCIDRs), finalNNC.Status.PodCIDRs)
	}
	if finalNNC.Status.PodCIDRs[0].CIDR == releasableCIDR {
		t.Fatalf("expected released CIDR %q to be removed from status", releasableCIDR)
	}
}

func TestStartControllersANEActivation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kubeClient := k8sfake.NewSimpleClientset()
	nncClient := nncfake.NewSimpleClientset()
	nodeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	nodeInformer := nodeInformerFactory.Core().V1().Nodes()

	testClusterValues := gce.DefaultTestClusterValues()
	fakeGCE := gce.NewFakeGCECloud(testClusterValues)

	trigger, ctrl, started, err := StartControllers(
		ctx,
		Options{
			EnableDynamicPodIPController: true,
			PodIPBackend:                 BackendTypeANE,
		},
		kubeClient,
		nncClient,
		nodeInformer,
		fakeGCE,
	)
	if err != nil {
		t.Fatalf("StartControllers failed: %v", err)
	}
	if !started {
		t.Fatalf("expected started == true")
	}
	if trigger == nil {
		t.Fatalf("expected non-nil trigger")
	}
	if ctrl == nil {
		t.Fatalf("expected non-nil ctrl")
	}

	// Specifying PodIPBackend requires EnableDynamicPodIPController to be true,
	// even if PopulateNodeNetworkConfig is true.
	_, _, startedStatusOnly, err := StartControllers(
		ctx,
		Options{
			EnableDynamicPodIPController: false,
			PopulateNodeNetworkConfig:    true,
			PodIPBackend:                 BackendTypeANE,
		},
		kubeClient,
		nncClient,
		nodeInformer,
		fakeGCE,
	)
	if err == nil {
		t.Fatalf("expected error when PodIPBackend is set without EnableDynamicPodIPController")
	}
	if startedStatusOnly {
		t.Fatalf("expected started == false when StartControllers returns an error")
	}

	_, _, started, err = StartControllers(
		ctx,
		Options{
			EnableDynamicPodIPController: false,
			PopulateNodeNetworkConfig:    false,
			PodIPBackend:                 BackendTypeANE,
		},
		kubeClient,
		nncClient,
		nodeInformer,
		fakeGCE,
	)
	if err == nil {
		t.Fatalf("expected error when PodIPBackend is set without EnableDynamicPodIPController")
	}
	if started {
		t.Fatalf("expected started == false when StartControllers returns an error")
	}
}

func TestCalculateAdditions(t *testing.T) {
	aliasRanges := NewAliasRangesBackend(nil)
	aneBackend := NewANEBackend(nil)

	// Test aliasRanges backend: 1 pod should request 1 block of /28
	adds1 := aliasRanges.CalculateAdditions("default", 1, nil)
	if len(adds1) != 1 || adds1[0] != DefaultBlockSize {
		t.Errorf("expected 1 block of %s, got %v", DefaultBlockSize, adds1)
	}

	// 17 pods should request 2 blocks of /28
	adds17 := aliasRanges.CalculateAdditions("default", 17, nil)
	if len(adds17) != 2 || adds17[0] != DefaultBlockSize || adds17[1] != DefaultBlockSize {
		t.Errorf("expected 2 blocks of %s, got %v", DefaultBlockSize, adds17)
	}

	// Test aneBackend: 5 pods should request 5 individual /32 allocations
	addsANE := aneBackend.CalculateAdditions("default", 5, nil)
	if len(addsANE) != 5 {
		t.Fatalf("expected 5 additions, got %d", len(addsANE))
	}
	for i, add := range addsANE {
		if add != "/32" {
			t.Errorf("addition[%d] = %q, want /32", i, add)
		}
	}
}

func TestGenerateANEName_RFC1035Compliance(t *testing.T) {
	rfc1035Regex := regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

	testNodeNames := []string{
		"node-1",
		"gce://test-project/us-central1-b/node-1.c.test-project.internal",
		"gke-cluster-pool-1-abc1234-def5",
		"a-very-long-node-name-that-is-forty-five-characters",
		"gke-my-massive-production-cluster-name-default-pool-abcdef1234567890-node-123",
		"node.with.dots.and--dashes--",
	}

	for _, nodeName := range testNodeNames {
		for i := 0; i < 5; i++ {
			name := generateANEName(nodeName, i)
			if len(name) > 63 {
				t.Errorf("name %q exceeds 63 characters (length: %d) for node %q", name, len(name), nodeName)
			}
			if !rfc1035Regex.MatchString(name) {
				t.Errorf("name %q does not match RFC 1035 regex for node %q", name, nodeName)
			}
		}
	}
}

func TestANEBackendMutate_IdempotentDelete(t *testing.T) {
	ctx := context.Background()
	testClusterValues := gce.DefaultTestClusterValues()
	testClusterValues.ProjectID = testProject
	testClusterValues.ZoneName = testZone
	testClusterValues.NetworkURL = testNetworkURL
	fakeGCE := gce.NewFakeGCECloud(testClusterValues)

	backend := NewANEBackend(fakeGCE)

	// Removing an IP with no corresponding ANE in GCE should be a silent
	// no-op (no error).
	err := backend.Mutate(ctx, testProviderID, testNetworkURL, nil, []string{"10.128.0.99/32"}, rangeSelection{})
	if err != nil {
		t.Fatalf("expected idempotent removal to succeed, got: %v", err)
	}
}

func TestANEBackendMutate_ConcurrentAdditionsAndRemovals(t *testing.T) {
	ctx := context.Background()
	fakeGCE := newFakeGCEWithDefaultInstance(t)

	backend := NewANEBackend(fakeGCE)

	// Test concurrent addition of 16 ANEs (exceeds a single batch at the original concurrency of 8)
	var additions []string
	for i := 0; i < 16; i++ {
		additions = append(additions, "/32")
	}

	err := backend.Mutate(ctx, testProviderID, testNetworkURL, additions, nil, rangeSelection{})
	if err != nil {
		t.Fatalf("Mutate concurrent additions failed: %v", err)
	}

	ifaces, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces failed: %v", err)
	}
	if len(ifaces) != 1 || len(aneCIDRs(ifaces[0])) != 16 {
		t.Fatalf("expected 16 ANE CIDRs, got %d", len(aneCIDRs(ifaces[0])))
	}

	// Verify all 16 IP CIDRs are unique
	ipSet := make(map[string]bool)
	for _, cidr := range aneCIDRs(ifaces[0]) {
		if ipSet[cidr] {
			t.Errorf("duplicate IP CIDR found: %q", cidr)
		}
		ipSet[cidr] = true
	}

	// Test concurrent removal of 8 ANEs
	var toRemove []string
	for i := 0; i < 8; i++ {
		toRemove = append(toRemove, aneCIDRs(ifaces[0])[i])
	}

	err = backend.Mutate(ctx, testProviderID, testNetworkURL, nil, toRemove, rangeSelection{})
	if err != nil {
		t.Fatalf("Mutate concurrent removals failed: %v", err)
	}

	ifacesAfter, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces after removal failed: %v", err)
	}
	if len(aneCIDRs(ifacesAfter[0])) != 8 {
		t.Fatalf("expected 8 ANE CIDRs remaining, got %d", len(aneCIDRs(ifacesAfter[0])))
	}

	// Verify the removed CIDRs are actually gone
	for _, rem := range toRemove {
		for _, remaining := range aneCIDRs(ifacesAfter[0]) {
			if remaining == rem {
				t.Errorf("removed CIDR %q still found in interfaces", rem)
			}
		}
	}

	// Test simultaneous additions and removals in a single Mutate call:
	// remove 4 of the remaining 8 ANEs while adding 6 new ANEs -> expect 10
	// total ANEs.
	simultaneousRemove := append([]string(nil), aneCIDRs(ifacesAfter[0])[:4]...)
	simultaneousAdd := []string{"/32", "/32", "/32", "/32", "/32", "/32"}
	err = backend.Mutate(ctx, testProviderID, testNetworkURL, simultaneousAdd, simultaneousRemove, rangeSelection{})
	if err != nil {
		t.Fatalf("Mutate simultaneous additions and removals failed: %v", err)
	}

	ifacesSimultaneous, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces after simultaneous mutate failed: %v", err)
	}
	if len(aneCIDRs(ifacesSimultaneous[0])) != 10 {
		t.Fatalf("expected 10 ANE CIDRs after simultaneous +6/-4, got %d", len(aneCIDRs(ifacesSimultaneous[0])))
	}
	for _, rem := range simultaneousRemove {
		for _, remaining := range aneCIDRs(ifacesSimultaneous[0]) {
			if remaining == rem {
				t.Errorf("simultaneously removed CIDR %q still found in interfaces", rem)
			}
		}
	}

	// Test context cancellation during mutation
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately
	err = backend.Mutate(canceledCtx, testProviderID, testNetworkURL, []string{"/32"}, nil, rangeSelection{})
	if err == nil {
		t.Fatal("expected error on canceled context, got nil")
	}
}

func TestANEBackendMutate_MultiInterfaceSubnetTargeting(t *testing.T) {
	ctx := context.Background()
	testClusterValues := gce.DefaultTestClusterValues()
	testClusterValues.ProjectID = testProject
	testClusterValues.ZoneName = testZone
	testClusterValues.NetworkURL = testNetworkURL
	fakeGCE := gce.NewFakeGCECloud(testClusterValues)

	netA := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/global/networks/net-a", testProject)
	subnetA := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/%s/subnetworks/subnet-a", testProject, "us-central1")
	netB := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/global/networks/net-b", testProject)
	subnetB := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/%s/subnetworks/subnet-b", testProject, "us-central1")

	instance := &computebeta.Instance{
		Name: testNodeName,
		Zone: testZone,
		NetworkInterfaces: []*computebeta.NetworkInterface{
			{
				Name:       "nic0",
				Network:    netA,
				Subnetwork: subnetA,
			},
			{
				Name:       "nic1",
				Network:    netB,
				Subnetwork: subnetB,
			},
		},
	}
	mockInstances, ok := fakeGCE.Compute().BetaInstances().(*gcloud.MockBetaInstances)
	if !ok {
		t.Fatalf("Failed to cast BetaInstances to MockBetaInstances")
	}
	instanceKey := meta.ZonalKey(testNodeName, testZone)
	mockInstances.Objects[*instanceKey] = &gcloud.MockInstancesObj{Obj: instance}

	backend := NewANEBackend(fakeGCE)

	// Mutate targeting netB -> should resolve subnetB for the ANE
	err := backend.Mutate(ctx, testProviderID, netB, []string{"/32"}, nil, rangeSelection{})
	if err != nil {
		t.Fatalf("Mutate netB failed: %v", err)
	}

	anes, err := fakeGCE.ListAliasNetworkEndpoints(ctx, testProviderID)
	if err != nil {
		t.Fatalf("ListAliasNetworkEndpoints: %v", err)
	}
	var foundSubnetB bool
	for _, ep := range anes {
		if ep.Subnetwork == subnetB {
			foundSubnetB = true
			break
		}
	}
	if !foundSubnetB {
		t.Fatalf("expected ANE created with subnetwork %q, got: %v", subnetB, anes)
	}

	// Mutate targeting netA -> should resolve subnetA for the ANE
	err = backend.Mutate(ctx, testProviderID, netA, []string{"/32"}, nil, rangeSelection{})
	if err != nil {
		t.Fatalf("Mutate netA failed: %v", err)
	}

	anes, err = fakeGCE.ListAliasNetworkEndpoints(ctx, testProviderID)
	if err != nil {
		t.Fatalf("ListAliasNetworkEndpoints: %v", err)
	}
	var foundSubnetA bool
	for _, ep := range anes {
		if ep.Subnetwork == subnetA {
			foundSubnetA = true
			break
		}
	}
	if !foundSubnetA {
		t.Fatalf("expected ANE created with subnetwork %q, got: %v", subnetA, anes)
	}

	// GetNetworkInterfaces should return both nic0 and nic1 with their
	// respective ANE IPs.
	// Add an active ANE with a non-matching Subnetwork (should be skipped
	// and not silently attributed to nic0).
	err = fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:       "ane-unmatched-subnet-3",
		Subnetwork: "https://www.googleapis.com/compute/v1/projects/test-project/regions/us-central1/subnetworks/other-subnet",
		Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			DefaultANEAliasNameIPv4: {
				EffectiveIpAddress: "10.128.0.30",
			},
		},
	})
	if err != nil {
		t.Fatalf("Create unmatched-subnet ANE: %v", err)
	}

	ifaces, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces failed: %v", err)
	}
	if len(ifaces) != 2 {
		t.Fatalf("expected 2 interfaces, got %d", len(ifaces))
	}
	if len(aneCIDRs(ifaces[0])) != 1 || len(aneCIDRs(ifaces[1])) != 1 {
		t.Fatalf("expected 1 IP on nic0 and 1 IP on nic1, got nic0=%v, nic1=%v", aneCIDRs(ifaces[0]), aneCIDRs(ifaces[1]))
	}
}

func TestANEBackend_FailFastOnSilentScrubbing(t *testing.T) {
	ctx := context.Background()
	fakeGCE := newFakeGCEWithDefaultInstance(t)
	backend := NewANEBackend(fakeGCE)

	// Insert an active endpoint that has missing aliases (simulating silent
	// scrubbing).
	err := fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:       "scrubbed-ane",
		Subnetwork: fakeGCE.SubnetworkURL(),
		Status: &computepreview.AliasNetworkEndpointStatus{
			State: gce.ANEStateActive,
		},
		// Aliases is nil/empty due to silent scrubbing
	})
	if err != nil {
		t.Fatalf("CreateAliasNetworkEndpoint failed: %v", err)
	}

	_, err = backend.GetNetworkInterfaces(ctx, testProviderID)
	if err == nil {
		t.Fatal("expected GetNetworkInterfaces to fail fast on scrubbed active ANE, got nil")
	}
	if !strings.Contains(err.Error(), "silent scrubbing") {
		t.Errorf("expected error to mention silent scrubbing, got: %v", err)
	}

	if err := fakeGCE.DeleteAliasNetworkEndpoint(ctx, testProviderID, "scrubbed-ane"); err != nil {
		t.Fatalf("DeleteAliasNetworkEndpoint failed: %v", err)
	}

	// Now insert an active endpoint that has an alias with an empty IP
	err = fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:       "scrubbed-ane-empty-ip",
		Subnetwork: fakeGCE.SubnetworkURL(),
		Status: &computepreview.AliasNetworkEndpointStatus{
			State: gce.ANEStateActive,
		},
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			DefaultANEAliasNameIPv4: {
				EffectiveIpAddress: "",
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateAliasNetworkEndpoint failed: %v", err)
	}

	_, err = backend.GetNetworkInterfaces(ctx, testProviderID)
	if err == nil {
		t.Fatal("expected GetNetworkInterfaces to fail fast on empty IP active ANE, got nil")
	}
	if !strings.Contains(err.Error(), "empty IP address") {
		t.Errorf("expected error to mention empty IP address, got: %v", err)
	}
}

func TestDefaultANEAliasNameIPv4Immutable(t *testing.T) {
	// Guard against accidental modification of DefaultANEAliasNameIPv4,
	// which would cause the controller to fail to recognize existing ANEs
	// after an upgrade and lead to NodeNetworkConfig drift and Pod IP
	// disruption.
	const expectedAliasKey = "gke-pod-ipv4"
	if DefaultANEAliasNameIPv4 != expectedAliasKey {
		t.Fatalf("DefaultANEAliasNameIPv4 = %q, want %q; changing this constant is disallowed", DefaultANEAliasNameIPv4, expectedAliasKey)
	}

	ctx := context.Background()
	fakeGCE := newFakeGCEWithDefaultInstance(t)
	backend := NewANEBackend(fakeGCE)

	// Verify that an existing ANE keyed with the literal
	// "gke-pod-ipv4" is recognized by GetNetworkInterfaces and
	// Mutate.
	err := fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:       "ane-existing-pre-upgrade",
		Subnetwork: fakeGCE.SubnetworkURL(),
		Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			expectedAliasKey: {
				EffectiveIpAddress: "10.128.0.55",
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateAliasNetworkEndpoint failed: %v", err)
	}

	ifaces, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces failed to recognize ANE with key %q: %v", expectedAliasKey, err)
	}
	if len(ifaces) != 1 || len(aneCIDRs(ifaces[0])) != 1 || aneCIDRs(ifaces[0])[0] != "10.128.0.55/32" {
		t.Fatalf("unexpected ANECIDRs: %v", aneCIDRs(ifaces[0]))
	}
}

// aneCIDRs returns the CIDRs of the ACTIVE AliasNetworkEndpoints on iface, in
// order.
func aneCIDRs(iface *networkInterface) []string {
	var out []string
	for _, ane := range iface.ANEs {
		out = append(out, ane.IPCIDRRange)
	}
	return out
}

// aneName returns the name of the AliasNetworkEndpoint on iface carrying cidr,
// or "".
func aneName(iface *networkInterface, cidr string) string {
	for _, ane := range iface.ANEs {
		if ane.IPCIDRRange == cidr {
			return ane.Name
		}
	}
	return ""
}

// TestANEBackend_IgnoresIPv6Endpoints pins the policy for IPv6
// AliasNetworkEndpoints, which GCE does not support and this controller never
// creates: should one ever appear it is ignored, not published and not an
// error, so a stray endpoint cannot wedge the node.
func TestANEBackend_IgnoresIPv6Endpoints(t *testing.T) {
	ctx := context.Background()
	fakeGCE := newFakeGCEWithDefaultInstance(t)
	backend := NewANEBackend(fakeGCE)

	endpoints := []*computepreview.AliasNetworkEndpoint{
		{
			// Declared IPv6 under the IPv4 alias key.
			Name:       "ane-v6-declared",
			Subnetwork: fakeGCE.SubnetworkURL(),
			Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
			Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
				DefaultANEAliasNameIPv4: {IpVersion: gce.ANEIPVersionIPv6, EffectiveIpAddress: "2600:1900:4000:1::5"},
			},
		},
		{
			// IPv6 address family without a declared version.
			Name:       "ane-v6-address",
			Subnetwork: fakeGCE.SubnetworkURL(),
			Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
			Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
				DefaultANEAliasNameIPv4: {EffectiveIpAddress: "2600:1900:4000:1::6"},
			},
		},
		{
			// Only an IPv6 alias under some other key: not scrubbing.
			Name:       "ane-v6-other-key",
			Subnetwork: fakeGCE.SubnetworkURL(),
			Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
			Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
				"some-ipv6-alias": {IpVersion: gce.ANEIPVersionIPv6, EffectiveIpAddress: "2600:1900:4000:1::7"},
			},
		},
		{
			Name:       "ane-v4",
			Subnetwork: fakeGCE.SubnetworkURL(),
			Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
			Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
				DefaultANEAliasNameIPv4: {IpVersion: gce.ANEIPVersionIPv4, EffectiveIpAddress: "10.128.0.9"},
			},
		},
	}
	for _, ep := range endpoints {
		if err := fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, ep); err != nil {
			t.Fatalf("CreateAliasNetworkEndpoint(%s) failed: %v", ep.Name, err)
		}
	}

	ifaces, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces failed: %v", err)
	}
	if got := aneCIDRs(ifaces[0]); len(got) != 1 || got[0] != "10.128.0.9/32" {
		t.Errorf("expected only the IPv4 endpoint to be visible, got %v", got)
	}
	if ifaces[0].HasTransientANE {
		t.Errorf("IPv6 endpoints must not be reported as transient")
	}
}

// TestANEBackend_ActiveEndpointWithoutSubnetworkFailsFast: subnetwork is a
// required field on AliasNetworkEndpoint, so its absence on an ACTIVE endpoint
// is a scrubbed response. As with a missing alias, fail fast rather than lose
// track of an allocated IP.
func TestANEBackend_ActiveEndpointWithoutSubnetworkFailsFast(t *testing.T) {
	ctx := context.Background()
	fakeGCE := newFakeGCEWithDefaultInstance(t)
	backend := NewANEBackend(fakeGCE)

	if err := fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:   "ane-no-subnet",
		Status: &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateActive},
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			DefaultANEAliasNameIPv4: {EffectiveIpAddress: "10.128.0.9"},
		},
	}); err != nil {
		t.Fatalf("CreateAliasNetworkEndpoint failed: %v", err)
	}
	_, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err == nil || !strings.Contains(err.Error(), "no subnetwork") {
		t.Fatalf("expected a fail-fast error about the missing subnetwork, got %v", err)
	}

	// A transient endpoint without a subnetwork still defers reconciliation.
	if err := fakeGCE.DeleteAliasNetworkEndpoint(ctx, testProviderID, "ane-no-subnet"); err != nil {
		t.Fatalf("DeleteAliasNetworkEndpoint failed: %v", err)
	}
	if err := fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:   "ane-creating-no-subnet",
		Status: &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateCreating},
	}); err != nil {
		t.Fatalf("CreateAliasNetworkEndpoint failed: %v", err)
	}
	ifaces, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces failed: %v", err)
	}
	if !ifaces[0].HasTransientANE {
		t.Errorf("expected the transient endpoint to flag the primary interface")
	}
}

// TestANEBackend_TransientFlagFollowsSubnetwork: a transient endpoint is
// flagged on the interface in its subnetwork, not blindly on nic0, so that a
// future per-interface consumer sees the right one.
func TestANEBackend_TransientFlagFollowsSubnetwork(t *testing.T) {
	ctx := context.Background()
	fakeGCE := newFakeGCEWithDefaultInstance(t)
	backend := NewANEBackend(fakeGCE)

	subnetB := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/us-central1/subnetworks/subnet-b", testProject)
	mockInstances := fakeGCE.Compute().BetaInstances().(*gcloud.MockBetaInstances)
	inst := mockInstances.Objects[*meta.ZonalKey(testNodeName, testZone)].Obj.(*computebeta.Instance)
	inst.NetworkInterfaces = append(inst.NetworkInterfaces, &computebeta.NetworkInterface{
		Name:       "nic1",
		Network:    fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/global/networks/vpc-b", testProject),
		Subnetwork: subnetB,
	})

	if err := fakeGCE.CreateAliasNetworkEndpoint(ctx, testProviderID, &computepreview.AliasNetworkEndpoint{
		Name:       "ane-creating-on-nic1",
		Subnetwork: subnetB,
		Status:     &computepreview.AliasNetworkEndpointStatus{State: gce.ANEStateCreating},
	}); err != nil {
		t.Fatalf("CreateAliasNetworkEndpoint failed: %v", err)
	}
	ifaces, err := backend.GetNetworkInterfaces(ctx, testProviderID)
	if err != nil {
		t.Fatalf("GetNetworkInterfaces failed: %v", err)
	}
	if ifaces[0].HasTransientANE || !ifaces[1].HasTransientANE {
		t.Errorf("expected the transient flag on nic1 only, got nic0=%v nic1=%v", ifaces[0].HasTransientANE, ifaces[1].HasTransientANE)
	}
}

// TestANEBackend_ResolveSubnetworkURLByAttachment: for a PSC interface,
// resolveGCENetworkURL hands Mutate the interface's network attachment URL
// rather than a VPC network URL, and the subnetwork lookup must accept it.
func TestANEBackend_ResolveSubnetworkURLByAttachment(t *testing.T) {
	ctx := context.Background()
	fakeGCE := newFakeGCEWithDefaultInstance(t)
	backend := NewANEBackend(fakeGCE).(*aneBackend)

	attachment := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/us-central1/networkAttachments/psc-attach", testProject)
	subnetPSC := fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/us-central1/subnetworks/psc-subnet", testProject)
	mockInstances := fakeGCE.Compute().BetaInstances().(*gcloud.MockBetaInstances)
	inst := mockInstances.Objects[*meta.ZonalKey(testNodeName, testZone)].Obj.(*computebeta.Instance)
	inst.NetworkInterfaces = append(inst.NetworkInterfaces, &computebeta.NetworkInterface{
		Name:              "nic1",
		NetworkAttachment: attachment,
		Subnetwork:        subnetPSC,
	})

	got, err := backend.resolveSubnetworkURL(ctx, testProviderID, attachment)
	if err != nil {
		t.Fatalf("resolveSubnetworkURL(attachment) failed: %v", err)
	}
	if got != subnetPSC {
		t.Errorf("resolveSubnetworkURL(attachment) = %q, want %q", got, subnetPSC)
	}
	// The VPC network URL path still works.
	got, err = backend.resolveSubnetworkURL(ctx, testProviderID, testNetworkURL)
	if err != nil || got != fakeGCE.SubnetworkURL() {
		t.Errorf("resolveSubnetworkURL(network) = (%q, %v), want %q", got, err, fakeGCE.SubnetworkURL())
	}
}

// TestANEBackend_MutateEncodesRangeSelection: the ANE API only has a list of
// subnetwork range names, so a pinned range (additional networks) becomes a
// one-element list and candidates (default network) are passed through.
func TestANEBackend_MutateEncodesRangeSelection(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		sel  rangeSelection
		want []string
	}{
		{name: "pinned", sel: rangeSelection{Range: "blue-pods"}, want: []string{"blue-pods"}},
		{name: "candidates", sel: rangeSelection{Candidates: []string{"pods-a", "pods-b"}}, want: []string{"pods-a", "pods-b"}},
		{name: "unspecified", sel: rangeSelection{}, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeGCE := newFakeGCEWithDefaultInstance(t)
			backend := NewANEBackend(fakeGCE)
			if err := backend.Mutate(ctx, testProviderID, testNetworkURL, []string{"/32"}, nil, tc.sel); err != nil {
				t.Fatalf("Mutate failed: %v", err)
			}
			anes, err := fakeGCE.ListAliasNetworkEndpoints(ctx, testProviderID)
			if err != nil || len(anes) != 1 {
				t.Fatalf("expected 1 ANE, got %d (err=%v)", len(anes), err)
			}
			got := anes[0].Aliases[DefaultANEAliasNameIPv4].SubnetworkRangeNames
			if len(got) != len(tc.want) {
				t.Fatalf("SubnetworkRangeNames = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("SubnetworkRangeNames = %v, want %v", got, tc.want)
				}
			}
		})
	}
}
