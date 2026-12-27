# Boxes, Disks, and VMs

## Disks and Image Seeding

A box uses a persistent ext4 filesystem on a sparse ZFS zvol. Each box has a ZFS dataset of its own, `$CRADLE_ZFS/boxes/<name>`, which holds its disks and the files that go with them:

| Path | What it is |
| --- | --- |
| `<dataset>/root` | The root disk. |
| `<dataset>/data` | The data disk, with the box's volumes. |
| `<dataset>/prev` | The root disk before the last reseed. |
| `<dataset>/new` | The disk a reseed is making. |
| `image.json` | The image's defaults, in the dataset's mount point `/var/lib/cradle/disks/<name>`. |
| `prev.json` | The same for `prev`. |
| `next.json` | The same for `new`, while a reseed swaps it in. If a reseed is killed after the swap, the next start finishes it from this file. |
| `reseed` | A reseed `cradle reseed` asked for. |

On a box's first start:

1. `cradle` resolves `Image=` (a registry reference or an uncompressed `docker save` tarball) to the platform config digest.
2. If the digest is not cached, `cradle` unpacks it onto `$CRADLE_ZFS/images/<id>` (ext4, minimum **1 GiB**) with an empty `/etc/machine-id`.
3. `cradle` snapshots that volume, clones it to `$CRADLE_ZFS/boxes/<name>/root`, and grows the clone to `DiskSize=`. A `DiskSize=` smaller than the image volume is an error.
4. `cradle` records the last seed time in `/var/lib/cradle/images/<id>.json`. `cradle prune [<unused for>]` (default **30d**) destroys images not seeded from in that time that no disk is cloned from, including a box's previous disk from its last reseed.
5. `cradle` writes image defaults (`mode`, command, `Env`, `WorkingDir`, `USER`, login user, `expose`, `credentials`, `keep_root`, `volumes`) to `image.json` in the box's dataset.

On every start, `cradle` writes `/etc/machine-id` (kept across reseeds), `/etc/systemd/network/10-cyac.network`, and `/etc/resolv.conf`. On the first start, it writes the hostname and `/etc/hosts` if missing. All other changes persist across stops, starts, and host reboots.

## Reseeding

Unless `Root=keep` or the image label `cyac.nullvoid.space/root=keep` is set (or `Image=` is unset), `cradle` checks on start whether `Image=` resolves to a different digest:

- On start, `cradle` checks whether `Image=` changed or its registry tag moved (with a **5-second** timeout).
- When the digest differs, `cradle` clones the new image to `new`, copies SSH host keys from the old root, and swaps it with `zfs rename`.
- The previous root remains at `prev` (and `prev.json`) until the next reseed.
- While `prev` holds data not yet copied to the box's volumes, a start does not reseed. A changed `Image=` takes effect on the first start after the copy succeeds.
- If the registry check times out or reseeding fails, the box starts on its existing disk and logs the error.
- Removing `Image=` keeps the existing disk.

`cradle reseed [--force [--destructive]] <name>` writes `reseed` in the box's dataset and calls `systemctl try-restart`:

- If the box is running, it restarts and reseeds without the **5-second** timeout, failing if the registry is unreachable.
- If the box is stopped, the reseed occurs on its next start.
- `--force` reseeds even if the digest did not change.
- While `prev` holds data not yet copied to the box's volumes, `cradle reseed` fails with or without `--force`. `--force --destructive` reseeds anyway and discards that data.
- `cradle reseed` fails if the box has no disk yet or if an earlier reseed hasn't finished (start the box first), and does nothing if `Image=` is unset.

`Root=replace` overrides `cyac.nullvoid.space/root=keep`, and `cradle reseed` overrides both.

## Volumes and Disk Growth

Box volumes combine image `VOLUME` entries and `Volume=` keys.

- All volumes of a box share one ext4 zvol at `$CRADLE_ZFS/boxes/<name>/data`, sized to `DataSize=` (or `DiskSize=` if unset).
- Each volume uses a systemd-escaped directory name (for example, `var-lib-docker` for `/var/lib/docker`). `cradle-init` bind-mounts volumes from `/dev/vdb`.
- A new volume is copied once from the root disk at that path, or from an existing parent volume on the data disk if nested inside one. A volume added during a reseed is copied from the previous root if present there.
- Volume lists only grow. To remove a volume, delete its path from `kept_volumes` in `/var/lib/cradle/disks/<name>/image.json` and remove its directory from the data disk.
- A volume path must be absolute and must not be `/`. `cradle-init` mounts volumes before it writes the network config, so a volume can be mounted over `/etc`.

Increasing `DiskSize=` grows the root zvol on the next start, and grows the data zvol if `DataSize=` is unset. Neither disk shrinks. For the root disk, the VM grows its own filesystem (`x-systemd.growfs` or `resize2fs /dev/vda`). For the data disk, the host runs an offline `e2fsck -fp` and `resize2fs` on start.

## Export, Import, Clone, and Rename

`cradle export <box> -o <file>` writes a box to a tar file. `cradle import <file>` makes a box from that file again, on the same host or another one. The file holds:

| Entry | What it is |
| --- | --- |
| `manifest.json` | The format (`cradle-box/1`), the box's full name, and the snapshot it was sent from. |
| `box.ini` | The box's settings, as an INI file. |
| `route.json` | Its exposed ports, if it has any. |
| `credentials/<name>` | Its own credentials, unencrypted, only with `cradle export --credentials`. |
| `box/00000000`, ... | Its dataset's own files (`image.json` and the rest) as `zfs send`, in chunks of 4 MiB. `cat box/*` puts the stream back together. |
| `disk/<disk>/00000000`, ... | Each of its disks (`root`, `data`, `prev`) as a full `zfs send`, chunked the same way. |

The box's address and the grants for it do not go in the file. An imported box gets a new address, and its tokens are created again. A running box can be exported: its disks are snapshotted together, as if its power was cut at that moment. Every disk goes in the file in full, including one cloned from an image.

`cradle import` names the box `--name`, or by default the name it was exported under. The name can be in any tenant that exists on the host. The import refuses a name that a box already uses, or that still has credentials. It refuses settings that are not valid on this host, for example one whose `Network=` the tenant doesn't have, before it receives the disks. If the credentials can't be saved, the box is still imported, and the command says so. `--machine-id` and `--host-keys` take `keep` (the default) or `new`. `new` gives the box its own machine ID, or removes its SSH host keys from `/etc/ssh` so that sshd creates new ones on the next boot. If the box's `/etc/hostname` still holds its old name, the import removes it and `/etc/hosts`, and the next start writes both for the new name.

`cradle clone <box> <name>` is an export piped into an import. It defaults to `new` for the machine ID and host keys, and copies credentials only with `--credentials`.

When run from a terminal, `export`, `import` and `clone` ask for any choice their flags leave out. `import` can only ask when it reads the export from a file.

To rename a box, export it, import the file under the new name, and then remove the old box (see [Configuration](configuration.md)). This copies every disk.

## Copying a Disk by Hand

`cradle` starts a box from any dataset at `$CRADLE_ZFS/boxes/<name>` that has a `root` zvol and an `image.json`. This is how a box moves over from another runtime with the same layout, such as `cyac`. `cradle` never does it for you.

This copies the box `web` from `cyac`. The old box stays as it is, but must be stopped:

```sh
old=rpool/cyac/boxes/web
new=rpool/cradle/boxes/web

cyac stop web
zfs snapshot -r $old@copy
zfs create -p ${new%/*}
zfs send $old@copy | zfs receive -u -o mountpoint=/var/lib/cradle/disks/web $new
zfs send $old/root@copy | zfs receive -u -o volmode=dev $new/root
zfs send $old/data@copy | zfs receive -u -o volmode=dev $new/data   # only if it has a data disk
zfs destroy -r $old@copy
zfs destroy -r $new@copy

cradle new web --network dev --start
```

- If `/var/lib/cyac/disks/web` holds a `next.json`, or its `image.json` has `fill_from`, a reseed hasn't finished. Start the box under `cyac` once before you copy it, because the copy leaves out the `new` and `prev` disks.
- Don't pass `--image`. Without it, the box keeps its disk. With it, the box is reseeded if the image has changed since.
- The copy can have another name: change it in `new`, in `mountpoint=` and in `cradle new`.
- Pass the other settings to `cradle new`. `cyac`'s are in `/var/lib/cyac/conf`. A disk smaller than `--disk` (default **50G**) grows on the first start.
- Grants, exposed ports and credentials aren't copied.
- The copy has the machine ID (`machine_id` in `image.json`) and SSH host keys of the original. Change them before you run both on one network.
- Destroy the `@copy` snapshots, as above. While one exists, `cradle` can't reseed the box or destroy its disks.

For a root disk without an `image.json`, such as an ext4 filesystem you made yourself, create the dataset with `zfs create -p -o mountpoint=/var/lib/cradle/disks/<name> $CRADLE_ZFS/boxes/<name>`. Put the zvol in it as `root`, and write `{"init":["/sbin/init"]}` to `image.json` in the mount point.

## Execution Modes

`cradle` selects a mode from `Exec=` or the image `ENTRYPOINT`+`CMD`:

- **init**: Command is named `init` or `systemd`, or the image has no command and contains `/sbin/init`. That binary runs as PID 1.
- **command**: Any other command. `cradle-init` runs as PID 1, reaps orphans, runs the command with configured `Env`, `WorkingDir`, and `USER`, and stops the box when the command exits.
- **pause**: No command and no `/sbin/init`. `cradle-init` stays up as PID 1 for `cradle exec`.

## Virtual Machines

Every box is a Cloud Hypervisor VM. This needs `/dev/kvm`, `cloud-hypervisor`, `/var/lib/cradle/vmlinux` and `cradle-init`. The root disk is `/dev/vda`, and the network link is a TAP device on the network's bridge.

## cradle-init, Shell, Console, and Power Management

- **cradle-init**: Each VM boots a fresh initramfs with the static `cradle-init` binary and box config. `/init` mounts `/dev/vda`, `/dev/vdb` volumes, `/dev`, `/dev/pts`, `/proc`, `/sys`, and `/run`. It copies itself to `/run/cyac/init` and its config to `/run/cyac/config.json`, writes network config, and switches root. It then starts the guest agent on vsock port **52** (one HTTP server with `GET /metrics`, `PUT`/`DELETE /files`, `POST /poweroff`, `POST /dial` upgrading to a raw TCP stream for the proxy, and `GET /exec` upgrading to a WebSocket for PTY exec) and runs the workload.
- **Exec (`cradle exec [--root] <box> [<cmd>...]`)**: Opens a PTY inside the box via the host-only vsock agent. The default command is `/bin/bash -l`. If the image sets `cyac.nullvoid.space/login-user` or `exe.dev/login-user`, `cradle` runs the command as that user via `runuser --pty -l`; `--root` skips this. `TERM` is forwarded.
- **Metrics and memory ballooning**: The daemon asks every running VM's agent every **10 seconds** (`GET /metrics` on vsock port **52**) for its 1/5/15 minute load averages, `MemTotal` and `MemAvailable` from `/proc/meminfo`, and the size and unprivileged free space (df's Avail) of its root disk and, if it has volumes, its data disk. It keeps the last answer, which `cradle ls` shows (1-minute load, % memory available, % root and data disk free). A VM whose agent hasn't answered for **30 seconds**, counted from the start of its run or its last answer, is logged and listed as `unresponsive`: its guest hangs or is too busy to answer. The guest agent sets its own `oom_score_adj` to `-1000` (resetting exec'd children to `0`) so the OOM killer spares it. Cloud Hypervisor VMs boot with `--balloon size=0,deflate_on_oom=on,free_page_reporting=on`: free guest pages are returned to the host automatically, and on each metrics tick the daemon adjusts `desired_balloon` via `vm.resize` — inflating gradually when idle down to `MemoryMin=` (default `min(Memory, max(256M, Memory/4))`) and deflating aggressively when `MemAvailable` drops or if the agent stops answering. The numbers are the guest's own: the daemon rejects only answers that don't add up (more free than total, negative load, over **64 KiB**).
- **Console (`cradle console <box>`)**: Appends serial output to `/var/lib/cradle/logs/<name>.console.log` without rotation. `cradle console` streams the last **16 KiB** and attaches interactively (`Ctrl-]` or `Enter ~ .` detaches). For a stopped box, it prints a notice, shows the last **16 KiB**, and polls every **200ms** until detached.
- **Reboots and stops**: A guest reboot resets the VM in place while Cloud Hypervisor keeps running. A guest ACPI poweroff ends the VM and its unit. Stopping a VM (`cradle stop`) calls `POST /poweroff` on the guest agent (`SIGRTMIN+4` to PID 1) every **500 ms** until the VM ends, because a guest that is still booting can miss it. It also triggers the ACPI power button once, and sends `SIGKILL` after **30 seconds**. In `command` mode, `cradle-init` sends `SIGTERM` to the child and `SIGKILL` after **10 seconds**. `cradle kill` ends Cloud Hypervisor at once with `SIGKILL`, also during a `cradle stop`, so the guest loses what it hasn't written to its disks. Guest kernels boot without `panic=`, so panics halt instead of looping.

## Box Info and Credentials

### Box Info (`/run/cyac/box.json`)

The daemon syncs `/run/cyac/box.json` inside each running box on start, within **5 seconds** of `expose`/`unexpose`, and every minute:

```json
{"name":"dev","tenant":"default","domain":"example.com","internal":"dev.cyac.internal",
 "ports":{"pi":{"port":8787,"host":"pi.dev.example.com","url":"https://pi.dev.example.com/"}}}
```

The file contains no tokens. `ports` is empty until ports are exposed.

On routed networks, every exposed host in `box.json` (and those of other boxes on the same network) is also reachable internally over HTTPS without proxy tokens: `cradle-dns` resolves it to the network's router, where `cradle-internal@<tenant>` terminates TLS with a host-managed internal CA (name-constrained to the endpoint domains) and forwards to the box. The daemon installs that CA into each box's system trust store at boot and syncs it to `/run/cyac/ca.crt`.

### Credentials

Images request credentials via labels named `cyac.nullvoid.space/credential.<name>` (for example, `exeuntu` requests `ssh-authorized-keys` and `tailscale-authkey`). Maximum size per credential is **64 KiB**.

Credentials are stored at `/var/lib/cradle/credentials/<tenant>/tenant/<name>` or `/var/lib/cradle/credentials/<tenant>/box/<box>/<name>` (directories **0700**, files **0600**). Box scope overrides tenant scope.

```sh
cradle credential set --tenant default tailscale-authkey ./ts.key
cradle credential set dev ssh-authorized-keys ~/.ssh/id_ed25519.pub
cradle credential ls dev
cradle credential rm dev ssh-authorized-keys
```

`<file>` defaults to stdin (`-`). The daemon writes requested credentials to `/run/cyac/credentials/<name>` (directory **0700**, files **0600**, root-owned) via the guest agent's HTTP file API. It updates or removes them on the same schedule as `box.json`. Images without matching labels receive nothing.
