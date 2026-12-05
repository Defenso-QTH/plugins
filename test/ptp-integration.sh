#!/bin/sh
# Copyright 2026 CNI authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Integration test of the FreeBSD ptp plugin with Podman, pf, firewall and
# portmap.
#
# Run as root on a disposable FreeBSD 15.1 machine or VM with the in6 fix
# (the same IPv6 address on several interfaces), Podman, catatonit and the
# plugins installed in /usr/local/libexec/cni. The script loads its own pf
# ruleset, enables pf and net.pf.filter_local, and creates jails, epairs
# and containers; it puts back pf and net.pf.filter_local at the end.
#
# Environment:
#   PTP_IT_DISPOSABLE=yes   required: confirms the machine is disposable
#   PTP_IT_ARTIFACTS=dir    where to store logs and snapshots
#   PTP_IT_CYCLES=100       podman run/rm cycles of the leak test
#   PTP_IT_EGRESS=if        egress interface for NAT (default: the
#                           interface of the default route)
#   PTP_IT_REMOTE_WAIT=s    also wait up to s seconds for a check of the
#                           published port from a real other machine: the
#                           script prints REMOTE-CHECK <address> <port>
#                           and waits for <artifacts>/remote-result to
#                           contain "ok" or "fail"
#
# Connections from another machine are also tested without one: a vnet jail
# on its own epair, a separate LAN with the host as its router, connects to
# the host's address on that LAN.

set -u

PATH=/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin
CNI_DIR=/usr/local/libexec/cni
NET_DIR=/usr/local/etc/cni/net.d
LEASE_DIR=/var/lib/cni/networks
ART=${PTP_IT_ARTIFACTS:-/var/tmp/ptp-it-$(date +%Y%m%d-%H%M%S)}
CYCLES=${PTP_IT_CYCLES:-100}
REMOTE_WAIT=${PTP_IT_REMOTE_WAIT:-0}
ROOTFS=$ART/rootfs
ROOTS=$ART/roots
NETS="ptpit4 ptpit6 ptpit46"

npass=0
nfail=0
nskip=0
nxfail=0

log() { echo "$*" | tee -a "$ART/summary.log"; }
ok() { npass=$((npass + 1)); log "ok   - $*"; }
bad() { nfail=$((nfail + 1)); log "FAIL - $*"; }
skip() { nskip=$((nskip + 1)); log "skip - $*"; }
# A failure that is not the plugin's: the same happens with the bridge plugin.
xfail() { nxfail=$((nxfail + 1)); log "xfail - $*"; }
die() { echo "ptp-integration: $*" >&2; exit 2; }
# check <description> <command...>: passes when the command succeeds
check() {
	_d=$1
	shift
	if "$@" >>"$ART/commands.log" 2>&1; then ok "$_d"; else bad "$_d"; fi
}
# expect <description> <expected substring> <command...>: passes when the
# output of the command contains the expected substring
expect() {
	_d=$1
	_e=$2
	shift 2
	_o=$("$@" 2>>"$ART/commands.log")
	echo "$_d: $_o" >>"$ART/commands.log"
	case $_o in
	*"$_e"*) ok "$_d" ;;
	*) bad "$_d (got: $(echo "$_o" | head -c 200))" ;;
	esac
}

[ "$(id -u)" = 0 ] || die "must run as root"
[ "${PTP_IT_DISPOSABLE:-}" = yes ] ||
	die "set PTP_IT_DISPOSABLE=yes: this script reconfigures pf and networking"
[ -x "$CNI_DIR/ptp" ] || die "$CNI_DIR/ptp is not installed"
command -v podman >/dev/null || die "podman is not installed"
command -v jq >/dev/null || die "jq is not installed"
mkdir -p "$ART" || die "cannot create $ART"
: >"$ART/summary.log"
: >"$ART/commands.log"

# expect_limit <description> <expected substring> <command...>: like expect,
# for a check that pf cannot pass on FreeBSD whatever the plugin: a
# connection from the host to its own published port is redirected when it
# enters lo0, and the container's reply enters on another interface, where
# the redirection state does not match it. It fails the same way with the
# bridge plugin. A pass is reported, as it would mean pf changed.
expect_limit() {
	_d=$1
	_e=$2
	shift 2
	_o=$("$@" 2>>"$ART/commands.log")
	echo "$_d: $_o" >>"$ART/commands.log"
	case $_o in
	*"$_e"*) ok "$_d (passes now: pf changed)" ;;
	*) xfail "$_d (pf limitation, same with the bridge plugin)" ;;
	esac
}

# ---------------------------------------------------------------- state

net_of() {
	case $1 in
	ptpit4) echo "10.90.4" ;;
	ptpit6) echo "fd00:90:6:" ;;
	ptpit46) echo "10.90.46 fd00:90:46:" ;;
	esac
}

# The state a run must leave as it found it.
state() {
	echo "interfaces: $(ifconfig -l | tr ' ' '\n' | sort | tr '\n' ' ')"
	echo "routes:"
	netstat -rn | grep -E '10\.90\.|fd00:90:' | awk '{print "  " $1, $2, $NF}' | sort
	echo "leases:"
	for n in $NETS; do
		[ -d "$LEASE_DIR/$n" ] || continue
		ls "$LEASE_DIR/$n" | grep -vE '^(lock|last_reserved_ip\..*)$' | sed "s|^|  $n/|"
	done
	echo "cni-nat: $(pfctl -t cni-nat -T show 2>/dev/null | tr -d ' ' | sort | tr '\n' ' ')"
	echo "cni-rdr anchors: $(pfctl -a cni-rdr -s Anchors 2>/dev/null | tr -d ' ' | sort | tr '\n' ' ')"
	echo "jails: $(jls -n name 2>/dev/null | sort | tr '\n' ' ')"
	echo "if_bridge: $(kldstat -q -m if_bridge && echo loaded || echo absent)"
	echo "net.link.bridge.pfil_member: $(sysctl -n net.link.bridge.pfil_member 2>/dev/null || echo absent)"
}

snapshot() {
	ifconfig -a >"$ART/$1.ifconfig" 2>&1
	netstat -rn >"$ART/$1.netstat" 2>&1
	pfctl -sa >"$ART/$1.pfctl" 2>&1
	state >"$ART/$1.state"
}

# same_state <description> <baseline>: the current state equals a snapshot
same_state() {
	state >"$ART/$2.now"
	if cmp -s "$ART/$2.state" "$ART/$2.now"; then
		ok "$1"
	else
		bad "$1"
		diff -u "$ART/$2.state" "$ART/$2.now" | sed 's/^/    /' | tee -a "$ART/summary.log"
	fi
}

# ---------------------------------------------------------------- setup

log "# ptp integration test, $(uname -srm), $(sysctl -n kern.bootfile)"
log "# artifacts in $ART"

if kldstat -q -m if_bridge; then
	die "if_bridge is loaded: the test needs a machine without it"
fi
ok "if_bridge is not loaded"
pfil_before=$(sysctl -n net.link.bridge.pfil_member 2>/dev/null || echo absent)
log "# net.link.bridge.pfil_member: $pfil_before"

kldload -n pf if_epair || die "cannot load pf and if_epair"
EGRESS=${PTP_IT_EGRESS:-$(route -n get default 2>/dev/null | awk '/interface:/ {print $2}')}
[ -n "$EGRESS" ] || die "no egress interface: set PTP_IT_EGRESS"
HOST_IP=$(ifconfig "$EGRESS" inet | awk '/inet / {print $2; exit}')
[ -n "$HOST_IP" ] || die "no IPv4 address on $EGRESS"
HAVE_V6_UPLINK=no
route -n -6 get default >/dev/null 2>&1 && HAVE_V6_UPLINK=yes
log "# egress $EGRESS ($HOST_IP), IPv6 uplink: $HAVE_V6_UPLINK"

# pf: the sample configuration of the port, on the egress interface.
pf_was_enabled=no
pfctl -s info 2>/dev/null | grep -q 'Status: Enabled' && pf_was_enabled=yes
filter_local_before=$(sysctl -n net.pf.filter_local)
cat >"$ART/pf.conf" <<EOF
v4egress_if = "$EGRESS"
v6egress_if = "$EGRESS"
nat on \$v4egress_if inet from <cni-nat> to any -> (\$v4egress_if)
nat on \$v6egress_if inet6 from <cni-nat> to !ff00::/8 -> (\$v6egress_if)
rdr-anchor "cni-rdr/*"
nat-anchor "cni-rdr/*"
table <cni-nat>
EOF
pfctl -q -f "$ART/pf.conf" || die "cannot load $ART/pf.conf"
pfctl -q -e 2>/dev/null
sysctl -q net.pf.filter_local=1 >/dev/null

LAN_HOST=198.51.100.1
LAN_PEER=198.51.100.2
LAN_JAIL=ptpit-lan
lan_if=""
restore() {
	jail -r "$LAN_JAIL" >/dev/null 2>&1
	[ -n "$lan_if" ] && ifconfig "$lan_if" destroy 2>/dev/null
	for n in $NETS; do rm -f "$NET_DIR/90-$n.conflist"; done
	if [ -f /etc/pf.conf ] && [ "$pf_was_enabled" = yes ]; then
		pfctl -q -f /etc/pf.conf
	else
		pfctl -q -F all 2>/dev/null
		[ "$pf_was_enabled" = yes ] || pfctl -q -d 2>/dev/null
	fi
	sysctl -q net.pf.filter_local="$filter_local_before" >/dev/null
	for m in $(mounts_left | sort -r); do umount -f "$m" 2>/dev/null; done
	rm -rf "$ROOTFS" "$ROOTS"
	: >"$ART/done"
}
trap restore EXIT
trap 'exit 3' INT TERM

# Mount points Podman left under the container roots.
mounts_left() {
	mount -p | awk -v r="$ART/" 'index($2, r) == 1 {print $2}'
}

# A container root: /rescue and an HTTP responder on port 80, IPv4 and IPv6.
# Containers that run at the same time need separate copies: Podman mounts
# its own /etc/hosts and /etc/resolv.conf over the root's files.
mkdir -p "$ROOTFS/bin" "$ROOTFS/sbin" "$ROOTFS/dev" "$ROOTFS/etc" "$ROOTFS/tmp"
cp /rescue/rescue "$ROOTFS/bin/rescue"
for c in sh ifconfig ping ping6 route ls cat sleep nc sed tail head kill; do
	ln -f "$ROOTFS/bin/rescue" "$ROOTFS/bin/$c"
done
ln -f "$ROOTFS/bin/rescue" "$ROOTFS/sbin/ping6"
cp /etc/hosts /etc/services /etc/protocols "$ROOTFS/etc/"
: >"$ROOTFS/etc/resolv.conf"
cat >"$ROOTFS/bin/httpd" <<'EOF'
#!/bin/sh
reply='HTTP/1.0 200 OK\r\nContent-Length: 7\r\n\r\nptp-ok\n'
for af in -4 -6; do
	( while :; do printf "$reply" | nc $af -N -l 80 >/dev/null; done ) &
done
wait
EOF
chmod 755 "$ROOTFS/bin/httpd"
root() { # name -> a private copy of the container root
	if [ ! -d "$ROOTS/$1" ]; then
		mkdir -p "$ROOTS"
		cp -Rp "$ROOTFS" "$ROOTS/$1"
	fi
	echo "$ROOTS/$1"
}

# One network per address family mix: ptp, firewall and portmap.
conflist() {
	_ranges=""
	_routes=""
	for p in $(net_of "$1"); do
		case $p in
		*:*) _ranges="$_ranges,[{\"subnet\":\"${p}:/64\"}]"; _routes="$_routes,{\"dst\":\"::/0\"}" ;;
		*) _ranges="$_ranges,[{\"subnet\":\"$p.0/24\"}]"; _routes="$_routes,{\"dst\":\"0.0.0.0/0\"}" ;;
		esac
	done
	cat <<EOF
{"cniVersion":"0.4.0","name":"$1","plugins":[
 {"type":"ptp","ipMasq":true,"ipam":{"type":"host-local",
  "ranges":[${_ranges#,}],"routes":[${_routes#,}]}},
 {"type":"firewall"},
 {"type":"portmap","capabilities":{"portMappings":true}}]}
EOF
}
mkdir -p "$NET_DIR"
for n in $NETS; do conflist "$n" >"$NET_DIR/90-$n.conflist"; done

# The other machine: created before any container, so that portmap
# redirects the host's address on its LAN too.
lan_if=$(ifconfig epair create) || die "cannot create the LAN epair"
ifconfig "$lan_if" inet "$LAN_HOST/24" up
jail -c name="$LAN_JAIL" vnet persist path=/ >/dev/null || die "cannot create the LAN jail"
ifconfig "${lan_if%a}b" vnet "$LAN_JAIL"
jexec "$LAN_JAIL" ifconfig lo0 inet 127.0.0.1/8 up
jexec "$LAN_JAIL" ifconfig "${lan_if%a}b" inet "$LAN_PEER/24" up
jexec "$LAN_JAIL" route -n -4 add default "$LAN_HOST" >/dev/null
from_lan() { # address port
	jexec "$LAN_JAIL" nc -w3 "$1" "$2" </dev/null
}

snapshot before
cp "$ART/before.state" "$ART/baseline.state"

# ---------------------------------------------------------------- CNI

# Direct invocations, as cnitool would make them, against a vnet jail.
log "# direct CNI calls"
for n in $NETS; do
	conf=$(jq -c --arg n "$n" '.plugins[0] + {cniVersion: .cniVersion, name: $n}' "$NET_DIR/90-$n.conflist")
	j=ptpit-cni-$n
	jail -c name=$j vnet persist path=/ >/dev/null || { bad "$n: create jail"; continue; }
	cni() {
		echo "$2" | env CNI_COMMAND=$1 CNI_CONTAINERID=$j CNI_NETNS=$j CNI_IFNAME=eth0 \
			CNI_PATH=$CNI_DIR "$CNI_DIR/ptp"
	}
	if res=$(cni ADD "$conf" 2>>"$ART/commands.log"); then
		ok "$n: ADD"
		echo "$res" >"$ART/cni-$n.result.json"
		withprev=$(echo "$conf" | jq -c --argjson r "$res" '. + {prevResult: $r}')
		check "$n: CHECK" cni CHECK "$withprev"
		for gw in $(echo "$res" | jq -r '.ips[].gateway'); do
			check "$n: jail reaches gateway $gw" jexec $j ping -c1 -t2 "$gw"
		done
		for a in $(echo "$res" | jq -r '.ips[].address | split("/")[0]'); do
			check "$n: host reaches $a" ping -c1 -t2 "$a"
		done
		check "$n: DEL" cni DEL "$withprev"
		check "$n: DEL again" cni DEL "$withprev"
		check "$n: DEL without prevResult" cni DEL "$conf"
	else
		bad "$n: ADD: $res"
	fi
	jail -r $j >/dev/null
done
same_state "direct CNI calls leave nothing behind" baseline

# ---------------------------------------------------------------- Podman

ctr_ips() { # container network -> addresses, one per line
	podman inspect "$1" | jq -r --arg n "$2" \
		'.[0].NetworkSettings.Networks[$n] | (.IPAddress, .GlobalIPv6Address) | select(. != null and . != "")'
}
run_in() { # network command...
	_n=$1
	shift
	podman run --rm --network "$_n" --rootfs "$(root client)" "$@"
}
fetch_from_host() { # address port
	nc -w3 "$1" "$2" </dev/null
}

log "# Podman"
expect "podman network ls lists the ptp networks" "ptpit46" podman network ls --format '{{.Name}} {{.Driver}}'

for n in $NETS; do
	srv=ptpit-srv-$n
	if ! podman run -d --name $srv --network $n -p 8080:80 --rootfs "$(root $srv)" /bin/httpd \
		>>"$ART/commands.log" 2>&1; then
		bad "$n: start a server container"
		continue
	fi
	ok "$n: start a server container"
	sleep 1
	ips=$(ctr_ips $srv $n)
	log "# $n server: $(echo $ips)"
	expect "$n: one host-side ptp interface for the server" "1" \
		sh -c "ifconfig -l | tr ' ' '\n' | grep -c '^ptp'"
	for a in $ips; do
		case $a in *:*) gw=$(net_of $n | tr ' ' '\n' | grep : ):1 ;; *) gw=$(net_of $n | tr ' ' '\n' | grep -v :).1 ;; esac
		expect "$n: container reaches gateway $gw" "1 packets received" \
			run_in $n ping -c1 -t2 "$gw"
		expect "$n: container reaches container $a" "ptp-ok" \
			run_in $n nc -w3 "$a" 80
		expect "$n: host reaches container $a" "ptp-ok" fetch_from_host "$a" 80
	done
	case $n in
	ptpit6) skip "$n: IPv4 internet and host access (IPv6-only network)" ;;
	*)
		expect "$n: container reaches the host's address $HOST_IP" "1 packets received" \
			run_in $n ping -c1 -t2 "$HOST_IP"
		check "$n: container reaches the internet over IPv4 (pf NAT)" \
			run_in $n nc -z -w5 1.1.1.1 80
		;;
	esac
	case $n in
	ptpit4) ;;
	*)
		if [ "$HAVE_V6_UPLINK" = yes ]; then
			check "$n: container reaches the internet over IPv6 (pf NAT)" \
				run_in $n nc -6 -z -w5 2606:4700:4700::1111 80
		else
			skip "$n: IPv6 internet (no IPv6 uplink on this machine)"
		fi
		;;
	esac
	case $n in
	ptpit6)
		expect_limit "$n: published port on [::1] from the host" "ptp-ok" fetch_from_host ::1 8080
		;;
	*)
		expect_limit "$n: published port on $HOST_IP from the host" "ptp-ok" fetch_from_host "$HOST_IP" 8080
		expect_limit "$n: published port on 127.0.0.1 from the host" "ptp-ok" fetch_from_host 127.0.0.1 8080
		expect "$n: published port from another container" "ptp-ok" \
			run_in $n nc -w3 "$HOST_IP" 8080
		if [ "$n" = ptpit46 ]; then
			expect_limit "$n: published port on [::1] from the host" "ptp-ok" fetch_from_host ::1 8080
		fi
		expect "$n: published port from another machine (LAN jail)" "ptp-ok" \
			from_lan "$LAN_HOST" 8080
		expect "$n: container reaches another machine (LAN jail)" "1 packets received" \
			run_in $n ping -c1 -t2 "$LAN_PEER"
		if [ "$REMOTE_WAIT" -gt 0 ]; then
			rm -f "$ART/remote-result"
			log "REMOTE-CHECK $HOST_IP 8080"
			i=0
			while [ ! -s "$ART/remote-result" ] && [ $i -lt "$REMOTE_WAIT" ]; do
				sleep 1
				i=$((i + 1))
			done
			case $(cat "$ART/remote-result" 2>/dev/null) in
			ok*) ok "$n: published port from a real other machine" ;;
			fail*) bad "$n: published port from a real other machine" ;;
			*) skip "$n: published port from a real other machine (no answer in ${REMOTE_WAIT}s)" ;;
			esac
		else
			skip "$n: published port from a real other machine (PTP_IT_REMOTE_WAIT not set)"
		fi
		;;
	esac
	check "$n: remove the server container" podman rm -f $srv
done
same_state "Podman runs leave nothing behind" baseline

# ---------------------------------------------------------------- pod

log "# pod"
if podman pod create --name ptpit-pod --network ptpit46 -p 8081:80 >>"$ART/commands.log" 2>&1; then
	ok "create a pod on ptpit46"
	check "start a server in the pod" \
		podman run -d --name ptpit-pod-srv --pod ptpit-pod --rootfs "$(root pod-srv)" /bin/httpd
	sleep 1
	expect "the pod has one host-side ptp interface" "1" \
		sh -c "ifconfig -l | tr ' ' '\n' | grep -c '^ptp'"
	expect "a second container of the pod reaches the first on localhost" "ptp-ok" \
		podman run --rm --pod ptpit-pod --rootfs "$(root pod-cli)" nc -w3 127.0.0.1 80
	srv_if=$(podman run --rm --pod ptpit-pod --rootfs "$(root pod-cli)" ifconfig eth0 | grep 'inet ')
	expect "both containers of the pod share eth0's address" "$(echo "$srv_if" | awk '{print $2}')" \
		podman exec ptpit-pod-srv ifconfig eth0
	expect "the pod's published port from another machine (LAN jail)" "ptp-ok" \
		from_lan "$LAN_HOST" 8081
	expect "the pod's published port from a container" "ptp-ok" \
		podman run --rm --network ptpit46 --rootfs "$(root client)" nc -w3 "$HOST_IP" 8081
	check "remove the pod" podman pod rm -f ptpit-pod
else
	bad "create a pod on ptpit46"
fi
same_state "the pod leaves nothing behind" baseline

# ---------------------------------------------------------------- leaks

log "# $CYCLES run/rm cycles on ptpit46 with a published port"
cyc_fail=0
i=0
while [ $i -lt "$CYCLES" ]; do
	i=$((i + 1))
	if ! podman run --rm --network ptpit46 -p 8082:80 --rootfs "$(root cycle)" sh -c : \
		>>"$ART/commands.log" 2>&1; then
		cyc_fail=$((cyc_fail + 1))
	fi
done
[ $cyc_fail = 0 ] && ok "$CYCLES cycles succeed" || bad "$cyc_fail of $CYCLES cycles failed"
same_state "$CYCLES cycles leave nothing behind" baseline

log "# kill -9 of the container's jail, then podman rm -f"
if podman run -d --name ptpit-kill --network ptpit46 -p 8083:80 --rootfs "$(root kill)" /bin/httpd \
	>>"$ART/commands.log" 2>&1; then
	sleep 1
	id=$(podman inspect -f '{{.Id}}' ptpit-kill)
	killed=0
	for jid in $(jls -n jid name | sed -n "s/^jid=\([0-9]*\) name=$id.*/\1/p"); do
		pkill -9 -j "$jid" && killed=$((killed + 1))
	done
	[ $killed -gt 0 ] && ok "SIGKILL every process of the container's jails" ||
		bad "no process killed in the container's jails"
	sleep 1
	check "podman rm -f after kill -9" podman rm -f ptpit-kill
else
	bad "start the container to kill"
fi
same_state "kill -9 and podman rm -f leave nothing behind" baseline

# ---------------------------------------------------------------- end

snapshot after
pfil_after=$(sysctl -n net.link.bridge.pfil_member 2>/dev/null || echo absent)
[ "$pfil_after" = "$pfil_before" ] && ok "net.link.bridge.pfil_member unchanged ($pfil_after)" ||
	bad "net.link.bridge.pfil_member changed: $pfil_before -> $pfil_after"
kldstat -q -m if_bridge && bad "if_bridge got loaded" || ok "if_bridge was never loaded"
left=$(mounts_left)
[ -z "$left" ] && ok "Podman left no mounts under the container roots" ||
	bad "Podman left mounts: $(echo $left)"

log "# $npass passed, $nfail failed, $nskip skipped, $nxfail known pf limitations"
[ $nfail = 0 ]
