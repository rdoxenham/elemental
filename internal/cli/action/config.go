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
	"strings"
	"text/tabwriter"

	"github.com/urfave/cli/v3"

	cmdpkg "github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/nodeconfig"
	"github.com/suse/elemental/v3/pkg/sys"
)

// ConfigApply converges the system to the given Day-2 configuration.
func ConfigApply(_ context.Context, cmd *cli.Command) error {
	args := &cmdpkg.ConfigArgs
	s, err := systemFromCommand(cmd)
	if err != nil {
		return err
	}

	data, err := s.FS().ReadFile(args.File)
	if err != nil {
		return fmt.Errorf("reading configuration: %w", err)
	}

	opts := nodeconfig.Options{DryRun: args.DryRun}
	if args.Options != "" {
		raw, err := s.FS().ReadFile(args.Options)
		if err != nil {
			return fmt.Errorf("reading options: %w", err)
		}
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&opts); err != nil {
			return fmt.Errorf("parsing options '%s': %w", args.Options, err)
		}
	}

	result, err := nodeconfig.NewApplier(s).Apply(data, opts)
	if err != nil {
		s.Logger().Error("Applying configuration failed")
		return err
	}

	w := writerOf(cmd)
	if args.Output == cmdpkg.ConfigOutputJSON {
		return writeJSON(w, result)
	}
	switch {
	case !result.Changed:
		_, err = fmt.Fprintln(w, "Configuration already applied, nothing to do")
	case result.DryRun:
		// Actions are only logged as they are performed, list them as the dry run result
		for _, action := range result.Actions {
			if _, err = fmt.Fprintf(w, "(dry run) %s\n", action); err != nil {
				return err
			}
		}
	default:
		changes := "changes"
		if len(result.Actions) == 1 {
			changes = "change"
		}
		_, err = fmt.Fprintf(w, "Configuration %s applied, %d %s\n", result.AppliedHash, len(result.Actions), changes)
	}
	if err != nil {
		return err
	}
	return writeRebootRequired(w, result.RebootRequired, result.RebootReasons)
}

// writeManaged prints the managed paths and units, one per line, with their origin and drift.
func writeManaged(w io.Writer, status *nodeconfig.Status) error {
	drift := map[string]string{}
	for _, d := range status.Drift {
		key := d.Path
		if d.Unit != "" {
			key = "unit:" + d.Unit
		}
		drift[key] = d.Reason
	}
	withDrift := func(line, key string) string {
		if reason, ok := drift[key]; ok {
			return line + "\tDRIFT: " + reason
		}
		return line
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "Managed paths: %d\n", status.ManagedPaths)
	for _, p := range status.Paths {
		origin := p.Origin
		switch {
		case p.Backup != "":
			origin = fmt.Sprintf("replaced, original in %s", p.Backup)
		case p.Origin == nodeconfig.OriginReplaced:
			origin = "replaced, original restored on removal"
		case p.Origin == nodeconfig.OriginParent:
			origin = "created (parent directory)"
		}
		fmt.Fprintln(tw, withDrift(fmt.Sprintf("  %s\t%s\t%s", p.Kind, p.Path, origin), p.Path))
	}
	fmt.Fprintf(tw, "Managed units: %d\n", status.ManagedUnits)
	for _, u := range status.Units {
		enablement := u.Enablement
		if enablement == "" {
			enablement = "unchanged"
		}
		origin := u.Origin
		if u.Origin == nodeconfig.OriginOS {
			origin = fmt.Sprintf("OS unit, originally %s", u.OriginalState)
		}
		fmt.Fprintln(tw, withDrift(fmt.Sprintf("  unit\t%s\t%s\t%s", u.Name, enablement, origin), "unit:"+u.Name))
	}
	return tw.Flush()
}

// writeRebootRequired prints whether a reboot is required and why.
func writeRebootRequired(w io.Writer, required bool, reasons []string) error {
	if !required {
		return nil
	}
	if _, err := fmt.Fprintln(w, "Reboot required:"); err != nil {
		return err
	}
	for _, reason := range reasons {
		if _, err := fmt.Fprintf(w, "  %s\n", reason); err != nil {
			return err
		}
	}
	return nil
}

// ConfigStatus shows the applied Day-2 configuration and any drift from it.
func ConfigStatus(_ context.Context, cmd *cli.Command) error {
	s, err := systemFromCommand(cmd)
	if err != nil {
		return err
	}

	status, err := nodeconfig.NewApplier(s).Status()
	if err != nil {
		return err
	}

	w := writerOf(cmd)
	if cmdpkg.ConfigArgs.Output == cmdpkg.ConfigOutputJSON {
		return writeJSON(w, status)
	}
	applied := "none"
	if status.AppliedHash != "" {
		applied = fmt.Sprintf("%s (%s)", status.AppliedHash, status.AppliedAt.Format("2006-01-02 15:04:05 MST"))
	}
	if _, err := fmt.Fprintf(w, "Applied configuration: %s\n", applied); err != nil {
		return err
	}
	if err := writeManaged(w, status); err != nil {
		return err
	}
	return writeRebootRequired(w, status.RebootRequired, status.RebootReasons)
}

func systemFromCommand(cmd *cli.Command) (*sys.System, error) {
	if cmd.Root().Metadata == nil || cmd.Root().Metadata["system"] == nil {
		return nil, fmt.Errorf("error setting up initial configuration")
	}
	return cmd.Root().Metadata["system"].(*sys.System), nil
}

func writerOf(cmd *cli.Command) io.Writer {
	if w := cmd.Root().Writer; w != nil {
		return w
	}
	return os.Stdout
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
