# Services: secrets boxes never see

A cyservice is a confined container with an address in every network that
attaches it (`<name>.cyac.internal`) and its own way out through a
gateway. Its `Secret=` lines become `LoadCredential=` on its unit and show up
read-only in `/run/secrets`, so a secret stays in a file on the host and
never reaches the nix store or a box.

`cmd/cyac-inject` is the first such service: a reverse proxy that adds one
header, read from a secret file, to every request it forwards. Boxes call it
over plain HTTP; it calls the upstream over HTTPS with the key. For
NanoGPT's API, with the key in `/var/lib/secrets/nanogpt` and the NixOS
module (which links the image to `/var/lib/cyac/images/cyac-inject.tar`;
elsewhere, `nix build .#cyac-inject-image`):

```ini
# /var/lib/cyac/conf/nanogpt.cyservice
[Service]
Image=/var/lib/cyac/images/cyac-inject.tar
Exec=/bin/cyac-inject -listen :80 -upstream https://nano-gpt.com/api/v1 -value-file /run/secrets/key -prefix "Bearer "
Memory=64M
Gateway=out
Port=80
Secret=key:/var/lib/secrets/nanogpt
```

Add `Attach=service:nanogpt` to the box's `.cynetwork`, run `systemctl
daemon-reload` and `systemctl restart cyservice@nanogpt` (a service makes
its network legs when it starts, so a running one needs a restart to join a
new network). The first start seeds the service's disk, so give it a few
seconds before calling it from the box:

```sh
curl http://nanogpt.cyac.internal/chat/completions -d @req.json
```

The proxy forwards any path under the upstream URL, replaces any value the
box sent for the header, and passes on no `X-Forwarded-*` headers. It reads
the secret once at start, so restart `cyservice@nanogpt` after changing it.
A service's disk reseeds like a box's when its `Image=` changes.
`cyac reseed` covers only boxes, so to pick up a rebuilt image under the
same tag, stop the service, `zfs destroy $CYAC_ZFS/services/nanogpt` and
remove `$CYAC_DIR/services/disks/nanogpt.json`.

`Image=` takes a registry reference or an absolute path to an uncompressed
`docker save` tarball.
