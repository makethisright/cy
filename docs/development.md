# Development

Every PR runs gofmt, `go vet`, `go test` and staticcheck. There is no VM
test; Cloud Hypervisor is tried on real hosts.

## Versions

Versions follow [PrideVer](https://pridever.org), PROUD.DEFAULT.SHAME:
PROUD for a release you're proud of, DEFAULT for an okay one, SHAME for
fixing things too embarrassing to admit. `VERSION` at the root holds
the number. The Nix package reads it and sets it in the binary with
`-X main.version` (`cyac version`, and the daemon logs it); a plain
`go build` says `dev`.

To release, run `scripts/release.sh proud|default|shame` (or give the
number). It bumps `VERSION` and regenerates `CHANGELOG.md`
from the pull requests merged since the last `v*` tag. Merge that as a
pull request titled "Release v<x.y.z>", then tag the merge commit
`v<x.y.z>`.

## What has been tested

`go test` covers the pure stages by comparing their output with golden
files (`internal/units/testdata`, `internal/render/testdata`) and checks
every rendered nft script with `nft -c`.

On a real NixOS host with KVM, before disks moved to zvols: seeding a box
from the conf files, and its network coming up. Disks on zvols haven't
run on a real ZFS host yet.

Earlier, before the conf files, in a sandbox without KVM:

- booting systemd under runc, and command and pause mode, including an
  image `USER` (`nginxinc/nginx-unprivileged`)
- every proxy auth path, header and cookie stripping, 404 for unknown hosts
  and 502 for stopped boxes
- clean systemd halt on stop, and persistence across stop/start
- cyac-init's initramfs under qemu (TCG) with the flake's guest kernel: a
  busybox disk in all three modes, and a NixOS disk booting to its login
  prompt and shutting down cleanly
- the exec agent's protocol, over a pipe

Not tested yet:

- **Services, WireGuard gateways, and services under gVisor** on a real
  host.
- **Exec over vsock and stop through the agent** since the move to Cloud
  Hypervisor.
- **Growing a disk**, online under runc or in a VM.
- **exeuntu itself.** Check that its `/etc/fstab` root entry matches a
  bare ext4 filesystem on `/dev/vda`.
- **Real ACME issuance**, and a non-root `cyac` group member using the
  socket.
