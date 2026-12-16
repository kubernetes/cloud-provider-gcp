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
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"

	"github.com/containernetworking/cni/pkg/skel"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	"k8s.io/metis/pkg/cni"
	"k8s.io/metis/pkg/store"
)

func (f *Fixture) initCNI(socketPath, dbPath string) {
	f.t.Helper()
	logPath := filepath.Join(filepath.Dir(dbPath), "metis-cni.log")
	f.cniPlugin = cni.NewPlugin(
		cni.WithSocketPath(socketPath),
		cni.WithDBPath(dbPath),
		cni.WithLogFile(logPath),
	)

	_, v4Net, err := net.ParseCIDR(InitialPodCIDR)
	if err != nil {
		f.t.Fatalf("invalid initial CIDR %s: %v", InitialPodCIDR, err)
	}

	conf := cni.PluginConf{
		PluginConf: cnitypes.PluginConf{
			CNIVersion: "0.3.1",
			Name:       "gke-pod-network",
			Type:       "metis",
		},
		DaemonSocket: socketPath,
		DBPath:       dbPath,
		LogFile:      logPath,
		IPAM: cni.IPAM{
			Ranges: [][]cni.SubnetRange{{{Subnet: cnitypes.IPNet(*v4Net)}}},
			Routes: []cni.Route{{Dst: "0.0.0.0/0"}},
		},
	}

	data, err := json.Marshal(conf)
	if err != nil {
		f.t.Fatalf("failed to marshal CNI config: %v", err)
	}
	f.cniNetConf = data
}

func (f *Fixture) cniCmdArgs(id string) *skel.CmdArgs {
	return &skel.CmdArgs{
		ContainerID: id,
		Netns:       "/var/run/netns/" + id,
		IfName:      "eth0",
		Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=default", id),
		StdinData:   f.cniNetConf,
	}
}

// AllocatePod invokes the Metis CNI plugin's CmdAdd workflow to allocate an IP
// for a pod, returning the assigned IP address and its CIDR block.
func (f *Fixture) AllocatePod(id string) (ip, cidr string) {
	f.t.Helper()
	result, err := f.cniPlugin.CmdAddResult(f.cniCmdArgs(id))
	if err != nil {
		f.t.Fatalf("CNI CmdAdd(%s) failed: %v", id, err)
	}
	for _, ipConf := range result.IPs {
		if ipConf.Address.IP.To4() != nil {
			ip = ipConf.Address.IP.String()
			cidr = (&net.IPNet{
				IP:   ipConf.Address.IP.Mask(ipConf.Address.Mask),
				Mask: ipConf.Address.Mask,
			}).String()
			return ip, cidr
		}
	}
	f.t.Fatalf("CNI CmdAdd(%s) returned no IPv4 address: %v", id, result.IPs)
	return "", ""
}

// DeletePod invokes the Metis CNI plugin's CmdDel workflow to release a pod IP.
func (f *Fixture) DeletePod(id string) {
	f.t.Helper()
	if err := f.cniPlugin.CmdDel(f.cniCmdArgs(id)); err != nil {
		f.t.Fatalf("CNI CmdDel(%s) failed: %v", id, err)
	}
}

// BlockState queries the SQLite store directly for the state of a CIDR block.
func (f *Fixture) BlockState(cidr string) store.CidrBlockState {
	f.t.Helper()
	var state string
	row := f.store.DB().QueryRowContext(f.ctx, "SELECT state FROM cidr_blocks WHERE cidr = ? AND network = ?", cidr, defaultNetwork)
	if err := row.Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		f.t.Fatalf("failed to query block state for cidr %s: %v", cidr, err)
	}
	return store.CidrBlockState(state)
}

// Usage returns the current IPv4 IP usage for the default network.
func (f *Fixture) Usage() store.NetworkIPUsage {
	f.t.Helper()
	u, err := f.store.GetIPUsage(f.ctx, defaultNetwork, store.IPv4)
	if err != nil {
		f.t.Fatalf("GetIPUsage(IPv4) failed: %v", err)
	}
	return u
}
