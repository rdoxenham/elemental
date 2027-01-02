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

package kernelcmdline

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/snapper"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/transaction"
)

const (
	procCmdline     = "/proc/cmdline"
	snapperName     = "snapper"
	snapperRootConf = "root"
)

// fipsArgs returns the kernel arguments required to boot a FIPS enabled deployment.
func fipsArgs() []string {
	return []string{"fips=1", fmt.Sprintf("boot=LABEL=%s", deployment.EfiLabel)}
}

// State describes the kernel command line of an installed system.
type State struct {
	// Snapshot is the ID of the running snapshot.
	Snapshot int `json:"snapshot"`
	// DefaultSnapshot is the ID of the snapshot booted by default on next boot.
	DefaultSnapshot int `json:"defaultSnapshot"`
	// Configured is the user defined kernel command line stored in the deployment file.
	// It is preserved across upgrades.
	Configured string `json:"configured"`
	// NextBoot is the full kernel command line of the default boot entry.
	NextBoot string `json:"nextBoot"`
	// Running is the kernel command line of the running system.
	Running string `json:"running"`
	// RebootRequired is true if the system will boot with a different kernel command line.
	RebootRequired bool `json:"rebootRequired"`
	// BootEntryDrift is true if the default boot entry doesn't match the configured kernel
	// command line (e.g. it was manually edited). Such changes are lost on the next upgrade.
	BootEntryDrift bool `json:"bootEntryDrift"`
}

// Manager reads and changes the kernel command line of the installed system it runs on.
type Manager struct {
	s *sys.System
}

// NewManager returns a new kernel command line manager for the running system.
func NewManager(s *sys.System) *Manager {
	return &Manager{s: s}
}

// installedSystem gathers the data of the running system needed to manage its kernel command line.
type installedSystem struct {
	d               *deployment.Deployment
	bl              bootloader.Bootloader
	espDir          string
	snapshot        int
	defaultSnapshot int
}

func (m Manager) load() (*installedSystem, error) {
	d, err := deployment.Parse(m.s, "/")
	if err != nil {
		return nil, fmt.Errorf("parsing deployment: %w", err)
	} else if d == nil {
		return nil, fmt.Errorf("deployment file not found, is this an installed Elemental system?")
	}

	if d.Snapshotter == nil || d.Snapshotter.Name != snapperName {
		return nil, fmt.Errorf("managing the kernel command line requires the '%s' snapshotter: %w", snapperName, errors.ErrUnsupported)
	}
	if d.BootConfig == nil {
		return nil, fmt.Errorf("no bootloader configuration found in deployment: %w", errors.ErrUnsupported)
	}

	bl, err := bootloader.New(d.BootConfig.Bootloader, m.s)
	if err != nil {
		return nil, fmt.Errorf("initializing bootloader: %w", err)
	}

	esp := d.GetEfiPartition()
	if esp == nil || esp.MountPoint == "" {
		return nil, fmt.Errorf("no mounted %s partition defined in deployment", deployment.EfiLabel)
	}

	snapshots, err := snapper.New(m.s).ListSnapshots("/", snapperRootConf)
	if err != nil {
		return nil, fmt.Errorf("listing snapshots: %w", err)
	}
	active, def := snapshots.GetActive(), snapshots.GetDefault()
	if active == 0 || def == 0 {
		return nil, fmt.Errorf("could not determine the running and default snapshots")
	}

	return &installedSystem{d: d, bl: bl, espDir: esp.MountPoint, snapshot: active, defaultSnapshot: def}, nil
}

// expectedKernelCmdline returns the full kernel command line Elemental generates for the running snapshot.
func (i installedSystem) expectedKernelCmdline(userArgs string) string {
	d := *i.d
	bootConfig := *i.d.BootConfig
	bootConfig.KernelCmdline = userArgs
	d.BootConfig = &bootConfig
	return d.SystemKernelCmdline(transaction.SnapperKernelCmdline(i.snapshot))
}

// State returns the current kernel command line state of the running system.
func (m Manager) State() (*State, error) {
	inst, err := m.load()
	if err != nil {
		return nil, err
	}
	return m.state(inst)
}

func (m Manager) state(inst *installedSystem) (*State, error) {
	running, err := m.s.FS().ReadFile(procCmdline)
	if err != nil {
		return nil, fmt.Errorf("reading running kernel command line: %w", err)
	}

	nextBoot, err := inst.bl.KernelCmdline(inst.espDir, bootloader.DefaultBootID)
	if err != nil {
		return nil, fmt.Errorf("reading default boot entry: %w", err)
	}

	st := &State{
		Snapshot:        inst.snapshot,
		DefaultSnapshot: inst.defaultSnapshot,
		Configured:      inst.d.BootConfig.KernelCmdline,
		NextBoot:        nextBoot,
		Running:         strings.TrimSpace(string(running)),
	}

	runningArgs, err := Parse(st.Running)
	if err != nil {
		return nil, fmt.Errorf("parsing running kernel command line: %w", err)
	}
	nextBootArgs, err := Parse(st.NextBoot)
	if err != nil {
		return nil, fmt.Errorf("parsing default boot entry kernel command line: %w", err)
	}
	st.RebootRequired = inst.snapshot != inst.defaultSnapshot || !runningArgs.WithoutBootloaderArgs().Equal(nextBootArgs)

	// The running deployment file only describes the default boot entry if both snapshots match
	if inst.snapshot == inst.defaultSnapshot {
		expected, err := Parse(inst.expectedKernelCmdline(inst.d.BootConfig.KernelCmdline))
		if err != nil {
			return nil, fmt.Errorf("parsing configured kernel command line: %w", err)
		}
		st.BootEntryDrift = !expected.Equal(nextBootArgs)
	}

	return st, nil
}

// Apply changes the user defined kernel command line of the running system. The change is stored
// in the deployment file, so it is kept on upgrades, and set on the boot entries of the running
// snapshot. Boot entries of other snapshots are not modified, so rolling back to a previous
// snapshot also rolls back its kernel command line. The change is effective after a reboot.
// With dryRun set nothing is written and the returned state shows the would-be result.
func (m Manager) Apply(edit Edit, dryRun bool) (*State, error) {
	logger := m.s.Logger()

	inst, err := m.load()
	if err != nil {
		return nil, err
	}

	if inst.snapshot != inst.defaultSnapshot {
		return nil, fmt.Errorf(
			"running snapshot %d is not the default snapshot %d (pending upgrade or rollback?): reboot into the default snapshot first",
			inst.snapshot, inst.defaultSnapshot,
		)
	}

	current, err := Parse(inst.d.BootConfig.KernelCmdline)
	if err != nil {
		return nil, fmt.Errorf("parsing configured kernel command line: %w", err)
	}

	updated, err := applyEdit(current, edit, inst.d.IsFipsEnabled())
	if err != nil {
		return nil, err
	}

	st, err := m.state(inst)
	if err != nil {
		return nil, err
	}

	if current.Equal(updated) {
		logger.Info("Kernel command line already up to date, nothing to do")
		return st, nil
	}

	if st.BootEntryDrift {
		logger.Warn("Default boot entry was modified outside of Elemental, its changes will be overwritten: '%s'", st.NextBoot)
	}

	newCmdline := inst.expectedKernelCmdline(updated.String())
	logger.Info("Updating kernel command line from '%s' to '%s'", current.String(), updated.String())

	if dryRun {
		st.Configured = updated.String()
		st.NextBoot = newCmdline
		st.BootEntryDrift = false
		runningArgs, _ := Parse(st.Running)
		newArgs, _ := Parse(newCmdline)
		st.RebootRequired = !runningArgs.WithoutBootloaderArgs().Equal(newArgs)
		return st, nil
	}

	err = m.write(inst, updated.String(), newCmdline)
	if err != nil {
		return nil, err
	}

	logger.Info("Kernel command line updated, reboot to apply it")
	return m.state(inst)
}

// applyEdit applies the edit to the configured user kernel arguments. FIPS arguments are owned by
// the deployment FIPS setting: they can never be added or changed (see Edit.Validate). On FIPS
// deployments they can't be removed either, the edit applies to the rest of the arguments and the
// FIPS arguments are kept, so even a Set preserves them. On non-FIPS deployments stray FIPS
// arguments can be deleted.
func applyEdit(current Cmdline, edit Edit, fips bool) (Cmdline, error) {
	if err := edit.Validate(); err != nil {
		return nil, err
	}
	if !fips {
		return current.Apply(edit)
	}

	for _, del := range edit.Delete {
		if IsFIPSArg(del) {
			return nil, fmt.Errorf("FIPS is enabled in this deployment, the '%s' kernel argument can't be removed", Key(del))
		}
	}

	required := fipsArgs()
	userArgs := slices.DeleteFunc(slices.Clone(current), IsFIPSArg)
	updatedUserArgs, err := userArgs.Apply(edit)
	if err != nil {
		return nil, err
	}

	// Keep the current command line untouched, including argument order, unless there are
	// actual changes or the FIPS arguments are not exactly the required ones.
	fipsInCurrent := slices.DeleteFunc(slices.Clone(current), func(arg string) bool {
		return !IsFIPSArg(arg)
	})
	if updatedUserArgs.Equal(userArgs) && fipsInCurrent.Equal(required) {
		return current, nil
	}
	return append(updatedUserArgs, required...), nil
}

// write sets the new kernel command line on the running snapshot boot entries and the deployment file.
// On failure previous boot entries are restored.
func (m Manager) write(inst *installedSystem, userArgs, fullCmdline string) (err error) {
	entries := []string{strconv.Itoa(inst.snapshot), bootloader.DefaultBootID}

	previous := map[string]string{}
	for _, id := range entries {
		previous[id], err = inst.bl.KernelCmdline(inst.espDir, id)
		if err != nil {
			return fmt.Errorf("reading boot entry '%s': %w", id, err)
		}
	}

	defer func() {
		if err == nil {
			return
		}
		for _, id := range entries {
			if rErr := inst.bl.SetKernelCmdline(inst.espDir, previous[id], id); rErr != nil {
				m.s.Logger().Error("Failed restoring boot entry '%s': %s", id, rErr.Error())
			}
		}
	}()

	err = inst.bl.SetKernelCmdline(inst.espDir, fullCmdline, entries...)
	if err != nil {
		return fmt.Errorf("updating boot entries: %w", err)
	}

	d := *inst.d
	bootConfig := *inst.d.BootConfig
	bootConfig.KernelCmdline = userArgs
	d.BootConfig = &bootConfig
	err = d.WriteDeploymentFile(m.s, "/")
	if err != nil {
		return fmt.Errorf("writing deployment file: %w", err)
	}
	inst.d = &d

	return nil
}
