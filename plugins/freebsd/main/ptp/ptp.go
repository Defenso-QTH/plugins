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

// The ptp plugin gives a container a routed point-to-point epair(4): one end
// in the host, one in the container's vnet jail, and no bridge. Each
// container address is a /32 or /128 routed to the host end; the host end
// carries the gateway addresses, shared by every epair of the network.
// IPv6 needs a kernel that allows the same address on several interfaces.
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/gizahNL/gojail"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/cni/pkg/version"
	"github.com/containernetworking/plugins/pkg/ip"
	"github.com/containernetworking/plugins/pkg/ipam"
	"github.com/containernetworking/plugins/pkg/utils"
	"github.com/sirupsen/logrus"

	bv "github.com/containernetworking/plugins/pkg/utils/buildversion"
)

// run runs a host command and returns an error that carries its output.
func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err,
			strings.TrimSpace(string(out)))
	}
	return nil
}

func family(addr net.IP) string {
	if addr.To4() != nil {
		return "inet"
	}
	return "inet6"
}

func routeFamily(addr net.IP) string {
	if addr.To4() != nil {
		return "-4"
	}
	return "-6"
}

func hasIPv6(p *plan) bool {
	for _, a := range p.ContAddrs {
		if a.IP.To4() == nil {
			return true
		}
	}
	return false
}

// configureHost sets up the host end: up, the gateways, and a route to each
// container address.
func configureHost(hostName string, p *plan) error {
	if hasIPv6(p) {
		if err := run("ifconfig", hostName, "inet6", "-ifdisabled", "no_dad", "-accept_rtadv"); err != nil {
			return err
		}
	}
	if err := run("ifconfig", hostName, "up"); err != nil {
		return err
	}
	for _, a := range p.HostAddrs {
		if err := run("ifconfig", hostName, family(a.IP), a.String(), "alias"); err != nil {
			if a.IP.To4() == nil && strings.Contains(err.Error(), "File exists") {
				return fmt.Errorf("%v: this kernel does not allow the same IPv6 address on several interfaces, which ptp needs for IPv6", err)
			}
			return err
		}
	}
	for _, r := range p.HostRoutes {
		if err := run("route", "-n", routeFamily(r.IP), "add", "-host", r.IP.String(), "-iface", hostName); err != nil {
			return err
		}
	}
	return nil
}

// configureContainer sets up the container end in the jail: the addresses,
// then the routes in order.
func configureContainer(jail gojail.Jail, ifName string, p *plan) error {
	if hasIPv6(p) {
		if err := utils.RunCommandInJail(jail, "ifconfig", ifName, "inet6", "-ifdisabled", "no_dad", "-accept_rtadv"); err != nil {
			return err
		}
	}
	for _, a := range p.ContAddrs {
		if err := utils.RunCommandInJail(jail, "ifconfig", ifName, family(a.IP), a.String(), "alias"); err != nil {
			return fmt.Errorf("failed to add address %v: %v", a.String(), err)
		}
	}
	if err := utils.RunCommandInJail(jail, "ifconfig", ifName, "up"); err != nil {
		return fmt.Errorf("failed to set %q up: %v", ifName, err)
	}
	if hasIPv4GatewayRoute(p) {
		if err := fixLoopbackMask(jail); err != nil {
			return err
		}
	}
	for _, r := range p.ContRoutes {
		var err error
		if r.GW == nil {
			err = utils.RunCommandInJail(jail, "route", "-n", routeFamily(r.Dst.IP), "add", "-host", r.Dst.IP.String(), "-iface", ifName)
		} else {
			err = utils.RunCommandInJail(jail, "route", "-n", routeFamily(r.Dst.IP), "add", "-net", r.Dst.String(), r.GW.String())
		}
		if err != nil {
			return fmt.Errorf("failed to add route to %v: %v", r.Dst.String(), err)
		}
	}
	return nil
}

// fixLoopbackMask gives a /8 to an IPv4 loopback address of lo0 that has no
// mask in the jail. Podman configures lo0 with "ifconfig lo0 inet 127.0.0.1",
// which makes a /0 on FreeBSD 15: a route via the gateway would then go out
// lo0, the only interface whose network covers the gateway.
func fixLoopbackMask(jail gojail.Jail) error {
	out, err := utils.RunCommandInJailOutput(jail, "ifconfig", "lo0", "inet")
	if err != nil {
		return fmt.Errorf("failed to read the addresses of lo0: %v", err)
	}
	info, err := parseIfconfig(string(out))
	if err != nil {
		return err
	}
	for _, a := range loopbackMaskFixes(info.Addrs) {
		if err := utils.RunCommandInJail(jail, "ifconfig", "lo0", "inet", a.String()); err != nil {
			return fmt.Errorf("failed to set the mask of %v on lo0: %v", a.IP, err)
		}
	}
	return nil
}

func dnsConfSet(dnsConf types.DNS) bool {
	return dnsConf.Nameservers != nil ||
		dnsConf.Search != nil ||
		dnsConf.Options != nil ||
		dnsConf.Domain != ""
}

func cmdAdd(args *skel.CmdArgs) error {
	success := false

	conf, err := loadNetConf(args.StdinData, true)
	if err != nil {
		return err
	}
	if conf.IPMasq {
		if _, err := os.Stat("/dev/pf"); err != nil && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("the pf kernel module must be loaded to support ipMasq networks")
		}
	}

	jail, err := gojail.JailGetByName(args.Netns)
	if err != nil {
		return fmt.Errorf("failed to find jail %s: %v", args.Netns, err)
	}

	hostName := hostIfName(args.ContainerID, args.IfName)
	if _, err := net.InterfaceByName(hostName); err == nil {
		return fmt.Errorf("interface %s already exists", hostName)
	}

	r, err := ipam.ExecAdd(conf.IPAM.Type, args.StdinData)
	if err != nil {
		return err
	}
	defer func() {
		if !success {
			if err := ipam.ExecDel(conf.IPAM.Type, args.StdinData); err != nil {
				logrus.Warnf("ptp: releasing addresses after a failed ADD: %v", err)
			}
		}
	}()

	result, err := current.NewResultFromResult(r)
	if err != nil {
		return err
	}
	if len(result.IPs) == 0 {
		return errors.New("IPAM plugin returned missing IP config")
	}

	p, err := computePlan(result.IPs, result.Routes)
	if err != nil {
		return err
	}

	if err := ip.EnableForward(result.IPs); err != nil {
		return fmt.Errorf("could not enable IP forwarding: %v", err)
	}

	hostIf, contIf, err := ip.SetupEpairWithName(args.IfName, hostName, conf.MTU, "", jail)
	if err != nil {
		return err
	}
	// Destroying the host end destroys the container end and the routes
	// through either.
	defer func() {
		if !success {
			if err := run("ifconfig", hostName, "destroy"); err != nil {
				logrus.Warnf("ptp: destroying %s after a failed ADD: %v", hostName, err)
			}
		}
	}()

	if err := configureHost(hostName, p); err != nil {
		return err
	}
	if err := configureContainer(jail, args.IfName, p); err != nil {
		return err
	}

	if conf.IPMasq {
		for i, ipc := range result.IPs {
			if err := ip.SetupIPMasq(&ipc.Address); err != nil {
				for _, done := range result.IPs[:i] {
					_ = ip.TeardownIPMasq(&done.Address)
				}
				return err
			}
		}
	}

	result.Interfaces = []*current.Interface{
		{Name: hostName, Mac: hostIf.HardwareAddr.String()},
		{Name: args.IfName, Mac: contIf.HardwareAddr.String(), Sandbox: jail.Name()},
	}
	for _, ipc := range result.IPs {
		ipc.Interface = current.Int(1)
	}
	if dnsConfSet(conf.DNS) {
		result.DNS = conf.DNS
	}

	success = true
	return types.PrintResult(result, conf.CNIVersion)
}

// hostIfInfo returns what ifconfig shows of a host interface, or nil if it
// does not exist.
func hostIfInfo(name string) (*ifconfigInfo, error) {
	if _, err := net.InterfaceByName(name); err != nil {
		return nil, nil
	}
	out, err := exec.Command("ifconfig", name).Output()
	if err != nil {
		return nil, fmt.Errorf("ifconfig %s: %v", name, err)
	}
	return parseIfconfig(string(out))
}

func prevResult(conf *NetConf) (*current.Result, error) {
	if conf.RawPrevResult == nil {
		return nil, nil
	}
	if err := version.ParsePrevResult(&conf.NetConf); err != nil {
		return nil, err
	}
	return current.NewResultFromResult(conf.PrevResult)
}

func cmdDel(args *skel.CmdArgs) error {
	conf, err := loadNetConf(args.StdinData, false)
	if err != nil {
		return err
	}
	result, err := prevResult(conf)
	if err != nil {
		return err
	}

	// Only an interface that is still ours is torn down, together with
	// the host routes and pf entries of its addresses: after the addresses
	// were released, they may belong to another container.
	hostName := hostIfName(args.ContainerID, args.IfName)
	info, err := hostIfInfo(hostName)
	if err != nil {
		return err
	}
	if info != nil && ownsInterface(info.Description, args.Netns, args.IfName) {
		if result != nil {
			for _, ipc := range result.IPs {
				dst := ipc.Address.IP.String()
				out, err := exec.Command("route", "-n", routeFamily(ipc.Address.IP), "get", "-host", dst).Output()
				if err == nil && parseRouteGet(string(out)).Interface == hostName {
					if err := run("route", "-n", routeFamily(ipc.Address.IP), "delete", "-host", dst); err != nil {
						logrus.Warnf("ptp: %v", err)
					}
				}
				if conf.IPMasq {
					if err := ip.TeardownIPMasq(&ipc.Address); err != nil {
						logrus.Warnf("ptp: %v", err)
					}
				}
			}
		}
		if err := run("ifconfig", hostName, "destroy"); err != nil {
			if _, lookupErr := net.InterfaceByName(hostName); lookupErr == nil {
				return err
			}
		}
	} else if info != nil {
		logrus.Warnf("ptp: %s exists but belongs to another attachment (%q); leaving it", hostName, info.Description)
	}

	if conf.IPAM.Type != "" {
		return ipam.ExecDel(conf.IPAM.Type, args.StdinData)
	}
	return nil
}

func cmdCheck(args *skel.CmdArgs) error {
	conf, err := loadNetConf(args.StdinData, true)
	if err != nil {
		return err
	}
	if err := ipam.ExecCheck(conf.IPAM.Type, args.StdinData); err != nil {
		return err
	}
	result, err := prevResult(conf)
	if err != nil {
		return err
	}
	if result == nil {
		return fmt.Errorf("required prevResult missing")
	}

	hostName := hostIfName(args.ContainerID, args.IfName)
	var sandbox string
	found := false
	for _, intf := range result.Interfaces {
		if intf.Name == args.IfName && intf.Sandbox != "" {
			sandbox = intf.Sandbox
			found = true
		}
	}
	if !found {
		return fmt.Errorf("prevResult has no interface %s in a sandbox", args.IfName)
	}
	if sandbox != args.Netns {
		return fmt.Errorf("sandbox in prevResult %s doesn't match configured netns: %s", sandbox, args.Netns)
	}

	ips := make([]*current.IPConfig, 0, len(result.IPs))
	for _, ipc := range result.IPs {
		c := *ipc
		ips = append(ips, &c)
	}
	p, err := computePlan(ips, result.Routes)
	if err != nil {
		return err
	}

	// Host end.
	info, err := hostIfInfo(hostName)
	if err != nil {
		return err
	}
	if info == nil {
		return fmt.Errorf("host interface %s not found", hostName)
	}
	if !ownsInterface(info.Description, args.Netns, args.IfName) {
		return fmt.Errorf("host interface %s belongs to another attachment (%q)", hostName, info.Description)
	}
	if !info.Up {
		return fmt.Errorf("host interface %s is down", hostName)
	}
	if !sameNets(info.Addrs, p.HostAddrs) {
		return fmt.Errorf("host interface %s has addresses %v, expected %v", hostName, info.Addrs, p.HostAddrs)
	}
	for _, r := range p.HostRoutes {
		out, err := exec.Command("route", "-n", routeFamily(r.IP), "get", "-host", r.IP.String()).Output()
		if err != nil || parseRouteGet(string(out)).Interface != hostName {
			return fmt.Errorf("no host route to %v through %s", r.IP, hostName)
		}
	}

	// Container end.
	jail, err := gojail.JailGetByName(args.Netns)
	if err != nil {
		return fmt.Errorf("failed to find jail %s: %v", args.Netns, err)
	}
	out, err := utils.RunCommandInJailOutput(jail, "ifconfig", args.IfName)
	if err != nil {
		return fmt.Errorf("container interface %s not found: %v", args.IfName, err)
	}
	cinfo, err := parseIfconfig(string(out))
	if err != nil {
		return err
	}
	if !cinfo.Up {
		return fmt.Errorf("container interface %s is down", args.IfName)
	}
	if !sameNets(cinfo.Addrs, p.ContAddrs) {
		return fmt.Errorf("container interface %s has addresses %v, expected %v", args.IfName, cinfo.Addrs, p.ContAddrs)
	}
	for _, r := range p.ContRoutes {
		out, err := utils.RunCommandInJailOutput(jail, "route", "-n", routeFamily(r.Dst.IP), "get", routeTarget(r.Dst))
		if err != nil {
			return fmt.Errorf("no container route to %v: %v", r.Dst.String(), err)
		}
		got := parseRouteGet(string(out))
		if got.Interface != args.IfName || (r.GW != nil && !got.Gateway.Equal(r.GW)) {
			return fmt.Errorf("container route to %v goes through %v on %s, expected %v on %s",
				r.Dst.String(), got.Gateway, got.Interface, r.GW, args.IfName)
		}
	}
	return nil
}

func main() {
	if level := os.Getenv("LOGLEVEL"); level != "" {
		if ll, err := strconv.Atoi(level); err == nil {
			logrus.SetLevel(logrus.Level(ll))
		}
	}
	skel.PluginMain(cmdAdd, cmdCheck, cmdDel, version.All, bv.BuildString("ptp"))
}
