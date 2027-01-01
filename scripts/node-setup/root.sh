#!/usr/bin/env bash
# The root half of a node's setup. host.sh copies this directory to the node
# and runs it once through sudo, so every step that needs root shares one
# password prompt. It installs packages, keeps the user's services running
# without a login, and turns on clock sync.
set -euo pipefail

bundle="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
user="${SUDO_USER:-}"

die() {
	printf 'root.sh: %s\n' "$*" >&2
	exit 1
}

[[ $EUID -eq 0 ]] || die "run this through sudo"
[[ -n "$user" && "$user" != root ]] || die "run this through sudo as the user the node is for"
[[ -r /etc/debian_version ]] || die "only Debian is supported"

# Package lists are words separated by spaces or lines; # starts a comment.
mapfile -t packages < <(sed 's/#.*//' "$bundle"/packages/*.conf | tr -s '[:space:]' '\n' | sed '/^$/d' | sort -u)

# A name such as libc6:armhf needs its architecture enabled before apt
# update can see it.
native="$(dpkg --print-architecture)"
mapfile -t foreign < <(dpkg --print-foreign-architectures)
for pkg in "${packages[@]}"; do
	[[ "$pkg" == *:* ]] || continue
	arch="${pkg##*:}"
	[[ "$arch" == "$native" || " ${foreign[*]} " == *" $arch "* ]] && continue
	printf 'Adding architecture %s\n' "$arch"
	dpkg --add-architecture "$arch"
	foreign+=("$arch")
done

export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y "${packages[@]}"

# Without lingering, the user's services stop at logout, and the coordinator
# and every instance with them.
loginctl enable-linger "$user"

# A node whose clock is off by more than a few minutes refuses remote starts.
timedatectl set-ntp true
