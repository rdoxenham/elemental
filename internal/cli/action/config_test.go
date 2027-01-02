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

package action_test

import (
	"bytes"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/internal/cli/action"
	"github.com/suse/elemental/v3/pkg/nodeconfig"
)

var _ = Describe("Config status output", func() {
	It("lists managed paths and units with their origin and drift", func() {
		status := &nodeconfig.Status{
			ManagedPaths: 3,
			ManagedUnits: 2,
			Paths: []nodeconfig.ManagedPath{
				{Path: "/etc/modprobe.d/blacklist.conf", Kind: nodeconfig.KindFile, Origin: nodeconfig.OriginCreated},
				{Path: "/etc/sysctl.conf", Kind: nodeconfig.KindFile, Origin: nodeconfig.OriginReplaced, Backup: "/var/lib/elemental/config/backup/ab12"},
				{Path: "/etc/systemd/system/sshd.service.d", Kind: nodeconfig.KindDirectory, Origin: nodeconfig.OriginParent},
			},
			Units: []nodeconfig.ManagedUnit{
				{Name: "hello.service", Enablement: "enabled", Origin: nodeconfig.OriginCreated},
				{Name: "sshd.service", Origin: nodeconfig.OriginOS, OriginalState: "enabled"},
			},
			Drift: []nodeconfig.Drift{{Path: "/etc/sysctl.conf", Reason: "contents changed"}},
		}
		var buf bytes.Buffer
		Expect(action.WriteManaged(&buf, status)).To(Succeed())
		GinkgoWriter.Println(buf.String())
		Expect(buf.String()).To(ContainSubstring("replaced, original in /var/lib/elemental/config/backup/ab12  DRIFT: contents changed"))
		Expect(buf.String()).To(ContainSubstring("created (parent directory)\n"))
		Expect(buf.String()).NotTo(MatchRegexp(` \n`))
		Expect(buf.String()).To(ContainSubstring("sshd.service"))
		Expect(buf.String()).To(MatchRegexp(`sshd\.service +unchanged +OS unit, originally enabled\n`))
	})
})
