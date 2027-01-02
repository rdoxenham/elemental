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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/ignition/v2/config/v3_5/types"

	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// SystemdUnitDir is where units and drop-ins are written.
const SystemdUnitDir = "/etc/systemd/system"

// Options tune how a configuration is applied.
type Options struct {
	// Activate applies the changes to the running system right away (default): units are started,
	// stopped or restarted and live actions, such as applying sysctl settings, are run. If false,
	// changes that need them take effect on next boot and a reboot is reported as required.
	Activate *bool `json:"activate,omitempty"`
	// DryRun reports the actions without applying them.
	DryRun bool `json:"-"`
}

// Result describes an apply.
type Result struct {
	AppliedHash string   `json:"appliedHash"`
	Changed     bool     `json:"changed"`
	DryRun      bool     `json:"dryRun,omitempty"`
	Actions     []string `json:"actions"`
	// RebootRequired is set if changes applied since boot, by this or previous applies, need a reboot
	// for the running system to match what a boot would give.
	RebootRequired bool     `json:"rebootRequired"`
	RebootReasons  []string `json:"rebootReasons,omitempty"`
}

// Applier applies Day-2 configurations to the running system.
type Applier struct {
	s        *sys.System
	systemd  systemd
	ids      idResolver
	stateDir string
	// chown changes the owner of a path, without following links.
	chown func(path string, uid, gid int) error
	// ownerOf returns the owner of a path from its file info.
	ownerOf func(path string, fi fs.FileInfo) (int, int)
}

// ApplierOption configures an Applier.
type ApplierOption func(*Applier)

// WithStateDir sets the state directory (default StateDir).
func WithStateDir(dir string) ApplierOption {
	return func(a *Applier) { a.stateDir = dir }
}

// WithOwnership sets the functions changing and reading path owners (default: the system ones).
func WithOwnership(chown func(path string, uid, gid int) error, ownerOf func(path string, fi fs.FileInfo) (int, int)) ApplierOption {
	return func(a *Applier) {
		a.chown = chown
		a.ownerOf = ownerOf
	}
}

// NewApplier returns an applier for the running system.
func NewApplier(s *sys.System, opts ...ApplierOption) *Applier {
	a := &Applier{s: s, systemd: systemd{s}, ids: idResolver{s.FS()}, stateDir: StateDir}
	a.chown = func(path string, uid, gid int) error {
		raw, err := s.FS().RawPath(path)
		if err != nil {
			return err
		}
		return os.Lchown(raw, uid, gid)
	}
	a.ownerOf = func(_ string, fi fs.FileInfo) (int, int) { return fileOwner(fi) }
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// desiredPath is a path as the configuration wants it.
type desiredPath struct {
	Kind    Kind
	Content []byte
	Target  string
	Mode    os.FileMode
	UID     int
	GID     int
	// Unit owning this path (unit files and drop-ins).
	Unit string
	// Implicit is a missing parent directory of a configuration path, created by the apply and
	// removed with the configuration if empty. Its mode and owner are not enforced.
	Implicit bool
}

func (d desiredPath) record(orig *Original) *PathRecord {
	rec := &PathRecord{Kind: d.Kind, Target: d.Target, Mode: uint32(d.Mode), UID: d.UID, GID: d.GID, Original: orig, Implicit: d.Implicit}
	if d.Kind == KindFile {
		rec.SHA256 = sha256Hex(d.Content)
	}
	return rec
}

// run is the state of a single apply.
type run struct {
	a            *Applier
	dryRun       bool
	activate     bool
	actions      []string
	changes      []pathChange
	effects      effects
	boot         *BootState
	relabel      []string
	changedUnits map[string]bool
	reload       bool
}

// act records an action and performs it, unless running in dry-run mode.
func (r *run) act(action string, f func() error) error {
	r.actions = append(r.actions, action)
	if r.dryRun {
		// Nothing is done, the caller reports the planned actions
		r.a.s.Logger().Debug("Dry run, skipping: %s", action)
		return nil
	}
	r.a.s.Logger().Info("%s", action)
	if err := f(); err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	return nil
}

// Apply converges the system to the given Ignition configuration: paths and units managed by the
// previous configuration and absent from this one are restored to their original state, the ones
// in this configuration are created or updated.
func (a *Applier) Apply(data []byte, opts Options) (*Result, error) {
	cfg, err := Parse(data)
	if err != nil {
		return nil, err
	}

	d, err := deployment.Parse(a.s, "/")
	if err != nil {
		return nil, fmt.Errorf("parsing deployment: %w", err)
	} else if d == nil {
		return nil, fmt.Errorf("deployment file not found, is this an installed Elemental system?")
	}

	policy := NewPathPolicy(d)
	paths, units, err := a.desired(cfg, policy)
	if err != nil {
		return nil, err
	}

	unlock, err := a.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()

	st, err := a.loadState()
	if err != nil {
		return nil, err
	}

	if err := a.addImplicitParents(st, policy, paths); err != nil {
		return nil, err
	}

	r := &run{
		a: a, dryRun: opts.DryRun, activate: opts.Activate == nil || *opts.Activate,
		changedUnits: map[string]bool{}, boot: a.currentBoot(st),
	}

	// Record how new paths and units are before touching anything, and persist it first so a failed
	// apply never loses an original.
	if err := r.captureOriginals(st, paths, units); err != nil {
		return nil, err
	}
	if !r.dryRun {
		if err := a.saveState(st); err != nil {
			return nil, err
		}
	}

	removedUnits, err := r.removeStale(st, paths, units)
	if err != nil {
		return nil, err
	}
	if err := r.applyPaths(st, paths); err != nil {
		return nil, err
	}
	// Before anything reads the new files
	if len(r.relabel) > 0 && !r.dryRun {
		a.restoreLabels(r.relabel)
	}
	if err := r.applyUnits(st, units, removedUnits); err != nil {
		return nil, err
	}
	if err := r.applyEffects(); err != nil {
		return nil, err
	}

	return r.finish(st, sha256Hex(data))
}

// finish records the applied configuration and any pending reboot, and returns the result.
func (r *run) finish(st *State, hash string) (*Result, error) {
	changed := len(r.actions) > 0
	for _, reason := range r.effects.reboot {
		if !slices.Contains(r.boot.Reasons, reason) {
			r.boot.Reasons = append(r.boot.Reasons, reason)
		}
	}
	// Changed files are compared as written, even if a dry run didn't write them
	current := map[string][]byte{}
	for _, c := range r.changes {
		current[c.path] = c.new
	}
	reasons := r.a.rebootReasons(r.boot, current)

	if !r.dryRun {
		st.Boot = r.boot
		if r.boot.isEmpty() {
			st.Boot = nil
		}
		if err := r.a.saveApplied(st, hash, changed); err != nil {
			return nil, err
		}
	}

	return &Result{
		AppliedHash: hash, Changed: changed, DryRun: r.dryRun, Actions: r.actions,
		RebootRequired: len(reasons) > 0, RebootReasons: reasons,
	}, nil
}

// desired returns the paths and units the configuration wants, after checking them against the policy.
func (a *Applier) desired(cfg types.Config, policy PathPolicy) (map[string]desiredPath, map[string]types.Unit, error) {
	paths := map[string]desiredPath{}
	var errs []error

	add := func(path string, p desiredPath) {
		if err := a.checkPath(policy, path); err != nil {
			errs = append(errs, err)
			return
		}
		if _, ok := paths[path]; ok {
			errs = append(errs, fmt.Errorf("path '%s' is defined more than once", path))
			return
		}
		paths[path] = p
	}

	for _, dir := range cfg.Storage.Directories {
		uid, gid, err := a.owner(dir.Node)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		add(dir.Path, desiredPath{Kind: KindDirectory, Mode: fileMode(dir.Mode, 0o755), UID: uid, GID: gid})
	}
	for _, file := range cfg.Storage.Files {
		uid, gid, err := a.owner(file.Node)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		content, err := decodeContents(file.Contents)
		if err != nil {
			errs = append(errs, fmt.Errorf("file '%s': %w", file.Path, err))
			continue
		}
		add(file.Path, desiredPath{Kind: KindFile, Content: content, Mode: fileMode(file.Mode, 0o644), UID: uid, GID: gid})
	}
	for _, link := range cfg.Storage.Links {
		uid, gid, err := a.owner(link.Node)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if link.Target == nil || *link.Target == "" {
			errs = append(errs, fmt.Errorf("link '%s' has no target", link.Path))
			continue
		}
		add(link.Path, desiredPath{Kind: KindLink, Target: *link.Target, Mode: 0o777, UID: uid, GID: gid})
	}

	units := map[string]types.Unit{}
	for _, unit := range cfg.Systemd.Units {
		if !validName(unit.Name) {
			errs = append(errs, fmt.Errorf("invalid unit name '%s'", unit.Name))
			continue
		}
		units[unit.Name] = unit
		if unit.Contents != nil && (unit.Mask == nil || !*unit.Mask) {
			add(filepath.Join(SystemdUnitDir, unit.Name),
				desiredPath{Kind: KindFile, Content: []byte(*unit.Contents), Mode: 0o644, Unit: unit.Name})
		}
		for _, dropin := range unit.Dropins {
			if !validName(dropin.Name) {
				errs = append(errs, fmt.Errorf("invalid drop-in name '%s' for unit '%s'", dropin.Name, unit.Name))
				continue
			}
			content := ""
			if dropin.Contents != nil {
				content = *dropin.Contents
			}
			add(filepath.Join(SystemdUnitDir, unit.Name+".d", dropin.Name),
				desiredPath{Kind: KindFile, Content: []byte(content), Mode: 0o644, Unit: unit.Name})
		}
	}

	return paths, units, errors.Join(errs...)
}

// saveApplied records the applied configuration. AppliedAt is when this configuration was applied,
// re-applying it without changes keeps it.
func (a *Applier) saveApplied(st *State, hash string, changed bool) error {
	if st.AppliedHash != hash || changed || st.AppliedAt == nil {
		now := time.Now().UTC()
		st.AppliedAt = &now
	}
	st.AppliedHash = hash
	return a.saveState(st)
}

// addImplicitParents adds the missing parent directories of the configuration paths, so they are
// tracked and removed with the configuration, as well as the ones a previous apply created.
func (a *Applier) addImplicitParents(st *State, policy PathPolicy, paths map[string]desiredPath) error {
	for _, path := range sortedKeys(paths) {
		for dir := filepath.Dir(path); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
			if _, ok := paths[dir]; ok {
				break
			}
			if rec, ok := st.Paths[dir]; !ok || !rec.Implicit {
				exists, err := vfs.Exists(a.s.FS(), dir)
				if err != nil {
					return fmt.Errorf("inspecting '%s': %w", dir, err)
				}
				// Paths outside the policy are still created, but never removed
				if exists || policy.Check(dir) != nil {
					break
				}
			}
			paths[dir] = desiredPath{Kind: KindDirectory, Mode: 0o755, Implicit: true}
		}
	}
	return nil
}

// checkPath checks the path, and the path with its parent directories resolved, so symbolic links
// can't be used to escape the policy.
func (a *Applier) checkPath(policy PathPolicy, path string) error {
	if err := policy.Check(path); err != nil {
		return err
	}
	parent, err := a.s.FS().RawPath(filepath.Dir(path))
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("resolving '%s': %w", filepath.Dir(path), err)
	}
	// Remove the test FS prefix, if any
	root, _ := a.s.FS().RawPath("/")
	if root != "/" {
		resolvedRoot, _ := filepath.EvalSymlinks(root)
		resolved = "/" + strings.TrimPrefix(strings.TrimPrefix(resolved, resolvedRoot), "/")
	}
	if resolved != filepath.Dir(path) {
		if err := policy.Check(filepath.Join(resolved, filepath.Base(path))); err != nil {
			return fmt.Errorf("path '%s' resolves to a path that can't be managed: %w", path, err)
		}
	}
	return nil
}

func (a *Applier) owner(n types.Node) (int, int, error) {
	uid, err := a.ids.uid(n.User)
	if err != nil {
		return 0, 0, fmt.Errorf("path '%s': %w", n.Path, err)
	}
	gid, err := a.ids.gid(n.Group)
	if err != nil {
		return 0, 0, fmt.Errorf("path '%s': %w", n.Path, err)
	}
	return uid, gid, nil
}

// captureOriginals records the original state of paths and units the state doesn't know yet.
func (r *run) captureOriginals(st *State, paths map[string]desiredPath, units map[string]types.Unit) error {
	for _, path := range sortedKeys(paths) {
		if _, ok := st.Paths[path]; ok {
			continue
		}
		orig, err := r.a.capture(path, r.dryRun)
		if err != nil {
			return err
		}
		// The desired fields are set once the path is applied
		st.Paths[path] = &PathRecord{Kind: paths[path].Kind, Original: orig}
	}
	for _, name := range sortedKeys(units) {
		if _, ok := st.Units[name]; ok {
			continue
		}
		st.Units[name] = &UnitRecord{OriginalState: r.a.systemd.enabledState(name)}
	}
	return nil
}

// capture returns the current state of a path, backing up regular files, or nil if it doesn't exist.
func (a *Applier) capture(path string, dryRun bool) (*Original, error) {
	fi, err := a.s.FS().Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspecting '%s': %w", path, err)
	}

	uid, gid := a.ownerOf(path, fi)
	orig := &Original{Mode: uint32(fileModeBits(fi.Mode())), UID: uid, GID: gid}
	switch {
	case fi.Mode().IsRegular():
		orig.Kind = KindFile
		orig.Backup = sha256Hex([]byte(path))
		if dryRun {
			return orig, nil
		}
		data, err := a.s.FS().ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("backing up '%s': %w", path, err)
		}
		dir := filepath.Join(a.stateDir, backupDir)
		if err := vfs.MkdirAll(a.s.FS(), dir, 0o700); err != nil {
			return nil, fmt.Errorf("creating backup directory: %w", err)
		}
		if err := a.s.FS().WriteFile(filepath.Join(dir, orig.Backup), data, 0o600); err != nil {
			return nil, fmt.Errorf("backing up '%s': %w", path, err)
		}
	case fi.Mode()&fs.ModeSymlink != 0:
		orig.Kind = KindLink
		orig.Target, err = a.s.FS().Readlink(path)
		if err != nil {
			return nil, fmt.Errorf("reading link '%s': %w", path, err)
		}
	case fi.IsDir():
		orig.Kind = KindDirectory
	default:
		return nil, fmt.Errorf("'%s' is not a regular file, directory or link", path)
	}
	return orig, nil
}

// removeStale restores the paths and units the previous configuration managed and the new one
// doesn't. It returns the removed units, whose enablement is restored once units are reloaded.
func (r *run) removeStale(st *State, paths map[string]desiredPath, units map[string]types.Unit) (map[string]*UnitRecord, error) {
	removedUnits := map[string]*UnitRecord{}
	for _, name := range sortedKeys(st.Units) {
		if _, ok := units[name]; ok {
			continue
		}
		rec := st.Units[name]
		removedUnits[name] = rec
		// Units created by a configuration are stopped and disabled while their file still exists
		if rec.OriginalState == unitNotFound {
			err := r.act(fmt.Sprintf("stop and disable unit %s", name), func() error {
				if r.a.systemd.isActive(name) {
					if err := r.a.systemd.stop(name); err != nil {
						return err
					}
				}
				if r.a.systemd.enabledState(name) == unitEnabled {
					return r.a.systemd.disable(name)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}

	var stale []string
	for path := range st.Paths {
		if _, ok := paths[path]; !ok {
			stale = append(stale, path)
		}
	}
	// Files and links first, then directories, deepest first
	slices.SortFunc(stale, func(x, y string) int {
		dx, dy := st.Paths[x].Kind == KindDirectory, st.Paths[y].Kind == KindDirectory
		switch {
		case dx != dy && dx:
			return 1
		case dx != dy:
			return -1
		case dx:
			return strings.Count(y, "/") - strings.Count(x, "/")
		}
		return strings.Compare(x, y)
	})

	for _, path := range stale {
		if err := r.restore(path, st.Paths[path]); err != nil {
			return nil, err
		}
		if isWithin(path, SystemdUnitDir) {
			r.reload = true
			if unit := unitOfPath(path); unit != "" {
				r.changedUnits[unit] = true
			}
		}
		if !r.dryRun {
			delete(st.Paths, path)
		}
	}
	return removedUnits, nil
}

// restore brings a path back to its original state, or removes it if it didn't exist.
func (r *run) restore(path string, rec *PathRecord) error {
	fs := r.a.s.FS()
	orig := rec.Original
	if rec.Kind != KindDirectory {
		r.recordRestore(path, rec)
	}
	if orig == nil {
		if rec.Kind == KindDirectory {
			entries, err := fs.ReadDir(path)
			if err == nil && len(entries) > 0 {
				r.a.s.Logger().Warn("Not removing directory '%s', it isn't empty", path)
				return nil
			}
		}
		if ok, _ := vfs.Exists(fs, path); !ok {
			return nil
		}
		return r.act(fmt.Sprintf("remove %s %s", rec.Kind, path), func() error { return fs.Remove(path) })
	}

	switch orig.Kind {
	case KindFile:
		return r.act(fmt.Sprintf("restore original file %s", path), func() error {
			backup := filepath.Join(r.a.stateDir, backupDir, orig.Backup)
			data, err := fs.ReadFile(backup)
			if err != nil {
				return fmt.Errorf("reading backup: %w", err)
			}
			if err := r.a.writeFile(path, data, os.FileMode(orig.Mode), orig.UID, orig.GID); err != nil {
				return err
			}
			r.relabel = append(r.relabel, path)
			return fs.Remove(backup)
		})
	case KindLink:
		return r.act(fmt.Sprintf("restore original link %s", path), func() error {
			return r.a.writeLink(path, orig.Target, orig.UID, orig.GID)
		})
	case KindDirectory:
		return r.act(fmt.Sprintf("restore original directory permissions of %s", path), func() error {
			return r.a.setMeta(path, os.FileMode(orig.Mode), orig.UID, orig.GID, false)
		})
	}
	return fmt.Errorf("unknown original kind '%s' for '%s'", orig.Kind, path)
}

// applyPaths creates or updates the paths of the configuration: directories first, shallowest
// first, then files and links.
func (r *run) applyPaths(st *State, paths map[string]desiredPath) error {
	ordered := sortedKeys(paths)
	slices.SortStableFunc(ordered, func(x, y string) int {
		dx, dy := paths[x].Kind == KindDirectory, paths[y].Kind == KindDirectory
		switch {
		case dx != dy && dx:
			return -1
		case dx != dy:
			return 1
		case dx:
			return strings.Count(x, "/") - strings.Count(y, "/")
		}
		return 0
	})

	for _, path := range ordered {
		want := paths[path]
		changed, err := r.a.differs(path, want)
		if err != nil {
			return err
		}
		if changed {
			if want.Kind != KindDirectory {
				r.changes = append(r.changes, pathChange{
					path: path, old: r.a.readRegular(path), new: want.Content, link: want.Kind == KindLink || r.a.isLink(path),
				})
			}
			err = r.act(fmt.Sprintf("write %s %s", want.Kind, path), func() error {
				switch want.Kind {
				case KindDirectory:
					return r.a.writeDir(path, want.Mode, want.UID, want.GID)
				case KindLink:
					return r.a.writeLink(path, want.Target, want.UID, want.GID)
				default:
					return r.a.writeFile(path, want.Content, want.Mode, want.UID, want.GID)
				}
			})
			if err != nil {
				return err
			}
			r.relabel = append(r.relabel, path)
			if want.Unit != "" {
				r.reload = true
				r.changedUnits[want.Unit] = true
			}
		}
		if !r.dryRun {
			st.Paths[path] = want.record(st.Paths[path].Original)
		}
	}
	return nil
}

// applyUnits reloads systemd if needed, sets the enablement of the configuration units, restores the
// enablement of removed units and starts, stops or restarts units as requested.
func (r *run) applyUnits(st *State, units map[string]types.Unit, removed map[string]*UnitRecord) error {
	sd := r.a.systemd
	if r.reload {
		if err := r.act("reload systemd units", sd.daemonReload); err != nil {
			return err
		}
	}

	for _, name := range sortedKeys(removed) {
		rec := removed[name]
		if err := r.restoreUnit(name, rec); err != nil {
			return err
		}
		if r.changedUnits[name] && rec.OriginalState != unitNotFound && sd.isActive(name) {
			if err := r.activation(fmt.Sprintf("restart unit %s", name), func() error { return sd.tryRestart(name) }); err != nil {
				return err
			}
		}
		if !r.dryRun {
			delete(st.Units, name)
		}
	}

	for _, name := range sortedKeys(units) {
		unit := units[name]
		if err := r.setEnablement(name, unit, st.Units[name]); err != nil {
			return err
		}
		if err := r.activateUnit(name, unit); err != nil {
			return err
		}
	}
	return nil
}

// setEnablement masks, unmasks, enables or disables a configured unit as requested.
func (r *run) setEnablement(name string, unit types.Unit, rec *UnitRecord) error {
	sd := r.a.systemd
	masked := unit.Mask != nil && *unit.Mask
	state := sd.enabledState(name)

	switch {
	case masked && state != unitMasked:
		if err := r.act(fmt.Sprintf("mask unit %s", name), func() error { return sd.mask(name) }); err != nil {
			return err
		}
	case !masked && rec.Mask && state == unitMasked:
		if err := r.act(fmt.Sprintf("unmask unit %s", name), func() error { return sd.unmask(name) }); err != nil {
			return err
		}
		state = sd.enabledState(name)
	}

	if !masked && unit.Enabled != nil {
		var err error
		switch {
		case *unit.Enabled && state != unitEnabled:
			err = r.act(fmt.Sprintf("enable unit %s", name), func() error { return sd.enable(name) })
		case !*unit.Enabled && state == unitEnabled:
			err = r.act(fmt.Sprintf("disable unit %s", name), func() error { return sd.disable(name) })
		}
		if err != nil {
			return err
		}
	}

	if !r.dryRun {
		rec.Mask = masked
		rec.Enabled = unit.Enabled
	}
	return nil
}

// restoreUnit restores the enablement of a unit no configuration manages anymore.
func (r *run) restoreUnit(name string, rec *UnitRecord) error {
	sd := r.a.systemd
	if rec.OriginalState == unitNotFound || (rec.Enabled == nil && !rec.Mask) {
		return nil
	}
	state := sd.enabledState(name)
	if rec.Mask && state == unitMasked && rec.OriginalState != unitMasked {
		if err := r.act(fmt.Sprintf("unmask unit %s", name), func() error { return sd.unmask(name) }); err != nil {
			return err
		}
		state = sd.enabledState(name)
	}
	switch {
	case rec.OriginalState == unitEnabled && state != unitEnabled:
		return r.act(fmt.Sprintf("enable unit %s (original state)", name), func() error { return sd.enable(name) })
	case rec.OriginalState == unitDisabled && state == unitEnabled:
		return r.act(fmt.Sprintf("disable unit %s (original state)", name), func() error { return sd.disable(name) })
	case rec.OriginalState == unitMasked && state != unitMasked:
		return r.act(fmt.Sprintf("mask unit %s (original state)", name), func() error { return sd.mask(name) })
	}
	return nil
}

// activateUnit makes the runtime state of a unit match the configuration: enabled units run,
// disabled and masked ones don't, and running units whose definition changed are restarted.
func (r *run) activateUnit(name string, unit types.Unit) error {
	sd := r.a.systemd
	active := sd.isActive(name)
	masked := unit.Mask != nil && *unit.Mask
	switch {
	case (masked || (unit.Enabled != nil && !*unit.Enabled)) && active:
		return r.activation(fmt.Sprintf("stop unit %s", name), func() error { return sd.stop(name) })
	case masked:
		return nil
	case unit.Enabled != nil && *unit.Enabled && !active:
		return r.activation(fmt.Sprintf("start unit %s", name), func() error { return sd.start(name) })
	case active && r.changedUnits[name]:
		return r.activation(fmt.Sprintf("restart unit %s", name), func() error { return sd.tryRestart(name) })
	}
	return nil
}

// activation performs an action on the running system, or defers it to next boot if activation is
// disabled, which requires a reboot.
func (r *run) activation(action string, f func() error) error {
	if !r.activate {
		r.effects.addReboot(fmt.Sprintf("%s: activation disabled, applies on reboot", action))
		return nil
	}
	return r.act(action, f)
}

// applyEffects runs the live actions the changed files need and collects the reboot reasons.
func (r *run) applyEffects() error {
	for _, c := range r.changes {
		r.a.evalChange(c, &r.effects, r.boot)
	}
	for _, l := range r.effects.live {
		err := r.activation(l.desc, func() error {
			out, err := r.a.s.Runner().Run(l.cmd, l.args...)
			if err != nil {
				return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// recordRestore records the change of restoring a path to its original state, or removing it.
func (r *run) recordRestore(path string, rec *PathRecord) {
	c := pathChange{path: path, old: r.a.readRegular(path), link: rec.Kind == KindLink || r.a.isLink(path)}
	if orig := rec.Original; orig != nil {
		switch orig.Kind {
		case KindFile:
			c.new, _ = r.a.s.FS().ReadFile(filepath.Join(r.a.stateDir, backupDir, orig.Backup))
		case KindLink:
			c.link = true
		}
	}
	if c.old == nil && c.new == nil && !c.link {
		return
	}
	r.changes = append(r.changes, c)
}

// readRegular returns the contents of a regular file, nil if missing or not a regular file.
func (a *Applier) readRegular(path string) []byte {
	fi, err := a.s.FS().Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	data, err := a.s.FS().ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

func (a *Applier) isLink(path string) bool {
	fi, err := a.s.FS().Lstat(path)
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

// differs reports whether a path doesn't match its desired state. It fails if the path exists with a
// kind it can't be converted from (a directory can't become a file or a link, and the opposite).
func (a *Applier) differs(path string, want desiredPath) (bool, error) {
	fi, err := a.s.FS().Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, fmt.Errorf("inspecting '%s': %w", path, err)
	}

	isDir := fi.IsDir()
	if isDir != (want.Kind == KindDirectory) {
		return false, fmt.Errorf("'%s' exists and is %s, can't make it a %s", path, describe(fi), want.Kind)
	}
	if want.Implicit {
		return false, nil
	}

	uid, gid := a.ownerOf(path, fi)
	if uid != want.UID || gid != want.GID {
		return true, nil
	}
	switch want.Kind {
	case KindLink:
		if fi.Mode()&fs.ModeSymlink == 0 {
			return true, nil
		}
		target, err := a.s.FS().Readlink(path)
		return err != nil || target != want.Target, nil
	case KindFile:
		if !fi.Mode().IsRegular() || fileModeBits(fi.Mode()) != want.Mode {
			return true, nil
		}
		data, err := a.s.FS().ReadFile(path)
		return err != nil || !bytes.Equal(data, want.Content), nil
	default:
		return fileModeBits(fi.Mode()) != want.Mode, nil
	}
}

// writeFile atomically replaces a file: a temporary file in the same directory renamed over it.
func (a *Applier) writeFile(path string, data []byte, mode os.FileMode, uid, gid int) error {
	fs := a.s.FS()
	if err := vfs.MkdirAll(fs, filepath.Dir(path), vfs.DirPerm); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.elemental-tmp", filepath.Base(path)))
	_ = fs.Remove(tmp)
	if err := fs.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := a.setMeta(tmp, mode, uid, gid, false); err != nil {
		_ = fs.Remove(tmp)
		return err
	}
	if err := fs.Rename(tmp, path); err != nil {
		_ = fs.Remove(tmp)
		return err
	}
	return nil
}

// writeLink atomically replaces a path with a symbolic link.
func (a *Applier) writeLink(path, target string, uid, gid int) error {
	fs := a.s.FS()
	if err := vfs.MkdirAll(fs, filepath.Dir(path), vfs.DirPerm); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.elemental-tmp", filepath.Base(path)))
	_ = fs.Remove(tmp)
	if err := fs.Symlink(target, tmp); err != nil {
		return err
	}
	if err := a.setMeta(tmp, 0, uid, gid, true); err != nil {
		_ = fs.Remove(tmp)
		return err
	}
	if err := fs.Rename(tmp, path); err != nil {
		_ = fs.Remove(tmp)
		return err
	}
	return nil
}

func (a *Applier) writeDir(path string, mode os.FileMode, uid, gid int) error {
	if err := vfs.MkdirAll(a.s.FS(), path, vfs.DirPerm); err != nil {
		return err
	}
	return a.setMeta(path, mode, uid, gid, false)
}

// setMeta sets the mode (unless link) and owner of a path.
func (a *Applier) setMeta(path string, mode os.FileMode, uid, gid int, link bool) error {
	if !link {
		if err := a.s.FS().Chmod(path, mode); err != nil {
			return err
		}
	}
	fi, err := a.s.FS().Lstat(path)
	if err != nil {
		return err
	}
	if curUID, curGID := a.ownerOf(path, fi); curUID == uid && curGID == gid {
		return nil
	}
	return a.chown(path, uid, gid)
}

// restoreLabels restores the SELinux labels of the given paths, if SELinux is enabled.
func (a *Applier) restoreLabels(paths []string) {
	if ok, _ := vfs.Exists(a.s.FS(), "/sys/fs/selinux/enforce"); !ok {
		return
	}
	var existing []string
	for _, p := range paths {
		if ok, _ := vfs.Exists(a.s.FS(), p); ok {
			existing = append(existing, p)
		}
	}
	if len(existing) == 0 {
		return
	}
	if out, err := a.s.Runner().Run("restorecon", existing...); err != nil {
		a.s.Logger().Warn("Failed restoring SELinux labels: %s: %s", err.Error(), strings.TrimSpace(string(out)))
	}
}

// fileMode converts an Ignition mode (permission bits plus setuid, setgid and sticky) to a FileMode.
func fileMode(mode *int, def os.FileMode) os.FileMode {
	if mode == nil {
		return def
	}
	m := os.FileMode(uint32(*mode & 0o777)) //nolint:gosec // bounded to the permission bits
	if *mode&0o4000 != 0 {
		m |= os.ModeSetuid
	}
	if *mode&0o2000 != 0 {
		m |= os.ModeSetgid
	}
	if *mode&0o1000 != 0 {
		m |= os.ModeSticky
	}
	return m
}

// fileModeBits returns the permission, setuid, setgid and sticky bits of a mode.
func fileModeBits(m os.FileMode) os.FileMode {
	return m & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

func fileOwner(fi fs.FileInfo) (int, int) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), int(st.Gid)
	}
	return 0, 0
}

func describe(fi fs.FileInfo) string {
	switch {
	case fi.IsDir():
		return "a directory"
	case fi.Mode()&fs.ModeSymlink != 0:
		return "a link"
	case fi.Mode().IsRegular():
		return "a file"
	}
	return "a special file"
}

// unitOfPath returns the unit a unit file or drop-in path belongs to.
func unitOfPath(path string) string {
	rel := strings.TrimPrefix(path, SystemdUnitDir+"/")
	if rel == path {
		return ""
	}
	first, _, _ := strings.Cut(rel, "/")
	return strings.TrimSuffix(first, ".d")
}

func validName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsRune(name, '/')
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
