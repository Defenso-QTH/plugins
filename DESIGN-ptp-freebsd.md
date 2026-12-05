# Design: `ptp` plugin for FreeBSD

Status: draft for review (Phase 1). Target: FreeBSD 15.1-RELEASE, amd64.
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
- **Forwarding:** `net.inet.ip.forwarding=1`, through the fork's
  `ip.EnableForward`, as `bridge` does. This sysctl is global but is not a
  bridge sysctl.

## 6. IPv6 addressing

Linux `ptp`'s model cannot carry over: on 15.1, the same global IPv6 address
on a second interface fails with `SIOCAIFADDR: File exists` (verified). The
model below was verified with two vnet jails (container to container, host to
container, container to host):

- **Host side:**
  - `ifconfig ptpXXXX inet6 -ifdisabled no_dad -accept_rtadv up`.
  - A fixed link-local next hop, `fe80::1%ptpXXXX/64`. Link-local addresses
    are scoped to their interface, so every epair can carry `fe80::1`.
  - `route add -6 -host <ctr-ip6> -iface ptpXXXX`.
- **Container side:**
  - `ifconfig -j <jail> eth0 inet6 -ifdisabled no_dad -accept_rtadv up`.
  - IPAM address as /128.
  - `route -6 add -net <subnet6> fe80::1%eth0`.
  - The IPAM routes via `fe80::1%eth0`.
- **DAD:** without `no_dad`, the container's address stays `tentative` for
  about a second after ADD, and the first packets fail with `Can't assign
  requested address` (verified). `no_dad` is safe on both ends:
  - the link has exactly two endpoints;
  - IPAM guarantees the global addresses are unique;
  - `fe80::1` cannot equal the container's EUI-64 link-local, which has the
    universal/local bit set.
- **The IPAM IPv6 gateway address** (for example `fd00:89::1`) is reported in
  the result, as IPAM returned it, but is not configured on the host, so the
  container cannot reach it as an address. See open question 1.
- **Forwarding:** `net.inet6.ip6.forwarding=1`. On a host that configures
  itself with SLAAC, forwarding makes the kernel ignore router advertisements
  unless `net.inet6.ip6.rfc6204w3=1`. This applies equally to `bridge` and
  Linux `ptp`; README item.

## 7. Multiple addresses and attachments

- **One invocation, one epair:** all IPAM addresses (v4, v6, or several of
  each) go on the same epair. The host side carries the IPv4 gateway of each
  v4 range and `fe80::1`.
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
- The host side exists, its description matches, and it is up with the IPv4
  gateway(s) /32 and/or `fe80::1`.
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
| v6 next hop | IPAM gateway /128 on every host veth | `fe80::1` on every host epair | the same global v6 address is refused on a second interface |
| v6 DAD | waits for DAD to settle | `no_dad` on both ends | avoids a second of failed sends; safe on a two-node link |
| ipMasq | iptables/nftables chain per container | pf table `cni-nat` | the fork's existing mechanism |
| DEL | enters the netns and deletes by name | destroys the host side by computed name | jails cannot be left again after `jail_attach`; the host side reaches the peer anyway |

## 13. Evidence gathered in Phase 0 (15.1-RELEASE-p6, amd64, VM)

- **Shared IPv4 gateway:** the same `10.99.0.1/32` on two epairs is accepted.
  Container to gateway, container to container and host to container pings
  all pass. Destroying one epair keeps `10.99.0.1 -> lo0` and the other
  container's connectivity.
- **Shared global IPv6 address:** refused on the second epair with
  `SIOCAIFADDR: File exists`.
- **IPv6 link-local next hop:** with `fe80::1` on each epair, all three paths
  pass. Without `no_dad`, the first packet fails for about a second.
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

## 14. Open questions for review

1. **IPv6 gateway address:** the IPAM v6 gateway is not configured anywhere,
   so the container cannot reach it as an address. Choose one:
   - leave it as is and document it (proposed);
   - put it on `lo0` while at least one ptp epair of the network exists, with
     reference counting in DEL;
   - set the result's IPv6 gateway to `fe80::1`.
2. **`portmap` localhost SNAT for IPv6:** the rule uses `(<host-if>)`, and
   for IPv6 the host side has only link-local addresses. Whether pf resolves
   this to a usable source is to be measured in Phase 3; if not, the fix
   belongs in ptp, not in `portmap`.
3. **Forwarding:** enabled automatically, as `bridge` and Linux do (proposed),
   or left to the administrator, with ADD failing when it is off.
4. **Targets:** the plan now targets 15.1 only. The `-j` options CHECK relies
   on exist since 13.3/14.0, so 14.x would probably work but is not tested.
