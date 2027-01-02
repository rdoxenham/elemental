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

package kernelcmdline_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/crypto"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/kernelcmdline"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	entriesDir = "/boot/loader/entries"
	userArgs   = "console=ttyS0 quiet"
)

func snapperList(active, def int) string {
	return fmt.Sprintf(`{"root": [
  {"number": 0, "default": false, "active": false},
  {"number": %d, "default": %t, "active": true},
  {"number": %d, "default": true, "active": %t}
]}`, active, active == def, def, active == def)
}

func snapshotCmdline(id int, args string) string {
	return strings.TrimSpace(fmt.Sprintf("root=LABEL=SYSTEM rootfstype=btrfs rootflags=subvol=@/.snapshots/%d/snapshot %s", id, args))
}

// grubEnv is a minimal grub2-editenv implementation over the test FS
func grubEnv(tfs vfs.FS, args ...string) ([]byte, error) {
	path := args[0]
	switch args[1] {
	case "list":
		return tfs.ReadFile(path)
	case "set":
		data, _ := tfs.ReadFile(path)
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		for _, kv := range args[2:] {
			key, _, _ := strings.Cut(kv, "=")
			lines = slices.DeleteFunc(lines, func(l string) bool { return l == "" || strings.HasPrefix(l, key+"=") })
			lines = append(lines, kv)
		}
		return nil, tfs.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), vfs.FilePerm)
	}
	return nil, errors.ErrUnsupported
}

func entryCmdline(tfs vfs.FS, id string) string {
	data, err := tfs.ReadFile(filepath.Join(entriesDir, id))
	Expect(err).NotTo(HaveOccurred())
	for l := range strings.SplitSeq(string(data), "\n") {
		if c, ok := strings.CutPrefix(l, "cmdline="); ok {
			return c
		}
	}
	return ""
}

var _ = Describe("Kernel cmdline manager", Label("kernelcmdline"), func() {
	var tfs vfs.FS
	var s *sys.System
	var cleanup func()
	var runner *sysmock.Runner
	var d *deployment.Deployment
	var manager *kernelcmdline.Manager
	var active, def int
	var failEditenvSet bool

	writeEntry := func(id, cmdline string) {
		content := fmt.Sprintf("display_name=SLES (%s)\nlinux=/sles/vmlinuz\ninitrd=/sles/initrd\ncmdline=%s\n", id, cmdline)
		Expect(tfs.WriteFile(filepath.Join(entriesDir, id), []byte(content), vfs.FilePerm)).To(Succeed())
	}

	BeforeEach(func() {
		var err error
		active, def = 2, 2
		failEditenvSet = false
		tfs, cleanup, err = sysmock.TestFS(map[string]any{
			"/proc/cmdline": "BOOT_IMAGE=/sles/vmlinuz " + snapshotCmdline(2, userArgs) + "\n",
		})
		Expect(err).NotTo(HaveOccurred())

		runner = sysmock.NewRunner()
		runner.SideEffect = func(command string, args ...string) ([]byte, error) {
			switch command {
			case "snapper":
				return []byte(snapperList(active, def)), nil
			case "grub2-editenv":
				if failEditenvSet && args[1] == "set" && strings.HasPrefix(args[2], "cmdline=root=LABEL=SYSTEM") &&
					strings.Contains(args[2], "intel_iommu") && filepath.Base(args[0]) == "active" {
					return nil, fmt.Errorf("environment block too small")
				}
				return grubEnv(tfs, args...)
			}
			return nil, fmt.Errorf("command '%s': %w", command, errors.ErrUnsupported)
		}

		s, err = sys.NewSystem(
			sys.WithRunner(runner),
			sys.WithFS(tfs),
			sys.WithLogger(log.New(log.WithDiscardAll())),
		)
		Expect(err).NotTo(HaveOccurred())

		d = deployment.DefaultDeployment()
		d.SourceOS = deployment.NewDirSrc("/some/image")
		d.BootConfig = &deployment.BootConfig{Bootloader: "grub", KernelCmdline: userArgs}
		Expect(d.WriteDeploymentFile(s, "/")).To(Succeed())

		Expect(vfs.MkdirAll(tfs, entriesDir, vfs.DirPerm)).To(Succeed())
		writeEntry("1", snapshotCmdline(1, "console=ttyS0"))
		writeEntry("2", snapshotCmdline(2, userArgs))
		writeEntry("active", snapshotCmdline(2, userArgs))

		manager = kernelcmdline.NewManager(s)
	})
	AfterEach(func() {
		cleanup()
	})

	It("reports the current state", func() {
		st, err := manager.State()
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Snapshot).To(Equal(2))
		Expect(st.DefaultSnapshot).To(Equal(2))
		Expect(st.Configured).To(Equal(userArgs))
		Expect(st.NextBoot).To(Equal(snapshotCmdline(2, userArgs)))
		Expect(st.Running).To(Equal("BOOT_IMAGE=/sles/vmlinuz " + snapshotCmdline(2, userArgs)))
		Expect(st.RebootRequired).To(BeFalse())
		Expect(st.BootEntryDrift).To(BeFalse())
	})

	It("detects manual changes to the default boot entry", func() {
		writeEntry("active", snapshotCmdline(2, userArgs+" mynewarg"))
		st, err := manager.State()
		Expect(err).NotTo(HaveOccurred())
		Expect(st.BootEntryDrift).To(BeTrue())
		Expect(st.RebootRequired).To(BeTrue())
	})

	It("reports a pending reboot into a different snapshot", func() {
		def = 3
		writeEntry("3", snapshotCmdline(3, userArgs))
		writeEntry("active", snapshotCmdline(3, userArgs))
		st, err := manager.State()
		Expect(err).NotTo(HaveOccurred())
		Expect(st.RebootRequired).To(BeTrue())
		Expect(st.BootEntryDrift).To(BeFalse())
	})

	It("applies changes to the deployment and running snapshot entries only", func() {
		st, err := manager.Apply(kernelcmdline.Edit{
			Append: []string{"intel_iommu=on", "iommu=pt"}, Delete: []string{"quiet"},
		}, false)
		Expect(err).NotTo(HaveOccurred())

		want := "console=ttyS0 intel_iommu=on iommu=pt"
		Expect(st.Configured).To(Equal(want))
		Expect(st.NextBoot).To(Equal(snapshotCmdline(2, want)))
		Expect(st.RebootRequired).To(BeTrue())
		Expect(st.BootEntryDrift).To(BeFalse())

		Expect(entryCmdline(tfs, "active")).To(Equal(snapshotCmdline(2, want)))
		Expect(entryCmdline(tfs, "2")).To(Equal(snapshotCmdline(2, want)))
		// previous snapshot keeps its own command line
		Expect(entryCmdline(tfs, "1")).To(Equal(snapshotCmdline(1, "console=ttyS0")))
		// other entry attributes are preserved
		data, err := tfs.ReadFile(filepath.Join(entriesDir, "active"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("linux=/sles/vmlinuz"))

		rd, err := deployment.Parse(s, "/")
		Expect(err).NotTo(HaveOccurred())
		Expect(rd.BootConfig.KernelCmdline).To(Equal(want))
	})

	It("does nothing if there are no changes", func() {
		st, err := manager.Apply(kernelcmdline.Edit{Append: []string{"quiet"}}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.RebootRequired).To(BeFalse())
		for _, cmd := range runner.GetCmds() {
			Expect(slices.Contains(cmd, "set")).To(BeFalse(), "unexpected command %v", cmd)
		}
	})

	It("overwrites manual changes of the boot entries", func() {
		writeEntry("active", snapshotCmdline(2, userArgs+" mynewarg"))
		_, err := manager.Apply(kernelcmdline.Edit{Append: []string{"mynewarg"}}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(entryCmdline(tfs, "active")).To(Equal(snapshotCmdline(2, userArgs+" mynewarg")))
		Expect(entryCmdline(tfs, "2")).To(Equal(snapshotCmdline(2, userArgs+" mynewarg")))
	})

	It("does not write anything in dry-run mode", func() {
		st, err := manager.Apply(kernelcmdline.Edit{Append: []string{"intel_iommu=on"}}, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Configured).To(Equal(userArgs + " intel_iommu=on"))
		Expect(st.NextBoot).To(Equal(snapshotCmdline(2, userArgs+" intel_iommu=on")))
		Expect(st.RebootRequired).To(BeTrue())

		Expect(entryCmdline(tfs, "active")).To(Equal(snapshotCmdline(2, userArgs)))
		rd, err := deployment.Parse(s, "/")
		Expect(err).NotTo(HaveOccurred())
		Expect(rd.BootConfig.KernelCmdline).To(Equal(userArgs))
	})

	It("refuses changes if the running snapshot is not the default one", func() {
		def = 3
		writeEntry("3", snapshotCmdline(3, userArgs))
		_, err := manager.Apply(kernelcmdline.Edit{Append: []string{"intel_iommu=on"}}, false)
		Expect(err).To(MatchError(ContainSubstring("not the default snapshot")))
	})

	It("restores boot entries on failure", func() {
		failEditenvSet = true
		_, err := manager.Apply(kernelcmdline.Edit{Append: []string{"intel_iommu=on"}}, false)
		Expect(err).To(MatchError(ContainSubstring("environment block too small")))

		Expect(entryCmdline(tfs, "active")).To(Equal(snapshotCmdline(2, userArgs)))
		Expect(entryCmdline(tfs, "2")).To(Equal(snapshotCmdline(2, userArgs)))
		rd, err := deployment.Parse(s, "/")
		Expect(err).NotTo(HaveOccurred())
		Expect(rd.BootConfig.KernelCmdline).To(Equal(userArgs))
	})

	It("keeps FIPS arguments on FIPS deployments", func() {
		d.Security.CryptoPolicy = crypto.FIPSPolicy
		d.BootConfig.KernelCmdline = userArgs + " fips=1 boot=LABEL=EFI"
		Expect(d.WriteDeploymentFile(s, "/")).To(Succeed())
		writeEntry("2", snapshotCmdline(2, d.BootConfig.KernelCmdline))
		writeEntry("active", snapshotCmdline(2, d.BootConfig.KernelCmdline))

		for _, e := range []kernelcmdline.Edit{
			{Delete: []string{"fips"}},
			{Delete: []string{"boot=LABEL=EFI"}},
		} {
			_, err := manager.Apply(e, false)
			Expect(err).To(MatchError(ContainSubstring("FIPS is enabled")), "%+v", e)
		}
		for _, e := range []kernelcmdline.Edit{
			{Replace: []string{"fips=10"}},
			{Replace: []string{"boot=LABEL=EFI2"}},
			{Append: []string{"fips=0"}},
			{Set: new("quiet fips=1")},
		} {
			_, err := manager.Apply(e, false)
			Expect(err).To(MatchError(ContainSubstring("managed by the FIPS configuration")), "%+v", e)
		}

		// No-op edits keep the command line untouched
		st, err := manager.Apply(kernelcmdline.Edit{Append: []string{"console=ttyS0"}}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Configured).To(Equal(userArgs + " fips=1 boot=LABEL=EFI"))

		st, err = manager.Apply(kernelcmdline.Edit{Append: []string{"iommu=pt"}}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Configured).To(Equal(userArgs + " iommu=pt fips=1 boot=LABEL=EFI"))

		// Set replaces the user arguments only
		st, err = manager.Apply(kernelcmdline.Edit{Set: new("quiet")}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Configured).To(Equal("quiet fips=1 boot=LABEL=EFI"))
		Expect(entryCmdline(tfs, "active")).To(Equal(snapshotCmdline(2, "quiet fips=1 boot=LABEL=EFI")))
	})

	It("refuses adding FIPS arguments on non-FIPS deployments", func() {
		for _, e := range []kernelcmdline.Edit{
			{Append: []string{"fips=1"}},
			{Append: []string{"boot=LABEL=EFI"}},
			{Replace: []string{"fips=1"}},
			{Set: new(userArgs + " fips=1")},
		} {
			_, err := manager.Apply(e, false)
			Expect(err).To(MatchError(ContainSubstring("managed by the FIPS configuration")), "%+v", e)
		}
		Expect(entryCmdline(tfs, "active")).To(Equal(snapshotCmdline(2, userArgs)))
	})

	It("allows deleting stray FIPS arguments on non-FIPS deployments", func() {
		d.BootConfig.KernelCmdline = userArgs + " fips=1"
		Expect(d.WriteDeploymentFile(s, "/")).To(Succeed())
		writeEntry("2", snapshotCmdline(2, d.BootConfig.KernelCmdline))
		writeEntry("active", snapshotCmdline(2, d.BootConfig.KernelCmdline))

		st, err := manager.Apply(kernelcmdline.Edit{Delete: []string{"fips"}}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Configured).To(Equal(userArgs))
		Expect(entryCmdline(tfs, "active")).To(Equal(snapshotCmdline(2, userArgs)))
	})

	It("fails without a deployment file", func() {
		Expect(tfs.Remove("/etc/elemental/deployment.yaml")).To(Succeed())
		_, err := manager.State()
		Expect(err).To(MatchError(ContainSubstring("deployment file not found")))
	})

	It("fails with the 'none' bootloader", func() {
		d.BootConfig.Bootloader = "none"
		Expect(d.WriteDeploymentFile(s, "/")).To(Succeed())
		_, err := manager.State()
		Expect(errors.Is(err, errors.ErrUnsupported)).To(BeTrue())
	})
})
