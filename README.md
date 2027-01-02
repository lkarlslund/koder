# <img src="internal/webui/assets/koder-logo.svg" alt="koder logo" width="36" height="36"> koder

Local-first coding and computer use agent. It runs as a single local Go process, serves multiple sessions via browser UI, and connects to your choice of OpenAI-compatible model providers.

Nice features from being browser based: multiple live sessions, rich chat rendering, visual file browsing, planning boards, model settings, permissions, TTS controls, approvals, debug traces, and repo state all stay visible and inspectable.

Author's current setup: Linux, local `llama.cpp`, Qwen 3.6 27B Q8 for 256K-token chat sessions, and a Qwen 3.5 4B summarizer model for compaction.

![Koder chat workspace](docs/screenshots/koder-demo-chat.png)

## Use Cases

- **Software development in real repositories.** Let the agent inspect code, search with structured tools, make targeted edits, run checks, explain failures, and keep a persistent trail of what changed.
- **Long-running investigations.** Keep multiple chats open for hypotheses, experiments, review, and follow-up while the session preserves tool output, approvals, summaries, and context usage.
- **Reverse engineering and security research.** Use repo tools, command execution, notes, file browsing, image viewing, and planning boards to work through unfamiliar code, binaries, traces, protocols, and generated artifacts.
- **Designing generated objects with visual feedback.** Iterate on things like OpenSCAD models, diagrams, generated images, reports, or markdown documents while both user and model can inspect rendered output.
- **Local-model workflows.** Run against `llama.cpp` or another OpenAI-compatible provider, tune custom model request JSON, use prompt-progress diagnostics, and keep sensitive work on your own machine.
- **Planning and delegating larger work.** Track milestones and tasks in the UI while an orchestrator chat manages scope and controlled execution chats handle focused pieces.

## Screenshots

![Koder file browser rendering Go source](docs/screenshots/koder-demo-files.png)

![Koder chat rendering a Mermaid architecture diagram](docs/screenshots/koder-demo-chat-mermaid.png)

## Remote File Management

Open a session's file browser to manage files on the machine running Koder:

- Select a folder (or **Project root**) and use **Upload**, or drop local files
  onto a folder. Multiple files are supported, up to 256 MB each.
- Drag a file or folder onto another folder or **Project root** to move it.
  **Rename / move** also accepts a project-relative destination path.
- Use **New folder** to organize files, and **Delete** to remove the selected
  file or folder. Deletion requires confirmation and is permanent; deleting a
  folder removes its contents too.

The tree and the open file follow changes on disk, such as files an agent
writes, without a manual refresh. Only the folders open in the tree are
watched, up to 256 of them.

**Changes** marks what changed since the page started watching: inserted
words in green and deleted words struck through in red, added and removed
paragraphs and source lines, and new, changed and removed entries in the
tree. **Clear** starts over from the current state. **Follow** picks where
the view goes when a file changes: *Off* stays put, *Edits in this file*
scrolls to each edit in the open file, and *Edited files* opens whichever
watched file changed last and scrolls to the edit. To show changes in files
you have not opened yet, the server keeps the text of each watched folder's
files from when the page started watching it (up to 1 MB per file and 32 MB
per page).

Markdown images, in the file browser and in chat, can be sized three ways:
`<img src="photo.jpg" width="86">`, `![alt](photo.jpg =40x40)` (Typora;
`=40x` and `=x40` set one side), and `![alt](photo.jpg){width=40}`
(Pandoc; `height=`, `%` and `em` work too). Relative paths are read from
the file's folder, or from the chat's project in chat. Absolute paths
inside the project load from it; other absolute paths and `file://` URLs
load any image on the machine.

Uploads and moves never overwrite existing names. Failed uploads are cleaned
up without publishing partial files. Operations stay inside the session's
project folder and use the server account's filesystem permissions; these are
human UI actions, separate from the agent's sandbox permissions. Moves across
different filesystems are not supported.

## Using Your Own Chrome

By default the browser tools drive a Chrome that Koder starts itself,
sandboxed with `bwrap` and with a profile of its own. To let the agent use
the Chrome you are already running, with your logins, choose **Your running
Chrome** under **Settings → Tools → Browser**, or set it in `config.toml`:

```toml
[browser.user_chrome]
enabled = true
attach = "auto"   # or "extension", or "http://127.0.0.1:9222"
```

The easiest way in is Koder's Chrome extension. Koder keeps a copy of it
in its state folder, `~/.local/state/koder/chrome-extension`, set up with
Koder's address and a pairing token. Open `chrome://extensions`, turn on
Developer mode, choose **Load unpacked** and pick that folder; **Your running
Chrome** in the browser settings shows the path. The extension connects by
itself, and after that Chrome never asks to allow Koder, not even after
either of them restarts. When Koder is upgraded it rewrites that folder, and
the extension reloads the new files the next time it connects.

For Chrome on another computer, choose **Download extension**, unzip it and
load the `koder-chrome` folder the same way. It connects to the address it
was downloaded from, but Koder cannot update it: the settings say when it is
out of date, and you download it again. File uploads do not work from
another computer, because that Chrome cannot read Koder's files.

Chrome shows a "started debugging this browser" bar while Koder controls a
tab, and the extension cannot reach `chrome://` pages.

Without the extension, `auto` uses remote debugging, in Chrome 144 and newer:
allow it once at `chrome://inspect/#remote-debugging`, and Chrome then asks you
to allow each connection Koder makes, which means after every Koder restart.
`auto` prefers the extension once it has connected, and waits up to 40 seconds
for it to come back after a restart. `extension` uses only the extension. An
address connects to a Chrome started with `--remote-debugging-port`; Koder must
then run on the same machine as that Chrome unless you forward its port.

In your Chrome, Koder opens tabs of its own and uses only those and the
popups they open. It does not list, read or close your tabs; with the
extension it cannot even see them, and its tabs are grouped as "Koder". Its tabs open
in the background, so the tab you are looking at stays in front; Chrome
slows timers in background tabs, which can make pages that animate or poll
slower. When Koder
disconnects (on stop, restart or a settings change) it closes its own tabs
and leaves Chrome running. Downloads go wherever your Chrome puts them, so
the browser's download tools see none. The agent acts with your logins on
every site, so use this for chats you trust.

## Quick Start

Download the latest Linux x64 or Linux arm64 build from GitHub Releases:

```bash
chmod +x koder-rNNNN-linux-amd64
./koder-rNNNN-linux-amd64 serve
```

Or build from source:

```bash
git clone https://github.com/lkarlslund/koder.git
cd koder
scripts/build-koder
.bin/koder serve
```

By default, Koder binds to a local ephemeral port and opens your browser. To choose the address or keep the browser closed:

```bash
koder serve --web-bind 127.0.0.1:8080
koder serve --nobrowser
```

To expose the Android voice endpoint on your LAN, bind Koder to the LAN and
set a dedicated bearer token:

```bash
KODER_VOICE_TOKEN='replace-with-a-long-random-token' \
  koder serve --web-bind 0.0.0.0:7979 --nobrowser
```

The Android client connects to `ws://<computer-address>:7979/voice/v1`. Do not
expose an unencrypted `ws://` endpoint beyond a trusted private network.
Android streams microphone and playback PCM; Koder performs STT and TTS through
the OpenAI-compatible providers selected in `[voice]`. See the
[Android setup](clients/android/README.md),
[as-built architecture](docs/voice-architecture.md), and
[voice.v1 contract](protocol/voice/v1/README.md).

Use a separate data directory when testing another instance:

```bash
koder --data-dir /tmp/koder-test serve --web-bind 127.0.0.1:7980 --nobrowser
```

Check configuration and provider connectivity:

```bash
koder doctor
```

## Providers And Models

Koder does not require a specific hosted service. Configure providers in Preferences or in `config.toml`, then choose the default model in the UI.

Example local `llama.cpp` provider:

```toml
[defaults]
provider_id = "local-llama"
model_id = "qwen3-coder"

[compaction]
auto_at_percent = 85
use_chat_model = true

[providers.local-llama]
kind = "openai-compatible"
name = "Local llama.cpp"
base_url = "http://127.0.0.1:8888/v1"
stream = true
timeout = "10m"

[[models]]
provider_id = "local-llama"
model_id = "qwen3-coder"
context_window = 32768
```

When the chat's own model compacts, Koder asks for the summary at the end of the chat's own request, so a provider with prompt caching (such as `llama.cpp`) processes only the new message instead of the whole history. A separate compaction model, or a context with less than 16K tokens free, uses a separate summary request that is processed from scratch.

Detected models are read-only. If a model needs special request settings, create a custom model from it and edit the JSON request options in the model dialog. Koder can use separate models for chat, compaction, thinking helpers, and TTS when that is useful.

## How It Works

Each session has its own repository root, chats, settings, permissions, transcript, and file watcher. The browser UI talks to the local Koder process over HTTP and WebSocket. The Koder process talks to the selected model provider and executes approved local tools.

The model sees a structured tool surface instead of a vague shell-only environment:

| Area | Tools and behavior |
| --- | --- |
| Repository understanding | `read`, `glob`, `grep`, code search, file tree browsing, image viewing |
| Editing | targeted `edit`, explicit full-file `write`, post-edit diagnostics where supported |
| Execution | shell commands, long-running exec sessions, command output capture, exit codes |
| Planning | milestones, tasks, status updates, planning board, controlled sub-chats |
| Context | context tracking, compaction, image-capability checks, prompt-progress diagnostics |
| Browser and extensions | Native shared Chrome automation, web fetch/search, MCP tools, skills, markdown and Mermaid validation |

## Feature Highlights

| Feature | What it is for |
| --- | --- |
| Browser-native multi-session workspace | Keep several repositories, chats, and investigations open in one local process without pretending everything is one terminal buffer. |
| Shared human/agent planning board | Milestones and tasks are editable by both the user in the UI and the model through tools, so planning state is not trapped in chat prose. |
| Controlled background execution chats | Let an orchestrator chat stay in charge while scoped sub-chats execute work, with limits on concurrent non-idle child chats. |
| Descriptive chat status | Chats can publish a durable objective, phase, blocked flag, and optional progress independently of runtime states such as reasoning, streaming, or idle. |
| Queue, steer, and send-now controls | Add normal queued messages, steer a running turn, promote/demote queued messages, or abort the current turn and send a new instruction immediately. |
| Visual artifact feedback loop | Browse rendered markdown, Mermaid diagrams, images, and generated files so both user and model can iterate on visual output, not just raw text. |
| Native shared browser automation | Drive one visible authenticated Chrome profile with chat-owned tabs, snapshots, interactions, screenshots, console and network inspection. Screenshots flow directly into model vision and the UI without Node.js or workspace temp files. |
| Local model diagnostics | Detect `llama.cpp` context/slot behavior, show prompt-progress/cache signals, and expose provider HTTP traces when cache reuse or streaming looks wrong. |
| Custom model variants | Create derived models with custom request JSON, defaults, TTS settings, thinking settings, and compaction choices without changing the backing provider. |
| Explicit sandbox safety controls | Permissions, network policy, workspace access, and model choices remain session-scoped; a separate global folder allowlist can expose narrowly selected caches or SDKs to every sandbox. |
| Inspectable persistence and debug API | Local transcripts, tool output, approvals, planning data, events, and HTTP traces remain available for review and troubleshooting after long runs. |

## Requirements

- Linux x64 or Linux arm64 for release binaries.
- Go toolchain when building from source.
- At least one OpenAI-compatible model provider.
- `rg` is optional; search falls back to a Go implementation when ripgrep is unavailable.
- `bwrap` is currently required for sandboxed shell command execution on Linux.
- Chrome or Chromium and `bwrap` are required for native browser automation. Node.js and Playwright are not runtime dependencies.
- macOS and Windows can run the web UI and non-shell features, but shell sandboxing is currently Linux-oriented.

Folders such as `~/.cache` or `~/go/pkg/mod` can be shared without exposing the rest of the home directory under **Settings → Access → Folders shared with every session**. Each grant is independently read-only or read-write, applies to existing and new Koder and Codex chats, and can also be configured with `[[global_mounts]]` entries in `config.toml`. A session's own access (its project folder, home, and session folders) overrides shared folders: a project inside a read-only shared `/storage` stays writable, and a session folder overrides a shared one at the same or a deeper path. Within each, the most specific path wins.

## Useful Commands

```bash
koder serve
koder --data-dir /tmp/koder-test serve
koder serve --web-bind 127.0.0.1:8080
koder serve --nobrowser
koder doctor
koder doctor --provider local-llama --model qwen3-coder
koder doctor --tts
koder debug info
koder debug tail --session <session-id> --url http://127.0.0.1:7979
koder session --help
koder skill --help
koder version
```

## Upgrading A Running Service

Send Koder `SIGUSR2` to make it exit once it is idle. Koder waits until no
chat is running, queued or waiting for approval and no exec session is running,
then shuts down cleanly and exits 0. A systemd unit with `Restart=on-failure`
then stays stopped.

`scripts/koder-upgrade NEW_BINARY [TARGET] [UNIT]` upgrades a systemd user
service using that signal:

1. It checks that the new binary runs `version`.
2. It sends `SIGUSR2` and waits for the service to stop.
3. It keeps the old binary as `TARGET.prev`, moves the new one into place and
   starts the service.

`TARGET` defaults to `~/.local/bin/koder` and `UNIT` to `koder.service`.

To upgrade by dropping a binary at `~/.local/bin/koder.new`:

1. Copy `scripts/koder-upgrade` to `~/.local/bin`.
2. Copy `scripts/systemd/koder-upgrade.path` and `koder-upgrade.service` to
   `~/.config/systemd/user`.
3. Run `systemctl --user enable --now koder-upgrade.path`.

After that, `scp koder host:.local/bin/koder.new` is enough. A binary that does
not run is renamed `koder.new.rejected`.

## Debug API

Koder exposes debug endpoints on the same web server as the UI. If the UI is running at `http://127.0.0.1:44323`, the debug API is under `http://127.0.0.1:44323/debug`.

Useful endpoints include:

- `/debug/runtime`
- `/debug/sessions`
- `/debug/sessions/<id>/transcript`
- `/debug/sessions/<id>/events`
- `/debug/chats`
- `/debug/http`

See [docs/debug-api.md](docs/debug-api.md) for details.

## Build

For normal local development:

```bash
go test ./...
go build ./cmd/koder
```

For release-style build metadata in `koder version` and the debug API:

```bash
scripts/build-koder
```

That injects version, commit, dirty state, and build time into the binary with Go linker flags.
