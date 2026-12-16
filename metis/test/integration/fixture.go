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

// Package integration tests the Metis CNI IPAM plugin, the Metis daemon, and
// the CCM dynamic pod IP controllers end-to-end against fake GCE and fake
// Kubernetes apiservers.
//
// The harness exercises the full end-to-end loop:
//
//	pod ADD/DEL via Metis CNI IPAM plugin (CmdAdd/CmdDel)
//	  -> Metis daemon (gRPC / SQLite)
//	  -> NodeNetworkConfig spec
//	  -> CCM spec controller -> (fake) GCE alias IP ranges
//	  -> CCM status controller -> NodeNetworkConfig status
//	  -> Metis watcher/monitor -> SQLite
//
// Both the Metis daemon and CCM controllers share the same fake
// NodeNetworkConfig clientset, which plays the role of the Kubernetes API
// server.
package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	nncfake "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/clientset/versioned/fake"
	gcloud "github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/go-logr/logr"
	computebeta "google.golang.org/api/compute/v0.beta"
	compute "google.golang.org/api/compute/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/cloud-provider-gcp/pkg/controller/dynamicpodip"
	gce "k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/metis/pkg/cni"
	"k8s.io/metis/pkg/daemon"
	"k8s.io/metis/pkg/store"
)

const (
	// InitialPodCIDR is the primary alias range the node boots with. It
	// reaches the daemon through the CNI config (pb.IPConfig.InitialPodCidr),
	// not through CCM, which is what makes bootstrap interesting.
	InitialPodCIDR = "10.0.0.0/28"

	// InitialUsableIPs is the allocatable capacity of the initial /28 block
	// (16 IPs minus the 3 reserved by the daemon).
	InitialUsableIPs = 13

	nodeName       = "test-node"
	defaultZone    = "us-central1-a"
	defaultProject = "test-project"
	defaultNetwork = networkv1.DefaultPodNetworkName
	networkURL     = "https://www.googleapis.com/compute/v1/projects/" + defaultProject + "/global/networks/default"
	nodeProviderID = "gce://" + defaultProject + "/" + defaultZone + "/" + nodeName

	monitorInterval = 200 * time.Millisecond
	eventuallyTick  = 50 * time.Millisecond
	eventuallyMax   = 15 * time.Second
)

// Fixture orchestrates an in-process integration test environment coupling
// simulated K8s and GCE backends with live CCM controllers, a Metis daemon, and
// an in-process Metis CNI IPAM plugin.
type Fixture struct {
	t   *testing.T
	ctx context.Context

	kubeClient *k8sfake.Clientset
	nncClient  *nncfake.Clientset
	gce        *gce.Cloud

	cniPlugin  *cni.Plugin
	cniNetConf []byte
	store      *store.Store

	// aliasSeq hands out 10.100.<n>.0 for every "/28" the spec controller asks
	// the fake GCE for, so dynamically added ranges are predictable.
	aliasSeq       atomic.Int32
	fingerprintSeq atomic.Int64
}

// NewFixture boots an isolated integration test environment with fake K8s/NNC
// clientsets, a fake GCE compute backend, live CCM dynamic pod IP controllers,
// a live Metis daemon backed by SQLite, and an in-process Metis CNI plugin. All
// background goroutines and temporary files are cleaned up when the test ends.
func NewFixture(t *testing.T) *Fixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	f := &Fixture{
		t:          t,
		ctx:        ctx,
		kubeClient: k8sfake.NewSimpleClientset(),
		nncClient:  nncfake.NewSimpleClientset(),
	}
	emulateAPIServerSemantics(f.nncClient)

	// Fake Kubernetes Node.
	if _, err := f.kubeClient.CoreV1().Nodes().Create(ctx, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		Spec:       corev1.NodeSpec{ProviderID: nodeProviderID},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create fake Node: %v", err)
	}

	// Fake GCE cloud and VM instance with the bootstrap alias IP range.
	values := gce.DefaultTestClusterValues()
	values.ProjectID = defaultProject
	values.ZoneName = defaultZone
	values.NetworkURL = networkURL
	f.gce = gce.NewFakeGCECloud(values)

	mockInstances, ok := f.gce.Compute().BetaInstances().(*gcloud.MockBetaInstances)
	if !ok {
		t.Fatalf("fake GCE BetaInstances is %T, want *gcloud.MockBetaInstances", f.gce.Compute().BetaInstances())
	}
	mockInstances.UpdateNetworkInterfaceHook = f.updateNetworkInterfaceHook

	if err := f.gce.Compute().Instances().Insert(ctx, meta.ZonalKey(nodeName, defaultZone), &compute.Instance{
		Name: nodeName,
		Zone: defaultZone,
		NetworkInterfaces: []*compute.NetworkInterface{{
			Name:          "nic0",
			Network:       networkURL,
			Subnetwork:    "default",
			AliasIpRanges: []*compute.AliasIpRange{{IpCidrRange: InitialPodCIDR}},
		}},
	}); err != nil {
		t.Fatalf("failed to insert fake GCE instance: %v", err)
	}

	// Live CCM dynamic pod IP controllers.
	nodeInformerFactory := informers.NewSharedInformerFactory(f.kubeClient, 0)
	nodeInformer := nodeInformerFactory.Core().V1().Nodes()
	nodeInformer.Informer()
	nodeInformerFactory.Start(ctx.Done())
	nodeInformerFactory.WaitForCacheSync(ctx.Done())

	_, _, started, err := dynamicpodip.StartControllers(ctx, dynamicpodip.Options{
		EnableDynamicPodIPController: true,
		// Static candidate range keeps the spec controller off the Container
		// API.
		MultiSecondaryRanges: []string{"pods-range=ACTIVE"},
	}, f.kubeClient, f.nncClient, nodeInformer, f.gce)
	if err != nil || !started {
		t.Fatalf("failed to start dynamic pod IP controllers: started=%v err=%v", started, err)
	}

	// Live Metis daemon, isolated SQLite DB, and in-process CNI plugin.
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "metis.sqlite")
	socketPath := filepath.Join(dir, "metis.sock")
	t.Setenv("NODE_NAME", nodeName)

	dConfig := daemon.Config{
		DBPath:                          dbPath,
		SocketPath:                      socketPath,
		MonitorInterval:                 monitorInterval,
		ReleaseCooldown:                 100 * time.Millisecond,
		DrainingExpiration:              200 * time.Millisecond,
		SustainedLowUtilizationDuration: 100 * time.Millisecond,
		LowUtilizationThreshold:         0.3,
	}

	daemonCtx, daemonCancel := context.WithCancel(ctx)
	daemonDone := make(chan struct{})
	d := daemon.NewDaemon(dConfig)
	d.NNCClient = f.nncClient
	d.KubeClient = f.kubeClient
	go func() {
		defer close(daemonDone)
		if err := d.Run(daemonCtx); err != nil && daemonCtx.Err() == nil {
			t.Errorf("daemon exited with error: %v", err)
		}
	}()

	f.Eventually("daemon socket is ready", func(a *Assert) {
		_, err := os.Stat(socketPath)
		a.check(err == nil, "stat %s: %v", socketPath, err)
	})

	s, err := store.NewStore(ctx, logr.Discard(), dbPath)
	if err != nil {
		daemonCancel()
		<-daemonDone
		t.Fatalf("failed to open store handle: %v", err)
	}
	f.store = s
	f.initCNI(socketPath, dbPath)

	t.Cleanup(func() {
		daemonCancel()
		<-daemonDone
		_ = f.store.Close()
	})

	return f
}

// updateNetworkInterfaceHook emulates GCE's updateNetworkInterface on the mock
// instance store: it enforces the interface fingerprint and resolves "/28"
// placeholders into concrete ranges.
func (f *Fixture) updateNetworkInterfaceHook(_ context.Context, key *meta.Key, ifaceName string, iface *computebeta.NetworkInterface, mock *gcloud.MockBetaInstances, _ ...gcloud.Option) error {
	mock.Lock.Lock()
	defer mock.Lock.Unlock()

	obj, ok := mock.Objects[*key]
	if !ok {
		return fmt.Errorf("instance %v not found in mock store", key)
	}
	instance := obj.ToBeta()
	for i, ni := range instance.NetworkInterfaces {
		if ni.Name != ifaceName {
			continue
		}
		if ni.Fingerprint != "" && iface.Fingerprint != ni.Fingerprint {
			return fmt.Errorf("stale fingerprint for interface %q: got %q, want %q", ifaceName, iface.Fingerprint, ni.Fingerprint)
		}
		instance.NetworkInterfaces[i].AliasIpRanges = f.resolveAliasRanges(iface.AliasIpRanges)
		instance.NetworkInterfaces[i].Fingerprint = fmt.Sprintf("fingerprint-%d", f.fingerprintSeq.Add(1))
		mock.Objects[*key] = &gcloud.MockInstancesObj{Obj: instance}
		return nil
	}
	return fmt.Errorf("network interface %q not found on mock instance %v", ifaceName, key)
}

func (f *Fixture) resolveAliasRanges(ranges []*computebeta.AliasIpRange) []*computebeta.AliasIpRange {
	resolved := make([]*computebeta.AliasIpRange, 0, len(ranges))
	for _, r := range ranges {
		out := *r
		if len(out.IpCidrRange) > 0 && out.IpCidrRange[0] == '/' {
			out.IpCidrRange = fmt.Sprintf("10.100.%d.0%s", f.aliasSeq.Add(1)-1, out.IpCidrRange)
		}
		resolved = append(resolved, &out)
	}
	return resolved
}

// GCEAliasRanges returns the CIDRs of all alias IP ranges currently attached to
// the fake GCE instance's primary interface.
func (f *Fixture) GCEAliasRanges() []string {
	f.t.Helper()
	inst, err := f.gce.Compute().BetaInstances().Get(f.ctx, meta.ZonalKey(nodeName, defaultZone))
	if err != nil {
		f.t.Fatalf("failed to get fake GCE instance: %v", err)
	}
	for _, iface := range inst.NetworkInterfaces {
		if iface.Name == "nic0" {
			var ranges []string
			for _, r := range iface.AliasIpRanges {
				ranges = append(ranges, r.IpCidrRange)
			}
			return ranges
		}
	}
	return nil
}

// Eventually polls cond until all assertions pass or the timeout elapses. If
// the deadline expires, the test fails with a bulleted list of the last
// observed unmet conditions.
func (f *Fixture) Eventually(desc string, cond func(a *Assert)) {
	f.t.Helper()
	var lastDetail string
	err := wait.PollUntilContextTimeout(f.ctx, eventuallyTick, eventuallyMax, true, func(_ context.Context) (bool, error) {
		a := &Assert{}
		cond(a)
		if len(a.unmet) > 0 {
			lastDetail = formatUnmet(a.unmet)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		f.t.Fatalf("timed out waiting for %s; last observation: %s", desc, lastDetail)
	}
}

// Assert collects condition failures during an Eventually tick.
type Assert struct {
	unmet []string
}

func (a *Assert) check(ok bool, format string, args ...any) bool {
	if !ok {
		a.unmet = append(a.unmet, fmt.Sprintf(format, args...))
	}
	return ok
}

// True asserts that condition is true.
func (a *Assert) True(desc string, condition bool) bool {
	return a.check(condition, "%s is false", desc)
}

// Equal asserts that got equals want.
func (a *Assert) Equal(desc string, got, want any) bool {
	return a.check(got == want, "%s: got %v, want %v", desc, got, want)
}

// EqualSets asserts that got and want contain the same elements regardless of
// order.
func (a *Assert) EqualSets(desc string, got, want []string) bool {
	return a.check(EqualSets(got, want), "%s: got %v, want %v", desc, got, want)
}

func formatUnmet(unmet []string) string {
	return "\n  - " + strings.Join(unmet, "\n  - ")
}

// EqualSets reports whether two string slices contain the same elements,
// regardless of order.
func EqualSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	aCopy := slices.Clone(a)
	bCopy := slices.Clone(b)
	slices.Sort(aCopy)
	slices.Sort(bCopy)
	return slices.Equal(aCopy, bCopy)
}
