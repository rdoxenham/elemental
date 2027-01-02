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
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/internal/cli/action"
	"github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/kernelcmdline"
)

var _ = Describe("Kernel arguments output", func() {
	const elementalArgs = "root=LABEL=SYSTEM rootfstype=btrfs rootflags=subvol=@/.snapshots/1/snapshot"
	var state *kernelcmdline.State
	var buf *bytes.Buffer

	BeforeEach(func() {
		buf = &bytes.Buffer{}
		state = &kernelcmdline.State{
			Snapshot:        1,
			DefaultSnapshot: 1,
			Configured:      "console=ttyS0 quiet",
			NextBoot:        elementalArgs + " console=ttyS0 quiet",
			Running:         "BOOT_IMAGE=/sles/vmlinuz " + elementalArgs + " console=ttyS0 quiet",
		}
	})

	It("shows the user kernel arguments", func() {
		Expect(action.PrintKernelArgsState(buf, state, &cmd.KernelArgsFlags{})).To(Succeed())
		Expect(buf.String()).To(Equal("Kernel arguments: console=ttyS0 quiet\nReboot required:  no\n"))
	})

	It("shows what changes on next boot", func() {
		state.Configured = "console=ttyS0 iommu=on"
		state.NextBoot = elementalArgs + " console=ttyS0 iommu=on"
		state.RebootRequired = true
		Expect(action.PrintKernelArgsState(buf, state, &cmd.KernelArgsFlags{DryRun: true})).To(Succeed())
		Expect(buf.String()).To(Equal("Kernel arguments: console=ttyS0 iommu=on\n" +
			"Reboot required:  yes (on next boot: +iommu=on -quiet)\n" +
			"Dry run, nothing was changed.\n"))
	})

	It("shows the full command lines and boot entry changes", func() {
		state.BootEntryDrift = true
		Expect(action.PrintKernelArgsState(buf, state, &cmd.KernelArgsFlags{Verbose: true})).To(Succeed())
		Expect(buf.String()).To(ContainSubstring("Next boot:        " + elementalArgs + " console=ttyS0 quiet\n"))
		Expect(buf.String()).To(ContainSubstring("Running:          BOOT_IMAGE=/sles/vmlinuz "))
		Expect(buf.String()).To(ContainSubstring("Warning: the default boot entry was modified outside of Elemental"))
	})

	It("prints the whole state as JSON", func() {
		Expect(action.PrintKernelArgsState(buf, state, &cmd.KernelArgsFlags{Output: cmd.KernelArgsOutputJSON})).To(Succeed())
		var decoded kernelcmdline.State
		Expect(json.Unmarshal(buf.Bytes(), &decoded)).To(Succeed())
		Expect(decoded).To(Equal(*state))
	})
})
