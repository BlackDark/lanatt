# Using lanatt

One binary, two roles.

## Daemon (root)

```sh
lanatt daemon -config /etc/lanatt/config.json
```

```json
{
  "socket": "/run/lanatt/lanatt.sock",
  "state": "/run/lanatt/claims.json",
  "uids": [1000],
  "allowRoot": false,
  "networks": [
    {"name": "lab", "parent": "eno1", "prefix": "192.168.10.0/24", "gateway": "192.168.10.1", "driver": "macvlan",
     "ranges": ["192.168.10.200-192.168.10.219"], "prefix6": "fd00:10::/64", "gateway6": "fd00:10::1"}
  ]
}
```

- The file is one JSON object. Keys are case-sensitive and unknown keys are refused; trailing data after the object is refused.
- `socket` and `state` default to the values above. `state` is on tmpfs: attachments do not survive a reboot, so claims must not either.
- `uids` is the allowlist. `0` is refused there. An empty list fails at load unless `allowRoot` is set.
- `allowRoot` (default `false`) accepts UID 0 callers, the hooks of rootful containers. A root caller may join any pid's netns except the host's; every other check applies. See ADR-0009.
- `driver` is `macvlan` (bridge mode, each attachment has its own MAC) or `ipvlan` (L2 mode, no MAC: attachments share the parent's). See ADR-0011. A parent carries one driver: macvlan and ipvlan networks cannot share a `parent`. A caller-chosen MAC must be unique among attachments on the parent NIC each was made on, whatever the network; a join that reuses one is refused. Two parent NICs on one switch are not checked against each other.
- Two networks on one `parent` cannot have overlapping `prefix`; a config that does is refused at load.
- `ranges` (optional) limits which addresses callers may claim: `"a-b"` (inclusive) or CIDR entries. Each must hold only host addresses of `prefix`, exclude the gateway, and not overlap another. Without it, any host address in `prefix` except the gateway is allowed.
- `gateway` must be a host address in `prefix`. lanatt does not create the host shim.
- `noSLAAC` (optional, default `false`) on an IPv4-only network stops the attachment from taking SLAAC addresses and routes from the LAN. The daemon sets `accept_ra=0` and `autoconf=0` before the link comes up; link-local stays. Needs a writable `/proc/sys` in a container, as `prefix6` does. Refused with `prefix6`. See ADR-0012.
- `prefix6` (optional) turns on IPv6 for the network. It must be a `/48` to `/64` inside `fd00::/8` (ULA). A global prefix needs `allowGlobal6: true`. Two networks on one `parent` cannot have overlapping `prefix6`. `gateway6` (optional) must be a host address in `prefix6`. Without `prefix6`, `gateway6`, `allowGlobal6: true` and `allowSLAAC: true` are refused. See ADR-0012.
- `allowSLAAC: true` (optional) lets a `prefix6` attachment accept router advertisements (RA) and use SLAAC alongside its static `address6`. Enable it on a LAN whose router you trust to supply global prefixes and routing. Router advertisements arrive asynchronously. Choose a static `address6` distinct from any address the interface generates from an advertised prefix. IPvlan siblings share a MAC, so they need distinct interface identifiers to use SLAAC on the same LAN.
- By default, attachments on a network with `prefix6` use static `address6` with RA disabled. A join that omits `address6` gets no static address. Each still has an automatic IPv6 link-local address (`fe80::`), which lanatt does not manage. Attachments on IPv4-only networks are not touched, so SLAAC from a dual-stack LAN still reaches them, unless the network sets `noSLAAC`.
- On start, and before each attach, a claim is dropped unless its owner still holds it: the same boot, the owner pid still alive with the same start time, and the owner still in the claim's netns. Claims saved before owners were recorded are dropped on the first start. Each dropped claim is logged with its short id, address and reason.
- Each device is marked with the alias `lanatt:<token>`. A device whose removal could not be verified keeps a `pending` record in the state file until a later start, stop, or attach that conflicts with it removes it. A record from an earlier boot is retired without a removal attempt. A record is never dropped on owner exit alone. See ADR-0007.
- The caller must be the real host UID of the target pid. Stop drops only the caller's own claims for that container id.

The daemon calls `/usr/sbin/ip` and `/usr/bin/nsenter`.

## Hook (caller UID)

Register as OCI hooks:

- `createRuntime`: `lanatt hook create [-socket /run/lanatt/lanatt.sock]`
- `poststop`: `lanatt hook stop [-socket /run/lanatt/lanatt.sock]`

The hook reads the OCI state on stdin and the annotation `io.lanatt.attachments` from the bundle's `config.json`. No annotation: exit 0, the daemon is not contacted. A refusal exits 1, so the engine does not start the workload.

```json
[
  {"network": "lab", "address": "192.168.10.200", "mac": "02:42:c0:a8:0a:c8", "address6": "fd00:10::200"},
  {"network": "iot", "address": "10.20.0.50", "mac": "02:42:0a:14:00:32", "interface": "iot", "default": true}
]
```

- `interface` defaults to `lan0`, `lan1`, … in list order.
- `address6` (optional, needs `prefix6`) adds a static IPv6 address in `prefix6`. Clash rules are the same as for `address`. A hook that sends `address6` needs a daemon from the release that added it: an older daemon refuses the unknown field.
- `default: true` replaces the netns default route with one via the network gateway, in each family the attachment serves. The replaced route keeps its metric. A v6 replace needs `gateway6` and `address6`. If the join fails after a default changed, the daemon attempts to restore the previous default and reports any restore error. Without it, a default route is added only when the netns has none, per family. In static-only mode a v6 default needs `gateway6` and `address6`. With `allowSLAAC: true`, the attachment learns its IPv6 default from RA even when `gateway6` is configured. An explicit `default: true` with both `gateway6` and `address6` installs the configured IPv6 default and disables RA default learning on that attachment while keeping SLAAC.
- A duplicate IPv6 address on the LAN is detected by DAD. The join is refused and its device is removed.
- IPv6 limits: static-only ULA attachments have LAN reachability and keep the parent MTU. With `allowSLAAC`, global connectivity depends on LAN router advertisements and upstream routing. lanatt does not configure a DNS resolver or run a DHCPv6 client.
- A failed attach rolls back its new joins. Each device whose removal cannot be verified keeps a `pending` record. The daemon retries on startup, matching stop, or a conflicting attach. A conflicting attach is refused while cleanup is pending.
- If the daemon cannot save state after verifying removal, it refuses further attaches until a save succeeds.
- A stop removes the container's devices. The daemon keeps each claimed netns open for this, because the netns can outlive its workload, for example while orphaned TCP sockets retransmit after a SIGKILL. The device would hold its MAC and address on the parent until then.
- A device the stop could not remove, for example one claimed before the daemon restarted while its owner was gone, lives until the kernel frees its netns. A new join with its MAC then waits up to the 20 s attach budget. If the MAC is still in use, the start fails with `MAC <mac> is still in use on <parent>`, and the engine's restart policy retries.
- The same join again is success. A different address, address6 or MAC for the same network and netns is refused. So is an address or address6 another netns holds on that network, and a MAC another attachment holds on the parent that attachment was made on, even if its network has been edited or removed since. A claim saved before parents were recorded has no known parent, so it blocks its MAC on every parent.

## Debugging claims

`lanatt claims` lists the stored claims and whether each is still held by a live workload. It is read-only and needs root, since the state file is root-owned.

```sh
lanatt claims [-config /etc/lanatt/config.json] [-json]
```

```text
ID            UID   NETWORK  ADDRESS    MAC                IFACE  NETNS       BOOT      OWNER         REASON
a6eabd1adc12  1001  lan      10.0.1.51  02:42:0a:00:01:33  lan0   4026532504  this      4711/traefik  -
b7fbce2bed23  1001  lan      10.0.1.52  02:42:0a:00:01:34  lan0   4026532505  previous  none          other boot
```

- `BOOT` is `this` for the current boot, `previous` for an earlier one, `unknown` for a legacy claim with no boot id.
- `OWNER` is `pid/comm` of the owner while it is alive, a bare pid if its name cannot be read, or `none` when the claim is dead.
- `REASON` is why a claim is dead: `other boot`, `owner gone`, `owner pid reused`, `netns changed`, or `no owner recorded`. `-` when alive.
- `-json` prints an array of claim objects with every claim field (`id`, `uid`, `netns`, `network`, `parent`, `address`, `address6`, `mac`, `interface`, `boot_id`, `owner_pid`, `owner_start`, and `token`, the device's alias token, when set), plus `alive`, `reason` (empty when alive) and `owner_comm`. The table's short id and labels are not used. An empty state prints `[]`.

## Recovering pending cleanup

Inspect the configured state file as root. Its `pending` entries include the boot ID, namespace inode, network, interface, parent, addresses, MAC, temporary host name and token. Use `ip -d link show` on the host and in the recorded namespace, if you can still reach it, to look for the `lanatt:<token>` alias. If you can verify the marked device and remove it, retry the original operation or restart the daemon so it can verify absence and clear the record.

If the daemon cannot reach the namespace or finds an unmarked temporary link, the reservation stays in place. An exited owner or a search that finds no namespace reference is insufficient evidence to release it. If you independently verify that the original device is gone, stop the daemon, back up the state file, remove only that token's entry from `pending`, preserve the file's ownership and permissions, then restart the daemon. If you cannot verify removal, leave the record in place. A reboot destroys the devices and retires any earlier-boot records that remain on disk.

## Container image

The image runs the daemon. Linux `amd64` and `arm64`, published to GHCR when a release-please release PR is merged. It needs the host netns, the host pid namespace, root, and three capabilities:

```sh
podman run -d --name lanatt --network host --pid host \
  --cap-drop=ALL --cap-add=NET_ADMIN,SYS_ADMIN,SYS_PTRACE \
  --security-opt apparmor=unconfined --security-opt no-new-privileges --read-only \
  -v /etc/lanatt:/etc/lanatt:ro -v /run/lanatt:/run/lanatt \
  ghcr.io/blackdark/lanatt:<version>
```

- Networks with `prefix6` or `noSLAAC` write sysctls under `/proc/sys`, which is read-only in a container by default. Add `--security-opt unmask=/proc/sys` to the run command when you use either. Other IPv4-only deployments do not need it.
- `NET_ADMIN` creates the macvlan or ipvlan and configures it. `SYS_ADMIN` enters the workload netns (`setns`). `SYS_PTRACE` opens another user's `/proc/<pid>/ns/net`. Dropping any one of them breaks the join; this was checked one by one.
- AppArmor: Podman's `containers-default` profile denies reading another process's `/proc/<pid>/ns/net` even with `SYS_PTRACE`, so the container runs unconfined. Docker applies its own `docker-default` profile; running the daemon under Docker with these flags is untested.
- The root filesystem can be read-only: the daemon writes only to the `/run/lanatt` mount, which holds the socket and the state file.

For a native daemon systemd unit, use `RuntimeDirectory=lanatt` and `RuntimeDirectoryPreserve=yes` instead of a mount. For Quadlet, keep `Volume=/run/lanatt:/run/lanatt` so host hooks can reach the socket. Order `lanatt.service` with `Before=user@<uid>.service` so it stops after the user manager's containers. Otherwise `hook stop` finds no daemon and its claim survives.

Set `"socket": "/run/lanatt/lanatt.sock"` in the config so the socket appears on the host through the `/run/lanatt` mount.

## Engines

The hook runs on the host. Each release attaches `lanatt-linux-amd64`, `lanatt-linux-arm64` and `SHA256SUMS`; install the binary as `/usr/local/bin/lanatt` (see [`examples/`](../examples/README.md)). The binary is the same as the one in the image.

- **Podman** finds hooks through `hooks_dir`. Its built-in default is only `/usr/share/containers/oci/hooks.d`, which belongs to packages. lanatt's hooks go in `/etc/containers/oci/hooks.d`, which a `containers.conf.d` drop-in adds. Rootful and rootless Podman both read it. A rootful container's hook runs as UID 0: it needs `"allowRoot": true`, and without it an annotated rootful container fails to start.
- **Docker** has no hook directory. `lanatt-runc`, a symlink to `lanatt`, is registered as a Docker runtime. On `create` it adds the lanatt hooks to an annotated bundle, then runs `runc`. Unannotated bundles pass through unchanged.
  - **Target runtime:** the wrapper runs the name after `lanatt-`, looked up on `PATH`, so `lanatt-crun` runs `crun`. Register one symlink per target. `LANATT_RUNTIME`, a bare name or an absolute path, overrides the symlink name for callers that can set the environment; Docker cannot.

Ready-to-install files for Podman, Quadlet, Docker and Compose are in [`examples/`](../examples/README.md).

The host cannot reach its own macvlan attachments. Test from another LAN host. ipvlan attachments were tested only between each other on a dummy parent; the host cannot reach them either (ADR-0011).

## Performance

An attachment is a kernel macvlan or ipvlan, so its traffic takes the kernel's normal path, like the host's own NIC. No user-space forwarder sits in between, unlike Podman's rootless networks:

| Path | Datapath |
|---|---|
| lanatt attachment | Kernel macvlan or ipvlan |
| `--network host`, systemd socket activation | Kernel, the host's own sockets |
| `pasta` (rootless default since Podman 5.0) | User space, no NAT |
| `slirp4netns` (legacy, planned for removal in Podman 6) | User space with NAT, the slowest |

The Podman-side ordering comes from the references below. lanatt's own throughput has not been benchmarked.

- **Fastest:** run the workload with `--network none`, so the attachment is its only network and every packet, inbound and outbound, stays in the kernel. The examples do this.
- **Keeping an engine network** (`pasta` or a custom network) next to the attachment: the IPv4 default route stays on the engine network unless the join sets `"default": true`. In static-only mode, an IPv6 default is added when the join has `address6`, the network has `gateway6`, and the netns has no IPv6 default. With `"default": true`, the configured gateway replaces the existing default. With `allowSLAAC: true`, an RA-learned IPv6 default can coexist with the engine route. Route selection follows the kernel’s routing rules unless the join requests a configured override.
- Port publishing (`-p`, `PublishPort=`) does not apply to the attachment: services listen on the attachment's address directly.
- The link inherits the parent NIC's MTU. With RA enabled, the router can advertise a different IPv6 MTU.

## References

Rootless Podman networking, for workloads that combine lanatt with Podman's own networks:

- [eriksjolund/podman-networking-docs](https://github.com/eriksjolund/podman-networking-docs): methods compared by performance, source address preservation and binding, with Quadlet examples. Covers socket activation and pasta options such as `--map-gw` and `-T`.
- [Podman pasta vs slirp4netns](https://sanj.dev/post/podman-pasta-vs-slirp4netns-networking/): why pasta avoids slirp4netns's user-space NAT, how to check the active backend, and common pasta pitfalls (a `127.0.0.53` DNS loop with systemd-resolved, broken IPv6 paths, VPN interface choice).
- [How to use pasta networking with Podman](https://oneuptime.com/blog/post/2026-03-17-use-pasta-networking-podman/view): installing `passt`, passing pasta options, port forwarding and IPv6.

## Acceptance

`test/accept.sh` drives the daemon through the hook against a dummy parent and `10.254.1.0/28`. Run as root on a test VM with Python 3 for the isolated RA fixture (`VM=<host>`).

```sh
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/lanatt ./cmd/lanatt
scp /tmp/lanatt test/accept.sh test/send-ra.py root@$VM:/tmp/
ssh root@$VM bash /tmp/accept.sh /tmp/lanatt
```

Engines end to end. This uses the real LAN, so use only the addresses you have been given (`10.0.1.64`–`69`). It installs `examples/` on the VM, starts the daemon as a rootful Quadlet, and starts nginx as a rootless user with `podman run` on `.64`, a Quadlet on `.65`, Docker Compose on `.66`, and Docker with `lanatt-crun` on `.69`. With `allowRoot`, it also starts rootful Podman on `.67` and rootful Docker on `.68`. It needs `podman`, `docker.io`, `docker-compose`, `rootlesskit`, `slirp4netns`, `uidmap` and `dbus-user-session`.

```sh
docker buildx build --platform linux/amd64 -o type=docker,dest=/tmp/lanatt.tar -t localhost/lanatt:dev .
scp /tmp/lanatt.tar test/engines-e2e.sh root@$VM:/tmp/ && scp -r examples root@$VM:/tmp/lanatt-ex
ssh root@$VM bash /tmp/engines-e2e.sh up /tmp/lanatt.tar /tmp/lanatt-ex
for a in 64 65 66; do curl -s http://10.0.1.$a/ | grep title; done
ssh root@$VM bash /tmp/engines-e2e.sh down
```
