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

package nodeconfig

import (
	"fmt"
	"slices"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys"
)

// Unit states reported by 'systemctl is-enabled' that matter here.
const (
	unitEnabled  = "enabled"
	unitDisabled = "disabled"
	unitMasked   = "masked"
	unitNotFound = "not-found"
)

// systemd runs systemctl commands on the host.
type systemd struct {
	s *sys.System
}

func (d systemd) run(args ...string) error {
	out, err := d.s.Runner().Run("systemctl", args...)
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (d systemd) daemonReload() error          { return d.run("daemon-reload") }
func (d systemd) enable(unit string) error     { return d.run("enable", unit) }
func (d systemd) disable(unit string) error    { return d.run("disable", unit) }
func (d systemd) mask(unit string) error       { return d.run("mask", unit) }
func (d systemd) unmask(unit string) error     { return d.run("unmask", unit) }
func (d systemd) start(unit string) error      { return d.run("start", unit) }
func (d systemd) stop(unit string) error       { return d.run("stop", unit) }
func (d systemd) tryRestart(unit string) error { return d.run("try-restart", unit) }

// enabledStates are the states 'systemctl is-enabled' reports.
var enabledStates = []string{
	"enabled", "enabled-runtime", "linked", "linked-runtime", "alias", "masked", "masked-runtime",
	"static", "indirect", "disabled", "generated", "transient", "bad", "not-found",
}

// enabledState returns the 'systemctl is-enabled' state of a unit (e.g. enabled, disabled, masked,
// static, not-found). The command fails for any state other than enabled, so only its output counts,
// and errors (e.g. a missing unit file) are reported as not-found.
func (d systemd) enabledState(unit string) string {
	out, _ := d.s.Runner().Run("systemctl", "is-enabled", unit)
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 1 && slices.Contains(enabledStates, fields[0]) {
			return strings.TrimSuffix(fields[0], "-runtime")
		}
	}
	return unitNotFound
}

// isActive reports whether a unit is active (or activating/reloading).
func (d systemd) isActive(unit string) bool {
	out, _ := d.s.Runner().Run("systemctl", "is-active", unit)
	state := strings.TrimSpace(string(out))
	return state == "active" || state == "activating" || state == "reloading"
}
