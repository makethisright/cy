# CyberAcme Runtime

## Introduction and AI Disclaimer

`cy` is an exe-inspired VMM (virtual machine monitor) with some neatly integrated tooling.

It is obviously made with quite heavy AI assistance. I like to think that my  professional 
experience in writing this type of code for more than a decade has informed a lot of the
design decisions and that measured increments of change have minimized the typical artifacts
of LLM-assisted coding, but there obviously is a different framework of "authorship" at work.

The repo moves a lot faster and can outpace *deep* human understanding. This isn't all
too unusual for one person working on a large codebase, but `cy` is not that large and it
could be wholly understood if it was written from scratch.

I'm not happy about this development and the prospect of all future code being written like
this; I like deeply understanding some code instead of having a surface level understanding of
a lot of code. But I'm still making this for my own personal use as a pilot, to hedge my bets
for where the future of my career lies.

## Features that are cool

I make `cy` for myself, and I break formats, APIs and conventions whenever it is convenient
for me. Please do not expect stable footing, at least not yet.

* cloud-hypervisor, runsc (aka gVisor) and runc (the bones of docker) support
* boots most standard containers, but also can boot `systemd` as PID 1, making it more of a
  classic VM
* all data is on a real block device (ZFS zvol) using ext4, not overlayfs/virtiofs.
* the root disk is replaced when the image changes (and `Root=keep` is not set)
* every VOLUME definition from the container is mounted from a secondary data disk and
  seeded once
* network egress via dedicated network namespace, with routes by DNS name to services
  (mostly credential-injecting proxies for now) and exits, either using the upstream
  directly (with private ranges locked down) or via a wireguard config.
* a daemon to put in your VM, facilitating...
  * credential injection into VMs on a tenant and box level
  * spawning a fully-functional terminal inside your box
  * delivering host proxy terminated HTTP traffic into your box
  * metrics
  * all of that over vsock; the NIC is for egress only
* a proxy on the host, plus the ability to peer a different machine to share ingress routing
  from that machine (i.e. a cheap VPS forwards traffic to your Mini PC at home)