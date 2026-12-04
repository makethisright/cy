# Disks, images and runtimes

**A box is a disk, not a container.** On a box's first start, cyac
resolves its image to the image ID (the digest of that platform's config).
The first time it sees an ID, it unpacks the image onto an ext4 filesystem
on a sparse ZFS zvol (`$CYAC_ZFS/images/<id>`), with an empty machine-id,
and snapshots it. The box's disk (`$CYAC_ZFS/boxes/<name>`) is a ZFS clone
of that snapshot, grown to its `DiskSize=`, so boxes from one image share
its blocks; only a box asking for a smaller disk than the image's gets a
copy unpacked of its own. Each image records when a box was last seeded
from it (`$CYAC_DIR/images/<id>.json`), for pruning later; a clone pins its
image's snapshot, so ZFS won't destroy an image while a box cloned from it
exists. The host keeps each box's machine ID next to its disk and writes
it to `/etc/machine-id` on every start, so a reseed keeps it (a disk from
before that keeps the one it has). The box's first start writes its hostname and an `/etc/hosts` that
resolves it, where missing. It saves the
image's defaults (command, `Env`, `WorkingDir`, `USER`, login user) next to
the disk, so later starts don't need the registry. Every start also writes
a systemd-networkd config for `eth0` with the box's address, gateway and
DNS, and an `/etc/resolv.conf` that points at the network's resolver. From
then on the disk *is* the box. apt installs, files in `/root`, and
everything else survive stops, starts and host reboots.

**Changing `Image=` reseeds the disk.** On the next start, a box whose
`Image=` names another image than its disk came from gets a new disk,
cloned from the new image, with only its SSH host keys carried over; everything else on the old disk is gone from the box,
except its volumes (below). The
new disk is made as `<name>.new` and swapped in by `zfs rename`, so the
old one is untouched until then and stays as `<name>.prev` (and its
defaults as `disks/<name>.prev.json`) until the next reseed. Dropping
`Image=`, or leaving it as it is, keeps the disk. A tag that moved in its
registry is the same `Image=`, so starts never need the registry;
`cyac reseed <name>` follows it, reseeding if the tag now resolves to
another image (`--force`: always), and restarts the box if it runs. To
never reseed, set `Root=keep` on the box, or label the image
`cyac.nullvoid.space/root=keep`; `Root=replace` overrides the label, and
`cyac reseed` overrides both. Services reseed the same way.

**Volumes outlive reseeds.** A box's volumes are its image's `VOLUME`s
plus its `Volume=`s. They live on a second zvol, `$CYAC_ZFS/boxes/<name>.data`
(an ext4 of `DataSize=`, made when the box first has a volume, and grown
by the host while the box is stopped when `DataSize=` rises), as one
directory each, named like systemd names a path's mount unit
(`/var/lib/docker` is `var-lib-docker`), bind-mounted at its path: by
cyac-init from `/dev/vdb` in a VM, by the host under runc. All volumes
share the one disk and its size, and a full disk is an ordinary "no space
left" in the box. A new volume is filled once from what the root disk has
at its path, as Docker fills a new volume from its image (copied: the
root's copy stays, hidden under the mount, until the next reseed). A
volume that is new with a reseed (an image that adds a
`VOLUME`) is filled from the old root where it has the path,
so data the box kept there moves over instead of being replaced. A volume inside a kept
one starts with what that one has at its path. The
list only grows: a volume the image or the file stops naming stays
mounted where it was, so dropping a `VOLUME` line never loses data. To
drop one, remove it from `kept_volumes` in `$CYAC_DIR/disks/<name>.json`
and its directory from the data disk. A volume can be any absolute path
but `/`; one over `/etc` hides the network config cyac writes there on
every start, which is the box's own problem. Services have no volumes.

Raising `DiskSize=` grows the
zvol on the next start (it never shrinks); a VM grows its own filesystem
(exeuntu's `x-systemd.growfs`, or `resize2fs /dev/vda`), and under runc the
host runs an online `resize2fs`.

**What runs in it** is the image's `ENTRYPOINT`+`CMD`, or `Exec=`. cyac
picks one of three modes:

- **init**: the command is named `init` or `systemd` (exeuntu's is
  `/usr/local/bin/init`, which starts systemd; a NixOS disk's `/sbin/init`
  is its stage 2), or the image has no command but has `/sbin/init`. It
  becomes PID 1, and the box behaves like a VM.
- **command**: any other command, such as nginx. cyac-init is PID 1, like a
  container runtime plus tini: it reaps orphans and runs the command with
  the image's `Env`, `WorkingDir` and `USER` (or the file's), sending its
  output to the console. When the command exits, the box stops.
- **pause**: no command and no `/sbin/init`. cyac-init is PID 1 and runs
  nothing, like Kubernetes' pause container, so the box stays up for
  `cyac shell`.

The same disk boots under one of these runtimes. A box uses its
`Runtime=`, else `CYAC_RUNTIME`, else `cloud-hypervisor`. A box never
falls back to runc on its own: on a host without KVM it fails to start
until its file says `Runtime=runc`, or the whole machine opts in with
`services.cyac.defaultRuntime = "runc"` (which sets `CYAC_RUNTIME`).

| | `cloud-hypervisor` (VM) | `runc` (container) |
|---|---|---|
| When | the default; needs `/dev/kvm`, `cloud-hypervisor` on PATH and `$CYAC_DIR/vmlinux` | only with `Runtime=runc` |
| Root | disk as `/dev/vda`, mounted by cyac-init from an initramfs | zvol mounted on the host |
| Link | a tap on the network's bridge | a veth into the box's own netns |
| Isolation | a VM boundary | **none worth the name: trusted boxes only** |

The runc runtime gives a box `CAP_SYS_ADMIN`, `CAP_NET_ADMIN` and a
writable cgroup subtree, because systemd needs them. Treat it as "my own
code on my own machine", not as a sandbox.

A third runtime, `runsc`, runs the same bundle under gVisor. A box gets
it only with `Runtime=runsc`, since systemd doesn't run under gVisor.
Services run under it by default and under runc only with `Runtime=runc`;
like boxes, they never fall back on their own. `CYAC_RUNTIME` (and
`services.cyac.defaultRuntime`) only sets the default for boxes.
