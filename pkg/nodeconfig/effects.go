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
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// Writing a file is not always enough for a change to take effect: some files are only read at boot,
// others need a command to be applied to the running system. The rules below decide, for each file a
// configuration writes, restores or removes, the live actions applying the change, and whether a
// reboot is needed to get the running system to what a boot would give. For the latter they compare
// the versions of the file seen since boot, boot version first, with the current one, so changes
// reverted before a reboot don't require one. When unsure they require a reboot. Files matching no
// rule need nothing: they are read the next time a service starts or a user logs in.

// pathChange is a file or link an apply writes, restores or removes.
type pathChange struct {
	path string
	// Contents before and after the change, nil if missing (or a link).
	old, new []byte
	// link is set if the path is or was a link, its effect can't be checked.
	link bool
}

// liveAction is a command applying changes to the running system.
type liveAction struct {
	desc string
	cmd  string
	args []string
}

// effects are the live actions and the reboot reasons of an apply that can't be checked again,
// without duplicates.
type effects struct {
	live   []liveAction
	reboot []string
}

func (e *effects) addLive(desc, cmd string, args ...string) {
	if !slices.ContainsFunc(e.live, func(l liveAction) bool { return l.desc == desc }) {
		e.live = append(e.live, liveAction{desc: desc, cmd: cmd, args: args})
	}
}

func (e *effects) addReboot(reason string) {
	if !slices.Contains(e.reboot, reason) {
		e.reboot = append(e.reboot, reason)
	}
}

// Impact is the most a change to a path can need to take effect.
type Impact string

const (
	// ImpactNone changes are read the next time a service starts or a user logs in.
	ImpactNone Impact = "none"
	// ImpactLive changes are applied to the running system by a command.
	ImpactLive Impact = "live"
	// ImpactMayReboot changes may need a reboot, depending on the change and the system.
	ImpactMayReboot Impact = "mayReboot"
)

// rule handles the changes of the files matching paths (files, or directories and their contents)
// and suffix.
type rule struct {
	paths  []string
	suffix string
	impact Impact
	// live adds the live actions of a change.
	live func(c pathChange, e *effects)
	// reboot returns why a reboot is needed, given the versions of the file since boot (boot
	// version first, nil if missing) and its current contents.
	reboot func(a *Applier, path string, versions [][]byte, current []byte) []string
}

func (r rule) matches(path string) bool {
	if !slices.ContainsFunc(r.paths, func(p string) bool { return isWithin(path, p) }) {
		return false
	}
	return r.suffix == "" || strings.HasSuffix(path, r.suffix) || slices.Contains(r.paths, path)
}

func ruleFor(path string) (rule, bool) {
	for _, r := range rules {
		if r.matches(path) {
			return r, true
		}
	}
	return rule{}, false
}

// ChangeImpact returns the most a change to the given path can need to take effect, so callers can
// plan for it (e.g. drain nodes before a change that may need a reboot). The applier decides on the
// actual change and system.
func ChangeImpact(path string) Impact {
	if r, ok := ruleFor(path); ok {
		return r.impact
	}
	return ImpactNone
}

const confSuffix = ".conf"

var rules = []rule{
	{paths: []string{"/etc/sysctl.conf", "/etc/sysctl.d"}, suffix: confSuffix, impact: ImpactMayReboot, live: sysctlLive, reboot: sysctlReboot},
	{paths: []string{"/etc/modules-load.d"}, suffix: confSuffix, impact: ImpactMayReboot, live: modulesLoadLive, reboot: modulesLoadReboot},
	{paths: []string{"/etc/modprobe.d"}, suffix: confSuffix, impact: ImpactMayReboot, reboot: modprobeReboot},
	{paths: []string{"/etc/tmpfiles.d"}, suffix: confSuffix, impact: ImpactLive, live: tmpfilesLive},
	{paths: []string{"/etc/udev/rules.d"}, suffix: ".rules", impact: ImpactMayReboot, live: udevLive, reboot: changedSinceBoot("udev rules apply to existing devices on reboot")},
	{paths: []string{"/etc/systemd/journald.conf", "/etc/systemd/journald.conf.d"}, impact: ImpactLive, live: restartService("systemd-journald.service")},
	{paths: []string{"/etc/systemd/timesyncd.conf", "/etc/systemd/timesyncd.conf.d"}, impact: ImpactLive, live: restartService("systemd-timesyncd.service")},
	{paths: []string{"/etc/systemd/resolved.conf", "/etc/systemd/resolved.conf.d"}, impact: ImpactLive, live: restartService("systemd-resolved.service")},
	{
		paths: []string{
			"/etc/systemd/system.conf", "/etc/systemd/system.conf.d",
			"/etc/systemd/user.conf", "/etc/systemd/user.conf.d",
			"/etc/systemd/logind.conf", "/etc/systemd/logind.conf.d",
		},
		impact: ImpactMayReboot,
		reboot: changedSinceBoot("systemd reads it at boot"),
	},
}

// evalChange adds the live actions of a change, and records it in the boot state if it can need a
// reboot.
func (a *Applier) evalChange(c pathChange, e *effects, boot *BootState) {
	r, ok := ruleFor(c.path)
	if !ok {
		return
	}
	if c.link {
		e.addReboot(fmt.Sprintf("%s: links can't be checked", c.path))
		return
	}
	if r.live != nil {
		r.live(c, e)
	}
	if r.reboot != nil {
		boot.record(c.path, c.old, c.new)
	}
}

// rebootReasons returns why a reboot is needed for the files changed since boot. current overrides
// the contents on disk (dry runs).
func (a *Applier) rebootReasons(boot *BootState, current map[string][]byte) []string {
	reasons := slices.Clone(boot.Reasons)
	for _, path := range sortedKeys(boot.Files) {
		r, ok := ruleFor(path)
		if !ok || r.reboot == nil {
			continue
		}
		data, ok := current[path]
		if !ok {
			data = a.readRegular(path)
		}
		for _, reason := range r.reboot(a, path, boot.versions(path), data) {
			if !slices.Contains(reasons, reason) {
				reasons = append(reasons, reason)
			}
		}
	}
	return reasons
}

// sysctlLive applies the sysctl settings of added or changed files.
func sysctlLive(c pathChange, e *effects) {
	if c.new != nil {
		// All files, so the usual precedence between them applies
		e.addLive("apply sysctl settings", "/usr/lib/systemd/systemd-sysctl")
	}
}

// sysctlReboot requires a reboot for settings set since boot and no longer in the file, whose running
// value is one the file set: they keep it until reboot. Settings whose running value is none of them
// were never in effect (e.g. added by hand and not applied).
func sysctlReboot(a *Applier, path string, versions [][]byte, current []byte) []string {
	set := map[string][]string{}
	for _, v := range versions {
		for key, value := range sysctlSettings(v) {
			set[key] = append(set[key], value)
		}
	}
	var dropped []string
	for _, key := range missing(sortedKeys(set), sortedKeys(sysctlSettings(current))) {
		running, ok := a.sysctlValue(key)
		if !ok || slices.Contains(set[key], running) {
			dropped = append(dropped, key)
		}
	}
	if len(dropped) > 0 {
		return []string{fmt.Sprintf("%s: %s no longer set, the running value is kept until reboot", path, strings.Join(dropped, ", "))}
	}
	return nil
}

// sysctlSettings returns the settings of a sysctl file, values with normalized whitespace.
func sysctlSettings(data []byte) map[string]string {
	settings := map[string]string{}
	for _, line := range configLines(data) {
		key, value, _ := strings.Cut(line, "=")
		key = strings.ReplaceAll(strings.TrimPrefix(strings.TrimSpace(key), "-"), "/", ".")
		if key != "" {
			settings[key] = strings.Join(strings.Fields(value), " ")
		}
	}
	return settings
}

// sysctlValue returns the running value of a setting, with normalized whitespace.
func (a *Applier) sysctlValue(key string) (string, bool) {
	data, err := a.s.FS().ReadFile(filepath.Join("/proc/sys", strings.ReplaceAll(key, ".", "/")))
	if err != nil {
		return "", false
	}
	return strings.Join(strings.Fields(string(data)), " "), true
}

// modulesLoadLive loads the modules added to a file.
func modulesLoadLive(c pathChange, e *effects) {
	if len(missing(moduleNames(configLines(c.new)), moduleNames(configLines(c.old)))) > 0 {
		e.addLive("load kernel modules", "systemctl", "restart", "systemd-modules-load.service")
	}
}

// modulesLoadReboot requires a reboot for modules listed since boot, no longer listed and loaded.
func modulesLoadReboot(a *Applier, path string, versions [][]byte, current []byte) []string {
	var mods []string
	for _, v := range versions {
		mods = append(mods, moduleNames(configLines(v))...)
	}
	var reasons []string
	for _, mod := range missing(mods, moduleNames(configLines(current))) {
		if a.moduleLoaded(mod) {
			reasons = append(reasons, fmt.Sprintf("%s: module %s is loaded and no longer listed", path, mod))
		}
	}
	return reasons
}

// modprobeReboot requires a reboot for loaded modules whose configuration differs from the boot one,
// as it applies the next time the module is loaded.
func modprobeReboot(a *Applier, path string, versions [][]byte, current []byte) []string {
	bootCfg, cfg := modprobeConfig(versions[0]), modprobeConfig(current)
	mods := map[string]bool{}
	for mod := range bootCfg {
		mods[mod] = true
	}
	for mod := range cfg {
		mods[mod] = true
	}
	var reasons []string
	for _, mod := range sortedKeys(mods) {
		if !slices.Equal(bootCfg[mod], cfg[mod]) && a.moduleLoaded(mod) {
			reasons = append(reasons, fmt.Sprintf("%s: module %s is loaded, its new configuration applies on next load", path, mod))
		}
	}
	return reasons
}

// modprobeConfig returns the configuration lines of each module.
func modprobeConfig(data []byte) map[string][]string {
	cfg := map[string][]string{}
	for _, line := range configLines(data) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "blacklist", "install", "remove", "options", "softdep":
			mod := moduleName(fields[1])
			cfg[mod] = append(cfg[mod], line)
		}
	}
	return cfg
}

// tmpfilesLive creates the entries of added or changed files.
func tmpfilesLive(c pathChange, e *effects) {
	if c.new != nil {
		e.addLive(fmt.Sprintf("create tmpfiles entries of %s", c.path), "systemd-tmpfiles", "--create", c.path)
	}
}

// udevLive reloads the rules, for new events. Existing devices get them on reboot, as triggering them
// again can disrupt running devices.
func udevLive(_ pathChange, e *effects) {
	e.addLive("reload udev rules", "udevadm", "control", "--reload")
}

func restartService(unit string) func(pathChange, *effects) {
	return func(_ pathChange, e *effects) {
		e.addLive(fmt.Sprintf("restart unit %s", unit), "systemctl", "try-restart", unit)
	}
}

// changedSinceBoot requires a reboot if the file differs from its boot version.
func changedSinceBoot(why string) func(*Applier, string, [][]byte, []byte) []string {
	return func(_ *Applier, path string, versions [][]byte, current []byte) []string {
		if !bytes.Equal(versions[0], current) || (versions[0] == nil) != (current == nil) {
			return []string{fmt.Sprintf("%s: %s", path, why)}
		}
		return nil
	}
}

// moduleLoaded reports whether a kernel module is loaded (or built in with parameters).
func (a *Applier) moduleLoaded(mod string) bool {
	ok, _ := vfs.Exists(a.s.FS(), filepath.Join("/sys/module", moduleName(mod)))
	return ok
}

// moduleName normalizes a module name, '-' and '_' are equivalent.
func moduleName(mod string) string {
	return strings.ReplaceAll(mod, "-", "_")
}

func moduleNames(mods []string) []string {
	out := make([]string, len(mods))
	for i, mod := range mods {
		out[i] = moduleName(mod)
	}
	return out
}

// configLines returns the lines of a configuration file, without comments and blank lines.
func configLines(data []byte) []string {
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// missing returns the items of from that are not in in, sorted and without duplicates.
func missing(from, in []string) []string {
	var out []string
	for _, item := range from {
		if !slices.Contains(in, item) && !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	slices.Sort(out)
	return out
}
