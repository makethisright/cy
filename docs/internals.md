# Internals

## Daemon and CLI

`cyac daemon` serves the API and the proxy's broker, and holds a
lock on `$CYAC_DIR` (default `/var/lib/cyac`; one daemon per directory). It
never touches the kernel or the conf files: boxes are whatever the files
define, and they run in their own units, so they keep running when the
daemon restarts. Every other command is a client that sends JSON over HTTP
to the daemon's unix socket, `$CYAC_SOCKET` (default `/run/cyac/cyac.sock`).
`cyac ls` lists the boxes in the conf with their state and route; `cyac
start` and `cyac stop` are `systemctl start|stop cybox@<name>`; `cyac
shell` and `cyac console` upgrade their connection to a raw terminal
stream. The endpoints are listed in `internal/api`. A box's unit logs its
plan's commands, the seed's progress and the runtime's lifecycle
(`journalctl -u cybox@<name>`); the daemon logs every API call
(`journalctl -u cyac`).

## States

A box's or service's unit runs `cyac run start`, which
supervises it: it reports every state change to the daemon, and serves
the current state on a socket in `/run/cyac-run`, so a restarted daemon
can query it. A workload is `stopped`, `starting`, `running` or `stopping`, and
while starting or stopping it says with what: `seeding`, `reseeding`,
`resizing`, `filling volumes`, `booting`, `shutting down`, `cleaning up`.
One that failed keeps the error until it next starts (or the daemon
restarts). Only root's processes may report states.

## cyac-init

Every VM boots into a small initramfs written at each
start, holding a static Go binary, `cyac-init`, and the box's config. As
`/init` it mounts `/dev/vda`, mounts `/dev`, `/dev/pts`, `/proc`, `/sys`
and a `/run` tmpfs into it (systemd and NixOS's stage 2 take these over),
writes `resolv.conf` and the networkd config, copies itself to
`/run/cyac`, and switches root. Then it starts the exec agent and runs the
box's init or command, or nothing. Nothing of cyac's lives on the disk, so
it can't go stale or be deleted by the box. Under runc, cyac-init is
bind-mounted in as PID 1 for command and pause mode only.

## Shell

`cyac shell` runs a command on a pty in the box. Under runc
that is `runc exec`. In a VM the daemon reaches cyac-init's agent over
Cloud Hypervisor's vsock device, which only the host can reach, so it needs
no sshd, keys or guest network. The image can still run sshd for its own
users. If the image names a login user, with the label
`cyac.nullvoid.space/login-user` or else exe.dev's `exe.dev/login-user`,
the command runs as that user through `runuser --pty -l`; `cyac shell
--root` skips that. Either way the command gets your `TERM`.

## Console

A VM's serial console is always appended to
`$CYAC_DIR/logs/<name>.console.log`, which survives stops and keeps one old
copy past 8 MiB (checked at start). `cyac console <name>` shows its tail,
follows it, and sends what you type to the serial port, where a getty or a
command reading stdin gets it. Ctrl-] or Enter ~ . detaches (Ctrl-C and
Ctrl-D go to the box). For a stopped box it shows the last output, which is
where boot failures end up; a box that fails to start also puts the
console's last lines in its unit's error. Under runc the log only gets what
PID 1 prints before it detaches from its stdio (systemd does so right
away), so use `cyac shell` there.

## Reboots and stops

A guest reboot resets the VM in place; Cloud
Hypervisor keeps running. A guest poweroff (ACPI) ends it, and so its unit.
Stopping the unit (`cyac stop`, or the host shutting down) asks the agent
to run `cyac-init poweroff`, which sends PID 1 `SIGRTMIN+4` (systemd powers
off; cyac-init stops the box), presses the ACPI power button for a guest
without a working agent, and kills the VM after 30 seconds. Guest kernels
boot without `panic=`, so a panicked guest halts rather than rebooting in a
loop; its console log says why. `Autostart=yes` boxes come back with
`cyac.target` after a host reboot.

## Socket access

The socket has no authentication yet. It is created mode 0600, so only
root can use it, unless the daemon runs with `--group <g>`: then it is 0660
and owned by that group, like docker's. The NixOS module creates a `cyac`
group for this; add users to it with `extraGroups = [ "cyac" ]`. Members
can do anything the daemon can, so the group is equivalent to root. This will
change before the API is reachable from anywhere but the host.

## Code layout

The path from a file to a running box goes through one package per stage,
and the first three are pure, so each is tested by comparing text:

- `internal/conf` reads and checks the files.
- `internal/units` turns them into units; `cmd/cyac-generator` writes
  them.
- `internal/render` turns one object into its plan of commands.
- `internal/run` runs a plan, seeds and grows disks, and runs workloads.

`driver.Runtime` in `internal/driver` is the interface between `run` and the
runtimes: `internal/runtime/cloudhypervisor` and `internal/runtime/runc`
(which is also `runsc`). `internal/box` builds disks from images.
`internal/dns` is `cyac dns`. `internal/proxy` is the HTTPS reverse proxy.
`internal/server` serves the API in `internal/api` on the socket, and
`internal/client` calls it. `cmd/cyac` is the CLI, the daemon and the
units' `cyac run` and `cyac dns`, and wires concrete runtimes together.
`cmd/cyac-init` is the static PID 1 and exec agent described above;
`internal/agent` holds what it shares with the host (its config, the
initramfs, the exec protocol). A new runtime is one package that
implements one interface, plus a line in `cmd/cyac/main.go`.
