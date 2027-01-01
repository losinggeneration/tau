# tau

tau is a terminal-based AI coding agent written in Go. It supports most major
model providers, keeps persistent resumable sessions, and you can extend it
with packages, plugins, and MCP servers.

## This is a personal project

tau is something I built for myself. I'm sharing it because it might be useful
to someone else, not because I want to run a project. Anyone is free to fork
(or rewrite it in Rust, after all, that's what all the cool kids are doing
now-a-days. Who would possibly rewrite something in Go when Rust exists?)
and modify it as they want and the license doesn't need my permission for
anything. This has no desire to be a community project, so issues and pull
requests are disabled on GitHub and I'm not looking for contributors. Don't
expect this repo to merge your work or take your direction. Features exist
because I want them, and I fix bugs when they annoy me. If you need something
stable and supported, fork and maintain your own line.

If that works for you, read on.

## Why tau exists

tau started as a port of [pi](https://github.com/earendil-works/pi) to Go. It
had two purposes at first: to see if the models at the start of 2026 could do
it, and to test out [rovel](https://github.com/losinggeneration/rovel), my
terminal UI library. It has since become my main agent and harness, but that
wasn't an initial goal.

Since it's a port, if you just want a coding agent to use, you're probably
better off with pi itself.

## Features

- Terminal UI for interactive coding sessions, plus one-shot prompts from the
  command line
- Providers: Anthropic (including OAuth), OpenAI, OpenAI Codex, Google Gemini,
  Vertex AI, Azure OpenAI, Amazon Bedrock, GitHub Copilot, Mistral, Z.ai,
  OpenRouter, local models via llama.cpp, and Claude models through a Claude
  Agent SDK backend
- Sessions are stored as JSONL, with list/resume/fork/compact/export under
  `tau sessions`
- Extensible through packages (skills, prompts, themes, extensions), subprocess
  plugins over gRPC, and MCP servers
- A coordinator daemon (`tau daemon`) that runs agents as separate processes,
  so closing a client doesn't stop a running agent
- Clients for the daemon: the terminal UI and a Go client library. Remote
  access goes over SSH with per-device tokens
- An embeddable SDK for driving tau from Go code
- Built-in tools: read, write, edit, bash, grep, find, ls

## Building

Requires Go 1.26+.

```
go build -o tau ./cmd/tau
```

## Quick start

```
tau login anthropic            # or: tau login anthropic --oauth
tau set-model anthropic/claude-sonnet-4
tau "what does this repo do?"
```

Without arguments, tau starts an interactive session in the current directory.
`tau --help` lists all commands; `--standalone` runs the UI without
connecting to a running instance.

## Nodes

A node is another machine running tau. `tau daemon` links to each node you
configure over SSH and reports its status:

```
tau node add build user@build.example.com
tau node list
tau node status
```

`tau node remove build` drops a node. A running daemon picks up changes
within a few seconds.

The node list is per user, shared by every tau configuration directory. It
lives in `nodes.json` in the sandbox policy directory, `~/.config/tau-sandbox/`.
Agents in the sandbox can't change which machines the daemon connects to: tau
keeps that directory out of the sandbox, and mounts it read-only when your
project directory contains it.

Each node needs tau installed and `tau daemon` running. The link uses your
own OpenSSH configuration, keys and `known_hosts`. tau stores no credentials
and never prompts, so `ssh -o BatchMode=yes user@build.example.com true` has
to work first.

ssh runs the link through a non-interactive shell. That shell doesn't read
`~/.profile`, and Debian's default `~/.bashrc` returns early for it, so a tau
installed in `~/.local/bin` isn't found. Give its path with `--command`,
quoted so the node expands the `~`:

```
tau node add build user@build.example.com --command '~/.local/bin/tau'
```

The node's shell startup files must not print anything for non-interactive
shells, because the link carries tau's protocol over the same stream.

`scripts/node-setup/host.sh build user@build.example.com` sets up a Debian
machine as a node from here, and running it again updates the node. It
builds tau and your native plugins for the node, copies over your tau
configuration and logins, installs packages through one sudo prompt, starts
`tau daemon` as a lingering systemd user service, and adds the node with
agent commands on. Extra packages, plugins, and setup hooks go in
`~/.config/tau/node-setup/`; the header of `host.sh` describes each file.

On the node, you can limit the origin's key to node links with a forced
command in `~/.ssh/authorized_keys`, such as
`command="~/.local/bin/tau daemon link --peer --restricted",restrict ssh-ed25519 AAAA...`.
That key can then only open node links, with no forwarding and no login
shell, and such a key keeps the node sandboxed-only: `--unsafe` with
`tau --node` or `tau node run` is refused over it. The origin still sees
the node's status, instances and saved sessions, and controls the instances
that run in the sandbox, including sending them messages and shell commands
that run inside their sandbox. It runs sandboxed commands, and starts and
resumes instances, only in synced directories. So the key reaches whatever
an agent in those sandboxes can reach: the project directories involved,
and Tau's own configuration and credentials on the node. It is a narrower
key, not a harmless one.

A forced command without `--restricted`, as in
`command="~/.local/bin/tau daemon link --peer"`, is recognized as limited
only through `SSH_ORIGINAL_COMMAND`, which sshd sets only when the client
asked for a command of its own. That covers the usual case and nothing
more, so add `--restricted` to such lines. The `tau` the forced command
names must be the same Tau as the node's daemon. An older link passes the
origin's hello through unchanged, so the daemon would take it for a full
link; a newer link with an older daemon refuses links over a limited key
until the daemon is updated too. Update both together.

`tau node sync` and `tau node fetch` run a different command on the node,
so they don't work with that key. Neither does `tau --node`, unless the
project was synced earlier with a full key and you pass `--no-sync`.

## Syncing projects

`tau node sync` makes the project's directory on a node match your working
tree here, and `tau node fetch` brings back what changed there:

```
tau node sync build
tau node fetch build
```

The project is the git work tree containing the current directory, or
`--project`. It lands at the same path on the node. Sync sends tracked files
with your uncommitted changes and untracked files git doesn't ignore, on top
of the current commit and branch. It doesn't send ignored files or anything
outside the work tree unless the project's sync configuration asks for
them. On the node every uncommitted change arrives
unstaged, whatever you had staged here.

The local daemon runs the sync over the same SSH setup as the node link, so
`tau daemon` has to be running on both machines. The node refuses a sync
while one of its instances works in that directory, and refuses a target
directory that exists, isn't empty, and wasn't created by a sync. Changes
made on the node since the last sync are saved as a named snapshot before
they're replaced, and the sync prints the command that gets them:

```
  build had changes there; saved as 20261228T081500Z-1a2b3c4d
  Get them with: tau node fetch build --snapshot 20261228T081500Z-1a2b3c4d
```

`tau node fetch` brings a snapshot of the node's directory back as a ref,
`refs/tau/<node>/<snapshot>`: the newest, or the one `--snapshot` names.
Without `--snapshot`, the node first saves any changes made since the last
sync as a new snapshot and may drop old ones. With it, the fetch only reads:
the node returns that snapshot and changes nothing. It prints how to see and
apply what the node changed:

```
git diff R^ R
git diff --binary R^ R | git apply
git diff --binary R^ R | git apply --3way
```

where `R` is the ref. Run from anywhere but the project's root, each `git`
in them becomes `git -C <project>`, so they act on the whole project. The
first shows what changed on the node after the sync
the snapshot was captured from. The second applies those changes to your
working tree, uncommitted edits of your own included, and changes nothing
when an edit of yours overlaps one of the node's. For that case, commit your
work and run the third, which merges and marks the conflicts. Fetch never
touches your working tree, index, branches, or `HEAD`.

Commits an agent makes on a node stay on the node. A fetch brings back the
files as they were, not the commits. When a later sync moves the node's
branch away from such commits, Tau keeps the old tip there as
`refs/tau/kept/NAME` and says so.

On a node, Tau writes a synced directory's `.git` on each sync so that git
works there. Changes made directly to it, apart from commits on the current
branch, don't survive the next sync.

Inside a synced directory, a sandbox on the node mounts that directory and
the extra roots synced with it, and nothing the directory's contents name.
A `.git` file that points at another directory is ignored there, and so is
an entry under `.tau` or `.git` that is a link out of the directory.

A synced directory can't be inside another one. Sync refuses a project that
lies inside a directory it already syncs into on the node, or that holds
one.

Each project has a sync configuration per machine,
`sync/<slug>.<hash>` in `~/.config/tau-sandbox/`. The slug is the name of the
project's bind list, and the hash is the first 8 hex digits of the SHA-256 of
the project's path, so two paths with the same slug, such as `/a/b-c` and
`/a-b/c`, get different files. It takes two directives, one per line:

```
# Lines starting with # are comments.
include .env
include testdata/large
root ~/src/shared-lib
```

`include` sends a path git ignores, relative to the project. `root` syncs
another checkout the project builds against, given as an absolute path or
one starting with `~/`. A root brings its own `include` lines but not its
roots. On the node, agents sandboxed for the project can read its roots and
nothing else new; the node lists them in `mirrors/<slug>.<hash>` in its
`~/.config/tau-sandbox/`, and mounts a root only while it is still a
directory sync manages. `tau node config` shows the file that applies and what it
says, and `tau node config --edit` opens it. Like the node list, agents in
the sandbox can't change it, and nothing inside a project can supply or
override it.

Sync refuses projects it can't reproduce faithfully: submodules, files that
use large-file storage or another git filter, shallow clones, and sparse
checkouts.

## Running commands on a node

`tau node run` syncs the project to a node, runs a command in its directory
there, and streams the output back:

```
tau node run --result out/report.html build -- go test -run 'A|B' ./...
```

The sync is the same as `tau node sync`; `--no-sync` skips it and runs
against what the node already has. The command runs inside the node's
sandbox, which gets the project, its git directories, and the extra roots
synced with it, but none of Tau's own configuration. A node takes commands
from other machines only on Linux with a working bubblewrap, and while a
command runs there, no sync changes its directory or extra roots.

`tau node run --unsafe build -- make install` runs the command outside the
node's sandbox instead, in that directory on the node, which must exist but
needn't be synced. It reaches everything the node's user can. It still
needs a Linux node whose sandbox works, as every command from another
machine does. A node reached with a key limited to node links refuses it.

The command gets only `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `LANG`,
`LANGUAGE`, `TERM`, `TZ`, and the `LC_*` variables from the node's daemon,
so API keys, tokens, and the display stay out of reach. A command that needs
another variable sets it itself, as in
`tau node run build 'GOFLAGS=-v go test ./...'`.

`--result` copies a file back to the same path here when the command ends,
only once it has arrived whole, and `--timeout` stops the command after a
duration such as `10m`. The exit status is the command's own. If the link to
the node is lost, the node stops the command when it notices, within about
a minute, and the exit status is unknown.

Tau's flags go before the node or right after it, so
`tau node run build --no-sync go test -v ./...` skips the sync and runs
`go test -v ./...`. The command starts at the first word after the node that
isn't one of Tau's flags, or after `--`, and everything from there belongs to
it, so its flags are never taken as Tau's. Use `--` when the command itself
starts with `-`. One argument is a shell command line used as written, such
as `tau node run build 'cd sub && make'`; several are words the node runs as
they are.

Agents can't run commands on a node until you allow it:

```
tau node set build --agent-commands on
```

Agents on this machine then get a tool that runs commands on `build` against
their own project. Like the node list, the setting lives outside the
sandbox, so an agent can't turn it on. `--max-commands N` lets this machine
run up to 4 commands on the node at once, the most a node runs; the rest
wait their turn.

## Instances on a node

Instances running on a connected node show up in the instance picker (F8 or
`/instances`) next to this machine's, with the node's name. You can open,
prompt, interrupt and stop them from here as if they ran locally. When a node
can't be reached, its instances stay listed as unreachable and keep running
there; they come back when the link does.

Inside a node's instance, `/resume` lists the sessions saved on that node and
resumes the one you pick there. An instance started outside the sandbox on a
node is listed and controlled like the others, unless the node was reached
with a key limited to node links or runs an older Tau; then only that machine
can control it. The same goes for every instance of a node started with
`--unsafe` or on another system than Linux.

### Starting an instance on a node

`--node` starts the terminal UI's instances on a node instead of this
machine:

```
tau --node build
```

The daemon syncs the project to the node first, the same push as
`tau node sync`, then starts the instance in the same directory there. From
a subdirectory it syncs the whole project and starts in that subdirectory.
The first message you send, and "Start a new instance" in the picker, start
on the node. `/new` typed in a node's instance starts another instance on
that node in the same directory, and `/instance-new <dir>` starts one in the
directory you name there, both without syncing. Typed in one of this
machine's instances, they start here.

Nothing is synced when an instance on the node already works in that
directory, or in one containing it or inside it: the new instance joins
that working copy, and the UI says so. An instance in a sibling
subdirectory of the project doesn't count, so the node refuses that sync
while it runs; stop it, or pass `--no-sync`. `--no-sync` skips the sync and
uses the node's directory as it is. Resuming a saved session, with `--resume` or
`/resume`, never syncs; with `--node`, `--resume` lists and resumes the
sessions saved on the node for this directory. `--continue` reads this
machine's sessions, so it doesn't combine with `--node`.

A node starts and resumes instances in its sandbox for another machine only
in a directory Tau synced to it. `tau --node` syncs first, so it always qualifies.
`--no-sync`, and `/new`, `/instance-new` and `/resume` typed in a node's
instance, work only in a directory that was synced before. You can still
watch and control an instance someone started on the node itself in another
directory, but you can't restart or resume it from here; restart it on the
node.

The instance runs with the node's settings, credentials, plugins, sandbox,
and project trust, not this machine's. `tau --node build --unsafe` starts
the instance outside the node's sandbox, as `--unsafe` does here. It syncs
first like any start, but with `--no-sync` the directory only has to exist
on the node, synced or not. Restarting it from the picker keeps it outside
the sandbox. In a `tau --unsafe` session, an instance the picker starts on
a node starts outside the node's sandbox too. A node started with
`--unsafe` or on another system than Linux starts only such instances. A
node reached with a key limited to node links, or running an older Tau,
never starts an instance outside its sandbox for another machine: it
refuses `--unsafe`, including the picker's starts in a `tau --unsafe`
session, and if it can't sandbox, it refuses new instances from here.

When the project holds its own settings or extensions and the node hasn't
been told whether to trust it, Tau asks:

- **Don't start** starts nothing and keeps your message.
- **Start without project resources** starts the instance without the
  project's settings and extensions, and saves nothing on the node.
- **Trust on build and start** saves trust for that directory on the node,
  then starts the instance.

A decision the node already has, or its default policy, always wins, and
you aren't asked. Trust on build and start saves trust on the node only for
a synced directory, which is the only place a start from here can happen.

File changes made on the node stay there until you fetch them. When you
leave a node's instance, Tau prints the command, such as
`tau node fetch build --project /home/me/app`, and the fetch prints the git
commands that apply the changes to your working tree. You run those
yourself. Commits made on the node don't travel back.

The node checks the time of the start it receives, so its clock must agree
with this machine's within a few minutes. Tau refuses the start and says
which way the node's clock is off when it doesn't.

### Continuing a session from another machine

When the daemon has nodes, `/resume` and the session picker list the
project's saved sessions from this machine and from every node, each one
from another machine labeled with its name, such as `n64 · fix the build`.
A node that's unreachable, or doesn't answer within ten seconds, is named in
a line above the list, and the list opens with the rest.

Picking a session from another machine continues a copy of it where you
are. Tau copies it, with its subagent logs, to the machine the view is on,
syncs the project there first when that machine is a node, and resumes the
copy. The copy gets a new ID and records the session and machine it came
from, and the original stays where it was, so both can go on separately. A
session that's still running is copied up to its last complete entry, and
Tau says so. From the command line:

```
tau --resume 01a2c011-43a7 --from-node n64
tau --node n64 --resume 01a2c011-43a7 --from-node local
```

The first continues a session saved on `n64` on this machine; the second
continues one of this machine's sessions on `n64`. A copy runs `tau node
session --stdio` over its own SSH connection, like a sync, so a key limited
to node links can't copy.

## Packages

tau can install skills, prompts, themes, and extensions:

```
tau install github.com/user/some-package
tau packages list
```

Packages are only set up by the CLI, never at startup. After moving `node` or
changing tau outside `tau update self`, run `tau install --reconfigure`.

## Sandbox

Agents run inside a [bubblewrap](https://github.com/containers/bubblewrap)
sandbox: the standalone TUI, print mode, and every daemon instance. They see
system directories, `$PATH` and the Go toolchain read-only, the project, tau's
state and Go's module and build caches read-write, and nothing else from
`$HOME`. On Linux, tau refuses to start if
the sandbox can't; elsewhere it warns and runs unsandboxed until you add a
launcher. `--unsafe` skips the sandbox; with a daemon running, the instances it
starts run unsandboxed and stay that way across restarts.

The launcher lives in `~/.config/tau-sandbox/`. tau creates `common` with
`~/.gitconfig` on first run and leaves it alone afterwards. Add paths to `common` or
`projects/<slug>`, one `PATH [ro|rw]` per line; the header of
`tau-sandbox.default.sh` explains both. `tau sandbox` shows which project file
applies to the current directory, and `tau sandbox --edit` (or
`tau sandbox --common --edit`) opens it in your editor. To replace the
launcher, copy it to `tau-sandbox.sh` there and edit that.

## License

[The Universal Permissive License (UPL), Version 1.0](LICENSE).
