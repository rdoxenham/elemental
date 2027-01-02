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

// Output formats of the config command.
const (
	ConfigOutputText = "text"
	ConfigOutputJSON = "json"
)

type ConfigFlags struct {
	File    string
	Options string
	DryRun  bool
	Output  string
}

var ConfigArgs ConfigFlags

func configOutputFlag() *cli.StringFlag {
	return &cli.StringFlag{
		Name:        "output",
		Aliases:     []string{"o"},
		Usage:       "Output format: text or json",
		Value:       ConfigOutputText,
		Destination: &ConfigArgs.Output,
		Validator: func(v string) error {
			if v != ConfigOutputText && v != ConfigOutputJSON {
				return fmt.Errorf("invalid --output value '%s', expected '%s' or '%s'", v, ConfigOutputText, ConfigOutputJSON)
			}
			return nil
		},
	}
}

func NewConfigCommand(appName string, apply, status func(context.Context, *cli.Command) error) *cli.Command {
	return &cli.Command{
		Name:  "config",
		Usage: "Apply Day-2 configuration to the installed system",
		Description: "Applies a subset of the Ignition configuration (files, directories, links and systemd units) to the\n" +
			"running system, within its writable volumes. Paths and units no longer in the configuration are restored\n" +
			"to how they were before they were first managed.",
		Commands: []*cli.Command{
			{
				Name:      "apply",
				Usage:     "Converge the system to an Ignition configuration",
				UsageText: fmt.Sprintf("%s config apply --file CONFIG [--options OPTIONS] [--dry-run] [OPTIONS]", appName),
				Action:    apply,
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:        "file",
						Aliases:     []string{"f"},
						Usage:       "Ignition configuration (spec 3.0 to 3.5) to apply",
						Destination: &ConfigArgs.File,
						Required:    true,
					},
					&cli.StringFlag{
						Name:        "options",
						Usage:       "JSON file with apply options, e.g. {\"activate\": false} to defer changes to next boot",
						Destination: &ConfigArgs.Options,
					},
					&cli.BoolFlag{
						Name:        "dry-run",
						Usage:       "Show the actions without applying them",
						Destination: &ConfigArgs.DryRun,
					},
					configOutputFlag(),
				},
			},
			{
				Name:      "status",
				Usage:     "Show the applied configuration and any drift from it",
				UsageText: fmt.Sprintf("%s config status [OPTIONS]", appName),
				Action:    status,
				Flags:     []cli.Flag{configOutputFlag()},
			},
		},
	}
}
