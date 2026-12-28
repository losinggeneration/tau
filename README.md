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

On the node, you can limit the origin's key to node links with a forced
command in `~/.ssh/authorized_keys`, such as
`command="~/.local/bin/tau daemon link --peer",restrict ssh-ed25519 AAAA...`.
That key can then only connect as a peer, which lets the origin see this
node's status and nothing else: no instances, no shell, no forwarding.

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
made on the node since the last sync are saved before they're replaced, and
the sync tells you so.

`tau node fetch` brings the node's changes back as a ref,
`refs/tau/<node>/<snapshot>`, and prints the `git diff` that shows them and
the `git restore` that applies them. It never touches your working tree,
index, branches, or `HEAD`.

Each project has a sync configuration per machine, `sync/<slug>` in
`~/.config/tau-sandbox/`, named like the project's bind list. It takes two
directives, one per line:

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
nothing else new. `tau node config` shows the file that applies and what it
says, and `tau node config --edit` opens it. Like the node list, agents in
the sandbox can't change it, and nothing inside a project can supply or
override it.

Sync refuses projects it can't reproduce faithfully: submodules, files that
use large-file storage or another git filter, shallow clones, and sparse
checkouts.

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
