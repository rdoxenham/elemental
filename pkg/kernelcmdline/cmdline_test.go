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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/kernelcmdline"
)

func mustParse(s string) kernelcmdline.Cmdline {
	c, err := kernelcmdline.Parse(s)
	Expect(err).NotTo(HaveOccurred())
	return c
}

var _ = Describe("Kernel cmdline", Label("kernelcmdline"), func() {
	Describe("Parse", func() {
		It("splits arguments on any whitespace", func() {
			Expect(mustParse("  console=ttyS0\tquiet \n loglevel=3 ")).To(Equal(kernelcmdline.Cmdline{"console=ttyS0", "quiet", "loglevel=3"}))
		})
		It("keeps quoted values with spaces as a single argument", func() {
			c := mustParse(`quiet dyndbg="file foo.c +p" console=ttyS0,115200`)
			Expect(c).To(Equal(kernelcmdline.Cmdline{"quiet", `dyndbg="file foo.c +p"`, "console=ttyS0,115200"}))
			Expect(c.String()).To(Equal(`quiet dyndbg="file foo.c +p" console=ttyS0,115200`))
		})
		It("parses an empty command line", func() {
			Expect(mustParse("   ")).To(BeEmpty())
		})
		It("fails on unbalanced quotes", func() {
			_, err := kernelcmdline.Parse(`dyndbg="file foo.c`)
			Expect(err).To(MatchError(ContainSubstring("unbalanced quotes")))
		})
	})

	It("returns the key of an argument", func() {
		Expect(kernelcmdline.Key("quiet")).To(Equal("quiet"))
		Expect(kernelcmdline.Key("rootflags=subvol=@/.snapshots/1/snapshot")).To(Equal("rootflags"))
	})

	It("drops bootloader generated arguments", func() {
		c := mustParse("BOOT_IMAGE=/vmlinuz root=LABEL=SYSTEM initrd=/initrd quiet")
		Expect(c.WithoutBootloaderArgs()).To(Equal(kernelcmdline.Cmdline{"root=LABEL=SYSTEM", "quiet"}))
		// original is untouched
		Expect(c).To(HaveLen(4))
	})

	Describe("Apply", func() {
		var c kernelcmdline.Cmdline
		BeforeEach(func() {
			c = mustParse("console=tty0 console=ttyS0 quiet loglevel=3 iommu=pt")
		})
		It("appends arguments only if not present", func() {
			r, err := c.Apply(kernelcmdline.Edit{Append: []string{"quiet", "intel_iommu=on", "console=ttyS1"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(r.String()).To(Equal("console=tty0 console=ttyS0 quiet loglevel=3 iommu=pt intel_iommu=on console=ttyS1"))
			// original is untouched
			Expect(c.String()).To(Equal("console=tty0 console=ttyS0 quiet loglevel=3 iommu=pt"))
		})
		It("deletes a key in all its forms", func() {
			r, err := c.Apply(kernelcmdline.Edit{Delete: []string{"console", "quiet", "notpresent"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(r.String()).To(Equal("loglevel=3 iommu=pt"))
		})
		It("deletes exact key=value arguments only", func() {
			r, err := c.Apply(kernelcmdline.Edit{Delete: []string{"console=ttyS0", "loglevel=7"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(r.String()).To(Equal("console=tty0 quiet loglevel=3 iommu=pt"))
		})
		It("replaces all values of a key in place", func() {
			r, err := c.Apply(kernelcmdline.Edit{Replace: []string{"console=ttyS0,115200", "loglevel=7", "mitigations=off"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(r.String()).To(Equal("console=ttyS0,115200 quiet loglevel=7 iommu=pt mitigations=off"))
		})
		It("sets the whole command line before other changes", func() {
			set := "foo bar=1"
			r, err := c.Apply(kernelcmdline.Edit{Set: &set, Delete: []string{"foo"}, Append: []string{"baz"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(r.String()).To(Equal("bar=1 baz"))
		})
		It("sets an empty command line", func() {
			set := ""
			r, err := c.Apply(kernelcmdline.Edit{Set: &set})
			Expect(err).NotTo(HaveOccurred())
			Expect(r).To(BeEmpty())
		})
		It("is idempotent", func() {
			e := kernelcmdline.Edit{Delete: []string{"quiet"}, Replace: []string{"loglevel=7"}, Append: []string{"iommu=pt"}}
			r1, err := c.Apply(e)
			Expect(err).NotTo(HaveOccurred())
			r2, err := r1.Apply(e)
			Expect(err).NotTo(HaveOccurred())
			Expect(r2.Equal(r1)).To(BeTrue())
		})
		It("rejects arguments managed by Elemental", func() {
			for _, e := range []kernelcmdline.Edit{
				{Append: []string{"root=/dev/sda"}},
				{Replace: []string{"rootflags=subvol=foo"}},
				{Set: new("quiet rootfstype=ext4")},
			} {
				_, err := c.Apply(e)
				Expect(err).To(MatchError(ContainSubstring("managed by Elemental")))
			}
		})
		It("rejects adding or changing FIPS arguments", func() {
			for _, e := range []kernelcmdline.Edit{
				{Append: []string{"fips=1"}},
				{Append: []string{"fips"}},
				{Replace: []string{"boot=LABEL=EFI"}},
				{Set: new("quiet fips=0")},
			} {
				_, err := c.Apply(e)
				Expect(err).To(MatchError(ContainSubstring("managed by the FIPS configuration")), "%+v", e)
			}
			_, err := c.Apply(kernelcmdline.Edit{Delete: []string{"fips"}})
			Expect(err).NotTo(HaveOccurred())
		})
		It("rejects malformed arguments", func() {
			for _, e := range []kernelcmdline.Edit{
				{Append: []string{"two args"}},
				{Append: []string{""}},
				{Delete: []string{`a="b`}},
				{Replace: []string{"novalue"}},
				{Append: []string{"=value"}},
				{Set: new(`a="b`)},
			} {
				_, err := c.Apply(e)
				Expect(err).To(HaveOccurred(), "%+v", e)
			}
		})
		It("accepts quoted arguments with spaces", func() {
			r, err := c.Apply(kernelcmdline.Edit{Append: []string{`dyndbg="file foo.c +p"`}})
			Expect(err).NotTo(HaveOccurred())
			Expect(r[len(r)-1]).To(Equal(`dyndbg="file foo.c +p"`))
		})
	})
})
