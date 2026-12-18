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
	"flag"
	"log"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"k8s.io/klog/v2"
)

const logFlushFreq = 5 * time.Second

// klogWriter bridges the standard log package to klog so library log output
// respects klog's configured destination (including file-only logging in CNI mode).
type klogWriter struct{}

func (klogWriter) Write(data []byte) (int, error) {
	klog.InfoDepth(1, string(data))
	return len(data), nil
}

func main() {
	defer klog.Flush()
	klog.InitFlags(nil)
	// Opt into the new klog behavior so that -stderrthreshold is honored even
	// when -logtostderr=true (the default).
	// Ref: kubernetes/klog#212, kubernetes/klog#432
	_ = flag.Set("legacy_stderr_threshold_behavior", "false")
	_ = flag.Set("stderrthreshold", "INFO")
	log.SetOutput(klogWriter{})
	log.SetFlags(0)
	klog.StartFlushDaemon(logFlushFreq)
	defer klog.StopFlushDaemon()

	// Base command (defaults to CNI plugin mode)
	rootCmd := &cobra.Command{
		Use:   "metis",
		Short: "Metis implements adaptive cluster IPAM for GKE",
		Run: func(_ *cobra.Command, _ []string) {
			runCni()
		},
	}

	// Register subcommands
	rootCmd.AddCommand(newDaemonCommand())
	rootCmd.AddCommand(newInstallCommand())
	rootCmd.AddCommand(newHealthCheckCommand())
	rootCmd.AddCommand(newAdminCommand())

	// Register standard/logging flags globally
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	rootCmd.PersistentFlags().AddFlagSet(pflag.CommandLine)

	// Execute parses flags and routes to the matching command
	if err := rootCmd.Execute(); err != nil {
		klog.ErrorS(err, "metis command failed")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
}
