/*
Copyright © 2027 SUSE LLC
SPDX-License-Identifier: Apache-2.0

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

package cmd

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"
)

const (
	KernelArgsOutputText = "text"
	KernelArgsOutputJSON = "json"
)

type KernelArgsFlags struct {
	Append  []string
	Delete  []string
	Replace []string
	Set     string
	DryRun  bool
	Verbose bool
	Output  string
}

var KernelArgsArgs KernelArgsFlags

func NewKernelArgsCommand(appName string, action func(context.Context, *cli.Command) error) *cli.Command {
	return &cli.Command{
		Name:      "kargs",
		Usage:     "Show or change the kernel command line of the installed system",
		UsageText: fmt.Sprintf("%s kargs [--append ARG]... [--delete ARG]... [--replace KEY=VALUE]... [--set ARGS] [OPTIONS]", appName),
		Description: "Without any change flag the current kernel command line is shown. Changes are stored in the deployment\n" +
			"file, so they are kept on upgrades, and applied to the boot entries of the running snapshot. They are effective\n" +
			"after a reboot. Changes are applied in the following order: --set, --delete, --replace and --append.",
		Before: func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
			if KernelArgsArgs.Output != KernelArgsOutputText && KernelArgsArgs.Output != KernelArgsOutputJSON {
				return ctx, cli.Exit(fmt.Sprintf("Error: Invalid --output value '%s', expected '%s' or '%s'.",
					KernelArgsArgs.Output, KernelArgsOutputText, KernelArgsOutputJSON), 1)
			}
			if KernelArgsArgs.DryRun && !cmd.IsSet("append") && !cmd.IsSet("delete") && !cmd.IsSet("replace") && !cmd.IsSet("set") {
				return ctx, cli.Exit("Error: --dry-run requires at least one of --append, --delete, --replace or --set.", 1)
			}
			return ctx, nil
		},
		Action: action,
		// Kernel arguments may include commas (e.g. 'console=ttyS0,115200'), each flag is a single argument
		DisableSliceFlagSeparator: true,
		Flags: []cli.Flag{
			&cli.StringSliceFlag{
				Name:        "append",
				Usage:       "Append a kernel argument, unless already present. Can be repeated",
				Destination: &KernelArgsArgs.Append,
			},
			&cli.StringSliceFlag{
				Name:        "delete",
				Usage:       "Delete a kernel argument: 'KEY=VALUE' deletes the exact argument, 'KEY' deletes the key with any value. Can be repeated",
				Destination: &KernelArgsArgs.Delete,
			},
			&cli.StringSliceFlag{
				Name:        "replace",
				Usage:       "Set 'KEY=VALUE' replacing any previous value of KEY, appended if KEY is not present. Can be repeated",
				Destination: &KernelArgsArgs.Replace,
			},
			&cli.StringFlag{
				Name:        "set",
				Usage:       "Replace the whole user defined kernel command line",
				Destination: &KernelArgsArgs.Set,
			},
			&cli.BoolFlag{
				Name:        "dry-run",
				Usage:       "Show the resulting kernel command line without applying it",
				Destination: &KernelArgsArgs.DryRun,
			},
			&cli.BoolFlag{
				Name:        "verbose",
				Usage:       "Also show the full next boot and running kernel command lines, including the arguments managed by Elemental",
				Destination: &KernelArgsArgs.Verbose,
			},
			&cli.StringFlag{
				Name:        "output",
				Aliases:     []string{"o"},
				Usage:       "Output format: text or json",
				Value:       KernelArgsOutputText,
				Destination: &KernelArgsArgs.Output,
			},
		},
	}
}
