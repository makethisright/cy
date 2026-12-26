# Boxes, Disks, and Runtimes

## Disks and Image Seeding

A box uses a persistent ext4 filesystem on a sparse ZFS zvol. Each box has a ZFS dataset of its own, `$CYAC_ZFS/boxes/<name>` (`$CYAC_ZFS/services/<name>` for services), which holds its disks and the files that go with them:

| Path | What it is |
| --- | --- |
| `<dataset>/root` | The root disk. |
| `<dataset>/data` | The data disk, with the box's volumes. |
| `<dataset>/prev` | The root disk before the last reseed. |
| `<dataset>/new` | The disk a reseed is making. |
| `image.json` | The image's defaults, in the dataset's mount point `/var/lib/cyac/disks/<name>` (`/var/lib/cyac/services/disks/<name>` for services). |
| `prev.json` | The same for `prev`. |
| `next.json` | The same for `new`, while a reseed swaps it in. If a reseed is killed after the swap, the next start finishes it from this file. |
| `reseed` | A reseed `cyac reseed` asked for. |

On a box's first start:

1. `cyac` resolves `Image=` (a registry reference or an uncompressed `docker save` tarball) to the platform config digest.
2. If the digest is not cached, `cyac` unpacks it onto `$CYAC_ZFS/images/<id>` (ext4, minimum **1 GiB**) with an empty `/etc/machine-id`.
3. `cyac` snapshots that volume, clones it to `$CYAC_ZFS/boxes/<name>/root`, and grows the clone to `DiskSize=`. A `DiskSize=` smaller than the image volume is an error.
4. `cyac` records the last seed time in `/var/lib/cyac/images/<id>.json`. `cyac prune [<unused for>]` (default **30d**) destroys images not seeded from in that time that no disk is cloned from, including a box's previous disk from its last reseed.
5. `cyac` writes image defaults (`mode`, command, `Env`, `WorkingDir`, `USER`, login user, `expose`, `credentials`, `keep_root`, `volumes`) to `image.json` in the box's dataset.

On every start, `cyac` writes `/etc/machine-id` (kept across reseeds), `/etc/systemd/network/10-cyac.network`, and `/etc/resolv.conf`. On the first start, it writes the hostname and `/etc/hosts` if missing. All other changes persist across stops, starts, and host reboots.

## Reseeding

Unless `Root=keep` or the image label `cyac.nullvoid.space/root=keep` is set (or `Image=` is unset), `cyac` checks on start whether `Image=` resolves to a different digest:

- On start, `cyac` checks whether `Image=` changed or its registry tag moved (with a **5-second** timeout).
- When the digest differs, `cyac` clones the new image to `new`, copies SSH host keys from the old root, and swaps it with `zfs rename`.
- The previous root remains at `prev` (and `prev.json`) until the next reseed.
- While `prev` holds data not yet copied to the box's volumes, a start does not reseed. A changed `Image=` takes effect on the first start after the copy succeeds.
- If the registry check times out or reseeding fails, the box starts on its existing disk and logs the error.
- Removing `Image=` keeps the existing disk.

`cyac reseed [--force [--destructive]] <name>` writes `reseed` in the box's dataset and calls `systemctl try-restart`:

- If the box is running, it restarts and reseeds without the **5-second** timeout, failing if the registry is unreachable.
- If the box is stopped, the reseed occurs on its next start.
- `--force` reseeds even if the digest did not change.
- While `prev` holds data not yet copied to the box's volumes, `cyac reseed` fails with or without `--force`. `--force --destructive` reseeds anyway and discards that data.
- `cyac reseed` fails if the box has no disk yet or if an earlier reseed hasn't finished (start the box first), and does nothing if `Image=` is unset.

`Root=replace` overrides `cyac.nullvoid.space/root=keep`, and `cyac reseed` overrides both. Services reseed by the same start-time rules, but `cyac reseed` targets boxes only.

## Volumes and Disk Growth

Box volumes combine image `VOLUME` entries and `Volume=` keys. Services do not have volumes.

- All volumes of a box share one ext4 zvol at `$CYAC_ZFS/boxes/<name>/data`, sized to `DataSize=` (or `DiskSize=` if unset).
- Each volume uses a systemd-escaped directory name (for example, `var-lib-docker` for `/var/lib/docker`). `cyac-init` bind-mounts volumes from `/dev/vdb` in VMs; the host bind-mounts them under `runc`.
- A new volume is copied once from the root disk at that path, or from an existing parent volume on the data disk if nested inside one. A volume added during a reseed is copied from the previous root if present there.
- Volume lists only grow. To remove a volume, delete its path from `kept_volumes` in `/var/lib/cyac/disks/<name>/image.json` and remove its directory from the data disk.
- A volume path must be absolute and must not be `/`. Under `runc` and `runsc`, mounting a volume over `/etc` hides the network config written before bind-mounting. In VMs, `cyac-init` mounts volumes before writing network config.

Increasing `DiskSize=` grows the root zvol on the next start, and grows the data zvol if `DataSize=` is unset. Neither disk shrinks. For the root disk, VMs grow their own filesystem (`x-systemd.growfs` or `resize2fs /dev/vda`), while `runc` runs an online `resize2fs` on the host. For the data disk, the host always runs an offline `e2fsck -fp` and `resize2fs` on start for both VMs and `runc`.

## Export, Import, Clone, and Rename

`cyac export <box> -o <file>` writes a box to a tar file. `cyac import <file>` makes a box from that file again, on the same host or another one. The file holds:

| Entry | What it is |
| --- | --- |
| `manifest.json` | The format (`cyac-box/1`), the box's full name, and the snapshot it was sent from. |
| `box.cybox` | The box's file. |
| `route.json` | Its exposed ports, if it has any. |
| `credentials/<name>` | Its own credentials, unencrypted, only with `cyac export --credentials`. |
| `box/00000000`, ... | Its dataset's own files (`image.json` and the rest) as `zfs send`, in chunks of 4 MiB. `cat box/*` puts the stream back together. |
| `disk/<disk>/00000000`, ... | Each of its disks (`root`, `data`, `prev`) as a full `zfs send`, chunked the same way. |

The box's tokens and address do not go in the file. An imported box gets an address on its first start, and its tokens are created again. A running box can be exported: its disks are snapshotted together, as if its power was cut at that moment. Every disk goes in the file in full, including one cloned from an image.

`cyac import` names the box `--name`, or by default the name it was exported under. The name can be in any tenant that exists on the host. The import refuses a name that a box or service already uses, or that still has a route or credentials. It refuses a box file that would not load on this host, for example one whose `Network=` the tenant doesn't have, before it receives the disks. `--machine-id` and `--host-keys` take `keep` (the default) or `new`. `new` gives the box its own machine ID, or removes its SSH host keys from `/etc/ssh` so that sshd creates new ones on the next boot. If the box's `/etc/hostname` still holds its old name, the import removes it and `/etc/hosts`, and the next start writes both for the new name.

`cyac clone <box> <name>` is an export piped into an import. It defaults to `new` for the machine ID and host keys, and copies credentials only with `--credentials`.

When run from a terminal, `export`, `import` and `clone` ask for any choice their flags leave out. `import` can only ask when it reads the export from a file.

To rename a box, export it, import the file under the new name, and then remove the old box (see [Configuration](configuration.md)). This copies every disk.

## Execution Modes

`cyac` selects a mode from `Exec=` or the image `ENTRYPOINT`+`CMD`:

- **init**: Command is named `init` or `systemd`, or the image has no command and contains `/sbin/init`. That binary runs as PID 1.
- **command**: Any other command. `cyac-init` runs as PID 1, reaps orphans, runs the command with configured `Env`, `WorkingDir`, and `USER`, and stops the box when the command exits.
- **pause**: No command and no `/sbin/init`. `cyac-init` stays up as PID 1 for `cyac exec`.

## Runtimes

A box selects its runtime from `Runtime=`, then `CYAC_RUNTIME`, then **cloud-hypervisor**. Boxes never fall back to `runc` automatically. Services default to **runsc**, accept only `runsc` or `runc`, and ignore `CYAC_RUNTIME`.

| Property | `cloud-hypervisor` (VM) | `runc` (container) | `runsc` (gVisor) |
| :--- | :--- | :--- | :--- |
| Default for | Boxes | Opt-in only | Services (opt-in for boxes) |
| Requirements | `/dev/kvm`, `cloud-hypervisor`, `/var/lib/cyac/vmlinux`, `cyac-init` | `runc`, cgroup v2 | `runsc` |
| Root disk | `/dev/vda` via initramfs (`cyac-init`) | Zvol mounted on host | Zvol mounted on host |
| Network link | TAP on bridge | veth in box netns | veth in container netns |
| Isolation | VM boundary | Boxes: none (`CAP_SYS_ADMIN`, `CAP_NET_ADMIN`, `/dev/net/tun`, writable cgroups; trusted boxes only). Services: confined (`NoNewPrivileges`, reduced caps). | gVisor user-space kernel; cannot run systemd or host-proxied box ports |

## cyac-init, Shell, Console, and Power Management

- **cyac-init**: Each VM boots a fresh initramfs with the static `cyac-init` binary and box config. `/init` mounts `/dev/vda`, `/dev/vdb` volumes, `/dev`, `/dev/pts`, `/proc`, `/sys`, and `/run`. It copies itself to `/run/cyac/init` and its config to `/run/cyac/config.json`, writes network config, and switches root. It then starts the guest agent on vsock port **52** (one HTTP server with `GET /metrics`, `PUT`/`DELETE /files`, `POST /poweroff`, `POST /dial` upgrading to a raw TCP stream for the proxy, and `GET /exec` upgrading to a WebSocket for PTY exec) and runs the workload. Under `runc`, `cyac-init` is bind-mounted as PID 1 for `command` and `pause` modes.
  - **Upgrading from older `cyac-init`**: VMs started under the previous multi-port vsock protocol will not answer the new HTTP/WebSocket host daemon (affecting `cyac exec`, proxied ports, file/credential sync, metrics, and agent-assisted shutdown). Stop running VMs before upgrading the host daemon so they shut down cleanly, then start them again on the new initramfs.
- **Exec (`cyac exec [--root] <box> [<cmd>...]`)**: Opens a PTY inside the box via `runc exec` (`runc`) or the host-only vsock agent (VM). The default command is `/bin/bash -l`. If the image sets `cyac.nullvoid.space/login-user` or `exe.dev/login-user`, `cyac` runs the command as that user via `runuser --pty -l`; `--root` skips this. `TERM` is forwarded.
- **Metrics and memory ballooning**: The daemon asks every running VM's agent every **10 seconds** (`GET /metrics` on vsock port **52**) for its 1/5/15 minute load averages, `MemTotal` and `MemAvailable` from `/proc/meminfo`, and the size and unprivileged free space (df's Avail) of its root disk and, if it has volumes, its data disk. It keeps the last answer, which `cyac ls` shows (1-minute load, % memory available, % root and data disk free). A VM whose agent hasn't answered for **30 seconds**, counted from the start of its run or its last answer, is logged and listed as `unresponsive`: its guest hangs or is too busy to answer. The guest agent sets its own `oom_score_adj` to `-1000` (resetting exec'd children to `0`) so the OOM killer spares it. Cloud Hypervisor VMs boot with `--balloon size=0,deflate_on_oom=on,free_page_reporting=on`: free guest pages are returned to the host automatically, and on each metrics tick the daemon adjusts `desired_balloon` via `vm.resize` — inflating gradually when idle down to `MemoryMin=` (default `min(Memory, max(256M, Memory/4))`) and deflating aggressively when `MemAvailable` drops or if the agent stops answering. The numbers are the guest's own: the daemon rejects only answers that don't add up (more free than total, negative load, over **64 KiB**). Boxes under `runc` or `runsc` have no agent and no metrics yet.
- **Console (`cyac console <box>`)**: Appends serial/stdio output to `/var/lib/cyac/logs/<name>.console.log` without rotation. `cyac console` streams the last **16 KiB** and attaches interactively (`Ctrl-]` or `Enter ~ .` detaches). For a stopped box, it prints a notice, shows the last **16 KiB**, and polls every **200ms** until detached. Under `runc`, the log captures only output written before PID 1 detaches stdio.
- **Reboots and stops**: A guest reboot resets the VM in place while Cloud Hypervisor keeps running. A guest ACPI poweroff ends the VM and its unit. Stopping a VM (`cyac stop`) calls `POST /poweroff` on the guest agent (`SIGRTMIN+4` to PID 1) every **500 ms** until the VM ends, because a guest that is still booting can miss it. It also triggers the ACPI power button once, and sends `SIGKILL` after **30 seconds**. Stopping a `runc` or `runsc` container sends `SIGRTMIN+3` (signal **37**), then `SIGKILL` after **30 seconds**. In `command` mode, `cyac-init` sends `SIGTERM` to the child and `SIGKILL` after **10 seconds**. Guest kernels boot without `panic=`, so panics halt instead of looping.

## Box Info and Credentials

### Box Info (`/run/cyac/box.json`)

The daemon syncs `/run/cyac/box.json` inside each running box on start, within **5 seconds** of `expose`/`unexpose`, and every minute:

```json
{"name":"dev","tenant":"default","domain":"example.com","internal":"dev.cyac.internal",
 "ports":{"pi":{"port":8787,"host":"pi.dev.example.com","url":"https://pi.dev.example.com/"}}}
```

The file contains no tokens. `ports` is empty until ports are exposed.

### Credentials

Images request credentials via labels named `cyac.nullvoid.space/credential.<name>` (for example, `exeuntu` requests `ssh-authorized-keys` and `tailscale-authkey`). Maximum size per credential is **64 KiB**.

Credentials are stored at `/var/lib/cyac/credentials/<tenant>/tenant/<name>` or `/var/lib/cyac/credentials/<tenant>/box/<box>/<name>` (directories **0700**, files **0600**). Box scope overrides tenant scope.

```sh
cyac credential set --tenant default tailscale-authkey ./ts.key
cyac credential set dev ssh-authorized-keys ~/.ssh/id_ed25519.pub
cyac credential ls dev
cyac credential rm dev ssh-authorized-keys
```

`<file>` defaults to stdin (`-`). The daemon writes requested credentials to `/run/cyac/credentials/<name>` (directory **0700**, files **0600**, root-owned) via the guest agent's HTTP file API in VMs (or over the command terminal under `runc`, never argv). It updates or removes them on the same schedule as `box.json`. Images without matching labels receive nothing.
