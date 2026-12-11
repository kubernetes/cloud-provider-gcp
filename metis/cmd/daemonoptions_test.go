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

package main

import (
	"testing"
	"time"

	"github.com/spf13/pflag"
	"k8s.io/metis/pkg"
	"k8s.io/metis/pkg/daemon"
	"k8s.io/metis/pkg/ipam"
)

func TestDaemonOptionsFlags(t *testing.T) {
	// Default values match daemon/ipam/pkg package defaults.
	opts := newDaemonOptions()
	fs := pflag.NewFlagSet("daemon", pflag.ContinueOnError)
	opts.addFlags(fs)

	if err := fs.Parse(nil); err != nil {
		t.Fatalf("failed to parse default daemon flags: %v", err)
	}

	var cfg daemon.Config
	if err := opts.applyTo(&cfg); err != nil {
		t.Fatalf("applyTo failed: %v", err)
	}
	if cfg.MonitorInterval != daemon.DefaultMonitorInterval {
		t.Errorf("MonitorInterval = %v, want %v", cfg.MonitorInterval, daemon.DefaultMonitorInterval)
	}
	if cfg.ReleaseCooldown != ipam.DefaultReleaseCooldown {
		t.Errorf("ReleaseCooldown = %v, want %v", cfg.ReleaseCooldown, ipam.DefaultReleaseCooldown)
	}
	if cfg.DBPath != pkg.DefaultDBPath {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath, pkg.DefaultDBPath)
	}
	if cfg.SocketPath != pkg.DefaultSockPath {
		t.Errorf("SocketPath = %q, want %q", cfg.SocketPath, pkg.DefaultSockPath)
	}
	if cfg.DrainingExpiration != daemon.DefaultDrainingExpiration {
		t.Errorf("DrainingExpiration = %v, want %v", cfg.DrainingExpiration, daemon.DefaultDrainingExpiration)
	}
	if cfg.SustainedLowUtilizationDuration != daemon.DefaultSustainedLowUtilizationDuration {
		t.Errorf("SustainedLowUtilizationDuration = %v, want %v", cfg.SustainedLowUtilizationDuration, daemon.DefaultSustainedLowUtilizationDuration)
	}

	// Explicit overrides propagate through applyTo into daemon.Config.
	args := []string{
		"--monitor-interval=10s",
		"--release-cooldown=2m",
		"--db-path=/tmp/test.sqlite",
		"--socket-path=/tmp/test.sock",
		"--draining-expiration=3h",
		"--sustained-low-utilization-duration=4h",
	}
	if err := fs.Parse(args); err != nil {
		t.Fatalf("failed to parse custom daemon flags: %v", err)
	}
	if err := opts.applyTo(&cfg); err != nil {
		t.Fatalf("applyTo failed after custom parse: %v", err)
	}
	if cfg.MonitorInterval != 10*time.Second {
		t.Errorf("MonitorInterval = %v, want 10s", cfg.MonitorInterval)
	}
	if cfg.ReleaseCooldown != 2*time.Minute {
		t.Errorf("ReleaseCooldown = %v, want 2m", cfg.ReleaseCooldown)
	}
	if cfg.DBPath != "/tmp/test.sqlite" {
		t.Errorf("DBPath = %q, want /tmp/test.sqlite", cfg.DBPath)
	}
	if cfg.SocketPath != "/tmp/test.sock" {
		t.Errorf("SocketPath = %q, want /tmp/test.sock", cfg.SocketPath)
	}
	if cfg.DrainingExpiration != 3*time.Hour {
		t.Errorf("DrainingExpiration = %v, want 3h", cfg.DrainingExpiration)
	}
	if cfg.SustainedLowUtilizationDuration != 4*time.Hour {
		t.Errorf("SustainedLowUtilizationDuration = %v, want 4h", cfg.SustainedLowUtilizationDuration)
	}

	// Nil receiver and nil FlagSet are safe no-ops.
	var nilOpts *daemonOptions
	nilOpts.addFlags(fs)
	opts.addFlags(nil)
}

func TestDaemonCommandRegistersFlags(t *testing.T) {
	cmd := newDaemonCommand()
	expectedFlags := []string{
		"monitor-interval",
		"release-cooldown",
		"db-path",
		"socket-path",
		"draining-expiration",
		"sustained-low-utilization-duration",
	}
	for _, name := range expectedFlags {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("daemon command missing expected flag --%s", name)
		}
	}
}
