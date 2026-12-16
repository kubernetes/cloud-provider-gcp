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

package integration

import (
	"strconv"

	nncv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/nodenetworkconfig/v1"
	nncfake "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/clientset/versioned/fake"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgotesting "k8s.io/client-go/testing"
)

// emulateAPIServerSemantics installs a reactor on the fake NodeNetworkConfig
// clientset that reproduces the three apiserver behaviours the controllers
// depend on and the fake tracker does not implement:
//
//   - Status subresource isolation: a status write must not clobber spec
//     fields written concurrently by the other side (the daemon patches spec
//     while CCM writes status).
//   - metadata.resourceVersion changes on every write. The metis watcher drops
//     updates whose resourceVersion did not change.
//   - metadata.generation increments when a non-status write changes the spec.
//     The CCM spec controller drops updates whose generation did not change.
//
// Writes go through the tracker rather than back through the clientset, because
// the clientset lock is held while a reactor runs.
func emulateAPIServerSemantics(c *nncfake.Clientset) {
	c.PrependReactor("*", "nodenetworkconfigs", func(action clientgotesting.Action) (bool, runtime.Object, error) {
		var (
			gvr    = action.GetResource()
			ns     = action.GetNamespace()
			before *nncv1.NodeNetworkConfig
			after  *nncv1.NodeNetworkConfig
		)

		switch action.GetVerb() {
		case "create", "update":
			objAct, ok := action.(interface{ GetObject() runtime.Object })
			if !ok {
				return false, nil, nil
			}
			obj, ok := objAct.GetObject().(*nncv1.NodeNetworkConfig)
			if !ok {
				return false, nil, nil
			}
			if existing, err := c.Tracker().Get(gvr, ns, obj.Name); err == nil {
				before, _ = existing.(*nncv1.NodeNetworkConfig)
			}
			after = obj.DeepCopy()
			// Status subresource isolation: /status writes preserve stored spec.
			if action.GetSubresource() == "status" && before != nil {
				after.Spec = *before.Spec.DeepCopy()
			}

		case "patch":
			patch, ok := action.(clientgotesting.PatchAction)
			if !ok {
				return false, nil, nil
			}
			if existing, err := c.Tracker().Get(gvr, ns, patch.GetName()); err == nil {
				before, _ = existing.(*nncv1.NodeNetworkConfig)
			}
			handled, obj, err := clientgotesting.ObjectReaction(c.Tracker())(action)
			if !handled || err != nil {
				return handled, obj, err
			}
			stored, ok := obj.(*nncv1.NodeNetworkConfig)
			if !ok {
				return true, obj, nil
			}
			after = stored.DeepCopy()

		default:
			// Let client-go handle Get, List, Watch, Delete, etc.
			return false, nil, nil
		}

		// Metadata synthesis: resourceVersion changes on every write, and
		// generation increments only when a non-status write modifies the spec.
		prevRV, prevGen := 0, int64(0)
		if before != nil {
			prevRV, _ = strconv.Atoi(before.ResourceVersion)
			prevGen = before.Generation
		}
		after.ResourceVersion = strconv.Itoa(prevRV + 1)

		if before == nil {
			after.Generation = 1
		} else if action.GetSubresource() == "" && !apiequality.Semantic.DeepEqual(before.Spec, after.Spec) {
			after.Generation = prevGen + 1
		} else {
			after.Generation = prevGen
		}

		var err error
		if before == nil {
			err = c.Tracker().Create(gvr, after, ns)
		} else {
			err = c.Tracker().Update(gvr, after, ns)
		}
		if err != nil {
			return true, nil, err
		}
		return true, after, nil
	})
}

// NNC fetches the current NodeNetworkConfig object from the fake clientset.
func (f *Fixture) NNC() *nncv1.NodeNetworkConfig {
	f.t.Helper()
	nnc, err := f.nncClient.NetworkingV1().NodeNetworkConfigs().Get(f.ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		f.t.Fatalf("failed to get NodeNetworkConfig: %v", err)
	}
	return nnc
}

// StatusCIDRs extracts the CIDRs from NodeNetworkConfig.status.podCIDRs for the
// default network.
func StatusCIDRs(nnc *nncv1.NodeNetworkConfig) []string {
	var cidrs []string
	for _, pc := range nnc.Status.PodCIDRs {
		if pc.Network == defaultNetwork {
			cidrs = append(cidrs, pc.CIDR)
		}
	}
	return cidrs
}

// StatusReady reports whether the NodeNetworkConfig has Condition Ready=True.
func StatusReady(nnc *nncv1.NodeNetworkConfig) bool {
	return apimeta.IsStatusConditionTrue(nnc.Status.Conditions, string(nncv1.NodeNetworkConfigConditionReady))
}

// ReleasableCIDRs extracts CIDRs from NodeNetworkConfig.spec.releasableCIDRs
// for the default network.
func ReleasableCIDRs(nnc *nncv1.NodeNetworkConfig) []string {
	var cidrs []string
	for _, r := range nnc.Spec.ReleasableCIDRs {
		if r.Network == defaultNetwork {
			cidrs = append(cidrs, r.CIDR)
		}
	}
	return cidrs
}

// AddReleasableCIDR appends a CIDR to NodeNetworkConfig.spec.releasableCIDRs.
func (f *Fixture) AddReleasableCIDR(cidr string) {
	f.t.Helper()
	nnc := f.NNC().DeepCopy()
	nnc.Spec.ReleasableCIDRs = append(nnc.Spec.ReleasableCIDRs, nncv1.PodCIDR{
		Network: defaultNetwork,
		CIDR:    cidr,
	})
	if _, err := f.nncClient.NetworkingV1().NodeNetworkConfigs().Update(f.ctx, nnc, metav1.UpdateOptions{}); err != nil {
		f.t.Fatalf("failed to add releasable CIDR %s: %v", cidr, err)
	}
}

// SetAllocationsPods updates NodeNetworkConfig.spec.allocations for the default
// network.
func (f *Fixture) SetAllocationsPods(pods int32) {
	f.t.Helper()
	nnc := f.NNC().DeepCopy()
	found := false
	for i, a := range nnc.Spec.Allocations {
		if a.Network == defaultNetwork {
			nnc.Spec.Allocations[i].Pods = pods
			found = true
			break
		}
	}
	if !found {
		nnc.Spec.Allocations = append(nnc.Spec.Allocations, nncv1.Allocation{
			Network: defaultNetwork,
			Pods:    pods,
		})
	}
	if _, err := f.nncClient.NetworkingV1().NodeNetworkConfigs().Update(f.ctx, nnc, metav1.UpdateOptions{}); err != nil {
		f.t.Fatalf("failed to set allocations pods to %d: %v", pods, err)
	}
}
