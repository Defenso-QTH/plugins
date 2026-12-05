// Copyright 2026 CNI authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/plugins/pkg/ip"
)

// NetConf is the ptp network configuration: the same fields as the Linux
// ptp plugin.
type NetConf struct {
	types.NetConf
	IPMasq bool `json:"ipMasq"`
	MTU    int  `json:"mtu"`

	// IPMasqBackend selects iptables or nftables on Linux. pf is the only
	// backend here, so any value is refused rather than ignored.
	IPMasqBackend *string `json:"ipMasqBackend,omitempty"`
}

// loadNetConf parses the configuration. ADD and CHECK validate it; DEL
// does not, so that a network can always be torn down.
func loadNetConf(bytes []byte, validate bool) (*NetConf, error) {
	n := &NetConf{}
	if err := json.Unmarshal(bytes, n); err != nil {
		return nil, fmt.Errorf("failed to load netconf: %v", err)
	}
	if !validate {
		return n, nil
	}
	if n.IPAM.Type == "" {
		return nil, fmt.Errorf("ptp requires an ipam configuration")
	}
	if n.IPMasqBackend != nil && *n.IPMasqBackend != "" {
		return nil, fmt.Errorf("ipMasqBackend %q is not supported: ipMasq uses pf", *n.IPMasqBackend)
	}
	if n.MTU < 0 {
		return nil, fmt.Errorf("invalid MTU %d", n.MTU)
	}
	return n, nil
}

// hostIfPrefix starts every host-side interface name.
const hostIfPrefix = "ptp"

// hostIfName returns the host-side interface name for one attachment:
// "ptp" and 12 hex digits of a hash of the container ID and the container
// interface name, 15 characters, the most FreeBSD allows.
func hostIfName(containerID, ifName string) string {
	sum := sha256.Sum256([]byte(containerID + "\x00" + ifName))
	return hostIfPrefix + hex.EncodeToString(sum[:])[:12]
}

// ifDescription is the description pkg/ip gives the host side of an epair.
func ifDescription(jail, ifName string) string {
	return fmt.Sprintf("associated with jail: %s as nic: %s", jail, ifName)
}

// ownsInterface tells whether a host-side interface with this description
// belongs to the attachment. Without a jail name (a DEL without netns),
// the container interface name has to match.
func ownsInterface(description, jail, ifName string) bool {
	if jail != "" {
		return description == ifDescription(jail, ifName)
	}
	return strings.HasPrefix(description, "associated with jail: ") &&
		strings.HasSuffix(description, " as nic: "+ifName)
}

// route is a route in the container: through gateway GW, or, without a
// gateway, directly on the container interface.
type route struct {
	Dst net.IPNet
	GW  net.IP
}

// plan is what one attachment configures.
type plan struct {
	// HostAddrs are the gateways, one /32 or /128 each, set on the host
	// side of the epair.
	HostAddrs []net.IPNet
	// HostRoutes are the container addresses, routed to the host side.
	HostRoutes []net.IPNet
	// ContAddrs are the container addresses, one /32 or /128 each.
	ContAddrs []net.IPNet
	// ContRoutes are the container routes, in the order to add them: the
	// route to a gateway comes before the routes through it.
	ContRoutes []route
}

func hostBits(addr net.IP) int {
	if addr.To4() != nil {
		return 32
	}
	return 128
}

func hostNet(addr net.IP) net.IPNet {
	bits := hostBits(addr)
	if bits == 32 {
		addr = addr.To4()
	}
	return net.IPNet{IP: addr, Mask: net.CIDRMask(bits, bits)}
}

func appendNet(list []net.IPNet, n net.IPNet) []net.IPNet {
	for _, e := range list {
		if e.String() == n.String() {
			return list
		}
	}
	return append(list, n)
}

func appendRoute(list []route, r route) []route {
	for _, e := range list {
		if e.Dst.String() == r.Dst.String() {
			return list
		}
	}
	return append(list, r)
}

// computePlan works out the addresses and routes of an attachment from the
// IPAM result. Each address gets a gateway: the one IPAM gave, otherwise the
// first address of its subnet, which is written back into ips.
func computePlan(ips []*current.IPConfig, routes []*types.Route) (*plan, error) {
	p := &plan{}
	var gw4, gw6 net.IP

	for _, ipc := range ips {
		addr := ipc.Address.IP
		if addr == nil {
			return nil, fmt.Errorf("IPAM returned an address without IP: %v", ipc)
		}
		subnet := net.IPNet{IP: addr.Mask(ipc.Address.Mask), Mask: ipc.Address.Mask}
		if ipc.Gateway == nil {
			ipc.Gateway = ip.NextIP(subnet.IP)
		}
		gw := ipc.Gateway
		if (gw.To4() != nil) != (addr.To4() != nil) {
			return nil, fmt.Errorf("gateway %v and address %v are not the same IP version", gw, addr)
		}
		if gw.Equal(addr) {
			return nil, fmt.Errorf("address %v is its own gateway", addr)
		}
		if addr.To4() != nil {
			if gw4 == nil {
				gw4 = gw
			}
		} else if gw6 == nil {
			gw6 = gw
		}

		p.HostAddrs = appendNet(p.HostAddrs, hostNet(gw))
		p.HostRoutes = appendNet(p.HostRoutes, hostNet(addr))
		p.ContAddrs = appendNet(p.ContAddrs, hostNet(addr))
		p.ContRoutes = appendRoute(p.ContRoutes, route{Dst: hostNet(gw)})
		if ones, bits := subnet.Mask.Size(); ones < bits {
			p.ContRoutes = appendRoute(p.ContRoutes, route{Dst: subnet, GW: gw})
		}
	}

	for _, r := range routes {
		v4 := r.Dst.IP.To4() != nil
		gw := r.GW
		if gw == nil {
			if v4 {
				gw = gw4
			} else {
				gw = gw6
			}
		}
		if gw == nil {
			return nil, fmt.Errorf("no gateway for route to %v", r.Dst.String())
		}
		if (gw.To4() != nil) != v4 {
			return nil, fmt.Errorf("route to %v through %v mixes IP versions", r.Dst.String(), gw)
		}
		p.ContRoutes = appendRoute(p.ContRoutes, route{Dst: r.Dst, GW: gw})
	}

	return p, nil
}

// ifconfigInfo is what CHECK reads from ifconfig(8).
type ifconfigInfo struct {
	Description string
	Up          bool
	// Addrs are the addresses, link-local ones excepted, each as
	// address/prefix.
	Addrs []net.IPNet
}

// parseIfconfig reads the output of "ifconfig <interface>".
func parseIfconfig(out string) (*ifconfigInfo, error) {
	info := &ifconfigInfo{}
	sc := bufio.NewScanner(strings.NewReader(out))
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			first = false
			if i := strings.Index(line, "flags="); i >= 0 {
				if j := strings.Index(line[i:], "<"); j >= 0 {
					info.Up = strings.Contains(","+line[i+j+1:], ",UP,") ||
						strings.Contains(","+line[i+j+1:], ",UP>")
				}
			}
			continue
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "description:":
			info.Description = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "description:"))
		case "inet":
			if len(f) < 4 || f[2] != "netmask" {
				continue
			}
			addr := net.ParseIP(f[1]).To4()
			m, err := strconv.ParseUint(strings.TrimPrefix(f[3], "0x"), 16, 32)
			if addr == nil || err != nil {
				return nil, fmt.Errorf("cannot parse ifconfig line %q", line)
			}
			mask := net.IPv4Mask(byte(m>>24), byte(m>>16), byte(m>>8), byte(m))
			info.Addrs = append(info.Addrs, net.IPNet{IP: addr, Mask: mask})
		case "inet6":
			if len(f) < 4 || f[2] != "prefixlen" {
				continue
			}
			a := f[1]
			if i := strings.Index(a, "%"); i >= 0 {
				a = a[:i]
			}
			addr := net.ParseIP(a)
			plen, err := strconv.Atoi(f[3])
			if addr == nil || err != nil {
				return nil, fmt.Errorf("cannot parse ifconfig line %q", line)
			}
			if addr.IsLinkLocalUnicast() {
				continue
			}
			info.Addrs = append(info.Addrs, net.IPNet{IP: addr, Mask: net.CIDRMask(plen, 128)})
		}
	}
	return info, sc.Err()
}

// routeInfo is what CHECK reads from "route -n get".
type routeInfo struct {
	Interface string
	Gateway   net.IP
}

// parseRouteGet reads the output of "route -n get <destination>".
func parseRouteGet(out string) *routeInfo {
	info := &routeInfo{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 {
			continue
		}
		switch f[0] {
		case "interface:":
			info.Interface = f[1]
		case "gateway:":
			g := f[1]
			if i := strings.Index(g, "%"); i >= 0 {
				g = g[:i]
			}
			info.Gateway = net.ParseIP(g)
		}
	}
	return info
}

// routeTarget is the destination to give "route get" for a route.
func routeTarget(dst net.IPNet) string {
	if ones, _ := dst.Mask.Size(); ones == 0 {
		return "default"
	}
	return dst.IP.String()
}

// sameNets tells whether two lists hold the same networks, in any order.
func sameNets(a, b []net.IPNet) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, n := range a {
		seen[n.String()]++
	}
	for _, n := range b {
		seen[n.String()]--
	}
	for _, v := range seen {
		if v != 0 {
			return false
		}
	}
	return true
}

// hasIPv4GatewayRoute reports whether a container route of the plan goes
// through an IPv4 gateway.
func hasIPv4GatewayRoute(p *plan) bool {
	for _, r := range p.ContRoutes {
		if r.GW != nil && r.GW.To4() != nil {
			return true
		}
	}
	return false
}

// loopbackMaskFixes returns, for each IPv4 loopback address with an empty
// mask, the same address with the loopback network's /8 mask.
func loopbackMaskFixes(addrs []net.IPNet) []net.IPNet {
	var fixes []net.IPNet
	for _, a := range addrs {
		ip := a.IP.To4()
		if ip == nil || !ip.IsLoopback() {
			continue
		}
		if ones, bits := a.Mask.Size(); bits != 32 || ones != 0 {
			continue
		}
		fixes = append(fixes, net.IPNet{IP: ip, Mask: net.CIDRMask(8, 32)})
	}
	return fixes
}
