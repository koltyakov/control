# Control

<p align="center">
  <img src="./assets/logo.png" alt="Control logo" width="220" />
</p>

<p align="center">
  <a href="https://github.com/koltyakov/control/releases/latest"><img src="https://img.shields.io/github/v/release/koltyakov/control" alt="Latest release" /></a>
  <a href="https://github.com/koltyakov/control/actions/workflows/ci.yml"><img src="https://github.com/koltyakov/control/actions/workflows/ci.yml/badge.svg" alt="CI status" /></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/koltyakov/control" alt="MIT licence" /></a>
</p>

Control lets your AI agent work across your Windows, Linux, and macOS machines. Give each machine a name, then tell Claude Code, Codex, OpenCode, or another MCP client what you need:

> Wake `win-build`, build the release, and tell me if any tests fail.

> Encode yesterday's recording on `video-pc` and copy the result to `nas`.

Use it to reach the machine a job needs. Your agent can run commands there, copy files, drive desktop apps and browsers, and open services on that machine's network.

Control is self-hosted. Each account has a private fleet. You can run your agent on one computer and reach the others without SSH.

[Get started](#get-started) · [What you can ask](#what-you-can-ask-your-agent) · [Permissions and limits](#permissions-and-limits) · [Documentation](#documentation)

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="./assets/console-overview-dark.png" />
    <img src="./assets/console-overview-light.png" alt="Fleet overview showing gateway health and four machines with their status, connections, CPU, memory, and disk usage" width="820" />
  </picture>
</p>

<p align="center"><em>The web console shows three active operations on render-windows.</em></p>

## Get started

1. [Set up a gateway](docs/gateway.md) or ask your gateway operator for the URL and your account key.
2. On your main computer, [install Control and sign in](docs/installation.md#install-the-orchestrator-cli-and-ai-integrations). [Connect your AI client](docs/installation.md#mcp-and-skills) through MCP and restart it.
3. [Add a worker](docs/installation.md#add-a-machine) for each machine that will run jobs. Give it a name and run the one-time installer on that machine.

Try asking your agent:

> Which machines are online? Which one has the most free disk space?

You can also see your fleet in the [web console](docs/console.md) at your gateway URL. If a machine is missing, see [connection diagnostics](docs/connections.md#diagnose-a-connection).

## What you can ask your agent

> The API on `vps` started returning 502s after yesterday's deploy. Check the service logs and compare its config with `staging`. What changed?

Your agent contacts the AI provider from your laptop. The VPS only needs Control and the tools for the job. Even if its VPN blocks the model API, you can still work there as long as the VPS can reach your gateway.

### Reach services on another network

| Goal | Try asking |
| --- | --- |
| [Open a remote dev server](docs/tunnels.md) | The app is running on port 3000 on `dev-box`. Give me a local URL I can open on my laptop. |
| [Test a local app remotely](docs/installation.md#standalone-cli-and-mcp) | Open my laptop's dev server in Chrome on `win-build` and check whether the layout breaks there. |
| [Reach a private web console](docs/tunnels.md) | Open my home router's admin page through `home-pc`. Keep it accessible only from this laptop. |
| [Chrome via an HTTPS proxy](docs/tunnels.md#https-proxies-over-http2) | Launch a separate Chrome profile on my Mac and route its traffic through `office` so I can test the intranet. |
| [Use the worker's VPN](docs/tunnels.md#socks-proxies) | Start a SOCKS5 proxy through `office` so I can reach several internal services without connecting my laptop to the VPN. |

### Use apps where they're installed

Set up the automation tool or [MCP server](docs/protocol.md#ai-cli-and-mcp-configuration) on the worker that runs the app. Your agent can use it from another machine.

| Goal | Try asking |
| --- | --- |
| [Use Power BI on Windows from a Mac](https://github.com/microsoft/powerbi-modeling-mcp) | Use the Power BI MCP server on `win-bi` to check the Gross Margin measure in the open Sales model. Why is the total blank? |
| [Desktop automation (RPA)](docs/desktop.md) | Use agent-desktop on `win-office` to open the accounting app, export last month's invoices as CSV, and send the file back here. |
| [An existing Chrome tab](https://github.com/koltyakov/browser-bridge) | Use Browser Bridge in the Chrome window I enabled on `office`. In the Reports tab, filter by region and export the results. |
| [A new browser session](docs/browser.md) | Use agent-browser to open the internal portal on `office`. Let me sign in, then download the monthly report. |
| [A live view of the whole desktop](docs/screen.md) | Show me the screen of `office` so I can operate it myself. |

### Manage and test across machines

> Apply OS and package updates to all my Linux workers, one at a time. Tell me which ones need a reboot.

> Install Nginx on `server-b`, copy the site configuration from `server-a`, and validate it before reloading.

> Run Varro's AI and fuzzy tests in real VS Code instances on Linux, Windows, and macOS. Collect the logs on `nas` and show me which failures are specific to one platform.

> If the VPN on `office` drops, have `notifier` send me a Telegram message. Let me know when it's back up, too.

Save instructions for repeat jobs in [runbooks](docs/runbooks.md). For ongoing alerts, ask your agent to set up a [monitor and subscription](docs/events.md#send-a-telegram-message-when-a-vpn-drops). Both run on the workers.

## Permissions and limits

**Commands run with the worker's OS permissions.** Control doesn't sandbox them. An AI agent using your login can run the same commands you can.

- You can [limit which workers your agent can reach](docs/console.md#lock-worker-access) and use [Control Vault](docs/vault.md) to approve individual sessions.
- Workers can discover each other. Running a command on another worker requires a [grant for that exact instruction](docs/delegation.md).
- [Worker-local secrets](docs/secrets.md) let you refer to credentials by name. Control [masks values in text output](docs/secrets.md#what-this-protects), but unrestricted commands on the worker can read the unencrypted store.
- [Event rules](docs/events.md#standing-records-outlive-their-creator) can run while you're offline. Revoking the key that created them doesn't remove them.

Keep account keys and gateway state out of workers' reach, and keep the local API on loopback. See [security boundaries](docs/principles.md#authority-is-explicit-at-the-destination).

## Architecture

![The browser opens the web console over HTTPS. The client and workers connect to the gateway and exchange work and files over encrypted peer connections.](./assets/architecture.svg)

The orchestrator coordinates work through the CLI or MCP. Workers execute the jobs. A single gateway manages fleet membership, machine names, and software distribution. Control doesn't support gateway clustering or public signup.

Peers try a direct WebRTC connection first. If that fails, the gateway relays the encrypted traffic over WebSockets. Peers verify each other's identity with mutual TLS on both paths.

## Documentation

- [Installation and enrollment](docs/installation.md) · [Users and private fleets](docs/users.md) · [Managed updates](docs/updates.md) · [Gateway behind expose](docs/expose.md)
- [Prepare a Linux machine for agents](docs/agent-machines.md) with an audit and a setup skill
- [Dashboard](docs/dashboard.md) · [Remote terminals without SSH](docs/protocol.md#interactive-shells) · [Wake-on-LAN](docs/wake.md) · [File uploads and downloads](docs/uploads.md) · [Clipboard](docs/clipboard.md)
- [Configuration and protocol](docs/protocol.md) · [Worker proxies](docs/gateway-proxy.md) · [Streaming](docs/streaming.md) · [Workflow examples](examples)
- [Architecture](docs/architecture.md) · [Terminology](docs/terminology.md) · [Engineering principles](docs/principles.md) · [Design decisions](docs/decisions.md)
- [Build and test](docs/testing.md#local-development-commands) · [Docker Compose test fleet](docs/testing.md#keep-a-deployment-for-debugging) · [Contributor guide](AGENTS.md)

## Licence

[MIT](LICENSE)
