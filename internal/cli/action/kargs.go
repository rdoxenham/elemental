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

package action

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	cmdpkg "github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/kernelcmdline"
	"github.com/suse/elemental/v3/pkg/sys"
)

// KernelArgs shows or changes the kernel command line of the installed system.
func KernelArgs(_ context.Context, cmd *cli.Command) error {
	args := &cmdpkg.KernelArgsArgs

	if cmd.Root().Metadata == nil || cmd.Root().Metadata["system"] == nil {
		return fmt.Errorf("error setting up initial configuration")
	}
	s := cmd.Root().Metadata["system"].(*sys.System)

	edit := kernelcmdline.Edit{
		Delete:  args.Delete,
		Replace: args.Replace,
		Append:  args.Append,
	}
	if cmd.IsSet("set") {
		edit.Set = &args.Set
	}

	manager := kernelcmdline.NewManager(s)

	var state *kernelcmdline.State
	var err error
	if edit.IsEmpty() {
		state, err = manager.State()
	} else {
		state, err = manager.Apply(edit, args.DryRun)
	}
	if err != nil {
		s.Logger().Error("Managing kernel command line failed")
		return err
	}

	return printKernelArgsState(cmd.Root().Writer, state, args)
}

func printKernelArgsState(w io.Writer, state *kernelcmdline.State, args *cmdpkg.KernelArgsFlags) error {
	if w == nil {
		w = os.Stdout
	}

	if args.Output == cmdpkg.KernelArgsOutputJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(state)
	}

	reboot := "no"
	if state.RebootRequired {
		reboot = "yes"
		if changes := nextBootChanges(state); changes != "" {
			reboot = fmt.Sprintf("yes (on next boot: %s)", changes)
		}
	}
	lines := []string{fmt.Sprintf("Kernel arguments: %s", state.Configured)}
	if args.Verbose {
		lines = append(lines,
			fmt.Sprintf("Next boot:        %s", state.NextBoot),
			fmt.Sprintf("Running:          %s", state.Running),
		)
	}
	lines = append(lines, fmt.Sprintf("Reboot required:  %s", reboot))
	if state.BootEntryDrift {
		lines = append(lines, "Warning: the default boot entry was modified outside of Elemental, "+
			"these changes are lost on the next kargs change or upgrade.")
	}
	if args.DryRun {
		lines = append(lines, "Dry run, nothing was changed.")
	}
	_, err := fmt.Fprintln(w, strings.Join(lines, "\n"))
	return err
}

// nextBootChanges returns the arguments the next boot adds (+arg) and removes (-arg) compared with the
// running kernel command line, ignoring the ones the bootloader adds.
func nextBootChanges(state *kernelcmdline.State) string {
	next, err := kernelcmdline.Parse(state.NextBoot)
	if err != nil {
		return ""
	}
	running, err := kernelcmdline.Parse(state.Running)
	if err != nil {
		return ""
	}
	running = running.WithoutBootloaderArgs()

	var changes []string
	for _, arg := range next {
		if !slices.Contains(running, arg) {
			changes = append(changes, "+"+arg)
		}
	}
	for _, arg := range running {
		if !slices.Contains(next, arg) {
			changes = append(changes, "-"+arg)
		}
	}
	return strings.Join(changes, " ")
}
