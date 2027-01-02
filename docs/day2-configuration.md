# Day-2 Configuration

`elemental3ctl config` applies configuration changes to an installed, running system, without rebuilding
or upgrading the operating system image. It uses the same language as the configuration applied at
first boot: [Ignition](ignition-integration.md), typically written in Butane and translated with
`butane`. Only the parts of Ignition that make sense on a running system are supported.

Elemental Lifecycle Manager uses this command to roll out configuration changes to cluster nodes, but
it can also be used on its own.

## Applying a Configuration

```shell
cat > config.bu <<BU
variant: fcos
version: 1.6.0
storage:
  files:
    - path: /etc/modprobe.d/blacklist-rxrpc.conf
      mode: 0644
      contents:
        inline: |
          install rxrpc /bin/false
systemd:
  units:
    - name: hello.service
      enabled: true
      contents: |
        [Unit]
        Description=Hello
        [Service]
        Type=oneshot
        ExecStart=/usr/bin/echo "Hello, World!"
        [Install]
        WantedBy=multi-user.target
BU
butane --strict config.bu > config.ign
elemental3ctl config apply --file config.ign
```

```text
write file /etc/modprobe.d/blacklist-rxrpc.conf
write file /etc/systemd/system/hello.service
reload systemd units
enable unit hello.service
start unit hello.service
```

The configuration describes the whole desired state: applying a new configuration converges the system
to it. What the previous configuration managed and the new one doesn't is restored to how it was
before it was first managed:

* Files, directories and links created by a configuration are removed. This includes the missing
  parent directories created for them (for example `sshd.service.d` for a drop-in), unless something
  else was added to them since.
* Files that existed before (shipped in the image's `/etc`, written at first boot or by hand) are
  restored from the backup taken the first time they were managed. Later changes don't replace that
  backup.
* Units created by a configuration are stopped, disabled and removed. Units shipped with the operating
  system get their original enablement back (enabled, disabled or masked).

Applying the same configuration twice does nothing. `--dry-run` shows the actions without applying
them, and `--output json` prints a machine-readable result.

## Supported Configuration

| Ignition field          | Notes                                                                                |
|-------------------------|--------------------------------------------------------------------------------------|
| `storage.files`         | Inline contents only (Butane `inline` or `local`), optionally gzip compressed and verified. No `append`. |
| `storage.directories`   |                                                                                      |
| `storage.links`         | Symbolic links only.                                                                 |
| `systemd.units`         | Contents, drop-ins, `enabled` and `mask`.                                            |

Anything else (users and groups, disks and filesystems, kernel arguments, remote contents, references
to other configurations) is rejected, and nothing is changed. Kernel arguments are changed with
[`elemental3ctl kargs`](kernel-command-line.md).

Files are written atomically, with the requested mode and owner (root by default), and their SELinux
labels are restored.

### Paths

Files, directories and links must be within the writable volumes of the system, as described by its
deployment (by default `/etc`, `/var`, `/root`, `/opt`, `/srv`, `/home` and `/usr/local`, see
[Filesystem Layout](filesystem.md)). Within those, the following paths can't be managed:

| Path                                             | Reason                                           |
|--------------------------------------------------|--------------------------------------------------|
| `/etc/elemental`, `/etc/fstab`                   | Elemental's own state                            |
| `/etc/NetworkManager`, `/etc/sysconfig/network`  | network configuration belongs to NMState         |
| `/etc/rancher/rke2`                              | not supported yet (needs RKE2 restarts)          |
| `/etc/dracut.conf`, `/etc/dracut.conf.d`         | the initrd is part of the OS image, it isn't rebuilt on the system |
| `/var/lib/elemental`, `/var/lib/kubelet`         | runtime state                                    |
| `/var/lib/rancher`                               | RKE2 runtime state, except the two paths below   |

`/var/lib/rancher/rke2/server/manifests` (manifests applied by RKE2 on server nodes) and
`/var/lib/rancher/rke2/agent/pod-manifests` (static pods) can be managed.

### Systemd Units

Units and drop-ins are written to `/etc/systemd/system`. To change a unit shipped with the operating
system, prefer a drop-in: it only overrides what it sets, and keeps future updates of the unit.

By default, units are also started, stopped or restarted right away so the running system matches the
configuration, as it would after a reboot:

* enabled units are started if they aren't running,
* disabled and masked units are stopped,
* running units whose unit file or drop-ins changed are restarted.

Services reading a changed configuration file (e.g. `/etc/ssh/sshd_config`) aren't restarted
automatically.

## Applying Changes to the Running System

Writing a file isn't always enough for a change to take effect: some files are only read at boot, others
need a command to apply them. For the files below, `config apply` runs the live actions applying the
change, and reports when a reboot is still required:

| Path                                              | Added or changed                                   | Removed                                  |
|---------------------------------------------------|----------------------------------------------------|------------------------------------------|
| `/etc/sysctl.conf`, `/etc/sysctl.d/*.conf`        | settings applied                                   | reboot: removed settings keep their running value |
| `/etc/modules-load.d/*.conf`                      | modules loaded                                     | reboot, if a removed module is loaded    |
| `/etc/modprobe.d/*.conf`                          | reboot, if a module whose configuration changes is loaded | same                             |
| `/etc/tmpfiles.d/*.conf`                          | entries created (`systemd-tmpfiles --create`)      | nothing                                  |
| `/etc/udev/rules.d/*.rules`                       | rules reloaded; reboot, for existing devices       | same                                     |
| `journald.conf`, `timesyncd.conf`, `resolved.conf` in `/etc/systemd` (and their `.d`) | service restarted | same                     |
| `system.conf`, `user.conf`, `logind.conf` in `/etc/systemd` (and their `.d`)          | reboot            | same                     |

Changes to other files need nothing else: they are read the next time a service starts or a user logs
in. Links in the paths above always require a reboot, as their effect can't be checked.

Kernel modules loaded by the initrd aren't affected by `/etc/modprobe.d`, even after a reboot, as the
initrd is part of the OS image. To block them, use the `module_blacklist=` kernel argument with
[`elemental3ctl kargs`](kernel-command-line.md).

`config apply` never reboots. It reports why a reboot is required:

```text
Configuration 4f0e...9a applied, 2 changes
Reboot required:
  /etc/modprobe.d/blacklist-dirtyfrag.conf: module esp4 is loaded, its new configuration applies on next load
```

A reboot is required when the running system no longer matches what a boot would give. The files
above are compared with their versions since boot, so a change reverted before rebooting doesn't
require one, while a setting dropped by an earlier apply is still reported after later changes. The
running system is checked where possible: a module must be loaded, and a dropped sysctl setting must
still have a value the file set (in `/proc/sys`), for a reboot to be required.
`config status` evaluates this again every time (e.g. unloading a module that's no longer listed
clears its reason) until the system reboots. Reasons that can't be checked again (changes deferred by
`activate: false`, links) are kept until reboot. In JSON output, see `rebootRequired` and
`rebootReasons`.

### Options

An options file tunes how changes are applied. With `activate` set to `false`, units aren't started,
stopped or restarted and no live action runs: changes take effect on next boot, and a reboot is
reported as required if any needed it.

```shell
echo '{"activate": false}' > options.json
elemental3ctl config apply --file config.ign --options options.json
```

## Status and Drift

```shell
elemental3ctl config status
```

```text
Applied configuration: 5b1c...e0 (2027-01-02 11:00:00 UTC)
Managed paths: 3
  file       /etc/modprobe.d/blacklist-rxrpc.conf  created  DRIFT: contents changed
  file       /etc/ssh/sshd_config                  replaced, original in /var/lib/elemental/config/backup/9f2c...
  directory  /etc/systemd/system/sshd.service.d    created (parent directory)
Managed units: 2
  unit  hello.service  enabled    created
  unit  sshd.service   unchanged  OS unit, originally enabled
Reboot required:
  /etc/modprobe.d/blacklist-rxrpc.conf: module rxrpc is loaded, its new configuration applies on next load
```

Each managed path and unit shows what happens when no configuration manages it anymore: `created`
paths and units are removed, `replaced` paths get their original back from the backup shown (compare
them with `diff -u <backup> <path>`), and OS units get their original enablement back.

Drift marks managed paths and units that no longer match the applied configuration, for example after a
manual edit or a snapshot rollback (which reverts `/etc`). Applying the configuration again fixes it.
`--output json` prints a machine-readable status.

The state of the applied configuration and the backups of original files are kept in
`/var/lib/elemental/config`.
