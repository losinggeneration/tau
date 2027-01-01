#!/usr/bin/env bash
# The user half of a node's setup, run after root.sh. host.sh copies this
# directory to the node and runs it as the node's user. It installs Tau, the
# host's configuration, logins, and plugins, then starts the coordinator as a
# systemd user service.
set -euo pipefail

bundle="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
config="${TAU_CONFIG_DIR:-$HOME/.tau/agent}"
xdg_config="${XDG_CONFIG_HOME:-$HOME/.config}"
tau="$HOME/.local/bin/tau"

# systemctl --user and the coordinator's socket both live under the runtime
# directory, which a session without pam_systemd doesn't set.
: "${XDG_RUNTIME_DIR:=/run/user/$(id -u)}"
export XDG_RUNTIME_DIR

warn() { printf 'user.sh: %s\n' "$*" >&2; }
die() {
	warn "$*"
	exit 1
}
step() { printf '==> %s\n' "$*"; }

# replace_from_tar extracts archive into dest, removing each top-level entry
# it holds first, so files deleted on the host don't linger here.
replace_from_tar() {
	local dest="$1" archive="$2" name
	[[ -f "$archive" ]] || return 0
	install -d -m 0700 "$dest"
	while IFS= read -r name; do
		[[ -n "$name" && "$name" != . && "$name" != .. ]] || continue
		rm -rf -- "${dest:?}/$name"
	done < <(tar -tf "$archive" | cut -d/ -f1 | sort -u)
	tar -C "$dest" -xpf "$archive"
}

# conf_lines prints the non-empty lines of the given files with comments
# removed.
conf_lines() {
	local file
	for file in "$@"; do
		[[ -f "$file" ]] || continue
		sed 's/#.*//; s/^[[:space:]]*//; s/[[:space:]]*$//' "$file" | sed '/^$/d'
	done
}

umask 022

step "Installing Tau to $tau"
install -D -m 0755 "$bundle/tau" "$tau"

step "Copying configuration to $config"
install -d -m 0700 "$config"
replace_from_tar "$config" "$bundle/config.tar"
replace_from_tar "$config/extensions" "$bundle/extensions.tar"

if [[ -f "$bundle/home.tar" ]]; then
	step "Copying the Claude Code login"
	tar -C "$HOME" -xpf "$bundle/home.tar"
	if ! command -v claude >/dev/null && [[ ! -x "$HOME/.local/bin/claude" ]]; then
		step "Installing Claude Code"
		curl -fsSL https://claude.ai/install.sh | bash
	fi
fi

# Tau refuses a policy directory that group or others can write, which a
# umask of 002 would produce.
sandbox="$xdg_config/tau-sandbox"
install -d -m 0755 "$sandbox"
chmod go-w "$sandbox"
if [[ -f "$bundle/sandbox-common" ]]; then
	step "Copying the sandbox's common binds"
	install -m 0644 "$bundle/sandbox-common" "$sandbox/common"
fi

if [[ -f "$bundle/git-identity" && -z "$(git config --global user.name || true)" ]]; then
	{
		IFS= read -r name
		IFS= read -r email
	} <"$bundle/git-identity"
	step "Setting git's user to $name <$email>"
	git config --global user.name "$name"
	git config --global user.email "$email"
fi

mapfile -t modules < <(conf_lines "$bundle"/go-install/*.conf)
if ((${#modules[@]})); then
	command -v go >/dev/null || die "go-install.d needs Go; add golang-go to a packages.d file"
	for module in "${modules[@]}"; do
		step "go install $module"
		go install "$module"
	done
fi

step "Setting up installed packages for this machine"
# Tau installs pi-ext-shim with npm ci from a version 3 lockfile, which npm 6
# and older can't read. An old npm in /usr/local/bin comes before Debian's.
npm_version="$(npm --version)"
if ((${npm_version%%.*} < 7)); then
	die "npm $npm_version at $(command -v npm) is too old for Tau's pi-ext-shim; remove it so Debian's npm is used"
fi
"$tau" install --reconfigure

for hook in "$bundle"/hooks/*.sh; do
	[[ -f "$hook" ]] || continue
	step "Running hook ${hook##*/}"
	(cd "$HOME" && bash "$hook")
done

step "Starting the coordinator"
units="$xdg_config/systemd/user"
install -d "$units/tau.service.d"
"$tau" daemon --systemd-user-unit >"$units/tau.service.tmp"
mv "$units/tau.service.tmp" "$units/tau.service"
# Remote commands get their PATH from the coordinator, and the user manager's
# own PATH leaves out the user's bin directories.
printf '[Service]\nEnvironment="PATH=%s"\n' "$(cat "$bundle/path")" >"$units/tau.service.d/path.conf"
systemctl --user daemon-reload
systemctl --user enable tau.service
systemctl --user restart tau.service

# The same probe the coordinator runs for its sandbox status.
if ! bwrap --unshare-user --unshare-pid --ro-bind / / --proc /proc --dev /dev true; then
	warn "bubblewrap can't create its namespaces here, so the sandbox won't work"
	warn "check that unprivileged user namespaces are allowed"
	exit 1
fi
