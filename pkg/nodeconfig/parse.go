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

// Package nodeconfig applies a subset of the Ignition configuration schema to a running system, as
// Day-2 configuration: files, directories, links and systemd units within the writable volumes.
package nodeconfig

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/coreos/ignition/v2/config/v3_5"
	"github.com/coreos/ignition/v2/config/v3_5/types"
)

// Parse parses an Ignition configuration (spec 3.0 to 3.5) and checks it only uses supported fields.
func Parse(data []byte) (types.Config, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return types.Config{}, fmt.Errorf("configuration is empty: an empty Ignition configuration is '{\"ignition\":{\"version\":\"3.5.0\"}}'")
	}
	cfg, report, err := v3_5.ParseCompatibleVersion(data)
	if err != nil {
		if report.IsFatal() {
			return types.Config{}, fmt.Errorf("parsing Ignition configuration: %w: %s", err, report.String())
		}
		return types.Config{}, fmt.Errorf("parsing Ignition configuration: %w", err)
	}
	if err := CheckSupported(cfg); err != nil {
		return types.Config{}, err
	}
	return cfg, nil
}

// CheckSupported returns an error listing every field of the configuration that can't be applied
// to a running system.
func CheckSupported(cfg types.Config) error {
	var errs []error
	unsupported := func(field, reason string) {
		errs = append(errs, fmt.Errorf("%s is not supported: %s", field, reason))
	}

	if len(cfg.Ignition.Config.Merge) > 0 || cfg.Ignition.Config.Replace.Source != nil {
		unsupported("ignition.config", "the configuration must be self-contained")
	}
	if len(cfg.Passwd.Users) > 0 || len(cfg.Passwd.Groups) > 0 {
		unsupported("passwd", "users and groups can't be managed on running systems")
	}
	if len(cfg.Storage.Disks) > 0 || len(cfg.Storage.Raid) > 0 || len(cfg.Storage.Filesystems) > 0 || len(cfg.Storage.Luks) > 0 {
		unsupported("storage.disks, storage.raid, storage.filesystems and storage.luks",
			"the storage layout can only be set at installation")
	}
	if len(cfg.KernelArguments.ShouldExist) > 0 || len(cfg.KernelArguments.ShouldNotExist) > 0 {
		unsupported("kernelArguments", "use 'elemental3ctl kargs'")
	}

	for _, f := range cfg.Storage.Files {
		errs = append(errs, checkFile(f)...)
	}
	for _, l := range cfg.Storage.Links {
		if l.Hard != nil && *l.Hard {
			unsupported(fmt.Sprintf("storage.links[%s].hard", l.Path), "only symbolic links are supported")
		}
	}
	for _, u := range cfg.Systemd.Units {
		if u.Mask != nil && *u.Mask && u.Contents != nil {
			unsupported(fmt.Sprintf("systemd.units[%s]", u.Name), "a masked unit can't have contents")
		}
	}

	return errors.Join(errs...)
}

// checkFile returns the unsupported fields of a file.
func checkFile(f types.File) []error {
	var errs []error
	unsupported := func(field, reason string) {
		errs = append(errs, fmt.Errorf("storage.files[%s].%s is not supported: %s", f.Path, field, reason))
	}
	if len(f.Append) > 0 {
		unsupported("append", "files are replaced as a whole")
	}
	if f.Contents.Source != nil && !strings.HasPrefix(*f.Contents.Source, "data:") {
		unsupported("contents.source", "only inline (data:) contents are supported, the configuration must be self-contained")
	}
	if len(f.Contents.HTTPHeaders) > 0 {
		unsupported("contents.httpHeaders", "only inline contents are supported")
	}
	if c := f.Contents.Compression; c != nil && *c != "" && *c != "gzip" {
		unsupported("contents.compression", "only gzip is supported")
	}
	return errs
}
