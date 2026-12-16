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
	"context"
	"fmt"
	"slices"

	gcloud "github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	computebeta "google.golang.org/api/compute/v0.beta"
)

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
	orig := obj.ToBeta()
	for i, ni := range orig.NetworkInterfaces {
		if ni.Name != ifaceName {
			continue
		}
		if ni.Fingerprint != "" && iface.Fingerprint != ni.Fingerprint {
			return fmt.Errorf("stale fingerprint for interface %q: got %q, want %q", ifaceName, iface.Fingerprint, ni.Fingerprint)
		}
		// Copy-on-write so concurrent readers of previously returned
		// *computebeta.Instance values do not race with this update.
		updated := *orig
		updated.NetworkInterfaces = slices.Clone(orig.NetworkInterfaces)
		updatedNI := *ni
		updatedNI.AliasIpRanges = f.resolveAliasRanges(iface.AliasIpRanges)
		updatedNI.Fingerprint = fmt.Sprintf("fingerprint-%d", f.fingerprintSeq.Add(1))
		updated.NetworkInterfaces[i] = &updatedNI
		mock.Objects[*key] = &gcloud.MockInstancesObj{Obj: &updated}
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
