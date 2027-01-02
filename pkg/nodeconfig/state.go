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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	// StateDir keeps the applied configuration state and the backups of the original paths.
	StateDir = "/var/lib/elemental/config"

	stateFile  = "state.json"
	lockFile   = ".lock"
	backupDir  = "backup"
	stateFmtV1 = 1
)

// Kind is the type of a managed path.
type Kind string

const (
	KindFile      Kind = "file"
	KindDirectory Kind = "directory"
	KindLink      Kind = "link"
)

// State records what the applied configuration manages, so later configurations can update or
// remove it, and how managed paths and units were before they were first managed.
type State struct {
	Version     int                    `json:"version"`
	AppliedHash string                 `json:"appliedHash,omitempty"`
	AppliedAt   *time.Time             `json:"appliedAt,omitempty"`
	Paths       map[string]*PathRecord `json:"paths"`
	Units       map[string]*UnitRecord `json:"units"`
	// Boot records the changes applied since boot that can need a reboot.
	Boot *BootState `json:"boot,omitempty"`
}

// BootState records the changes applied in a boot that can need a reboot. It's discarded once the
// system boots again.
type BootState struct {
	// BootID of the boot the changes were applied in.
	BootID string `json:"bootID"`
	// Reasons a reboot is needed that can't be checked again (deferred activation, links).
	Reasons []string `json:"reasons,omitempty"`
	// Files are the versions of the files with boot time effects written since boot, boot version
	// first, nil if missing.
	Files map[string][]*string `json:"files,omitempty"`
}

// record adds a change of a file to its versions since boot.
func (b *BootState) record(path string, before, after []byte) {
	if b.Files == nil {
		b.Files = map[string][]*string{}
	}
	toVersion := func(data []byte) *string {
		if data == nil {
			return nil
		}
		v := string(data)
		return &v
	}
	versions, ok := b.Files[path]
	if !ok {
		versions = []*string{toVersion(before)}
	}
	last := versions[len(versions)-1]
	if (last == nil) != (after == nil) || (last != nil && *last != string(after)) {
		versions = append(versions, toVersion(after))
	}
	b.Files[path] = versions
}

// versions returns the versions of a file since boot, boot version first, nil if missing.
func (b *BootState) versions(path string) [][]byte {
	var out [][]byte
	for _, v := range b.Files[path] {
		if v == nil {
			out = append(out, nil)
		} else {
			out = append(out, []byte(*v))
		}
	}
	return out
}

func (b *BootState) isEmpty() bool {
	return len(b.Reasons) == 0 && len(b.Files) == 0
}

// PathRecord is a managed path: its desired state and its original state.
type PathRecord struct {
	Kind   Kind   `json:"kind"`
	SHA256 string `json:"sha256,omitempty"`
	Target string `json:"target,omitempty"`
	Mode   uint32 `json:"mode"`
	UID    int    `json:"uid"`
	GID    int    `json:"gid"`
	// Original is how the path was before it was first managed, nil if it didn't exist.
	Original *Original `json:"original,omitempty"`
	// Implicit is a parent directory created for other paths, its mode and owner are not enforced.
	Implicit bool `json:"implicit,omitempty"`
}

// Original is the state of a path before it was first managed.
type Original struct {
	Kind Kind `json:"kind"`
	// Backup is the file name of the original contents in the backup directory (files).
	Backup string `json:"backup,omitempty"`
	// Target of the original link (links).
	Target string `json:"target,omitempty"`
	Mode   uint32 `json:"mode"`
	UID    int    `json:"uid"`
	GID    int    `json:"gid"`
}

// UnitRecord is a managed systemd unit.
type UnitRecord struct {
	Enabled *bool `json:"enabled,omitempty"`
	Mask    bool  `json:"mask,omitempty"`
	// OriginalState is the 'systemctl is-enabled' state before the unit was first managed.
	OriginalState string `json:"originalState"`
}

func newState() *State {
	return &State{Version: stateFmtV1, Paths: map[string]*PathRecord{}, Units: map[string]*UnitRecord{}}
}

func (a Applier) loadState() (*State, error) {
	path := filepath.Join(a.stateDir, stateFile)
	data, err := a.s.FS().ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newState(), nil
	} else if err != nil {
		return nil, fmt.Errorf("reading state: %w", err)
	}

	st := newState()
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("parsing state '%s': %w", path, err)
	}
	if st.Version != stateFmtV1 {
		return nil, fmt.Errorf("unsupported state version %d in '%s'", st.Version, path)
	}
	if st.Paths == nil {
		st.Paths = map[string]*PathRecord{}
	}
	if st.Units == nil {
		st.Units = map[string]*UnitRecord{}
	}
	return st, nil
}

func (a Applier) saveState(st *State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("serializing state: %w", err)
	}
	if err := vfs.MkdirAll(a.s.FS(), a.stateDir, 0o700); err != nil {
		return fmt.Errorf("creating state directory: %w", err)
	}
	path := filepath.Join(a.stateDir, stateFile)
	tmp := path + ".tmp"
	if err := a.s.FS().WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	if err := a.s.FS().Rename(tmp, path); err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	return nil
}

// lock takes an exclusive lock on the state directory, so only one apply runs at a time.
func (a Applier) lock() (func(), error) {
	if err := vfs.MkdirAll(a.s.FS(), a.stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating state directory: %w", err)
	}
	raw, err := a.s.FS().RawPath(filepath.Join(a.stateDir, lockFile))
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(raw, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another configuration apply is running: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// bootIDPath is a random identifier of the current boot.
const bootIDPath = "/proc/sys/kernel/random/boot_id"

func (a *Applier) bootID() string {
	data, err := a.s.FS().ReadFile(bootIDPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// currentBoot returns the changes recorded in the current boot. If the boot can't be identified the
// recorded changes are kept.
func (a *Applier) currentBoot(st *State) *BootState {
	current := a.bootID()
	if st.Boot != nil && (current == "" || st.Boot.BootID == current) {
		boot := *st.Boot
		boot.Reasons = slices.Clone(st.Boot.Reasons)
		boot.Files = maps.Clone(st.Boot.Files)
		return &boot
	}
	return &BootState{BootID: current}
}
