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
	"fmt"
	"net"

	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
)

func mustCIDR(s string) net.IPNet {
	ip, n, err := net.ParseCIDR(s)
	Expect(err).NotTo(HaveOccurred())
	n.IP = ip
	if v4 := ip.To4(); v4 != nil {
		n.IP = v4
	}
	return *n
}

func ipConfig(addr, gw string) *current.IPConfig {
	c := &current.IPConfig{Address: mustCIDR(addr)}
	if gw != "" {
		c.Gateway = net.ParseIP(gw)
	}
	return c
}

func netStrings(list []net.IPNet) []string {
	var s []string
	for _, n := range list {
		s = append(s, n.String())
	}
	return s
}

func routeStrings(list []route) []string {
	var s []string
	for _, r := range list {
		if r.GW == nil {
			s = append(s, r.Dst.String()+" iface")
		} else {
			s = append(s, r.Dst.String()+" via "+r.GW.String())
		}
	}
	return s
}

func defaultRoute(dst string) *types.Route {
	_, n, err := net.ParseCIDR(dst)
	Expect(err).NotTo(HaveOccurred())
	return &types.Route{Dst: *n}
}

var _ = Describe("loadNetConf", func() {
	It("accepts the Linux ptp fields", func() {
		conf, err := loadNetConf([]byte(`{"cniVersion":"0.4.0","name":"n","type":"ptp","ipMasq":true,"mtu":1400,"ipam":{"type":"host-local"}}`), true)
		Expect(err).NotTo(HaveOccurred())
		Expect(conf.IPMasq).To(BeTrue())
		Expect(conf.MTU).To(Equal(1400))
	})
	It("requires ipam", func() {
		_, err := loadNetConf([]byte(`{"name":"n","type":"ptp"}`), true)
		Expect(err).To(MatchError(ContainSubstring("ipam")))
	})
	It("refuses an ipMasqBackend", func() {
		_, err := loadNetConf([]byte(`{"name":"n","type":"ptp","ipMasqBackend":"nftables","ipam":{"type":"host-local"}}`), true)
		Expect(err).To(MatchError(ContainSubstring("ipMasqBackend")))
	})
	It("accepts an empty ipMasqBackend", func() {
		_, err := loadNetConf([]byte(`{"name":"n","type":"ptp","ipMasqBackend":"","ipam":{"type":"host-local"}}`), true)
		Expect(err).NotTo(HaveOccurred())
	})
	It("refuses a negative MTU", func() {
		_, err := loadNetConf([]byte(`{"name":"n","type":"ptp","mtu":-1,"ipam":{"type":"host-local"}}`), true)
		Expect(err).To(HaveOccurred())
	})
	It("ignores unknown keys", func() {
		_, err := loadNetConf([]byte(`{"name":"n","type":"ptp","capabilities":{"ips":true},"ipam":{"type":"host-local"}}`), true)
		Expect(err).NotTo(HaveOccurred())
	})
	It("does not validate for DEL", func() {
		_, err := loadNetConf([]byte(`{"name":"n","type":"ptp","ipMasqBackend":"nftables"}`), false)
		Expect(err).NotTo(HaveOccurred())
	})
	It("refuses invalid JSON", func() {
		_, err := loadNetConf([]byte(`{`), false)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("hostIfName", func() {
	const id = "195e3770e19ff8acff10a1f8e64ad8bcf763f3b013985a63764391e2282508a5"

	It("fits IFNAMSIZ", func() {
		Expect(hostIfName(id, "eth0")).To(HaveLen(15))
		Expect(hostIfName(id, "eth0")).To(HavePrefix("ptp"))
	})
	It("is deterministic", func() {
		Expect(hostIfName(id, "eth0")).To(Equal(hostIfName(id, "eth0")))
	})
	It("differs per container interface and per container", func() {
		Expect(hostIfName(id, "eth0")).NotTo(Equal(hostIfName(id, "eth1")))
		Expect(hostIfName(id, "eth0")).NotTo(Equal(hostIfName(id[:63]+"6", "eth0")))
	})
	It("does not collide across many attachments", func() {
		seen := map[string]bool{}
		for i := 0; i < 50000; i++ {
			for _, ifn := range []string{"eth0", "eth1"} {
				n := hostIfName(fmt.Sprintf("%064x", i), ifn)
				Expect(seen[n]).To(BeFalse())
				seen[n] = true
			}
		}
	})
})

var _ = Describe("ownsInterface", func() {
	desc := ifDescription("abc", "eth0")
	It("matches its own description", func() {
		Expect(ownsInterface(desc, "abc", "eth0")).To(BeTrue())
	})
	It("refuses another jail or interface", func() {
		Expect(ownsInterface(desc, "abd", "eth0")).To(BeFalse())
		Expect(ownsInterface(desc, "abc", "eth1")).To(BeFalse())
		Expect(ownsInterface("", "abc", "eth0")).To(BeFalse())
	})
	It("matches by interface name without a jail", func() {
		Expect(ownsInterface(desc, "", "eth0")).To(BeTrue())
		Expect(ownsInterface(desc, "", "eth1")).To(BeFalse())
		Expect(ownsInterface("something else as nic: eth0", "", "eth0")).To(BeFalse())
	})
})

var _ = Describe("computePlan", func() {
	It("routes an IPv4 container through its gateway", func() {
		p, err := computePlan([]*current.IPConfig{ipConfig("10.88.0.5/16", "10.88.0.1")},
			[]*types.Route{defaultRoute("0.0.0.0/0")})
		Expect(err).NotTo(HaveOccurred())
		Expect(netStrings(p.HostAddrs)).To(Equal([]string{"10.88.0.1/32"}))
		Expect(netStrings(p.HostRoutes)).To(Equal([]string{"10.88.0.5/32"}))
		Expect(netStrings(p.ContAddrs)).To(Equal([]string{"10.88.0.5/32"}))
		Expect(routeStrings(p.ContRoutes)).To(Equal([]string{
			"10.88.0.1/32 iface",
			"10.88.0.0/16 via 10.88.0.1",
			"0.0.0.0/0 via 10.88.0.1",
		}))
	})
	It("routes an IPv6 container the same way", func() {
		p, err := computePlan([]*current.IPConfig{ipConfig("fd00:89::5/64", "fd00:89::1")},
			[]*types.Route{defaultRoute("::/0")})
		Expect(err).NotTo(HaveOccurred())
		Expect(netStrings(p.HostAddrs)).To(Equal([]string{"fd00:89::1/128"}))
		Expect(netStrings(p.ContAddrs)).To(Equal([]string{"fd00:89::5/128"}))
		Expect(routeStrings(p.ContRoutes)).To(Equal([]string{
			"fd00:89::1/128 iface",
			"fd00:89::/64 via fd00:89::1",
			"::/0 via fd00:89::1",
		}))
	})
	It("gives each family its own gateway", func() {
		p, err := computePlan([]*current.IPConfig{
			ipConfig("10.88.0.5/16", "10.88.0.1"),
			ipConfig("fd00:89::5/64", "fd00:89::1"),
		}, []*types.Route{defaultRoute("::/0"), defaultRoute("0.0.0.0/0")})
		Expect(err).NotTo(HaveOccurred())
		Expect(netStrings(p.HostAddrs)).To(Equal([]string{"10.88.0.1/32", "fd00:89::1/128"}))
		Expect(routeStrings(p.ContRoutes)).To(Equal([]string{
			"10.88.0.1/32 iface",
			"10.88.0.0/16 via 10.88.0.1",
			"fd00:89::1/128 iface",
			"fd00:89::/64 via fd00:89::1",
			"::/0 via fd00:89::1",
			"0.0.0.0/0 via 10.88.0.1",
		}))
	})
	It("computes and reports a missing gateway", func() {
		ipc := ipConfig("10.89.0.7/24", "")
		p, err := computePlan([]*current.IPConfig{ipc}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(ipc.Gateway.String()).To(Equal("10.89.0.1"))
		Expect(netStrings(p.HostAddrs)).To(Equal([]string{"10.89.0.1/32"}))
	})
	It("keeps a route's own gateway", func() {
		r := defaultRoute("192.168.0.0/16")
		r.GW = net.ParseIP("10.88.0.254")
		p, err := computePlan([]*current.IPConfig{ipConfig("10.88.0.5/16", "10.88.0.1")}, []*types.Route{r})
		Expect(err).NotTo(HaveOccurred())
		Expect(routeStrings(p.ContRoutes)).To(ContainElement("192.168.0.0/16 via 10.88.0.254"))
	})
	It("shares one gateway between addresses of a subnet", func() {
		p, err := computePlan([]*current.IPConfig{
			ipConfig("10.88.0.5/16", "10.88.0.1"),
			ipConfig("10.88.0.6/16", "10.88.0.1"),
		}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(netStrings(p.HostAddrs)).To(Equal([]string{"10.88.0.1/32"}))
		Expect(netStrings(p.ContAddrs)).To(Equal([]string{"10.88.0.5/32", "10.88.0.6/32"}))
		Expect(p.ContRoutes).To(HaveLen(2))
	})
	It("does not repeat a route IPAM also gives", func() {
		p, err := computePlan([]*current.IPConfig{ipConfig("10.88.0.5/16", "10.88.0.1")},
			[]*types.Route{defaultRoute("10.88.0.0/16")})
		Expect(err).NotTo(HaveOccurred())
		Expect(p.ContRoutes).To(HaveLen(2))
	})
	It("adds no subnet route for a host address", func() {
		p, err := computePlan([]*current.IPConfig{ipConfig("10.88.0.5/32", "10.88.0.1")}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(routeStrings(p.ContRoutes)).To(Equal([]string{"10.88.0.1/32 iface"}))
	})
	It("refuses a route without a gateway of its family", func() {
		_, err := computePlan([]*current.IPConfig{ipConfig("10.88.0.5/16", "10.88.0.1")},
			[]*types.Route{defaultRoute("::/0")})
		Expect(err).To(MatchError(ContainSubstring("no gateway")))
	})
	It("refuses an address that is its own gateway", func() {
		_, err := computePlan([]*current.IPConfig{ipConfig("10.88.0.1/16", "10.88.0.1")}, nil)
		Expect(err).To(MatchError(ContainSubstring("own gateway")))
	})
	It("refuses a gateway of the other family", func() {
		_, err := computePlan([]*current.IPConfig{ipConfig("10.88.0.5/16", "fd00::1")}, nil)
		Expect(err).To(HaveOccurred())
	})
})

const hostIfconfig = `ptp0123456789ab: flags=1008843<UP,BROADCAST,RUNNING,SIMPLEX,MULTICAST,LOWER_UP> metric 0 mtu 1500
	description: associated with jail: abc as nic: eth0
	options=60001b<RXCSUM,TXCSUM,VLAN_MTU,VLAN_HWTAGGING,RXCSUM_IPV6,TXCSUM_IPV6>
	ether 58:9c:fc:10:b8:71
	inet 10.88.0.1 netmask 0xffffffff broadcast 10.88.0.1
	inet6 fe80::5a9c:fcff:fe10:b871%ptp0123456789ab prefixlen 64 scopeid 0x4
	inet6 fd00:89::1 prefixlen 128
	groups: epair
	media: Ethernet 10Gbase-T (10Gbase-T <full-duplex>)
	status: active
	nd6 options=29<PERFORMNUD,IFDISABLED,NO_DAD>
`

const downIfconfig = `eth0: flags=1008802<BROADCAST,SIMPLEX,MULTICAST,LOWER_UP> metric 0 mtu 1500
	inet 10.88.0.5 netmask 0xffff0000 broadcast 10.88.255.255
	inet6 fd00:89::5 prefixlen 128 tentative
`

var _ = Describe("parseIfconfig", func() {
	It("reads description, state and addresses", func() {
		info, err := parseIfconfig(hostIfconfig)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Description).To(Equal("associated with jail: abc as nic: eth0"))
		Expect(info.Up).To(BeTrue())
		Expect(netStrings(info.Addrs)).To(Equal([]string{"10.88.0.1/32", "fd00:89::1/128"}))
	})
	It("sees a down interface and its prefixes", func() {
		info, err := parseIfconfig(downIfconfig)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Up).To(BeFalse())
		Expect(netStrings(info.Addrs)).To(Equal([]string{"10.88.0.5/16", "fd00:89::5/128"}))
	})
})

var _ = Describe("parseRouteGet", func() {
	It("reads the interface and gateway", func() {
		info := parseRouteGet(`   route to: default
destination: default
       mask: default
    gateway: 10.88.0.1
        fib: 0
  interface: eth0
      flags: <UP,GATEWAY,DONE,STATIC>
`)
		Expect(info.Interface).To(Equal("eth0"))
		Expect(info.Gateway.String()).To(Equal("10.88.0.1"))
	})
	It("reads a direct route", func() {
		info := parseRouteGet(`   route to: 10.88.0.5
destination: 10.88.0.5
        fib: 0
  interface: ptp0123456789ab
      flags: <UP,HOST,DONE,STATIC>
`)
		Expect(info.Interface).To(Equal("ptp0123456789ab"))
		Expect(info.Gateway).To(BeNil())
	})
})

var _ = Describe("helpers", func() {
	It("names the default route for route get", func() {
		Expect(routeTarget(mustCIDR("0.0.0.0/0"))).To(Equal("default"))
		Expect(routeTarget(mustCIDR("10.88.0.0/16"))).To(Equal("10.88.0.0"))
	})
	It("compares address sets in any order", func() {
		a := []net.IPNet{mustCIDR("10.0.0.1/32"), mustCIDR("fd00::1/128")}
		b := []net.IPNet{mustCIDR("fd00::1/128"), mustCIDR("10.0.0.1/32")}
		Expect(sameNets(a, b)).To(BeTrue())
		Expect(sameNets(a, a[:1])).To(BeFalse())
	})
})

var _ = Describe("loopbackMaskFixes", func() {
	const lo0 = `lo0: flags=1008049<UP,LOOPBACK,RUNNING,MULTICAST,LOWER_UP> metric 0 mtu 16384
	options=680003<RXCSUM,TXCSUM,LINKSTATE,RXCSUM_IPV6,TXCSUM_IPV6>
	inet 127.0.0.1 netmask 0x0
	inet 127.0.0.2 netmask 0xff000000
	inet 10.0.0.1 netmask 0x0
`
	It("gives a /8 to loopback addresses without a mask only", func() {
		info, err := parseIfconfig(lo0)
		Expect(err).NotTo(HaveOccurred())
		Expect(netStrings(loopbackMaskFixes(info.Addrs))).To(Equal([]string{"127.0.0.1/8"}))
	})
	It("finds nothing to fix on a configured lo0", func() {
		info, err := parseIfconfig("lo0: flags=8049<UP,LOOPBACK,RUNNING,MULTICAST> metric 0 mtu 16384\n\tinet 127.0.0.1 netmask 0xff000000\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(loopbackMaskFixes(info.Addrs)).To(BeEmpty())
	})
	It("runs only for plans with IPv4 gateway routes", func() {
		p := &plan{ContRoutes: []route{{Dst: mustCIDR("0.0.0.0/0"), GW: net.ParseIP("10.88.0.1")}}}
		Expect(hasIPv4GatewayRoute(p)).To(BeTrue())
		p = &plan{ContRoutes: []route{
			{Dst: mustCIDR("10.88.0.1/32")},
			{Dst: mustCIDR("::/0"), GW: net.ParseIP("fd00::1")},
		}}
		Expect(hasIPv4GatewayRoute(p)).To(BeFalse())
	})
})
