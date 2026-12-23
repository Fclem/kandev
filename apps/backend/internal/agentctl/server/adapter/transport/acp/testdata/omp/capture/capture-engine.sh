#!/usr/bin/env bash
# Runs a separate Docker Engine for the fixture captures, with its images,
# containerd, and BuildKit storage on clem-cache. Run it as root.
#
# Usage: capture-engine.sh start
#        capture-engine.sh check
#        capture-engine.sh capture <fixture|all> <key-env-file|rehearse> [output dir]
#        capture-engine.sh stop
#        capture-engine.sh remove
#
# A second dockerd in the host's namespaces would damage the shared Engine: it
# would use the system containerd when that socket exists, rebuild Docker's
# firewall chains, and share docker0. This Engine therefore runs in its own
# network and mount namespaces. Its mount namespace hides the system
# containerd socket, so dockerd starts its own containerd. The host gains one
# veth pair and one firewall chain, which "stop" removes. Containers reach the
# internet and the DNS server, but neither this host nor the private networks.
set -euo pipefail

self=$(realpath -e -- "$0")
here=$(dirname -- "$self")
cache=/mnt/clem-cache
cache_uuid=bdea9e5b-2aad-465b-bc28-9341cd97c078
root=$cache/omp-capture-docker
unit=omp-capture-docker
netns=omp-capture
host_if=ompcap0
engine_if=ompcap1
host_ip=10.231.77.1
engine_ip=10.231.77.2
chain=OMP-CAPTURE

die() { echo "capture engine: $*" >&2; exit 2; }

# The deepest existing ancestor decides, so this also covers new paths.
require_capture_cache() {
	local path
	path=$(realpath -m -- "$1")
	while [[ ! -e $path ]]; do path=$(dirname -- "$path"); done
	[[ $(findmnt -rn -o UUID --target "$path") == "$cache_uuid" ]] || die "not on clem-cache ($cache_uuid): $1"
}

shared_engine() { systemctl show docker containerd --property=Id,MainPID,ActiveEnterTimestampMonotonic; }

engine_docker() { env -i "PATH=$PATH" "HOME=$root" docker --config "$root/tmp/client" --host "unix://$root/docker.sock" "$@"; }

require_running() { systemctl is-active --quiet "$unit" || die 'not running'; }

in_engine_mounts() { nsenter --target "$(systemctl show "$unit" --property=MainPID --value)" --mount -- "$@"; }

network_up() {
	local dns=$1
	ip netns add "$netns"
	ip link add "$host_if" type veth peer name "$engine_if" netns "$netns"
	ip link set "$host_if" addrgenmode none
	ip address add "$host_ip/30" dev "$host_if"
	ip link set "$host_if" up
	ip -n "$netns" link set lo up
	ip -n "$netns" address add "$engine_ip/30" dev "$engine_if"
	ip -n "$netns" link set "$engine_if" up
	ip -n "$netns" route add default via "$host_ip"

	iptables -w -N "$chain"
	iptables -w -A "$chain" -i "$host_if" -d "$dns" -p udp --dport 53 -j ACCEPT
	iptables -w -A "$chain" -i "$host_if" -d "$dns" -p tcp --dport 53 -j ACCEPT
	iptables -w -A "$chain" -i "$host_if" -d 10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16 -j REJECT
	iptables -w -A "$chain" -i "$host_if" -j ACCEPT
	iptables -w -A "$chain" -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
	iptables -w -A "$chain" -j DROP
	iptables -w -I FORWARD 1 -i "$host_if" -j "$chain"
	iptables -w -I FORWARD 1 -o "$host_if" -j "$chain"
	iptables -w -I INPUT 1 -i "$host_if" -j DROP
	iptables -w -t nat -A POSTROUTING -s "$engine_ip/32" ! -o "$host_if" -j MASQUERADE
}

# network_down removes only what network_up added, and can run again.
network_down() {
	iptables -w -t nat -D POSTROUTING -s "$engine_ip/32" ! -o "$host_if" -j MASQUERADE 2>/dev/null || true
	iptables -w -D INPUT -i "$host_if" -j DROP 2>/dev/null || true
	iptables -w -D FORWARD -o "$host_if" -j "$chain" 2>/dev/null || true
	iptables -w -D FORWARD -i "$host_if" -j "$chain" 2>/dev/null || true
	iptables -w -F "$chain" 2>/dev/null || true
	iptables -w -X "$chain" 2>/dev/null || true
	ip link delete "$host_if" 2>/dev/null || true
	ip netns delete "$netns" 2>/dev/null || true
}

start() {
	local before dns tries path
	for path in "$root" "$root"/{data,exec,tmp,run-containerd,resolv.conf,engine.log}; do require_capture_cache "$path"; done
	! systemctl is-active --quiet "$unit" || die 'already running'
	[[ $(</proc/sys/net/ipv4/ip_forward) == 1 ]] || die 'IPv4 forwarding is off on this host'
	[[ -z $(ip -4 route show to match "$engine_ip" | grep -v '^default ') ]] || die "$engine_ip is already routed on this host"
	# The stub resolver on 127.0.0.53 does not exist in the Engine's network.
	dns=$(awk '$1 == "nameserver" && $2 ~ /^[0-9.]+$/ && $2 !~ /^127\./ { print $2; exit }' \
		/run/systemd/resolve/resolv.conf /etc/resolv.conf 2>/dev/null || true)
	[[ -n $dns && $(ip -4 route get "$dns") != local* ]] || die 'found no DNS server outside this host'

	before=$(shared_engine)
	install -d -m 700 -- "$root" "$root"/{data,exec,tmp,run-containerd}
	printf 'nameserver %s\n' "$dns" >"$root/resolv.conf"
	chmod 644 "$root/resolv.conf"
	network_down
	trap network_down EXIT
	network_up "$dns"
	systemd-run --quiet --collect --unit="$unit" --description='OMP capture Docker Engine' \
		--property=Delegate=yes --property=KillMode=mixed --property=TimeoutStopSec=60 --property=TasksMax=infinity \
		--property="StandardOutput=append:$root/engine.log" --property="StandardError=append:$root/engine.log" \
		nsenter --net="/run/netns/$netns" unshare --mount --propagation slave bash "$self" _serve
	trap - EXIT
	for ((tries = 0; tries < 60; tries++)); do
		! engine_docker version >/dev/null 2>&1 || break
		systemctl is-active --quiet "$unit" || break
		sleep 1
	done
	if [[ $(shared_engine) != "$before" ]]; then
		stop
		die 'the shared Engine changed state while this one started; check it now'
	fi
	# A subshell, so that a failed check still stops the Engine.
	(check) || { stop; die "the new Engine failed its checks; see $root/engine.log"; }
}

# serve becomes dockerd. verify-daemon-storage.py requires these exact
# arguments and this exact environment.
serve() {
	[[ $(readlink /proc/self/ns/net) != "$(readlink /proc/1/ns/net)" ]] || die 'refusing to run in the host network'
	[[ $(readlink /proc/self/ns/mnt) != "$(readlink /proc/1/ns/mnt)" ]] || die 'refusing to run in the host mounts'
	mount --bind "$root/resolv.conf" "$(realpath -e /etc/resolv.conf)"
	mount --bind "$root/run-containerd" /run/containerd
	[[ ! -e /run/containerd/containerd.sock ]] || die 'the system containerd is still visible'
	exec env -i "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
		"HOME=$root" "TMPDIR=$root/tmp" "DOCKER_TMPDIR=$root/tmp" \
		dockerd --config-file /dev/null \
		--host "unix://$root/docker.sock" --pidfile "$root/docker.pid" \
		--data-root "$root/data" --exec-root "$root/exec" \
		--storage-driver overlay2 --label com.kandev.omp-capture=isolated-overlay2-v1
}

check() {
	local path
	require_running
	in_engine_mounts python3 "$here/verify-daemon-storage.py" tree "$root" || die 'unexpected storage layout'
	in_engine_mounts python3 "$here/verify-daemon-storage.py" peer "$root" || die 'unexpected daemon configuration'
	for path in data data/containerd/daemon data/buildkit data/overlay2 exec tmp; do
		[[ -d $root/$path && $(findmnt -rn -o UUID --target "$root/$path") == "$cache_uuid" ]] ||
			die "missing or not on clem-cache: $root/$path"
		echo "on clem-cache: $root/$path"
	done
	engine_docker info --format 'capture engine: driver={{.Driver}} root={{.DockerRootDir}}' || die 'the Engine does not answer'
	systemctl show docker --property=ActiveState,ActiveEnterTimestamp | sed 's/^/shared engine: /'
}

capture() {
	local selection=${1:?fixture name or all} key=${2:?key env file or rehearse} output=${3:-$cache/omp-captures} home
	require_running
	require_capture_cache "$output"
	home=$(getent passwd "${SUDO_USER:-root}" | cut -d: -f6)
	[[ -d $output ]] || install -d -m 700 -o "${SUDO_UID:-0}" -g "${SUDO_GID:-0}" -- "$output"
	[[ $key == rehearse ]] || key=$(realpath -e -- "$key")
	output=$(realpath -e -- "$output")
	in_engine_mounts env -i "HOME=$root/tmp" "PATH=$PATH:$home/.local/bin" "OMP_CAPTURE_DOCKER_ROOT=$root" \
		bash "$here/run-capture.sh" "$selection" "$key" "$output"
}

stop() {
	systemctl stop "$unit" 2>/dev/null || true
	! systemctl is-active --quiet "$unit" || die "could not stop $unit"
	network_down
	echo 'capture engine: stopped'
}

remove() {
	stop
	[[ ! -L $root ]] || die "$root is a symlink"
	require_capture_cache "$root"
	[[ -z $(findmnt --list --noheadings --output TARGET | grep -F "$root/") ]] || die "something is still mounted under $root"
	rm -rf --one-file-system -- "$root"
	echo "capture engine: removed $root"
}

((EUID == 0)) || die 'run this with sudo'
command=${1:-}
shift || true
case $command in
start | check | capture | stop | remove) "$command" "$@" ;;
_serve) serve ;;
*) die 'usage: capture-engine.sh start|check|capture|stop|remove' ;;
esac
