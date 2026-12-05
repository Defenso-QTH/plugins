# Design: `ptp` plugin for FreeBSD

Status: reviewed; implemented in Phase 2. Target: FreeBSD 15.1-RELEASE, amd64,
with the kernel fix of section 6 (in6: allow the same address on several
interfaces). Kernels without it are not supported.
Base: `dfr/plugins` branch `freebsd`, tag `freebsd-v0.6` (4ff1b62), packaged
as `net/containernetworking-plugins` 0.6_21.

## 1. Purpose

Give each container attachment a routed point-to-point `epair(4)`: one end in
the host, one end in the container's vnet jail, no `if_bridge(4)` and no L2
segment shared between containers. Container-to-container traffic is routed
by the host. Behaviour follows the upstream Linux `ptp` plugin
(`plugins/main/ptp`) wherever FreeBSD allows it; every difference is listed
in section 12.

## 2. Location and build

- Source: `plugins/freebsd/main/ptp/` (`ptp.go`, `ptp_test.go`,
  `ptp_suite_test.go`), next to `plugins/freebsd/main/bridge/`.
- `build_freebsd.sh` builds every directory under `plugins/freebsd/main/*`,
  and the port installs `bin/*`. Neither file needs a change; the port only
  needs `libexec/cni/ptp` in `pkg-plist`.
- Licence header, `package main`, `skel.PluginMain(cmdAdd, cmdCheck, cmdDel,
  version.All, bv.BuildString("ptp"))`, and logrus `LOGLEVEL` handling are
  copied from the FreeBSD `bridge` plugin.

## 3. Config schema

```json
{
  "cniVersion": "0.4.0",
  "name": "ptpnet",
  "type": "ptp",
  "ipMasq": true,
  "mtu": 1500,
  "ipam": { "type": "host-local", "ranges": [[{ "subnet": "10.89.0.0/24" }]],
            "routes": [{ "dst": "0.0.0.0/0" }] },
  "dns": { "nameservers": ["10.89.0.1"] }
}
```

| Field | Linux `ptp` | FreeBSD `ptp` |
|---|---|---|
| `ipMasq` | iptables/nftables | supported, through the fork's pf `cni-nat` table (section 9) |
| `mtu` | veth MTU | supported, set on both ends of the epair |
| `ipam` | required | required; ADD fails without an IPAM type, as on Linux |
| `dns` | overrides IPAM DNS | same |
| `ipMasqBackend` (newer upstream) | iptables or nftables | **rejected** if set to anything but `""`: pf is the only backend, and accepting the field silently would hide a configuration that does not mean what it says |
| `runtimeConfig.mac`, `args.cni.mac` | not in Linux `ptp` | ignored, as on Linux |
| other unknown keys | ignored | ignored (CNI convention: Podman adds its own keys, such as `capabilities`) |

## 4. Interface naming

- Container side: `CNI_IFNAME` (Podman uses `eth0`, then `eth1`, and so on per
  attachment). The existing helper `ip.SetupEpairWithName` creates the pair,
  moves the `b` side into the jail with `ifconfig <if> vnet <jail>`, and renames it
  inside the jail.
- Host side: `ptp` + the first 12 hex digits of
  `sha256(CNI_CONTAINERID + "\x00" + CNI_IFNAME)`, which is 15 characters,
  the FreeBSD limit (`IFNAMSIZ` 16 including the NUL). Deterministic: DEL
  and CHECK compute the name without needing `prevResult`.
- Ownership: the helper already sets the host side's description to
  `associated with jail: <jail> as nic: <ifname>`. Before touching an
  existing interface of that name, DEL and CHECK compare the description and
  leave a non-matching interface alone. On ADD, if the name already exists,
  ADD fails without modifying it. This happens either when a previous ADD for the
  same container and interface was not deleted, or on a 48-bit hash collision.

## 5. IPv4 addressing

Verified on 15.1 with two vnet jails (section 13):

- **Host side: numbered.** The IPAM gateway (for example `10.89.0.1`) is set
  as a /32 on every host-side epair of the network:
  `ifconfig ptpXXXX inet 10.89.0.1/32 alias`.
  - FreeBSD accepts the same IPv4 /32 on several interfaces.
  - The local route `10.89.0.1 -> lo0` stays while any epair still holds it;
    destroying one epair removes neither the route nor the address on the
    other epairs.
- **Why numbered rather than unnumbered:**
  - The container's ARP request for the gateway gets an answer without proxy
    ARP or static ARP entries.
  - The container can reach its gateway, which DNS (a resolver on the gateway)
    and health checks need.
  - The fork's `portmap` writes `nat on <if> ... -> (<if>)` using the first
    interface of the result, and `(<if>)` needs an IPv4 address on that
    interface.
  - Linux `ptp` does the same.
- **Host route to the container:** `route add -host <ctr-ip> -iface ptpXXXX`.
  Destroying the epair removes this route (verified). DEL still deletes it
  explicitly.
- **Container side:**
  - IPAM address as /32: `ifconfig -j <jail> eth0 inet <ip>/32`.
  - `route -j <jail> add -host <gw> -iface eth0`.
  - `route -j <jail> add -net <subnet> <gw>`: other containers on the same
    network go through the host, as on Linux, even when IPAM has no default
    route.
  - Then every IPAM route via `<gw>`; a route without a gateway uses the
    family's gateway, as the fork's `ipam.ConfigureIface` does.
- **Loopback mask:** before the routes via the gateway, a `127.x` address
  of the jail's `lo0` with an empty mask gets a /8 (`ifconfig lo0 inet
  127.0.0.1/8`). Podman runs `ifconfig -j <jail> lo0 inet 127.0.0.1` before
  the plugin. Over netlink, FreeBSD 15's ifconfig sends a prefix length of 0
  for an address without a mask on loopback, so this gives a /0 (the old
  ioctl path gave a classful /8). Because the container's address is a /32,
  the kernel resolves the gateway of a route through the only interface whose
  network covers it, lo0, and all traffic beyond the gateway is lost. route(8)
  over netlink ignores `-ifp`, so the route cannot name eth0 instead. The
  bridge plugin is not affected: its /24 on eth0 covers the gateway.
- **Forwarding:** `net.inet.ip.forwarding=1`, through the fork's
  `ip.EnableForward`, as `bridge` does. This sysctl is global but is not a
  bridge sysctl.

## 6. IPv6 addressing

IPv6 follows the IPv4 model of section 5, as Linux `ptp` does:

- **Host side:**
  - `ifconfig ptpXXXX inet6 -ifdisabled no_dad -accept_rtadv`.
  - The IPAM gateway as a /128 on every host-side epair of the network.
  - `route -6 add -host <ctr-ip6> -iface ptpXXXX`.
- **Container side:**
  - `ifconfig -j <jail> eth0 inet6 -ifdisabled no_dad -accept_rtadv`.
  - The IPAM address as a /128.
  - `route -6 add -host <gw6> -iface eth0`.
  - `route -6 add -net <subnet6> <gw6>`.
  - The IPAM routes via `<gw6>`.

**Kernel requirement.** On a stock 15.1 kernel, the same global IPv6 address
on a second interface fails with `File exists`. In `in6_notify_ifa()`, the
`EEXIST` from adding a second loopback route for the address is returned to
the caller, which removes the address. IPv4 shares one loopback route between
such addresses (`in_localip_more()`).

The fix ("in6: Allow the same address on several interfaces") does the same
for IPv6:

- the route is added for the first address only;
- it is handed over with `ifa_switch_loopback_route()` when its owner goes
  away.

It is on `Defenso-QTH/freebsd-src`:

- `main`: branch `in6-shared-loopback-route` (6d39cce19bf);
- 15.1: backported to `15.1-build`.

There is no fallback for kernels without it. ADD fails there, with an error
naming the missing kernel support.

**Spec note.** RFC 4291 defines a unicast address as the identifier of one
interface, so one address on several interfaces is by definition anycast.
Linux `ptp` does the same thing on IPv6. Marking the gateway `anycast`
(`IN6_IFF_ANYCAST`) was measured and rejected:

- FreeBSD never uses an anycast address as a source. A ping to the gateway
  is answered from the host's link-local address.
- A UDP service listening on all addresses answers a query sent to the
  gateway from another address, and the client drops the reply. A resolver on
  the gateway would break.

Considered and decided against: a link-local next hop (`fe80::1`, RFC 7404),
with the gateway on `lo0` once.

The gateway is therefore a plain address on every host-side epair, as on
Linux.

**DAD.** Without `no_dad`, the container's address stays `tentative` for
about a second after ADD, and the first packets fail with `Can't assign
requested address` (measured). The host side has the same delay for the
gateway. `no_dad` is safe on both ends: the link has exactly two endpoints,
and IPAM guarantees the addresses are unique.

**Forwarding.** `net.inet6.ip6.forwarding=1`. On a host that configures
itself with SLAAC, forwarding makes the kernel ignore router advertisements
unless `net.inet6.ip6.rfc6204w3=1`. This applies equally to `bridge` and
Linux `ptp`; README item.

## 7. Multiple addresses and attachments

- **One invocation, one epair:** all IPAM addresses (v4, v6, or several of
  each) go on the same epair. The host side carries the gateway of each range,
  as a /32 or /128.
- **Several networks for one container or pod:** each is a separate invocation
  with a different `CNI_IFNAME`. That gives a different host-side name and a
  separate epair.
- **A pod:** Podman gives the pod one network jail. The containers of the pod
  share that jail's single attachment; ptp does nothing special.

## 8. ADD, rollback, DEL, CHECK

**ADD:**

1. Parse and validate the config. Check that `/dev/pf` exists if `ipMasq` is
   set; this is the same check as `bridge`.
2. Look up the jail (`gojail.JailGetByName(CNI_NETNS)`).
3. Run IPAM ADD.
4. Create the epair with the deterministic name and the MTU.
5. Configure the host side, then the container side (sections 5 and 6),
   enable forwarding, and add the `ipMasq` entries.
6. Print the result (section 10).

**Rollback:** if a step fails after the epair exists, destroy the host side,
which destroys the peer and its routes, then delete the host routes, the
`ipMasq` entries and the IPAM allocation. Each step that succeeded registers
its undo in a `defer` guarded by `success`, the pattern `bridge` already uses
for IPAM.

**DEL** must succeed, and leave nothing behind, whether the jail, the
interface or the IPAM lease is still there or not:

- **Host routes:** delete the host routes for the addresses in `prevResult`.
  "Not in table" is not an error.
- **The epair:** destroy the host side if it exists and its description
  matches. Destroying it also destroys the peer wherever it is. After
  `jail -r`, the peer is back in the host vnet under its container name
  (`eth0`), still paired; verified on 15.1.
- **`ipMasq`:** remove the `ipMasq` entries for the addresses in `prevResult`.
  An absent entry is not an error.
- **IPAM:** run IPAM DEL. `host-local` DEL is already idempotent.
- **Ordering:** DEL never enters the jail, so a missing jail is not an error.
- **Without `prevResult`:** DEL still destroys the epair and releases IPAM. It
  cannot remove host routes or `ipMasq` entries it has no addresses for.
  Destroying the epair removes the routes anyway.

**CHECK:** fail with a reason, otherwise succeed.

- `prevResult` is required, and IPAM CHECK must pass.
- The host side exists, its description matches, and it is up with exactly the
  gateways, as /32 or /128.
- In the jail (`ifconfig -j`), `CNI_IFNAME` exists and carries exactly the
  `prevResult` addresses.
- Host routes: `route -n get <ctr-ip>` resolves to the host side.
- Container routes: `route -j <jail> -n get` for each `prevResult` route and
  for the gateway resolves through `CNI_IFNAME`.

The `-j` options of `ifconfig`, `route` and `netstat` exist on 15.1
(verified), so CHECK never attaches to the jail.

## 9. ipMasq

Use the fork's existing pf mechanism, `ip.SetupIPMasq` and
`ip.TeardownIPMasq`. These add each container address to the pf table
`cni-nat`, which the sample `pf.conf` uses in
`nat on $egress from <cni-nat> -> ($egress)`. It involves no bridge
interface, so ptp containers get NAT exactly as bridge ones do, with the
same pf configuration. No new pf anchors or tables.

Existing defects in `pkg/ip/ipmasq_freebsd.go`: `fmt.Errorf` lacks its
`err` argument, and a failed `pfctl` is reported without its output. These
are fixed in a separate commit.

## 10. Result

- The result uses the vendored CNI library v1.0.1 types (`types/100`) and is
  converted to the requested `cniVersion` with `types.PrintResult`.
- Supported versions are `version.All`, like the other FreeBSD plugins;
  Podman 5.8 sends `0.4.0`.
- Interfaces are, in this order:
  1. host side: name and MAC, no sandbox;
  2. container side: `CNI_IFNAME`, MAC, `sandbox` = jail name.
- Every `ips[]` entry has `interface: 1`. Podman (libnetwork `cni/run.go`)
  keeps the interfaces with a sandbox.
- The fork's `portmap` takes `interfaces[0]` as the interface of its
  localhost SNAT rule, so the host side must come first, as in Linux `ptp`.
- The `routes` and `dns` fields are those IPAM returned, with `dns` replaced
  by the config's `dns` when set.

## 11. Helpers and fixes in shared code

- **`pkg/utils`:** add `RunCommandInJailOutput`, which runs a jail command and
  returns its stdout for CHECK. Same fallback as `RunCommandInJail`.
- **`pkg/ip/link_freebsd.go`:** `makeEpair` calls `cleanEpair(ifA.Name)`
  after the lookup of `ifA` failed, so `ifA` is nil there. Fix it to
  `cleanEpair(hostName)`, in a separate commit.
- **No change to `bridge`, `portmap`, `firewall`, Podman or ocijail.** The
  FreeBSD `firewall` plugin is a pass-through, and `portmap`'s
  `rdr pass ... to self` rules involve no interface.

## 12. Differences from Linux `ptp`

| Topic | Linux | FreeBSD | Reason |
|---|---|---|---|
| Host-side name | random `veth…` | `ptp` + 12 hex, from container ID and ifname | deterministic DEL/CHECK; 15-character limit |
| Container v4 prefix | IPAM prefix; the subnet route is replaced | /32 plus a host route to the gateway | FreeBSD has no `SCOPE_LINK` routes; a /32 plus `-iface` gives the same forwarding |
| v6 gateway | IPAM gateway /128 on every host veth | the same | needs the in6 kernel fix (section 6) |
| v6 DAD | waits for DAD to settle | `no_dad` on both ends | avoids a second of failed sends; safe on a two-node link |
| ipMasq | iptables/nftables chain per container | pf table `cni-nat` | the fork's existing mechanism |
| DEL | enters the netns and deletes by name | destroys the host side by computed name | jails cannot be left again after `jail_attach`; the host side reaches the peer anyway |

## 13. Evidence gathered in Phase 0 (15.1-RELEASE-p6, amd64, VM)

- **Shared IPv4 gateway:** the same `10.99.0.1/32` on two epairs is accepted.
  Container to gateway, container to container and host to container pings
  all pass. Destroying one epair keeps `10.99.0.1 -> lo0` and the other
  container's connectivity.
- **Shared global IPv6 address:** refused on the second epair with
  `SIOCAIFADDR: File exists` on a stock kernel. With the in6 fix, the same
  `/128` works on three epairs; removing the route's owner, destroying an
  interface and removing the last address all behave (20/20 checks).
- **DAD:** without `no_dad`, the first packet fails for about a second.
- **`jail -r`:** the container end returns to the host as `eth0`, still
  paired. Destroying the host end removes both ends and the host route.
- **Podman 5.8.10:** uses the CNI backend. It passes `CNI_NETNS` = container
  ID = name of a top-level `vnet persist` jail, and `cniVersion` 0.4.0. On a
  failed ADD it calls DEL twice.
- **Podman with a non-bridge conflist:** it accepts a first plugin of any
  type and logs at info level that inspect will be incomplete
  (`cni_conversion.go`).
- **Baseline `bridge`:** loads `if_bridge` and sets
  `net.link.bridge.pfil_member=1`, which ptp must not do.

## 14. Review decisions

1. **IPv6 gateway address:** resolved by the kernel fix. The gateway is a
   plain (not anycast) address on every host-side epair, as on Linux, chosen
   over the alternatives of section 6. There is no fallback for kernels
   without the fix.
2. **Published ports from the host itself:** they do not work, for IPv4 or
   IPv6, on the host's address or on localhost, with ptp or with the stock
   bridge network (measured in Phase 3). pf redirects the connection when it
   enters lo0. The container's reply enters on the container's interface,
   where the redirection state does not match it, so the host's socket sees
   the container's address and resets. Published ports work from other
   machines and from containers. The integration test reports these checks as
   known pf limitations.
3. **Forwarding:** enabled automatically.
4. **`ipMasqBackend`:** any non-empty value is rejected.
5. **Targets:** 15.1 only, with the kernel fix.
