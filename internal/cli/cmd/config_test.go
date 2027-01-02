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

var _ = Describe("Config command", Label("config"), func() {
	var applied, statused bool

	run := func(args ...string) error {
		apply := func(_ context.Context, _ *cli.Command) error { applied = true; return nil }
		status := func(_ context.Context, _ *cli.Command) error { statused = true; return nil }
		root := app.New("", cmd.GlobalFlags(), cmd.Setup, cmd.Teardown, cmd.NewConfigCommand("elemental3ctl", apply, status))
		// Return exit errors instead of terminating the test process
		root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
		return root.Run(context.Background(), append([]string{"elemental3ctl", "config"}, args...))
	}

	BeforeEach(func() {
		applied, statused = false, false
		cmd.ConfigArgs = cmd.ConfigFlags{}
	})

	It("applies a configuration file", func() {
		Expect(run("apply", "--file", "config.ign", "--options", "options.json", "--dry-run", "-o", "json")).To(Succeed())
		Expect(applied).To(BeTrue())
		Expect(cmd.ConfigArgs).To(Equal(cmd.ConfigFlags{File: "config.ign", Options: "options.json", DryRun: true, Output: "json"}))
	})

	It("requires a configuration file", func() {
		Expect(run("apply")).NotTo(Succeed())
		Expect(applied).To(BeFalse())
	})

	It("shows the status", func() {
		Expect(run("status")).To(Succeed())
		Expect(statused).To(BeTrue())
		Expect(cmd.ConfigArgs.Output).To(Equal("text"))
	})

	It("rejects unknown output formats", func() {
		Expect(run("status", "--output", "yaml")).NotTo(Succeed())
		Expect(statused).To(BeFalse())
	})
})
