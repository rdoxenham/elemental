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

package nodeconfig_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/nodeconfig"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// fakeUnit is the state of a unit in the fake systemd.
type fakeUnit struct {
	enabled string
	active  bool
}

// fakeSystemd emulates the systemctl commands used by the applier.
type fakeSystemd struct {
	tfs   vfs.FS
	units map[string]*fakeUnit
	cmds  []string
}

func (f *fakeSystemd) unit(name string) *fakeUnit {
	if u, ok := f.units[name]; ok {
		return u
	}
	for _, dir := range []string{"/etc/systemd/system", "/usr/lib/systemd/system"} {
		if ok, _ := vfs.Exists(f.tfs, dir+"/"+name); ok {
			f.units[name] = &fakeUnit{enabled: "disabled"}
			return f.units[name]
		}
	}
	return nil
}

func (f *fakeSystemd) run(args ...string) ([]byte, error) {
	if args[0] != "is-enabled" && args[0] != "is-active" {
		f.cmds = append(f.cmds, strings.Join(args, " "))
	}
	if args[0] == "daemon-reload" {
		return nil, nil
	}
	name := args[1]
	u := f.unit(name)
	switch args[0] {
	case "is-enabled":
		if u == nil {
			return []byte(fmt.Sprintf("Failed to get unit file state for %s: No such file or directory\n", name)), fmt.Errorf("exit 1")
		}
		return []byte(u.enabled + "\n"), nil
	case "is-active":
		if u != nil && u.active {
			return []byte("active\n"), nil
		}
		return []byte("inactive\n"), fmt.Errorf("exit 3")
	case "mask":
		if u == nil {
			f.units[name] = &fakeUnit{}
			u = f.units[name]
		}
		u.enabled = "masked"
		return nil, nil
	}
	if u == nil {
		return []byte(fmt.Sprintf("Unit %s not found.", name)), fmt.Errorf("exit 5")
	}
	switch args[0] {
	case "enable":
		u.enabled = "enabled"
	case "disable":
		u.enabled = "disabled"
	case "unmask":
		u.enabled = "disabled"
	case "start":
		u.active = true
	case "stop":
		u.active = false
	}
	return nil, nil
}

// owners emulates file ownership by inode, so it follows renames.
type owners map[uint64][2]int

func inode(fi fs.FileInfo) uint64 {
	return uint64(fi.Sys().(*syscall.Stat_t).Ino)
}

func dataURL(content string) string {
	return "data:," + url.PathEscape(content)
}

func ignition(cfg map[string]any) []byte {
	cfg["ignition"] = map[string]any{"version": "3.5.0"}
	data, err := json.Marshal(cfg)
	Expect(err).NotTo(HaveOccurred())
	return data
}

func file(path, content string, mode int) map[string]any {
	return map[string]any{"path": path, "mode": mode, "contents": map[string]any{"source": dataURL(content)}}
}

func storage(files ...map[string]any) map[string]any {
	return map[string]any{"storage": map[string]any{"files": files}}
}

var _ = Describe("Node configuration", Label("nodeconfig"), func() {
	var tfs vfs.FS
	var s *sys.System
	var cleanup func()
	var sd *fakeSystemd
	var own owners
	var applier *nodeconfig.Applier
	var restorecon [][]string
	var commands []string

	readFile := func(path string) string {
		data, err := tfs.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		return string(data)
	}
	modeOf := func(path string) fs.FileMode {
		fi, err := tfs.Lstat(path)
		Expect(err).NotTo(HaveOccurred())
		return fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	}
	apply := func(cfg []byte, opts nodeconfig.Options) *nodeconfig.Result {
		res, err := applier.Apply(cfg, opts)
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	BeforeEach(func() {
		var err error
		tfs, cleanup, err = sysmock.TestFS(map[string]any{
			"/etc/passwd":                              "root:x:0:0:root:/root:/bin/bash\nnobody:x:65534:65534::/:/sbin/nologin\n",
			"/etc/group":                               "root:x:0:\nnobody:x:65534:\n",
			"/etc/ssh/sshd_config":                     "PermitRootLogin no\n",
			"/etc/systemd/system/placeholder":          "",
			"/proc/sys/kernel/random/boot_id":          "boot-1\n",
			"/sys/module/esp4/refcnt":                  "0",
			"/usr/lib/systemd/system/sshd.service":     "[Service]\nExecStart=/usr/sbin/sshd\n",
			"/usr/lib/systemd/system/chronyd.service":  "[Service]\nExecStart=/usr/sbin/chronyd\n",
			"/sys/fs/selinux/enforce":                  "1",
			"/etc/elemental/placeholder":               "",
			"/var/lib/rancher/rke2/server/placeholder": "",
		})
		Expect(err).NotTo(HaveOccurred())

		sd = &fakeSystemd{tfs: tfs, units: map[string]*fakeUnit{
			"sshd.service":    {enabled: "enabled", active: true},
			"chronyd.service": {enabled: "enabled", active: true},
			// static OS units
			"systemd-modules-load.service": {enabled: "static", active: true},
			"systemd-journald.service":     {enabled: "static", active: true},
		}}
		restorecon = nil
		commands = nil
		runner := sysmock.NewRunner()
		runner.SideEffect = func(command string, args ...string) ([]byte, error) {
			switch command {
			case "systemctl":
				return sd.run(args...)
			case "restorecon":
				restorecon = append(restorecon, args)
				return nil, nil
			case "/usr/lib/systemd/systemd-sysctl", "udevadm", "systemd-tmpfiles":
				commands = append(commands, strings.TrimSpace(command+" "+strings.Join(args, " ")))
				return nil, nil
			}
			return nil, fmt.Errorf("unexpected command %s", command)
		}
		s, err = sys.NewSystem(sys.WithFS(tfs), sys.WithRunner(runner), sys.WithLogger(log.New(log.WithDiscardAll())))
		Expect(err).NotTo(HaveOccurred())

		d := deployment.DefaultDeployment()
		d.SourceOS = deployment.NewDirSrc("/some/image")
		Expect(d.WriteDeploymentFile(s, "/")).To(Succeed())

		own = owners{}
		applier = nodeconfig.NewApplier(s, nodeconfig.WithOwnership(
			func(path string, uid, gid int) error {
				fi, err := tfs.Lstat(path)
				if err != nil {
					return err
				}
				own[inode(fi)] = [2]int{uid, gid}
				return nil
			},
			func(_ string, fi fs.FileInfo) (int, int) {
				o := own[inode(fi)]
				return o[0], o[1]
			},
		))
	})
	AfterEach(func() {
		cleanup()
	})

	Describe("Parse", func() {
		It("rejects fields that can't be applied on a running system", func() {
			for _, cfg := range []map[string]any{
				{"passwd": map[string]any{"users": []any{map[string]any{"name": "foo"}}}},
				{"storage": map[string]any{"disks": []any{map[string]any{"device": "/dev/sda", "wipeTable": true}}}},
				{"storage": map[string]any{"files": []any{map[string]any{"path": "/etc/foo", "contents": map[string]any{"source": "https://example.com/foo"}}}}},
				{"storage": map[string]any{"files": []any{map[string]any{"path": "/etc/foo", "append": []any{map[string]any{"source": "data:,foo"}}}}}},
				{"storage": map[string]any{"links": []any{map[string]any{"path": "/etc/foo", "target": "/etc/bar", "hard": true}}}},
				{"kernelArguments": map[string]any{"shouldExist": []any{"quiet"}}},
			} {
				_, err := nodeconfig.Parse(ignition(cfg))
				Expect(err).To(MatchError(ContainSubstring("not supported")), "%v", cfg)
			}
		})
		It("rejects invalid configurations", func() {
			_, err := nodeconfig.Parse([]byte(`{"ignition": {"version": "9.9.9"}}`))
			Expect(err).To(HaveOccurred())
		})
		It("rejects empty configurations with a hint", func() {
			for _, data := range []string{"", " \n"} {
				_, err := nodeconfig.Parse([]byte(data))
				Expect(err).To(MatchError(ContainSubstring("configuration is empty")))
			}
		})
	})

	Describe("Path policy", func() {
		var policy nodeconfig.PathPolicy
		BeforeEach(func() {
			policy = nodeconfig.NewPathPolicy(deployment.DefaultDeployment())
		})
		It("allows paths within writable volumes", func() {
			Expect(policy.Writable).To(ContainElements("/etc", "/var", "/usr/local"))
			Expect(policy.Writable).NotTo(ContainElements("/", "/boot"))
			for _, p := range []string{"/etc/modprobe.d/foo.conf", "/var/lib/foo", "/usr/local/bin/foo",
				"/var/lib/rancher/rke2/server/manifests/foo.yaml", "/var/lib/rancher/rke2/agent/pod-manifests/foo.yaml"} {
				Expect(policy.Check(p)).To(Succeed(), p)
			}
		})
		It("rejects other paths", func() {
			for _, p := range []string{"/usr/bin/foo", "/boot/foo", "/etc", "etc/foo", "/etc/../usr/foo",
				"/etc/elemental/deployment.yaml", "/etc/fstab", "/etc/NetworkManager/system-connections/foo",
				"/var/lib/rancher/rke2/server/db/foo", "/var/lib/kubelet/foo", "/etc/rancher/rke2/config.yaml",
				"/etc/dracut.conf.d/foo.conf"} {
				Expect(policy.Check(p)).NotTo(Succeed(), p)
			}
		})
		It("rejects paths escaping the policy through links", func() {
			Expect(tfs.Symlink("/etc/elemental", "/etc/sneaky")).To(Succeed())
			_, err := applier.Apply(ignition(storage(file("/etc/sneaky/deployment.yaml", "x", 0o644))), nodeconfig.Options{})
			Expect(err).To(MatchError(ContainSubstring("resolves to a path that can't be managed")))
		})
	})

	Describe("Files, directories and links", func() {
		It("creates, updates and removes them", func() {
			cfg := ignition(map[string]any{"storage": map[string]any{
				"directories": []any{map[string]any{"path": "/opt/tool", "mode": 0o750}},
				"files": []any{
					file("/opt/tool/config", "v1", 0o640),
					map[string]any{"path": "/opt/tool/owned", "user": map[string]any{"name": "nobody"},
						"group": map[string]any{"id": 65534}, "contents": map[string]any{"source": dataURL("x")}},
				},
				"links": []any{map[string]any{"path": "/opt/tool/current", "target": "config"}},
			}})
			res := apply(cfg, nodeconfig.Options{})
			Expect(res.Changed).To(BeTrue())
			Expect(readFile("/opt/tool/config")).To(Equal("v1"))
			Expect(modeOf("/opt/tool/config")).To(Equal(fs.FileMode(0o640)))
			Expect(modeOf("/opt/tool")).To(Equal(fs.FileMode(0o750)))
			Expect(modeOf("/opt/tool/owned")).To(Equal(fs.FileMode(0o644)))
			fi, _ := tfs.Lstat("/opt/tool/owned")
			Expect(own[inode(fi)]).To(Equal([2]int{65534, 65534}))
			target, _ := tfs.Readlink("/opt/tool/current")
			Expect(target).To(Equal("config"))
			Expect(restorecon).To(HaveLen(1))
			Expect(restorecon[0]).To(ContainElements("/opt/tool", "/opt/tool/config", "/opt/tool/current"))

			// idempotent, and the apply time is kept
			before, err := applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(before.AppliedAt).NotTo(BeNil())
			time.Sleep(10 * time.Millisecond)
			res = apply(cfg, nodeconfig.Options{})
			Expect(res.Changed).To(BeFalse())
			Expect(res.Actions).To(BeEmpty())
			after, err := applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(after.AppliedAt).To(Equal(before.AppliedAt))

			// update
			res = apply(ignition(map[string]any{"storage": map[string]any{
				"directories": []any{map[string]any{"path": "/opt/tool", "mode": 0o750}},
				"files":       []any{file("/opt/tool/config", "v2", 0o600)},
			}}), nodeconfig.Options{})
			Expect(res.Actions).To(ConsistOf(
				"write file /opt/tool/config", "remove file /opt/tool/owned", "remove link /opt/tool/current"))
			Expect(readFile("/opt/tool/config")).To(Equal("v2"))
			Expect(modeOf("/opt/tool/config")).To(Equal(fs.FileMode(0o600)))

			// removal of everything
			res = apply(ignition(map[string]any{}), nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{"remove file /opt/tool/config", "remove directory /opt/tool"}))
			Expect(vfs.Exists(tfs, "/opt/tool")).To(BeFalse())
		})

		It("restores pre-existing files when no configuration manages them anymore", func() {
			Expect(tfs.Chmod("/etc/ssh/sshd_config", 0o600)).To(Succeed())
			apply(ignition(storage(file("/etc/ssh/sshd_config", "PermitRootLogin yes\n", 0o644))), nodeconfig.Options{})
			Expect(readFile("/etc/ssh/sshd_config")).To(Equal("PermitRootLogin yes\n"))

			// a later change doesn't overwrite the backup of the original
			apply(ignition(storage(file("/etc/ssh/sshd_config", "PermitRootLogin prohibit-password\n", 0o644))), nodeconfig.Options{})

			res := apply(ignition(map[string]any{}), nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{"restore original file /etc/ssh/sshd_config"}))
			Expect(readFile("/etc/ssh/sshd_config")).To(Equal("PermitRootLogin no\n"))
			Expect(modeOf("/etc/ssh/sshd_config")).To(Equal(fs.FileMode(0o600)))
			entries, err := tfs.ReadDir(nodeconfig.StateDir + "/backup")
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).To(BeEmpty())
		})

		It("tracks and removes the parent directories it creates", func() {
			cfg := ignition(storage(file("/etc/app/conf.d/a.conf", "a", 0o644)))
			res := apply(cfg, nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{
				"write directory /etc/app", "write directory /etc/app/conf.d", "write file /etc/app/conf.d/a.conf",
			}))

			// Still tracked once they exist, and their mode isn't enforced
			Expect(tfs.Chmod("/etc/app", 0o700)).To(Succeed())
			res = apply(cfg, nodeconfig.Options{})
			Expect(res.Actions).To(BeEmpty())
			st, err := applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.ManagedPaths).To(Equal(3))
			Expect(st.Drift).To(BeEmpty())

			// Removed with the configuration, unless something else was added to them
			Expect(tfs.WriteFile("/etc/app/other", []byte("x"), 0o644)).To(Succeed())
			res = apply(ignition(map[string]any{}), nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{
				"remove file /etc/app/conf.d/a.conf", "remove directory /etc/app/conf.d",
			}))
			Expect(vfs.Exists(tfs, "/etc/app/other")).To(BeTrue())
			st, err = applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.ManagedPaths).To(Equal(0))
		})

		It("keeps directories that aren't empty", func() {
			apply(ignition(map[string]any{"storage": map[string]any{
				"directories": []any{map[string]any{"path": "/srv/data"}},
			}}), nodeconfig.Options{})
			Expect(tfs.WriteFile("/srv/data/user-file", []byte("x"), 0o644)).To(Succeed())
			apply(ignition(map[string]any{}), nodeconfig.Options{})
			Expect(readFile("/srv/data/user-file")).To(Equal("x"))
		})

		It("decodes compressed and verified contents", func() {
			var buf bytes.Buffer
			zw := gzip.NewWriter(&buf)
			_, _ = zw.Write([]byte("compressed content"))
			Expect(zw.Close()).To(Succeed())
			sum := sha512.Sum512(buf.Bytes())
			cfg := ignition(storage(map[string]any{"path": "/etc/compressed", "contents": map[string]any{
				"source":       "data:;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()),
				"compression":  "gzip",
				"verification": map[string]any{"hash": "sha512-" + hex.EncodeToString(sum[:])},
			}}))
			apply(cfg, nodeconfig.Options{})
			Expect(readFile("/etc/compressed")).To(Equal("compressed content"))

			bad := strings.Replace(string(cfg), "sha512-"+hex.EncodeToString(sum[:]), "sha512-"+strings.Repeat("0", 128), 1)
			_, err := applier.Apply([]byte(bad), nodeconfig.Options{})
			Expect(err).To(MatchError(ContainSubstring("verification hash")))
		})

		It("refuses to replace a directory with a file", func() {
			Expect(vfs.MkdirAll(tfs, "/etc/somedir", 0o755)).To(Succeed())
			_, err := applier.Apply(ignition(storage(file("/etc/somedir", "x", 0o644))), nodeconfig.Options{})
			Expect(err).To(MatchError(ContainSubstring("is a directory")))
		})

		It("rejects paths outside the policy without changing anything", func() {
			_, err := applier.Apply(ignition(storage(
				file("/etc/fine", "x", 0o644), file("/usr/bin/evil", "x", 0o755))), nodeconfig.Options{})
			Expect(err).To(MatchError(ContainSubstring("not within a writable volume")))
			Expect(vfs.Exists(tfs, "/etc/fine")).To(BeFalse())
		})

		It("reports actions without applying them in dry-run mode", func() {
			res := apply(ignition(storage(file("/etc/ssh/sshd_config", "changed", 0o644), file("/etc/new", "x", 0o644))),
				nodeconfig.Options{DryRun: true})
			Expect(res.DryRun).To(BeTrue())
			Expect(res.Actions).To(ConsistOf("write file /etc/new", "write file /etc/ssh/sshd_config"))
			Expect(readFile("/etc/ssh/sshd_config")).To(Equal("PermitRootLogin no\n"))
			Expect(vfs.Exists(tfs, "/etc/new")).To(BeFalse())
			Expect(vfs.Exists(tfs, nodeconfig.StateDir+"/state.json")).To(BeFalse())
		})
	})

	Describe("Systemd units", func() {
		unitCfg := func(units ...map[string]any) []byte {
			return ignition(map[string]any{"systemd": map[string]any{"units": units}})
		}
		hello := func(content string) map[string]any {
			return map[string]any{"name": "hello.service", "enabled": true, "contents": content}
		}

		It("creates, starts, updates and removes units", func() {
			res := apply(unitCfg(hello("[Service]\nExecStart=/bin/true\n")), nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{
				"write file /etc/systemd/system/hello.service", "reload systemd units",
				"enable unit hello.service", "start unit hello.service",
			}))
			Expect(sd.units["hello.service"]).To(Equal(&fakeUnit{enabled: "enabled", active: true}))

			res = apply(unitCfg(hello("[Service]\nExecStart=/bin/false\n")), nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{
				"write file /etc/systemd/system/hello.service", "reload systemd units", "restart unit hello.service",
			}))

			res = apply(unitCfg(), nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{
				"stop and disable unit hello.service", "remove file /etc/systemd/system/hello.service", "reload systemd units",
			}))
			Expect(sd.units["hello.service"]).To(Equal(&fakeUnit{enabled: "disabled", active: false}))
			Expect(vfs.Exists(tfs, "/etc/systemd/system/hello.service")).To(BeFalse())
		})

		It("only enables units when activation is off, and requires a reboot", func() {
			res := apply(unitCfg(hello("[Service]\nExecStart=/bin/true\n")), nodeconfig.Options{Activate: new(false)})
			Expect(res.Actions).To(ContainElement("enable unit hello.service"))
			Expect(res.Actions).NotTo(ContainElement("start unit hello.service"))
			Expect(sd.units["hello.service"].active).To(BeFalse())
			Expect(res.RebootRequired).To(BeTrue())
			Expect(res.RebootReasons).To(Equal([]string{"start unit hello.service: activation disabled, applies on reboot"}))
		})

		It("changes OS units with drop-ins and restores them", func() {
			cfg := unitCfg(map[string]any{"name": "sshd.service", "dropins": []any{
				map[string]any{"name": "10-port.conf", "contents": "[Service]\nEnvironment=PORT=2222\n"},
			}})
			res := apply(cfg, nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{
				"write directory /etc/systemd/system/sshd.service.d",
				"write file /etc/systemd/system/sshd.service.d/10-port.conf", "reload systemd units", "restart unit sshd.service",
			}))

			res = apply(unitCfg(), nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{
				"remove file /etc/systemd/system/sshd.service.d/10-port.conf",
				"remove directory /etc/systemd/system/sshd.service.d", "reload systemd units", "restart unit sshd.service",
			}))
			Expect(vfs.Exists(tfs, "/etc/systemd/system/sshd.service.d")).To(BeFalse())
		})

		It("masks units and restores their original state", func() {
			res := apply(unitCfg(map[string]any{"name": "chronyd.service", "mask": true}), nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{"mask unit chronyd.service", "stop unit chronyd.service"}))

			res = apply(unitCfg(), nodeconfig.Options{})
			Expect(res.Actions).To(Equal([]string{"unmask unit chronyd.service", "enable unit chronyd.service (original state)"}))
			Expect(sd.units["chronyd.service"].enabled).To(Equal("enabled"))
		})

		It("disables OS units and restores them", func() {
			apply(unitCfg(map[string]any{"name": "chronyd.service", "enabled": false}), nodeconfig.Options{})
			Expect(sd.units["chronyd.service"]).To(Equal(&fakeUnit{enabled: "disabled", active: false}))
			apply(unitCfg(), nodeconfig.Options{})
			Expect(sd.units["chronyd.service"].enabled).To(Equal("enabled"))
		})
	})

	Describe("Effects of changes", func() {
		files := func(fs ...map[string]any) []byte { return ignition(storage(fs...)) }

		It("classifies the impact of changes by path", func() {
			Expect(nodeconfig.ChangeImpact("/etc/modprobe.d/foo.conf")).To(Equal(nodeconfig.ImpactMayReboot))
			Expect(nodeconfig.ChangeImpact("/etc/sysctl.conf")).To(Equal(nodeconfig.ImpactMayReboot))
			Expect(nodeconfig.ChangeImpact("/etc/systemd/logind.conf.d/x.conf")).To(Equal(nodeconfig.ImpactMayReboot))
			Expect(nodeconfig.ChangeImpact("/etc/tmpfiles.d/foo.conf")).To(Equal(nodeconfig.ImpactLive))
			Expect(nodeconfig.ChangeImpact("/etc/modprobe.d/README")).To(Equal(nodeconfig.ImpactNone))
			Expect(nodeconfig.ChangeImpact("/etc/ssh/sshd_config")).To(Equal(nodeconfig.ImpactNone))
		})

		It("applies sysctl settings and requires a reboot for settings no longer set", func() {
			res := apply(files(file("/etc/sysctl.d/90-day2.conf", "net.ipv4.ip_forward = 1\n-vm/swappiness=10\n", 0o644)), nodeconfig.Options{})
			Expect(res.Actions).To(ContainElement("apply sysctl settings"))
			Expect(commands).To(Equal([]string{"/usr/lib/systemd/systemd-sysctl"}))
			Expect(res.RebootRequired).To(BeFalse())

			res = apply(files(file("/etc/sysctl.d/90-day2.conf", "net.ipv4.ip_forward = 1\n", 0o644)), nodeconfig.Options{})
			Expect(res.RebootRequired).To(BeTrue())
			Expect(res.RebootReasons).To(Equal([]string{
				"/etc/sysctl.d/90-day2.conf: vm.swappiness no longer set, the running value is kept until reboot",
			}))

			// Compared with every version since boot
			res = apply(ignition(map[string]any{}), nodeconfig.Options{})
			Expect(res.RebootReasons).To(Equal([]string{
				"/etc/sysctl.d/90-day2.conf: net.ipv4.ip_forward, vm.swappiness no longer set, the running value is kept until reboot",
			}))

			// Setting them again makes the running system match again
			res = apply(files(file("/etc/sysctl.d/90-day2.conf", "net.ipv4.ip_forward = 1\n-vm/swappiness=10\n", 0o644)), nodeconfig.Options{})
			Expect(res.RebootRequired).To(BeFalse())
			st, err := applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.RebootRequired).To(BeFalse())

			// A setting dropped earlier in this boot isn't forgotten by later changes
			apply(files(file("/etc/sysctl.d/90-day2.conf", "net.ipv4.ip_forward = 1\n", 0o644)), nodeconfig.Options{})
			res = apply(files(file("/etc/sysctl.d/90-day2.conf", "net.ipv4.ip_forward = 1\nkernel.panic = 10\n", 0o644)), nodeconfig.Options{})
			Expect(res.RebootReasons).To(Equal([]string{
				"/etc/sysctl.d/90-day2.conf: vm.swappiness no longer set, the running value is kept until reboot",
			}))
		})

		It("only requires a reboot for dropped settings still in effect", func() {
			Expect(vfs.MkdirAll(tfs, "/proc/sys/vm", 0o755)).To(Succeed())
			Expect(tfs.WriteFile("/proc/sys/vm/dirty_ratio", []byte("20\n"), 0o644)).To(Succeed())
			Expect(tfs.WriteFile("/proc/sys/vm/swappiness", []byte("10\n"), 0o644)).To(Succeed())
			// A setting added by hand, never applied
			Expect(vfs.MkdirAll(tfs, "/etc/sysctl.d", 0o755)).To(Succeed())
			Expect(tfs.WriteFile("/etc/sysctl.d/90-day2.conf", []byte("vm.swappiness = 10\nvm.dirty_ratio = 5\n"), 0o644)).To(Succeed())

			res := apply(ignition(storage(file("/etc/sysctl.d/90-day2.conf", "kernel.panic = 10\n", 0o644))), nodeconfig.Options{})
			Expect(res.RebootReasons).To(Equal([]string{
				"/etc/sysctl.d/90-day2.conf: vm.swappiness no longer set, the running value is kept until reboot",
			}))
		})

		It("requires a reboot for configuration changes of loaded modules only", func() {
			cfg := files(file("/etc/modprobe.d/50-day2.conf", "install esp4 /bin/false\nblacklist rxrpc\n", 0o644))
			res := apply(cfg, nodeconfig.Options{})
			Expect(res.RebootReasons).To(Equal([]string{
				"/etc/modprobe.d/50-day2.conf: module esp4 is loaded, its new configuration applies on next load",
			}))
			Expect(commands).To(BeEmpty())

			st, err := applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.RebootRequired).To(BeTrue())

			// Reverted to the boot configuration
			res = apply(ignition(map[string]any{}), nodeconfig.Options{})
			Expect(res.RebootRequired).To(BeFalse())
			apply(cfg, nodeconfig.Options{})

			// Not needed anymore once the module is unloaded
			Expect(tfs.RemoveAll("/sys/module/esp4")).To(Succeed())
			st, err = applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.RebootRequired).To(BeFalse())
			Expect(vfs.MkdirAll(tfs, "/sys/module/esp4", 0o755)).To(Succeed())
			st, err = applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.RebootRequired).To(BeTrue())

			// Cleared by a reboot
			Expect(tfs.WriteFile("/proc/sys/kernel/random/boot_id", []byte("boot-2\n"), 0o644)).To(Succeed())
			st, err = applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.RebootRequired).To(BeFalse())
			res = apply(cfg, nodeconfig.Options{})
			Expect(res.Changed).To(BeFalse())
			Expect(res.RebootRequired).To(BeFalse())
		})

		It("loads modules and requires a reboot to unload them", func() {
			res := apply(files(file("/etc/modules-load.d/day2.conf", "# day2\nbr-netfilter\nesp4\n", 0o644)), nodeconfig.Options{})
			Expect(res.Actions).To(ContainElement("load kernel modules"))
			Expect(res.RebootRequired).To(BeFalse())

			res = apply(ignition(map[string]any{}), nodeconfig.Options{})
			Expect(res.Actions).NotTo(ContainElement("load kernel modules"))
			Expect(res.RebootReasons).To(Equal([]string{"/etc/modules-load.d/day2.conf: module esp4 is loaded and no longer listed"}))

			res = apply(files(file("/etc/modules-load.d/day2.conf", "esp4\n", 0o644)), nodeconfig.Options{})
			Expect(res.RebootRequired).To(BeFalse())
		})

		It("runs tmpfiles and udev actions, and restarts services", func() {
			res := apply(files(
				file("/etc/tmpfiles.d/day2.conf", "d /run/day2 0755 root root -\n", 0o644),
				file("/etc/udev/rules.d/99-day2.rules", "# rule\n", 0o644),
				file("/etc/udev/rules.d/README", "ignored\n", 0o644),
				file("/etc/systemd/journald.conf.d/day2.conf", "[Journal]\nStorage=persistent\n", 0o644),
			), nodeconfig.Options{})
			Expect(commands).To(Equal([]string{"systemd-tmpfiles --create /etc/tmpfiles.d/day2.conf", "udevadm control --reload"}))
			Expect(res.Actions).To(ContainElement("restart unit systemd-journald.service"))
			Expect(res.RebootReasons).To(Equal([]string{"/etc/udev/rules.d/99-day2.rules: udev rules apply to existing devices on reboot"}))
		})

		It("defers live actions to next boot when activation is off", func() {
			res := apply(files(file("/etc/sysctl.d/90-day2.conf", "vm.swappiness=10\n", 0o644)), nodeconfig.Options{Activate: new(false)})
			Expect(commands).To(BeEmpty())
			Expect(res.RebootReasons).To(Equal([]string{"apply sysctl settings: activation disabled, applies on reboot"}))
		})

		It("reports without recording a reboot in dry-run mode", func() {
			res := apply(files(file("/etc/modprobe.d/50-day2.conf", "blacklist esp4\n", 0o644)), nodeconfig.Options{DryRun: true})
			Expect(res.RebootRequired).To(BeTrue())
			st, err := applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.RebootRequired).To(BeFalse())
		})

		It("restoring an original file applies it", func() {
			Expect(tfs.WriteFile("/etc/sysctl.conf", []byte("vm.swappiness=60\n"), 0o644)).To(Succeed())
			apply(files(file("/etc/sysctl.conf", "vm.swappiness=10\nkernel.panic=10\n", 0o644)), nodeconfig.Options{})
			commands = nil
			res := apply(ignition(map[string]any{}), nodeconfig.Options{})
			Expect(res.Actions).To(ContainElements("restore original file /etc/sysctl.conf", "apply sysctl settings"))
			Expect(res.RebootReasons).To(Equal([]string{"/etc/sysctl.conf: kernel.panic no longer set, the running value is kept until reboot"}))
		})
	})

	Describe("Status", func() {
		It("reports no configuration on a fresh system", func() {
			st, err := applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Supported).To(BeTrue())
			Expect(st.AppliedHash).To(BeEmpty())
			Expect(st.Drift).To(BeEmpty())
		})

		It("lists managed paths and units with their origin", func() {
			apply(ignition(map[string]any{
				"storage": map[string]any{"files": []any{
					file("/etc/ssh/sshd_config", "PermitRootLogin yes\n", 0o600),
					file("/etc/app/conf.d/a.conf", "a", 0o644),
				}},
				"systemd": map[string]any{"units": []any{
					map[string]any{"name": "hello.service", "enabled": true, "contents": "[Service]\nExecStart=/bin/true\n"},
					map[string]any{"name": "chronyd.service", "enabled": false},
				}},
			}), nodeconfig.Options{})
			st, err := applier.Status()
			Expect(err).NotTo(HaveOccurred())

			origins := map[string]string{}
			for _, p := range st.Paths {
				origins[p.Path] = p.Origin
				if p.Origin == nodeconfig.OriginReplaced {
					Expect(readFile(p.Backup)).To(Equal("PermitRootLogin no\n"))
				}
			}
			Expect(origins).To(Equal(map[string]string{
				"/etc/ssh/sshd_config":              nodeconfig.OriginReplaced,
				"/etc/app":                          nodeconfig.OriginParent,
				"/etc/app/conf.d":                   nodeconfig.OriginParent,
				"/etc/app/conf.d/a.conf":            nodeconfig.OriginCreated,
				"/etc/systemd/system/hello.service": nodeconfig.OriginCreated,
			}))
			Expect(st.Units).To(Equal([]nodeconfig.ManagedUnit{
				{Name: "chronyd.service", Enablement: "disabled", Origin: nodeconfig.OriginOS, OriginalState: "enabled"},
				{Name: "hello.service", Enablement: "enabled", Origin: nodeconfig.OriginCreated},
			}))
		})

		It("reports drift from the applied configuration", func() {
			res := apply(ignition(map[string]any{
				"storage": map[string]any{"files": []any{file("/etc/a", "a", 0o644), file("/etc/b", "b", 0o644), file("/etc/c", "c", 0o644)}},
				"systemd": map[string]any{"units": []any{map[string]any{"name": "chronyd.service", "enabled": true}}},
			}), nodeconfig.Options{})

			st, err := applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.AppliedHash).To(Equal(res.AppliedHash))
			Expect(st.ManagedPaths).To(Equal(3))
			Expect(st.ManagedUnits).To(Equal(1))
			Expect(st.Drift).To(BeEmpty())

			Expect(tfs.WriteFile("/etc/a", []byte("edited"), 0o644)).To(Succeed())
			Expect(tfs.Chmod("/etc/b", 0o600)).To(Succeed())
			Expect(tfs.Remove("/etc/c")).To(Succeed())
			sd.units["chronyd.service"].enabled = "disabled"

			st, err = applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Drift).To(Equal([]nodeconfig.Drift{
				{Path: "/etc/a", Reason: "contents changed"},
				{Path: "/etc/b", Reason: "mode changed to 600"},
				{Path: "/etc/c", Reason: "missing"},
				{Unit: "chronyd.service", Reason: "expected enabled, found disabled"},
			}))

			// a new apply fixes the drift
			res = apply(ignition(map[string]any{
				"storage": map[string]any{"files": []any{file("/etc/a", "a", 0o644), file("/etc/b", "b", 0o644), file("/etc/c", "c", 0o644)}},
				"systemd": map[string]any{"units": []any{map[string]any{"name": "chronyd.service", "enabled": true}}},
			}), nodeconfig.Options{})
			Expect(slices.Contains(res.Actions, "enable unit chronyd.service")).To(BeTrue())
			st, err = applier.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Drift).To(BeEmpty())
		})
	})
})
