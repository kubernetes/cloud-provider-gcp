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
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"k8s.io/klog/v2"
	"k8s.io/metis/pkg/daemon"
)

func newDaemonCommand() *cobra.Command {
	opts := newDaemonOptions()

	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run the metis daemon",
		Run: func(cmd *cobra.Command, _ []string) {
			cmd.Flags().VisitAll(func(f *pflag.Flag) {
				klog.V(1).Infof("FLAG: --%s=%q", f.Name, f.Value)
			})
			var cfg daemon.Config
			_ = opts.applyTo(&cfg)
			d := daemon.NewDaemon(cfg)

			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			if err := d.Run(ctx); err != nil {
				klog.ErrorS(err, "Daemon failed to run")
				os.Exit(1)
			}
		},
	}

	opts.addFlags(cmd.Flags())

	return cmd
}
