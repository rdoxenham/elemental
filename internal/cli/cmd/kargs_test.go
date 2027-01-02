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

package cmd_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/urfave/cli/v3"

	"github.com/suse/elemental/v3/internal/cli/app"
	"github.com/suse/elemental/v3/internal/cli/cmd"
)

var _ = Describe("Kernel args command", Label("kargs"), func() {
	var called bool

	action := func(_ context.Context, _ *cli.Command) error {
		called = true
		return nil
	}

	run := func(args ...string) error {
		root := app.New("", cmd.GlobalFlags(), cmd.Setup, cmd.Teardown, cmd.NewKernelArgsCommand("elemental3ctl", action))
		// Return exit errors instead of terminating the test process
		root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
		return root.Run(context.Background(), append([]string{"elemental3ctl", "kargs"}, args...))
	}

	BeforeEach(func() {
		called = false
		cmd.KernelArgsArgs = cmd.KernelArgsFlags{}
	})

	It("keeps commas within kernel arguments", func() {
		Expect(run("--append", "console=ttyS0,115200", "--append", "quiet", "--delete", "a,b", "--replace", "x=1,2")).To(Succeed())
		Expect(called).To(BeTrue())
		Expect(cmd.KernelArgsArgs.Append).To(Equal([]string{"console=ttyS0,115200", "quiet"}))
		Expect(cmd.KernelArgsArgs.Delete).To(Equal([]string{"a,b"}))
		Expect(cmd.KernelArgsArgs.Replace).To(Equal([]string{"x=1,2"}))
		Expect(cmd.KernelArgsArgs.Output).To(Equal(cmd.KernelArgsOutputText))
	})

	It("accepts json output", func() {
		Expect(run("-o", "json")).To(Succeed())
		Expect(cmd.KernelArgsArgs.Output).To(Equal(cmd.KernelArgsOutputJSON))
	})

	It("accepts verbose output", func() {
		Expect(run("--verbose")).To(Succeed())
		Expect(cmd.KernelArgsArgs.Verbose).To(BeTrue())
	})

	It("rejects unknown output formats", func() {
		Expect(run("--output", "yaml")).NotTo(Succeed())
		Expect(called).To(BeFalse())
	})

	It("rejects --dry-run without changes", func() {
		Expect(run("--dry-run")).NotTo(Succeed())
		Expect(called).To(BeFalse())
	})
})
