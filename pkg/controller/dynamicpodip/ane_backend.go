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
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	computebeta "google.golang.org/api/compute/v0.beta"
	computepreview "google.golang.org/api/compute/v1.preview"
	"k8s.io/apimachinery/pkg/util/sets"
	gce "k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/klog/v2"
	netutils "k8s.io/utils/net"
)

const (
	// DefaultANEAliasNameIPv4 is the client-chosen RFC 1035 map key used in
	// AliasNetworkEndpoint.Aliases when creating an IPv4 Pod IP endpoint.
	// The GCE API requires a user-provided RFC 1035 identifier as the map
	// key and currently limits each endpoint to at most one entry
	// (max_length: 1).
	//
	// WARNING: Do not change this value. Modifying this constant will
	// prevent the controller from recognizing existing ANE aliases across
	// upgrades, causing NodeNetworkConfig drift and Pod IP disruption.
	DefaultANEAliasNameIPv4 = "gke-pod-ipv4"

	// DefaultANEDescription is the description set on AliasNetworkEndpoint
	// resources created by the dynamic Pod IP controller.
	DefaultANEDescription = "Managed by cloud-controller-manager for GKE Adaptive Cluster IPAM"

	// defaultANEMutationConcurrency is the maximum number of concurrent ANE
	// creation or deletion operations executed in parallel per node.
	//
	// Each ANE is one GCE operation of ~5.5s (p50) to ~12s (p90), and a
	// single scale-up on a busy node routinely asks for 20-40 of them. With
	// a limit of 8 those were serialized into 3-5 waves, so a pod waiting
	// on the last wave saw 30-40s. 50 lets a typical burst complete in one
	// wave; the effective ceiling is then the project's ANE operation
	// quota rather than this constant.
	defaultANEMutationConcurrency = 50

	// aneTopUpPollInterval bounds how often an AdditionDemandFunc is
	// consulted while creations are in flight and no additions are waiting
	// to be launched. The demand function reads from an informer cache, so
	// this is cheap; it mainly limits log noise.
	aneTopUpPollInterval = 500 * time.Millisecond

	// maxANETopUpPerMutate caps how many additions a single Mutate call may
	// absorb from its demand function on top of the initial batch. It is a
	// safety bound against a daemon that keeps raising its ask faster than
	// endpoints can be created; anything beyond it is left to the next
	// reconcile, which is exactly the pre-top-up behaviour.
	maxANETopUpPerMutate = 256
	// aneProgressInterval is the minimum time between two ProgressFunc
	// calls made while one batch of endpoints is being created.
	//
	// Each call makes the status controller re-read the instance and list
	// its ANEs, so this is what keeps a burst whose operations finish a few
	// hundred milliseconds apart from costing one GCE read per endpoint.
	// The first completion is reported immediately; whatever completes
	// within the interval after a report is covered by one further report,
	// sent on the dispatcher's next wake-up once the interval has passed,
	// which is at most aneTopUpPollInterval later.
	aneProgressInterval = 1 * time.Second
)

// aneCloud is the subset of *gce.Cloud that the ANE backend calls.
//
// It is here for tests only. Production code always supplies a *gce.Cloud
// (see NewANEBackend); the only other implementation is a wrapper in the
// tests. The fake cloud completes every endpoint operation instantly, so a
// test that has to observe a batch while some of its endpoints are still
// being created wraps the fake behind this interface and holds individual
// creations open. See ane_progress_test.go.
type aneCloud interface {
	GetInstanceNetworkInterfaces(ctx context.Context, providerID string) ([]*computebeta.NetworkInterface, error)
	ListAliasNetworkEndpoints(ctx context.Context, providerID string) ([]*computepreview.AliasNetworkEndpoint, error)
	CreateAliasNetworkEndpoint(ctx context.Context, providerID string, endpoint *computepreview.AliasNetworkEndpoint) error
	DeleteAliasNetworkEndpoint(ctx context.Context, providerID, name string) error
}

// aneBackend implements PodIPBackend using GCE AliasNetworkEndpoints.
type aneBackend struct {
	gceCloud aneCloud
}

// NewANEBackend constructs a PodIPBackend using GCE AliasNetworkEndpoints.
func NewANEBackend(gceCloud *gce.Cloud) PodIPBackend {
	return &aneBackend{gceCloud: gceCloud}
}

func (b *aneBackend) CalculateAdditions(network string, neededIPs int, currentIfaces []*networkInterface) []string {
	if neededIPs <= 0 {
		return nil
	}
	additions := make([]string, neededIPs)
	for i := range additions {
		additions[i] = "/32"
	}
	return additions
}

func (b *aneBackend) GetNetworkInterfaces(ctx context.Context, providerID string) ([]*networkInterface, error) {
	gceIfaces, err := b.gceCloud.GetInstanceNetworkInterfaces(ctx, providerID)
	if err != nil {
		return nil, err
	}
	ifaces := toNetworkInterfaces(gceIfaces)
	if len(ifaces) == 0 {
		return nil, fmt.Errorf("instance %q has no network interfaces", providerID)
	}

	anes, err := b.gceCloud.ListAliasNetworkEndpoints(ctx, providerID)
	if err != nil {
		return nil, fmt.Errorf("failed to list ANEs for %q: %w", providerID, err)
	}

	// notActive counts, by state, the endpoints that are left out below.
	notActive := map[string]int{}
	for _, endpoint := range anes {
		if endpoint == nil || endpoint.Status == nil {
			continue
		}
		// Attribute the endpoint to the interface in its subnetwork. The API
		// requires subnetwork on every AliasNetworkEndpoint, so one without
		// it, or in a subnetwork no interface is in, is not something this
		// node can account for.
		var targetIface *networkInterface
		for _, iface := range ifaces {
			if iface != nil && endpoint.Subnetwork != "" && gce.EqualResourceURLs(iface.Subnetwork, endpoint.Subnetwork) {
				targetIface = iface
				break
			}
		}
		if endpoint.Status.State != gce.ANEStateActive {
			// Skip endpoints in transient states (CREATING,
			// DELETING) and mark the interface so the spec and
			// status controllers requeue until they settle. If the
			// endpoint cannot be placed, flag the primary interface so
			// the deferral still happens.
			notActive[endpoint.Status.State]++
			if targetIface == nil {
				targetIface = ifaces[0]
			}
			targetIface.HasTransientANE = true
			continue
		}
		if endpoint.Subnetwork == "" {
			// Required by the API; its absence on an ACTIVE endpoint means
			// the response was scrubbed. Fail fast rather than lose track of
			// an allocated IP, as for the alias checks below.
			return nil, fmt.Errorf("active ANE %q on %q has no subnetwork (potential silent scrubbing or API version mismatch)", endpoint.Name, providerID)
		}
		if targetIface == nil {
			klog.Warningf("Skipping ANE %q on %q: subnetwork %q does not match any network interface on instance", endpoint.Name, providerID, endpoint.Subnetwork)
			continue
		}
		alias, ok := endpoint.Aliases[DefaultANEAliasNameIPv4]
		if !ok {
			// An endpoint carrying only an IPv6 alias is not one this
			// controller creates or understands (GCE does not support IPv6
			// ANEs today); leave it alone rather than fail the node.
			if hasOnlyIPv6Aliases(endpoint.Aliases) {
				klog.Warningf("Ignoring ANE %q on %q: IPv6 AliasNetworkEndpoints are not supported", endpoint.Name, providerID)
				continue
			}
			return nil, fmt.Errorf("active ANE %q on %q has no alias %q (potential silent scrubbing or API version mismatch)", endpoint.Name, providerID, DefaultANEAliasNameIPv4)
		}
		if alias.EffectiveIpAddress == "" {
			return nil, fmt.Errorf("active ANE %q on %q has empty IP address (potential silent scrubbing or API version mismatch)", endpoint.Name, providerID)
		}
		if alias.IpVersion == gce.ANEIPVersionIPv6 || netutils.IsIPv6String(alias.EffectiveIpAddress) {
			klog.Warningf("Ignoring ANE %q on %q: alias %q is IPv6 (%s), which is not supported", endpoint.Name, providerID, DefaultANEAliasNameIPv4, alias.EffectiveIpAddress)
			continue
		}

		targetIface.ANEs = append(targetIface.ANEs, aliasNetworkEndpoint{
			Name:                endpoint.Name,
			IPCIDRRange:         alias.EffectiveIpAddress + "/32",
			SubnetworkRangeName: alias.EffectiveSubnetworkRangeName,
		})
	}

	if len(notActive) > 0 {
		// One line per read rather than one per endpoint: the status
		// controller reads the instance while a batch is still being
		// created, when most of its endpoints are expected to be here.
		klog.V(2).Infof("Instance %q has ANEs that are not ACTIVE and are left out of its Pod CIDRs: %v", providerID, notActive)
	}

	return ifaces, nil
}

// hasOnlyIPv6Aliases reports whether every alias on an endpoint is IPv6, by
// declared version or by address family. Such endpoints are ignored: GCE does
// not support IPv6 AliasNetworkEndpoints and this controller never creates
// them.
func hasOnlyIPv6Aliases(aliases map[string]computepreview.AliasNetworkEndpointAlias) bool {
	if len(aliases) == 0 {
		return false
	}
	for _, a := range aliases {
		if a.IpVersion != gce.ANEIPVersionIPv6 && !netutils.IsIPv6String(a.EffectiveIpAddress) && !netutils.IsIPv6String(a.IpAddress) {
			return false
		}
	}
	return true
}

func (b *aneBackend) Mutate(ctx context.Context, providerID, networkURL string, additions []string, removals []string, sel rangeSelection) error {
	return b.MutateWithTopUp(ctx, providerID, networkURL, additions, removals, sel, nil, nil)
}

// MutateWithTopUp implements TopUpBackend.
func (b *aneBackend) MutateWithTopUp(ctx context.Context, providerID, networkURL string, additions []string, removals []string, sel rangeSelection, more AdditionDemandFunc, onProgress ProgressFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// Removals: find matching ANEs by CIDR and delete them concurrently.
	if len(removals) > 0 {
		anes, err := b.gceCloud.ListAliasNetworkEndpoints(ctx, providerID)
		if err != nil {
			return fmt.Errorf("failed to list ANEs for removal on %q: %w", providerID, err)
		}

		cidrToANEName := make(map[string]string, len(anes))
		for _, ep := range anes {
			if ep == nil {
				continue
			}
			alias, ok := ep.Aliases[DefaultANEAliasNameIPv4]
			if !ok || alias.EffectiveIpAddress == "" {
				continue
			}
			cidrToANEName[alias.EffectiveIpAddress+"/32"] = ep.Name
		}

		toDelete := sets.NewString()
		for _, rem := range removals {
			aneName, ok := cidrToANEName[rem]
			if !ok {
				klog.Warningf("ANE for removal CIDR %q not found on %q, skipping", rem, providerID)
				continue
			}
			toDelete.Insert(aneName)
		}

		if toDelete.Len() > 0 {
			g, gCtx := errgroup.WithContext(ctx)
			g.SetLimit(defaultANEMutationConcurrency)
			for _, targetName := range toDelete.List() {
				aneName := targetName
				g.Go(func() error {
					if err := gCtx.Err(); err != nil {
						return err
					}
					klog.Infof("Deleting ANE %q from %q", aneName, providerID)
					if err := b.gceCloud.DeleteAliasNetworkEndpoint(gCtx, providerID, aneName); err != nil {
						return fmt.Errorf("failed to delete ANE %q: %w", aneName, err)
					}
					return nil
				})
			}
			if err := g.Wait(); err != nil {
				return err
			}
		}
	}

	// Additions: create new ANEs for the instance concurrently. Every
	// addition is a /32, so the slice length is the number of endpoints.
	if len(additions) > 0 {
		subnetURL, err := b.resolveSubnetworkURL(ctx, providerID, networkURL)
		if err != nil {
			return err
		}
		// The ANE API only takes a list; a pinned range is a one-element list.
		return b.createANEs(ctx, providerID, subnetURL, sel.names(), len(additions), more, onProgress)
	}

	return nil
}

// newANEEndpoint builds the AliasNetworkEndpoint request body for the
// index-th endpoint created for providerID in this mutation.
func (b *aneBackend) newANEEndpoint(providerID, subnetURL string, candidateRanges []string, index int) *computepreview.AliasNetworkEndpoint {
	return &computepreview.AliasNetworkEndpoint{
		Name:                   generateANEName(providerID, index),
		Description:            DefaultANEDescription,
		Subnetwork:             subnetURL,
		SecurityTagInheritance: gce.ANESecurityTagInheritanceInherited,
		Aliases: map[string]computepreview.AliasNetworkEndpointAlias{
			DefaultANEAliasNameIPv4: {
				IpVersion:            gce.ANEIPVersionIPv4,
				SubnetworkRangeNames: candidateRanges,
			},
		},
	}
}

// createANEs creates initial endpoints for providerID with at most
// defaultANEMutationConcurrency operations in flight, and, if more is
// non-nil, keeps the slots busy with any further demand it reports.
//
// The dispatcher is a single goroutine that owns all the counters; workers
// only report completion on a channel. It consults more when launching
// would otherwise stall -- i.e. there is nothing left to launch but
// operations are still in flight -- and once more after the last operation
// completes, so demand that arrived during the final operation is served
// here rather than by a follow-up reconcile.
//
// If onProgress is non-nil it is called, at most once per
// aneProgressInterval, when endpoints have completed while others are still
// in flight. An endpoint is usable as soon as its own operation is done, so
// this lets the caller publish it without waiting for the slowest operation
// of a batch that top-ups may keep extending. Nothing is reported once the
// last operation has completed: returning is what tells the caller that.
//
// On the first failure the shared context is cancelled, which aborts the
// remaining in-flight operations the same way the errgroup did; the
// dispatcher then waits for them to report before returning the error.
func (b *aneBackend) createANEs(ctx context.Context, providerID, subnetURL string, candidateRanges []string, initial int, more AdditionDemandFunc, onProgress ProgressFunc) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make(chan error, defaultANEMutationConcurrency)
	// Dispatcher state. All of it is read and written only by the goroutine
	// running createANEs: launch and poll below are closures called
	// synchronously from the loop at the bottom, and the workers started by
	// launch never touch it -- each works on its own endpoint and reports
	// on results. So it needs no locking, and although launch and poll
	// update several of these in separate statements, nothing can observe
	// them part-way through.
	//
	// Between calls to launch and poll, which is wherever the loop reads
	// them, these hold:
	//
	//	launched + pending == initial + toppedUp
	//	0 <= inFlight <= defaultANEMutationConcurrency
	//	0 <= toppedUp <= maxANETopUpPerMutate
	//
	// A nil return happens only with pending == 0, inFlight == 0 and no
	// error, i.e. after exactly initial+toppedUp endpoints were created.
	var (
		// pending is the number of endpoints decided on but not yet
		// started: the initial batch plus everything absorbed by poll,
		// minus what launch has started. Only poll raises it and only
		// launch lowers it. It can remain positive when returning an error,
		// because nothing is launched after a failure.
		pending = initial
		// inFlight is the number of workers started whose result has not
		// yet been received, so launched-inFlight operations have finished.
		// launch raises it and receiving from results lowers it. results is
		// buffered to the concurrency limit, so a worker never blocks on
		// reporting, and createANEs only returns at inFlight == 0, so no
		// worker outlives the call.
		inFlight int
		// launched is the number of workers started so far. It never
		// decreases. It is also the index given to the next endpoint, which
		// keeps the names generated within one call distinct.
		launched int
		// toppedUp is the number of additions absorbed from more so far. It
		// never decreases and never exceeds maxANETopUpPerMutate.
		toppedUp int
		// firstErr is the first failure reported by a worker. Once it is
		// set nothing more is launched or absorbed; the dispatcher waits
		// for the workers still in flight and then returns it.
		firstErr error
	)
	progress := progressDebouncer{notify: onProgress, interval: aneProgressInterval}

	// launch starts a worker for the next pending endpoint. It runs on the
	// dispatcher goroutine; only the body of its go statement runs
	// concurrently, and that body does not touch the dispatcher state.
	launch := func() {
		endpoint := b.newANEEndpoint(providerID, subnetURL, candidateRanges, launched)
		launched++
		pending--
		inFlight++
		go func() {
			if err := ctx.Err(); err != nil {
				results <- err
				return
			}
			klog.Infof("Creating ANE %q on %q (subnetwork %q)", endpoint.Name, providerID, subnetURL)
			if err := b.gceCloud.CreateAliasNetworkEndpoint(ctx, providerID, endpoint); err != nil {
				results <- fmt.Errorf("failed to create ANE %q: %w", endpoint.Name, err)
				return
			}
			results <- nil
		}()
	}

	// poll asks more for new demand and adds it to pending, within the
	// top-up cap and the reconcile deadline. Like launch, it runs on the
	// dispatcher goroutine.
	poll := func() {
		if more == nil || firstErr != nil || ctx.Err() != nil || toppedUp >= maxANETopUpPerMutate {
			return
		}
		// Do not start work that cannot finish within the reconcile budget.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < gce.DefaultANEOperationTimeout {
			return
		}
		extra, err := more(ctx)
		if err != nil {
			klog.Warningf("Failed to check for additional ANE demand on %q, leaving it to the next reconcile: %v", providerID, err)
			return
		}
		n := min(len(extra), maxANETopUpPerMutate-toppedUp)
		if n <= 0 {
			return
		}
		klog.Infof("Absorbing %d additional ANE(s) for %q into the in-flight batch (initial=%d, topped up so far=%d)", n, providerID, initial, toppedUp)
		pending += n
		toppedUp += n
	}

	// The ticker bounds how long the dispatcher sleeps when nothing
	// completes, so that it keeps looking for new demand and delivers a
	// progress report that the debounce held back.
	ticker := time.NewTicker(aneTopUpPollInterval)
	defer ticker.Stop()

	for {
		for firstErr == nil && pending > 0 && inFlight < defaultANEMutationConcurrency {
			launch()
		}
		if inFlight == 0 {
			if firstErr != nil {
				return firstErr
			}
			// Nothing running and nothing queued: one last look for demand
			// that arrived during the final operation.
			poll()
			if pending == 0 {
				return nil
			}
			continue
		}
		// Operations are still in flight, so whatever has completed would
		// otherwise stay unpublished until they are done as well.
		if n := progress.flush(time.Now()); n > 0 {
			klog.V(2).Infof("Reported %d completed ANE(s) on %q while %d more are in flight", n, providerID, inFlight)
		}
		select {
		case err := <-results:
			inFlight--
			switch {
			case err == nil:
				progress.completed()
			case firstErr == nil:
				firstErr = err
				cancel()
			}
		case <-ticker.C:
		}
		// Only look for more work when the slots would otherwise go idle.
		if pending == 0 {
			poll()
		}
	}
}

// progressDebouncer turns the completions of one createANEs call into at
// most one ProgressFunc call per interval.
//
// The first completion is reported straight away, so the earliest endpoint
// is not held back at all; completions within interval of a report are
// folded into one further report once the interval has passed. It is owned
// by the dispatcher goroutine and is not safe for concurrent use.
type progressDebouncer struct {
	// notify may be nil, in which case nothing is ever reported.
	notify   ProgressFunc
	interval time.Duration

	// unreported counts completions since notify was last called, which
	// was at lastReport.
	unreported int
	lastReport time.Time
}

// completed records that one more endpoint has been created.
func (d *progressDebouncer) completed() {
	d.unreported++
}

// flush calls notify if there are completions it has not been told about
// and the previous call was at least interval before now. It returns how
// many completions the call covered, or 0 if it made none.
func (d *progressDebouncer) flush(now time.Time) int {
	if d.notify == nil || d.unreported == 0 || (!d.lastReport.IsZero() && now.Sub(d.lastReport) < d.interval) {
		return 0
	}
	n := d.unreported
	d.unreported = 0
	d.lastReport = now
	d.notify()
	return n
}

func (b *aneBackend) resolveSubnetworkURL(ctx context.Context, providerID, networkURL string) (string, error) {
	gceIfaces, err := b.gceCloud.GetInstanceNetworkInterfaces(ctx, providerID)
	if err != nil {
		return "", err
	}
	// networkURL is what resolveGCENetworkURL produced for the Kubernetes
	// network: the interface's VPC network URL, or its network attachment
	// URL for PSC interfaces, so match on either.
	for _, iface := range gceIfaces {
		if iface == nil || iface.Subnetwork == "" {
			continue
		}
		if networkURL == "" || gce.EqualResourceURLs(iface.Network, networkURL) ||
			(iface.NetworkAttachment != "" && gce.EqualResourceURLs(iface.NetworkAttachment, networkURL)) {
			return iface.Subnetwork, nil
		}
	}
	return "", fmt.Errorf("no subnetwork found on instance %q for network %q", providerID, networkURL)
}

// generateANEName creates an RFC 1035 compliant resource name for an ANE that
// is guaranteed to be at most 63 characters long:
// ane-<node-prefix>-<timestamp-hash>-<index>
//
// Note: The generated name is only used at creation time to ensure zonal name
// uniqueness. Lookups and deletions always match ANEs by Host.Instance and
// EffectiveIpAddress rather than parsing or reconstructing the resource name,
// so future changes to this format will not affect existing endpoints.
func generateANEName(nodeOrProviderID string, index int) string {
	nodeName := lastComponent(nodeOrProviderID)
	if dot := strings.Index(nodeName, "."); dot >= 0 {
		nodeName = nodeName[:dot]
	}

	var sb strings.Builder
	for _, ch := range strings.ToLower(nodeName) {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			sb.WriteRune(ch)
		} else {
			sb.WriteRune('-')
		}
	}
	cleanNode := strings.Trim(sb.String(), "-")

	suffix := fmt.Sprintf("-%x-%d", time.Now().UnixNano()%0xFFFFFF, index)
	maxNodeLen := 63 - len("ane-") - len(suffix)
	if len(cleanNode) > maxNodeLen {
		cleanNode = cleanNode[:maxNodeLen]
	}
	cleanNode = strings.Trim(cleanNode, "-")
	if cleanNode == "" {
		cleanNode = "node"
	}
	return fmt.Sprintf("ane-%s%s", cleanNode, suffix)
}
