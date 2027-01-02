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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Status describes the configuration applied to the running system.
type Status struct {
	// Supported is always true, it lets callers detect systems whose elemental3ctl supports this.
	Supported    bool       `json:"supported"`
	AppliedHash  string     `json:"appliedHash,omitempty"`
	AppliedAt    *time.Time `json:"appliedAt,omitempty"`
	ManagedPaths int        `json:"managedPaths"`
	ManagedUnits int        `json:"managedUnits"`
	// Paths and Units list what the applied configuration manages.
	Paths []ManagedPath `json:"paths"`
	Units []ManagedUnit `json:"units"`
	// Drift lists the managed paths and units that no longer match the applied configuration.
	Drift []Drift `json:"drift"`
	// RebootRequired is set if applied changes wait for a reboot, the reasons say which.
	RebootRequired bool     `json:"rebootRequired"`
	RebootReasons  []string `json:"rebootReasons,omitempty"`
}

// Origins of managed paths and units.
const (
	// OriginCreated paths and units didn't exist before, they are removed with the configuration.
	OriginCreated = "created"
	// OriginParent directories were created for other paths, they are removed with them if empty.
	OriginParent = "parent"
	// OriginReplaced paths existed before, they are restored from their backup with the configuration.
	OriginReplaced = "replaced"
	// OriginOS units are shipped with the operating system, their enablement is restored.
	OriginOS = "os"
)

// ManagedPath is a path managed by the applied configuration.
type ManagedPath struct {
	Path   string `json:"path"`
	Kind   Kind   `json:"kind"`
	Origin string `json:"origin"`
	// Backup of the original file, restored when no configuration manages the path anymore.
	Backup string `json:"backup,omitempty"`
}

// ManagedUnit is a unit managed by the applied configuration.
type ManagedUnit struct {
	Name string `json:"name"`
	// Enablement requested by the configuration: enabled, disabled, masked, or empty if unchanged.
	Enablement string `json:"enablement,omitempty"`
	Origin     string `json:"origin"`
	// OriginalState is the enablement before the unit was first managed (OS units).
	OriginalState string `json:"originalState,omitempty"`
}

// Drift is a managed path or unit that doesn't match the applied configuration.
type Drift struct {
	Path   string `json:"path,omitempty"`
	Unit   string `json:"unit,omitempty"`
	Reason string `json:"reason"`
}

// Status returns the applied configuration and any drift from it. It doesn't change the system.
func (a *Applier) Status() (*Status, error) {
	st, err := a.loadState()
	if err != nil {
		return nil, err
	}

	status := &Status{
		Supported:    true,
		AppliedHash:  st.AppliedHash,
		AppliedAt:    st.AppliedAt,
		ManagedPaths: len(st.Paths),
		ManagedUnits: len(st.Units),
		Paths:        []ManagedPath{},
		Units:        []ManagedUnit{},
		Drift:        []Drift{},
	}
	for _, path := range sortedKeys(st.Paths) {
		status.Paths = append(status.Paths, a.managedPath(path, st.Paths[path]))
	}
	for _, name := range sortedKeys(st.Units) {
		status.Units = append(status.Units, managedUnit(name, st.Units[name]))
	}
	if reasons := a.rebootReasons(a.currentBoot(st), nil); len(reasons) > 0 {
		status.RebootRequired = true
		status.RebootReasons = reasons
	}

	for _, path := range sortedKeys(st.Paths) {
		if reason := a.pathDrift(path, st.Paths[path]); reason != "" {
			status.Drift = append(status.Drift, Drift{Path: path, Reason: reason})
		}
	}
	for _, name := range sortedKeys(st.Units) {
		rec := st.Units[name]
		state := a.systemd.enabledState(name)
		switch {
		case rec.Mask && state != unitMasked:
			status.Drift = append(status.Drift, Drift{Unit: name, Reason: fmt.Sprintf("expected masked, found %s", state)})
		case !rec.Mask && rec.Enabled != nil && *rec.Enabled && state != unitEnabled:
			status.Drift = append(status.Drift, Drift{Unit: name, Reason: fmt.Sprintf("expected enabled, found %s", state)})
		case !rec.Mask && rec.Enabled != nil && !*rec.Enabled && state == unitEnabled:
			status.Drift = append(status.Drift, Drift{Unit: name, Reason: "expected disabled, found enabled"})
		}
	}
	return status, nil
}

func (a *Applier) managedPath(path string, rec *PathRecord) ManagedPath {
	mp := ManagedPath{Path: path, Kind: rec.Kind, Origin: OriginCreated}
	switch {
	case rec.Implicit:
		mp.Origin = OriginParent
	case rec.Original != nil:
		mp.Origin = OriginReplaced
		if rec.Original.Backup != "" {
			mp.Backup = filepath.Join(a.stateDir, backupDir, rec.Original.Backup)
		}
	}
	return mp
}

func managedUnit(name string, rec *UnitRecord) ManagedUnit {
	mu := ManagedUnit{Name: name, Origin: OriginOS, OriginalState: rec.OriginalState}
	if rec.OriginalState == unitNotFound {
		mu.Origin = OriginCreated
		mu.OriginalState = ""
	}
	switch {
	case rec.Mask:
		mu.Enablement = unitMasked
	case rec.Enabled != nil && *rec.Enabled:
		mu.Enablement = unitEnabled
	case rec.Enabled != nil:
		mu.Enablement = unitDisabled
	}
	return mu
}

// pathDrift returns why a managed path doesn't match its record, or an empty string.
func (a *Applier) pathDrift(path string, rec *PathRecord) string {
	fi, err := a.s.FS().Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "missing"
	} else if err != nil {
		return fmt.Sprintf("can't inspect: %s", err.Error())
	}

	switch rec.Kind {
	case KindDirectory:
		if !fi.IsDir() {
			return "not a directory"
		}
	case KindLink:
		if fi.Mode()&fs.ModeSymlink == 0 {
			return "not a link"
		}
		if target, err := a.s.FS().Readlink(path); err != nil || target != rec.Target {
			return "link target changed"
		}
	case KindFile:
		if !fi.Mode().IsRegular() {
			return "not a regular file"
		}
		data, err := a.s.FS().ReadFile(path)
		if err != nil || sha256Hex(data) != rec.SHA256 {
			return "contents changed"
		}
	}
	if rec.Implicit {
		return ""
	}
	if rec.Kind != KindLink && fileModeBits(fi.Mode()) != os.FileMode(rec.Mode) {
		return fmt.Sprintf("mode changed to %o", fileModeBits(fi.Mode()))
	}
	if uid, gid := a.ownerOf(path, fi); uid != rec.UID || gid != rec.GID {
		return fmt.Sprintf("owner changed to %d:%d", uid, gid)
	}
	return ""
}
