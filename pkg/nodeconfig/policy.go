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
	"path/filepath"
	"slices"
	"strings"

	"github.com/suse/elemental/v3/pkg/deployment"
)

// deniedPaths can't be managed, even if they are within a writable volume.
var deniedPaths = map[string]string{
	"/etc/dracut.conf":       "the initrd is part of the OS image, it isn't rebuilt on the system",
	"/etc/dracut.conf.d":     "the initrd is part of the OS image, it isn't rebuilt on the system",
	"/etc/elemental":         "Elemental's own state",
	"/etc/fstab":             "Elemental's own state",
	"/etc/NetworkManager":    "network configuration belongs to NMState",
	"/etc/sysconfig/network": "network configuration belongs to NMState",
	"/etc/rancher/rke2":      "RKE2 configuration is not supported yet",
	"/var/lib/elemental":     "Elemental's runtime state",
	"/var/lib/kubelet":       "Kubernetes runtime state",
	"/var/lib/rancher":       "RKE2 runtime state",
}

// allowedPaths are exceptions within denied paths.
var allowedPaths = []string{
	// RKE2 applies the manifests placed here (server nodes)
	"/var/lib/rancher/rke2/server/manifests",
	// static pods run by the kubelet
	"/var/lib/rancher/rke2/agent/pod-manifests",
}

// PathPolicy decides which paths can be managed on a system.
type PathPolicy struct {
	// Writable are the writable locations of the system (RW volumes and additional partitions).
	Writable []string
}

// NewPathPolicy returns the path policy for the given deployment: paths within its RW volumes and
// mounted partitions, other than the root and the ESP, can be managed.
func NewPathPolicy(d *deployment.Deployment) PathPolicy {
	var writable []string
	var espMnt string
	if esp := d.GetEfiPartition(); esp != nil {
		espMnt = esp.MountPoint
	}
	for _, disk := range d.Disks {
		for _, part := range disk.Partitions {
			if part == nil {
				continue
			}
			for _, vol := range part.RWVolumes {
				writable = append(writable, filepath.Clean(vol.Path))
			}
			if part.MountPoint != "" && part.MountPoint != "/" && part.MountPoint != espMnt {
				writable = append(writable, filepath.Clean(part.MountPoint))
			}
		}
	}
	slices.Sort(writable)
	return PathPolicy{Writable: slices.Compact(writable)}
}

// Check returns an error if the given path can't be managed.
func (p PathPolicy) Check(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("path '%s' must be absolute and clean", path)
	}

	if !slices.ContainsFunc(p.Writable, func(w string) bool { return w != path && isWithin(path, w) }) {
		return fmt.Errorf("path '%s' is not within a writable volume (%s)", path, strings.Join(p.Writable, ", "))
	}

	if slices.ContainsFunc(allowedPaths, func(a string) bool { return isWithin(path, a) }) {
		return nil
	}
	for denied, reason := range deniedPaths {
		if isWithin(path, denied) {
			return fmt.Errorf("path '%s' can't be managed: %s", path, reason)
		}
	}
	return nil
}

// isWithin reports whether path is dir or is inside dir.
func isWithin(path, dir string) bool {
	if dir == "/" {
		return true
	}
	return path == dir || strings.HasPrefix(path, dir+"/")
}
