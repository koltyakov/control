# Control

<p align="center">
  <img src="./assets/logo.png" alt="Control logo" width="220" />
</p>

<p align="center">
  <a href="https://github.com/koltyakov/control/releases/latest"><img src="https://img.shields.io/github/v/release/koltyakov/control" alt="Latest release" /></a>
  <a href="https://github.com/koltyakov/control/actions/workflows/ci.yml"><img src="https://github.com/koltyakov/control/actions/workflows/ci.yml/badge.svg" alt="CI status" /></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/koltyakov/control" alt="MIT licence" /></a>
</p>

Control is a self-hosted tool for running jobs on your Windows, Linux, and macOS machines. Pick a machine by name in your terminal or ask an AI agent like Claude Code, Codex, or OpenCode:

> Build the release on `win-build` and tell me if any tests fail.

> Encode yesterday's recording on `studio` and copy the result to `nas`.

Once `studio` accepts the task, you can close your laptop. The job keeps running on `studio`. When you come back, ask how it went or check the logs yourself.

Your machines connect to a gateway you run. Each account has its own private fleet. You don't need an SSH server on each machine.

[Get started](#get-started) · [Connect an AI client](#4-connect-an-ai-client) · [Examples](#examples) · [Permissions and limits](#permissions-and-limits)

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="./assets/console-overview-dark.png" />
    <img src="./assets/console-overview-light.png" alt="Fleet overview showing gateway health and four machines with their status, connections, CPU, memory, and disk usage" width="820" />
  </picture>
</p>

<p align="center"><em>The web console shows three active operations on render-windows.</em></p>

## Get started

You'll need a gateway URL and an account key. Ask your gateway operator for both, or follow the [Linux VPS guide](docs/gateway.md) to set up HTTPS and create your first account. If you already use expose, see the [expose guide](docs/expose.md).

Want to try Control locally first? The [Docker Compose test fleet](docs/testing.md#keep-a-deployment-for-debugging) runs a gateway and three workers.

### 1. Install the CLI and log in

Install the command-line tool on the computer you'll use to start jobs. You only need [local worker setup](docs/installation.md#configure-the-main-host-once) if you also want to run jobs there.

Linux or macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/koltyakov/control/main/scripts/install.sh | sh
```

Windows:

```powershell
powershell.exe -NoProfile -c "irm https://raw.githubusercontent.com/koltyakov/control/main/scripts/install.ps1|iex"
```

On Windows, open a new terminal after installation. On Linux or macOS, add `~/.local/bin` to your `PATH` if needed.

Replace the URL below with yours and enter your account key at the prompt. If you're already logged in as the gateway operator, [switch to your own account](docs/gateway.md#6-provision-the-first-fleet).

```sh
control login --gateway https://control.example.com
control machines --compact
```

If your fleet already has an online worker, [run your first command](#3-run-your-first-command) using its name.

### 2. Add a worker

A worker is a machine that runs your commands. On the computer where you just logged in, create an invitation for a worker named `studio`. Choose `linux`, `windows`, or `macos` to match the worker:

```sh
control machines add studio --platform linux --service user
```

Copy the one-time command that Control prints. Run it **on the worker** in Bash on Linux or macOS, or in PowerShell on Windows. The invitation expires after 15 minutes by default. The worker doesn't need your account key.

With `--service user`, commands run as the user who installed the worker. The worker may stop at logout. For boot-time startup, see [User, System, and Hybrid options](docs/installation.md#choose-a-startup-context).

### 3. Run your first command

Back on your computer, check that `studio` shows `"online": true`, then ask it for its hostname:

```sh
control machines --compact
control exec studio -- hostname
```

Look for `"state": "succeeded"` and the worker's hostname in `result.stdout`. The hostname can differ from the name you chose in Control.

If you can't reach the worker, run [`control doctor studio`](docs/connections.md#diagnose-a-connection) to check your login, gateway, and connection.

### 4. Connect an AI client

If you use an AI client, connect it to Control through MCP on the computer where you logged in. For Claude Code, run:

```sh
control install-mcp claude
```

You can also install a local copy of the [Control skill](docs/installation.md#mcp-and-skills) with `control install-skill claude`. It teaches your agent how to use the CLI.

For other clients, replace `claude` in either command with `opencode`, `codex`, `cursor`, `copilot`, `windsurf`, `antigravity`, or `agents`.

Restart your AI client and try:

> Which machines are online? How much free disk space does `studio` have?

The agent uses your saved login and can see what each worker can run. You can give it [runbooks](docs/runbooks.md) for repeatable jobs and [limit which workers it can access](docs/console.md#lock-worker-access).

## Examples

### Start a long job and check on it later

Suppose `studio` has FFmpeg installed and a recording at `/media/talk.mov`. Use `--detach` to get your prompt back as soon as the worker accepts the job:

```sh
control exec studio --detach --id encode-42 --timeout 4h -- ffmpeg -n -i /media/talk.mov /media/talk.mp4
```

Use the task ID to check progress or follow the logs:

```sh
control task get studio encode-42
control task logs studio encode-42 --follow
```

Press Ctrl+C to stop following the logs. To stop the job itself, run `control task cancel studio encode-42`.

If you lose the connection during submission, check the same ID before starting another job. Control never automatically reruns an interrupted task. Use a new ID for each new job. See [task recovery and retention](docs/protocol.md#bounded-task-results-and-recovery).

### Open your local dev server on another machine

If your app runs on port 3000 on your laptop, start a reverse tunnel there:

```sh
control tunnel studio 127.0.0.1:3000 --reverse --listen 127.0.0.1:3000
```

Open `http://localhost:3000` in a browser on `studio`. Press Ctrl+C on your laptop to close the tunnel. To keep a tunnel open after you exit, see [persistent tunnels](docs/tunnels.md).

### Run a workflow across machines

The [sample workflow](examples/workflow-task.json) generates a test clip on `source` and encodes it on `worker`. The clip travels between the workers without passing through your laptop.

If your fleet has machines named `source` and `worker` with FFmpeg installed, run this from the repository root:

```sh
control task start source --wait "@examples/workflow-task.json"
```

You can also [choose workers by label](docs/protocol.md#target-selection-and-fan-out) or [run a step on every matching machine](examples/workflow-fanout-task.json).

### More things to try

| Goal | Start here |
| --- | --- |
| See which machines are busy | Run [`control dashboard`](docs/dashboard.md) or open the [web console](docs/console.md) at your gateway URL. Set a separate browser password with `control console password`. |
| Open a remote terminal | [Enable interactive shells](docs/protocol.md#interactive-shells), then run `control shell studio -- bash` for a Linux or macOS worker, or `control shell studio -- powershell` for Windows. |
| Send a file to a worker | Run `control upload start studio ./clip.mov clip.mov` to [upload a file](docs/uploads.md) or [paste from your clipboard](docs/clipboard.md). |
| Wake a sleeping computer | Set up [Wake-on-LAN](docs/wake.md) with another worker on the same network. |
| Export a report after signing in | Set up [browser automation](docs/browser.md) or [desktop automation](docs/desktop.md) on the worker. |
| Get notified when a VPN drops | [Set up a monitor and a Telegram notification](docs/events.md#send-a-telegram-message-when-a-vpn-drops). |

## Permissions and limits

**Commands run with the worker's OS permissions.** Control doesn't sandbox them. An AI agent using your login can run the same commands you can.

- Each worker's `allow` rules limit which operations a caller can use. [Control Vault](docs/vault.md) lets you require approval for local CLI and MCP sessions.
- Workers can discover each other, but one can only run a command on another with a [revocable grant for that exact instruction](docs/delegation.md).
- [Worker-local secrets](docs/secrets.md) let you refer to credentials by name. Control [masks values in text output](docs/secrets.md#what-this-protects), but unrestricted commands on the worker can read the unencrypted store.
- [Event rules](docs/events.md#standing-records-outlive-their-creator) can run while you're offline. Revoking the key that created them doesn't remove them.

Keep account keys and gateway state out of workers' reach, and keep the local API on loopback. See [security boundaries](docs/principles.md#authority-is-explicit-at-the-destination).

## Architecture

![The browser opens the web console over HTTPS. The client and workers connect to the gateway and exchange work and files over encrypted peer connections.](./assets/architecture.svg)

The orchestrator coordinates work through the CLI or MCP. Workers execute the jobs. A single gateway manages fleet membership, machine names, and software distribution. Control doesn't support gateway clustering or public signup.

Peers try a direct WebRTC connection first. If that fails, the gateway relays the encrypted traffic over WebSockets. Peers verify each other's identity with mutual TLS on both paths.

## Updates

Run `control update` to update your CLI from GitHub Releases. The gateway [updates workers](docs/updates.md) when they're idle. Offline workers catch up when they reconnect.

## Build and test

Control builds as a single Go binary without CGO. To build from source, use Go 1.27.5 or newer:

```sh
make build
make fmt-check
make lint
make check
```

Run `make install` to install your build. With Docker Compose, `make test-compose` tests a gateway and three workers over both direct and relayed connections. See [testing](docs/testing.md) and the [contributor guide](AGENTS.md).

## Documentation

- [Installation and enrollment](docs/installation.md) · [Users and private fleets](docs/users.md) · [Installing through a worker proxy](docs/gateway-proxy.md)
- [Configuration and protocol](docs/protocol.md) · [Connection tests](docs/connections.md) · [Streaming](docs/streaming.md) · [Examples](examples)
- [Architecture](docs/architecture.md) · [Terminology](docs/terminology.md) · [Engineering principles](docs/principles.md) · [Design decisions](docs/decisions.md)

## Licence

[MIT](LICENSE)
