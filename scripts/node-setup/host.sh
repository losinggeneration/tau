#!/usr/bin/env bash
# Set up a Debian machine as a Tau node, from the host that will use it.
#
#   scripts/node-setup/host.sh [--max-commands N] [--tau-source DIR] <name> <ssh-destination>
#
# ssh -o BatchMode=yes <ssh-destination> true has to work first. The script
# builds Tau and the native plugins for the node's platform, copies them to
# the node with this machine's Tau configuration, runs root.sh there through
# sudo (one password prompt) and user.sh as the node's user, then adds the
# node here and waits for its link. Running it again updates the node.
#
# What the node gets beyond Tau itself comes from
# ~/.config/tau/node-setup/ (TAU_NODE_SETUP_DIR overrides it). In every
# file, # starts a comment.
#
#   packages.d/*.conf   apt packages, separated by spaces or lines. They're
#                       installed with minimal.conf in one apt call. A name
#                       such as libc6:armhf enables its architecture first.
#   plugins.d/*.conf    one native plugin per line: its source directory,
#                       then the command that builds it. The command runs in
#                       the source directory with GOOS, GOARCH, GOARM and
#                       CGO_ENABLED=0 set for the node, and must write the
#                       binary that the plugin's [run] command names into
#                       $OUT. It defaults to: go build -o "$OUT/<binary>" .
#                         ~/src/tau-subagent go build -o "$OUT/tau-subagent" ./cmd/tau-subagent
#   go-install.d/*.conf one go install argument per line, such as
#                       golang.org/x/tools/cmd/goimports@latest.
#   hooks.d/*.sh        scripts run on the node as its user, in name order,
#                       after everything else is installed.
#   path.conf           directories, one per line, put ahead of the
#                       coordinator's default PATH of ~/.local/bin, ~/go/bin
#                       and the system directories.
#
# From this machine's Tau configuration the node gets settings.json,
# AGENTS.md, skills, prompts, themes, agents, auth.json, usage.jsonl and the
# installed packages, plus the extensions that aren't native binaries; a
# native one has to be listed in plugins.d. It also gets the Claude Code
# login, the sandbox's common binds, and git's user name and email when the
# node has none. Each run replaces what the node had of these.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
setup_dir="${TAU_NODE_SETUP_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/tau/node-setup}"
tau_config="${TAU_CONFIG_DIR:-$HOME/.tau/agent}"
sandbox_dir="${XDG_CONFIG_HOME:-$HOME/.config}/tau-sandbox"
tau_source="$(cd "$here/../.." && pwd)"
ssh_opts=(-o BatchMode=yes -o ConnectTimeout=10)
default_path="%h/.local/bin:%h/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

goarch=""
goarm=""
built_plugins=()
stage=""
remote_tmp=""
dest=""

usage() {
	sed -n '3,4s/^# \{0,1\}//p' "${BASH_SOURCE[0]}" >&2
	exit 2
}

warn() { printf 'host.sh: %s\n' "$*" >&2; }
die() {
	warn "$*"
	exit 1
}
step() { printf '==> %s\n' "$*"; }

# conf_lines prints the non-empty lines of the given files with comments and
# surrounding space removed.
conf_lines() {
	local file
	for file in "$@"; do
		[[ -f "$file" ]] || continue
		sed 's/#.*//; s/^[[:space:]]*//; s/[[:space:]]*$//' "$file" | sed '/^$/d'
	done
}

# set_goarch maps a uname -m machine name to Go's architecture.
set_goarch() {
	case "$1" in
	x86_64) goarch=amd64 ;;
	aarch64 | arm64) goarch=arm64 ;;
	armv7l) goarch=arm goarm=7 ;;
	armv6l) goarch=arm goarm=6 ;;
	riscv64) goarch=riscv64 ;;
	*) die "no Go architecture for machine $1" ;;
	esac
}

# toml_value prints key's value from section of a TOML file, without quotes.
# It reads only the simple key = "value" lines that tau-package.toml uses.
toml_value() {
	awk -v section="[$2]" -v key="$3" '
		/^[[:space:]]*\[/ { gsub(/[[:space:]]/, ""); current = $0; next }
		current == section && $0 ~ "^[[:space:]]*" key "[[:space:]]*=" {
			sub(/^[^=]*=[[:space:]]*/, "")
			sub(/[[:space:]]*$/, "")
			gsub(/^"|"$/, "")
			print
			exit
		}' "$1"
}

is_elf() {
	[[ -f "$1" && -x "$1" && "$(od -An -tx1 -N4 "$1" | tr -d ' ')" == 7f454c46 ]]
}

# is_native reports whether an extension is an ELF executable or a
# directory holding one at its top level.
is_native() {
	local file
	if [[ ! -d "$1" ]]; then
		is_elf "$1"
		return
	fi
	for file in "$1"/*; do
		if is_elf "$file"; then
			return 0
		fi
	done
	return 1
}

go_env() {
	CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" GOARM="$goarm" "$@"
}

build_tau() {
	step "Building Tau for linux/$goarch from $tau_source"
	(cd "$tau_source" && go_env go build -o "$1/tau" ./cmd/tau)
}

# build_plugins builds each plugins.d entry into $1/<source directory name>
# and records the names in built_plugins.
build_plugins() {
	local out_root="$1" line src cmd manifest run bin name out
	while IFS= read -r line; do
		read -r src cmd <<<"$line"
		src="${src/#\~/$HOME}"
		src="${src%/}"
		manifest="$src/tau-package.toml"
		[[ -f "$manifest" ]] || die "plugin $src has no tau-package.toml"
		run="$(toml_value "$manifest" run command)"
		[[ "$run" == ./* ]] || die "plugin $src: its [run] command ${run:-(none)} isn't a binary in its directory"
		bin="${run%% *}"
		bin="${bin#./}"
		name="${src##*/}"
		out="$out_root/$name"
		mkdir -p "$out"
		: "${cmd:=go build -o \"\$OUT/$bin\" .}"
		step "Building plugin $name"
		(cd "$src" && OUT="$out" go_env bash -c "$cmd") || die "plugin $name: build failed: $cmd"
		[[ -x "$out/$bin" ]] || die "plugin $name: the build didn't write $out/$bin"
		cp "$manifest" "$out/"
		built_plugins+=("$name")
	done < <(conf_lines "$setup_dir"/plugins.d/*.conf)
}

# stage_extensions builds the native plugins and copies every other
# extension into $1/extensions, then archives them.
stage_extensions() {
	local ext="$1/extensions" dir name
	mkdir -p "$ext"
	build_plugins "$ext"
	for dir in "$tau_config"/extensions/*; do
		[[ -e "$dir" ]] || continue
		name="${dir##*/}"
		if [[ " ${built_plugins[*]} " == *" $name "* ]]; then
			continue
		fi
		if is_native "$dir"; then
			warn "skipping extension $name: it's a native binary; list its source in plugins.d to build it for the node"
			continue
		fi
		cp -a "$dir" "$ext/"
	done
	if [[ -n "$(ls -A "$ext")" ]]; then
		(cd "$ext" && tar -cf "$1/extensions.tar" -- *)
	fi
	rm -rf "$ext"
}

stage_config() {
	local entry present=()
	for entry in settings.json AGENTS.md skills prompts themes agents auth.json usage.jsonl packages; do
		if [[ -e "$tau_config/$entry" ]]; then
			present+=("$entry")
		fi
	done
	((${#present[@]})) || return 0
	tar -C "$tau_config" --exclude='*~' --exclude='*.lock' --exclude='.tau-install-lock-*' \
		-cf "$1/config.tar" -- "${present[@]}"
}

stage_home() {
	local entry present=()
	for entry in .claude/.credentials.json .claude.json; do
		if [[ -e "$HOME/$entry" ]]; then
			present+=("$entry")
		fi
	done
	((${#present[@]})) || return 0
	tar -C "$HOME" -cf "$1/home.tar" -- "${present[@]}"
}

stage_files() {
	local stage="$1" file name email path line
	cp "$here/root.sh" "$here/user.sh" "$stage/"
	mkdir -p "$stage/packages" "$stage/go-install" "$stage/hooks"
	cp "$here/minimal.conf" "$stage/packages/"
	for file in "$setup_dir"/packages.d/*.conf; do
		if [[ -f "$file" ]]; then
			cp "$file" "$stage/packages/user-${file##*/}"
		fi
	done
	for file in "$setup_dir"/go-install.d/*.conf; do
		if [[ -f "$file" ]]; then
			cp "$file" "$stage/go-install/"
		fi
	done
	for file in "$setup_dir"/hooks.d/*.sh; do
		if [[ -f "$file" ]]; then
			cp "$file" "$stage/hooks/"
		fi
	done
	if [[ -f "$sandbox_dir/common" ]]; then
		cp "$sandbox_dir/common" "$stage/sandbox-common"
	fi
	name="$(git config --global user.name || true)"
	email="$(git config --global user.email || true)"
	if [[ -n "$name" && -n "$email" ]]; then
		printf '%s\n%s\n' "$name" "$email" >"$stage/git-identity"
	fi
	path="$default_path"
	while IFS= read -r line; do
		path="${line/#\~/%h}:$path"
	done < <(conf_lines "$setup_dir/path.conf" | tac)
	printf '%s\n' "$path" >"$stage/path"
}

# build_bundle fills $1 with everything the node's half of the setup needs.
build_bundle() {
	build_tau "$1"
	stage_extensions "$1"
	stage_config "$1"
	stage_home "$1"
	stage_files "$1"
}

# remote runs a command line in the node's shell.
remote() {
	# shellcheck disable=SC2029 # The caller builds the remote command line.
	ssh "${ssh_opts[@]}" "$dest" "$@"
}

cleanup() {
	if [[ -n "$stage" ]]; then
		rm -rf "$stage"
	fi
	if [[ -n "$remote_tmp" ]]; then
		remote "rm -rf '$remote_tmp'" || warn "remove $remote_tmp on $dest yourself"
	fi
}

# register_node adds the node here, or replaces it when its destination or
# command changed, and lets agents run commands on it.
register_node() {
	local name="$1" command="$2" max="$3" current
	current="$(tau node list | awk -v n="$name" 'NR > 1 && $1 == n { print $2 " " $3 }')"
	if [[ "$current" != "$dest $command" ]]; then
		if [[ -n "$current" ]]; then
			step "Replacing node $name, which was $current"
			tau node remove "$name"
		fi
		step "Adding node $name"
		tau node add "$name" "$dest" --command "$command"
	fi
	tau node set "$name" --agent-commands on ${max:+--max-commands "$max"}
}

# wait_connected waits for the node's link and checks that git and the
# sandbox work there.
wait_connected() {
	local name="$1" status block
	step "Waiting for the link to $name"
	for _ in $(seq 30); do
		status="$(tau node status 2>&1 || true)"
		block="$(awk -v n="$name:" '$1 == n { f = 1; print; next } /^[^ ]/ { f = 0 } f' <<<"$status")"
		if [[ "$(head -n1 <<<"$block")" == "$name: connected" ]]; then
			printf '%s\n' "$block"
			grep -q 'Git: yes, sandbox: yes' <<<"$block" || die "$name is connected, but git or the sandbox doesn't work there"
			return 0
		fi
		sleep 2
	done
	printf '%s\n' "${block:-$status}" >&2
	die "$name didn't connect within a minute"
}

main() {
	local max="" name info remote_home
	while (($#)); do
		case "$1" in
		--max-commands)
			max="${2:?--max-commands needs a number}"
			shift 2
			;;
		--tau-source)
			tau_source="$(cd "${2:?--tau-source needs a directory}" && pwd)"
			shift 2
			;;
		-h | --help) usage ;;
		--) shift && break ;;
		-*) die "unknown option $1" ;;
		*) break ;;
		esac
	done
	(($# == 2)) || usage
	name="$1"
	dest="$2"

	local tool
	for tool in go ssh tar tau git awk od; do
		command -v "$tool" >/dev/null || die "$tool isn't installed here"
	done

	step "Checking $dest"
	info="$(remote true)" || die "ssh -o BatchMode=yes $dest true failed; set up key login and known_hosts first"
	[[ -z "$info" ]] || die "the node's shell startup files print output for non-interactive commands, which breaks Tau's link: $info"
	# shellcheck disable=SC2016 # $HOME is the node's.
	mapfile -t info < <(remote 'uname -m; id -u; printf "%s\n" "$HOME"; if [ -r /etc/debian_version ]; then echo debian; fi')
	set_goarch "${info[0]}"
	[[ "${info[1]}" != 0 ]] || die "connect as the user the node is for, not root"
	remote_home="${info[2]}"
	[[ "${info[3]:-}" == debian ]] || die "$dest isn't Debian"
	if [[ "$remote_home" != "$HOME" ]]; then
		warn "the node's home is $remote_home and this one's is $HOME; copied settings that name absolute paths won't match"
	fi

	trap cleanup EXIT
	stage="$(mktemp -d /tmp/tau-node-setup-XXXXXX)"
	build_bundle "$stage"

	step "Copying the setup to $dest"
	remote_tmp="$(remote 'mktemp -d /tmp/tau-node-setup.XXXXXX')"
	tar -C "$stage" -cf - . | remote "tar -C '$remote_tmp' -xf -"

	step "Running root.sh on $dest; sudo asks for your password there"
	ssh -t "${ssh_opts[@]}" "$dest" "sudo bash '$remote_tmp/root.sh'"
	step "Running user.sh on $dest"
	remote "bash '$remote_tmp/user.sh'"

	register_node "$name" "$remote_home/.local/bin/tau" "$max"
	wait_connected "$name"
	step "Done. Instances that were already running get the node_run tool for $name once they restart."
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
	main "$@"
fi
