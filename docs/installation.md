# Installation and machine enrollment

[README](../README.md) · [Protocol](protocol.md) · [Managed updates](updates.md) · [Testing](testing.md)

Use [orchestrator machine](terminology.md) for the coordinating host, worker for a node receiving work, and client, node, and gateway for the components. A main host is an installation convenience, not a separate runtime type.

For the gateway itself, follow [install a gateway on a Linux VPS](gateway.md). It covers the verified binary, private superuser key, dedicated service account, systemd, HTTPS, and account provisioning. The steps below install an orchestrator client or worker, not a gateway.

## Install the orchestrator CLI and AI integrations

1. Install the native binary using the Linux/macOS or Windows command under [install the host CLI](#install-the-host-cli). Unix defaults to `~/.local/bin/control`; Windows defaults to `%LOCALAPPDATA%\Programs\control\control.exe`. Add the Unix directory to PATH if needed, or open a new Windows terminal after installation. If Windows resolves its unrelated `System32\control.exe`, invoke the installed executable by its full path.
2. Get your own account key from the gateway operator. Run `control login --gateway https://YOUR_GATEWAY` and enter it at the hidden prompt. Do not use a common worker key for execution.
3. Install MCP, the CLI skill, or both for your AI client. For OpenCode, run `control install-mcp opencode` and `control install-skill opencode`, then restart OpenCode. Use `codex` for OpenAI Codex, `claude` for Claude Code, or `agents` for a generic `.agents` layout. The release installer already installs the OpenCode skill. See [commands for each client and file locations](#mcp-and-skills).
4. Verify with `control machines` and `control call WORKER node.describe`. A client needs no `control setup`, local service, or enrolled machine to execute remotely.

```sh
control login --gateway https://control.example.com
control install-mcp opencode
control install-skill opencode
control machines
```

Only use `control setup --name main --client opencode` if this orchestrator machine should also execute requested work as a node. On Windows, default setup needs Administrator PowerShell; `--service user` selects login startup instead.

## Install workers on each platform

Create invitations on the logged-in orchestrator, then run each generated command on the corresponding target:

```sh
control machines add win-worker --platform windows --service user
control machines add mac-worker --platform macos --service user
control machines add linux-worker --platform linux --service system
```

| Target | Where to run the generated command | Startup and requirements |
| --- | --- | --- |
| Windows | PowerShell under the intended user's account | User mode creates a limited login task; UAC approval is requested separately for executable-scoped firewall rules. System mode requires Administrator PowerShell and runs as LocalService. |
| macOS | Bash from the intended user's terminal | User mode installs a LaunchAgent and depends on the login session. System mode uses sudo, installs a root LaunchDaemon, and has no interactive desktop access. |
| Linux | Bash on the target | User mode uses systemd's user manager; linger is needed for logout/reboot persistence. System mode uses sudo and a root systemd service. |

Unix targets need Bash, curl or wget, CA certificates, and a SHA-256 tool such as `sha256sum` or `shasum`. Windows needs Windows PowerShell and HTTPS access. All targets need outbound access to the gateway; they need no inbound SSH port for Control operation. Configure application/provider dependencies on the worker separately. GUI tools require a desktop session and the [platform permissions](desktop.md#enable-on-a-worker).

The invitation pins verified binaries for both amd64 and arm64; the installer selects the target architecture. The gateway needs a selected bundle covering the chosen OS. Commands expire after 15 minutes by default, so generate a fresh invitation if needed. Do not log the installation URL, which is a temporary credential. Workers do not need the orchestrator's account key or a separate `control login`.

Verify from the orchestrator:

```sh
control machines
control call win-worker node.describe
control call mac-worker node.describe
control call linux-worker node.describe
```

Use `auto` or omit the name for target-hostname naming. See [add a machine](#add-a-machine) for replacement/recovery and [startup context](#choose-a-startup-context) before selecting system mode or migrating an existing installation.

## Install the host CLI

Linux or macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/koltyakov/control/main/scripts/install.sh | sh
```

Windows, from PowerShell, CMD, or Bash:

```powershell
powershell.exe -NoProfile -c "irm https://raw.githubusercontent.com/koltyakov/control/main/scripts/install.ps1|iex"
```

The scripts download a prebuilt binary from GitHub Releases. They check its SHA-256 against metadata from the same release tag, then install it for the current user. No Go toolchain is needed. The Unix script needs `curl` and either `sha256sum` or `shasum`. Defaults are `~/.local/bin/control` on Unix and `%LOCALAPPDATA%\Programs\control\control.exe` on Windows. The PowerShell script adds the directory to its own session and saved user PATH, not the calling shell. Open a new terminal after installation; other applications may need a new login session to receive it. On Unix, add `~/.local/bin` to PATH if needed.

The release scripts, `make install`, and `control install-self` also install the bundled Control skill at `~/.config/opencode/skills/control/SKILL.md`, or under `XDG_CONFIG_HOME` when set, together with its sibling `references/` directory. OpenCode does not need to be installed yet. Reinstallation refreshes Control-managed skill files and refuses to overwrite an unmanaged core or bundled reference file. This needs no gateway login or local node and does not configure MCP. Restart OpenCode to load the skill; use `control install-mcp opencode` separately if needed.

`make install` also refreshes existing Control-managed global skill bundles for other supported clients using the new build. It skips missing or unmanaged copies and leaves project-local skills alone. To refresh a project-local copy, run `control install-skill CLIENT --project DIR`.

Set `CONTROL_INSTALL_DIR` to change the executable directory, `CONTROL_VERSION` to select a release tag, or `CONTROL_RELEASE_REPO` to select another repository. The scripts require published release assets. Before publishing a release, use `make build` and run `bin/control setup` from a checkout.

After installation, run `control update` to update the CLI in place, or `control upgrade` as an alias. `control update --version TAG` selects a release. This command needs no gateway login; running nodes use the gateway's separate managed rollout. Older binaries without this command need a current build or a one-time reinstall. See [CLI updates](updates.md#update-the-local-cli).

### Shell completion

`control completion bash|zsh|fish|powershell` prints a completion script for commands, subcommands, and their flags. Installers do not change shell profiles; add one line yourself:

| Shell | Load in the current shell or profile | Or save once |
| --- | --- | --- |
| bash | `eval "$(control completion bash)"` in `~/.bashrc` | `~/.local/share/bash-completion/completions/control` |
| zsh | `source <(control completion zsh)` in `~/.zshrc`, after `compinit` | `_control` in a directory on `$fpath` |
| fish | `control completion fish \| source` | `~/.config/fish/completions/control.fish` |
| PowerShell | `control completion powershell \| Out-String \| Invoke-Expression` in `$PROFILE` | |

The bash script works with or without the bash-completion package and with macOS bash 3.2, which cannot `source <(...)`. By default the script covers only the commands help shows to every credential, so printing it needs no login and never contacts the gateway. `--login` instead uses the same role lookup as `control help`, adding fleet commands for an account key and gateway administration for the superuser. That lookup contacts the gateway, so save its output to a file instead of generating it at every shell start, and regenerate it after `control login` or a CLI update. Machine names are not completed, because that would query the gateway on every Tab press.

## Log in once

```sh
control login --gateway https://control.example.com
```

Enter your gateway account key at the hidden prompt. Login validates it through `/v1/auth` before atomically saving the URL and key in `admin.json` under the Control user configuration directory. On Unix, the file uses `0600` permissions. Failed credential validation leaves existing credentials intact. Repeating login for the same gateway revalidates the saved key without prompting. Use `--api-key` or `--key-stdin` to select a replacement key.

A superuser login also persists gateway-scoped update authorization in `update-admin.json`. A later normal account login does not erase it. `make update` reuses this authorization without asking for a key; an ordinary account alone still lacks gateway-wide update permission. See [development updates](updates.md#push-from-a-development-machine).

For automation, pipe a key into `control login --gateway URL --key-stdin`. Login also accepts `--api-key` or the existing credential environment variables. `--help` and usage errors name those variables but never print their values. Ctrl-C at a hidden prompt ends the command and restores the terminal. Subsequent gateway commands use the saved login without a local node. Use `control keys create NAME --role orchestrator-enroll` for a single key that can enroll a machine with `control setup`, discover peers and run CLI/MCP work. Use `--role orchestrator` for discovery and work without enrollment. Both support tunnels, Wake-on-LAN and [Control Vault](vault.md). Creating installation invitations with `control machines add` requires a fleet administrator.

## Standalone CLI and MCP

To require explicit approval of local CLI and MCP callers, use [Control Vault](vault.md). It is opt-in; ordinary standalone login follows below.

After `control login`, remote commands work without `control setup` or a running local service when the gateway and target nodes support client sessions:

```sh
control exec worker -- hostname
control call worker node.describe
control system worker
control mcp
```

Default CLI/MCP remote work uses the saved account login to open an outbound-only client session, even when a local node is running. Explicit `--api` or `CONTROL_API` selects only that node's local API, which cannot independently execute peer work. No authentication or application failure triggers a backend switch or replay. A redeemed installation key cannot open client sessions; unbound common-key clients permit discovery only. See [orchestrator authority and worker delegation](delegation.md).

The persistent owner identity is stored under `clients/<gateway-and-fleet-hash>/identity.key` in the Control configuration directory. It identifies the requesting client, not an enrolled machine. Each process generates a separate in-memory TLS key and signs its connection metadata with both keys. Client sessions have no execution API, capabilities, health reports, machine lifecycle, or managed binary updates. Optional TCP forward listeners run locally on the orchestrator, not as fleet execution providers. Clients never appear in `control machines`, dashboard machine counts, worker selection, or update participants. Immutable account ownership, client role, and transport-to-owner bindings are persisted. Routing metadata exists while connected and disappears when the process exits. Use `control update` for the CLI.

Upgrade the gateway and target nodes before using standalone mode. The gateway advertises `clientSessions` and `clientOwners` through `/v1/auth`, and compatible nodes advertise them in their directory records. Older gateways and nodes produce an upgrade error before work is sent; the CLI never falls back to enrolling a machine. New nodes remain compatible with older fleet-aware gateways. Gateway startup migrates the previous implementation's exact capability-free `cli-<identity-prefix>` registrations out of the machine catalog, preserving their identities and task ownership. See [client-session separation](decisions.md#d029-authenticated-client-sessions-are-not-fleet-machines), [concurrent owners](decisions.md#d030-concurrent-client-connections-with-stable-task-owners), and [database upgrades](users.md#persistence-and-upgrades).

Tasks and leases retain the same owner across client invocations, including concurrent CLI/MCP processes sharing this state directory. Keep it to recover them. The identity lock is held only during key loading or creation. The gateway defaults to 64 connected client processes per account, with additional global/account connection, handshake, identity-churn and packet budgets. Operators can configure positive limits; see [resource admission](protocol.md#gateway-resource-admission). Long-lived MCP clients avoid repeated transport-identity creation. Previous node-owned tasks keep their ownership and can be inspected through the executing node's local API; they are not reassigned. Account clients can aggregate peer activity without a local node. Calls require a target except `nodes.list`, `nodes.select`, and `activities.pool`. Artifact downloads and TCP tunnels use the client peer too.

Add `--raw` to print only the command's output and exit with its status, or `--follow` to see the output live. Use `control exec worker --detach --id job-001 --timeout 4h -- COMMAND ARG...` to return after durable acceptance. `control task logs worker job-001 --follow --offset 0` follows bounded logs until completion; stopping the follower or task wait leaves the task running. Use `control task cancel` to stop it. `control session` reports this process's role, stable owner ID, transport ID, and connections without adding a machine registration.

`control tunnel worker HOST:PORT --listen 127.0.0.1:PORT` stays open until cancelled. MCP exposes `control_forward_start`, `control_forward_list`, and `control_forward_stop`, with listeners owned by the MCP process rather than the individual tool call. `control_session` also lists that process's forwards. Forwards default to `127.0.0.1:0`; non-loopback listeners must be explicitly selected and expose the remote service to their local network. `control tunnel worker --socks` instead runs a local SOCKS5 proxy through `worker`; see [SOCKS proxies](tunnels.md#socks-proxies). See [forwarding semantics and limits](protocol.md#orchestrator-sessions-and-forwards).

Use `control tunnel start worker HOST:PORT --listen 127.0.0.1:PORT --id NAME` for a retained tunnel that outlives the invoking client. Its first start installs a separate profile-scoped user tunnel service without enrolling a node. `tunnel list` inspects state; `tunnel dispose NAME` durably removes it. Optional `--ttl` preserves a fixed expiry across reconnects and restarts. User-manager availability and login requirements apply to automatic restoration. Explicit local API routing is unsupported. See [persistent tunnel startup, private credentials, and recovery](tunnels.md).

To reach a dev server on your orchestrator from a remote browser, use `control tunnel worker 127.0.0.1:3000 --reverse --listen 127.0.0.1:3000`. Open `http://localhost:3000` on `worker`. MCP uses the same `node`, `address`, and `listen` with `reverse: true`. This requires `tcp.listen` permission and a receiving node with reverse-listener support. If using a local node API, upgrade that node too. Standalone clients need no local node. Closing the requesting process closes the remote listener, but leaves your dev server running.

Compatible nodes stream followed logs and negotiate TCP half-close. Older nodes retain polling or raw full-close behavior. Upgrading the gateway and both peers also enables `peerChannels`, which reuses one WebRTC carrier for control, bulk, and interactive traffic. `control session` reports lane/session counts. See [fleet streaming](streaming.md) for compatibility, limits, and remaining gaps.

## Configure the main host once

```sh
control setup --name main --client opencode
```

Setup reuses the gateway and account key saved by login. For first-time setup without login, supply `--gateway` and enter the account key at the prompt, or set `CONTROL_USER_KEY`. The gateway operator registers users with `control users create NAME`. Setup issues a common key for the host's node and saves the account credential separately for fleet management and orchestrator execution. A common `CONTROL_TOKEN` can set up a worker, but cannot initiate remote execution through MCP. The operator can use `CONTROL_SUPERUSER_KEY` to set up a host in the superuser key's own fleet. See [users and private fleets](users.md).

Setup creates a node configuration, identity, and workspace, installs background startup, and waits until the node is registered and online. On Windows, run setup in Administrator PowerShell for the default automatic system service, or use `--service user` for startup at your login under your normal user account. `--client` installs MCP plus the Control CLI skill. Restart the AI client to load the integration. Afterward, use the saved configuration:

```sh
control machines
control dashboard
control service status
control machines invites
```

New host profiles permit discovery from fleet members and execution from account-authenticated clients through the `@orchestrator` access selector. Worker installations also require account-client initiation or instruction-bound delegation. Local worker credentials never authorize independent peer execution. Existing restrictive host profiles need an explicit client-owner or `@orchestrator` rule before account clients can execute on that host. Other users cannot discover or connect to either hosts or workers. Keep account management credentials outside worker-accessible files; see [delegation and upgrade requirements](delegation.md).

`--listen 127.0.0.1:7332` changes the loopback API port. Setup refuses to overwrite an existing node configuration. Use `service start` to resume an existing installation and `install-mcp` or `install-skill` to add integrations.

## Add a machine

On the configured main host:

```sh
control machines add render-01 --platform windows
control machines add linux-worker --platform linux
control machines add mac-worker --platform macos
control machines add auto --platform windows
control machines add --platform linux
```

Or press `a` in `control dashboard`, enter a name, select the platform, and choose User context or System context. Enter `auto` or leave the name blank to use the target machine's hostname. The wizard creates the invitation and copies the command to the local clipboard. It keeps the command visible if copying fails and lets `c` retry without creating another invitation.

With `auto`, or an omitted CLI name, the installer reads `os.Hostname()` on the machine running the installation command. It does not use the orchestrator's hostname or OS username. The hostname is used unchanged and must satisfy the usual 1..63-character machine-name rules. The installer saves the resolved name in pending enrollment and signs it in the redemption proof. Retries keep that name even if the OS hostname changes. No name is reserved when an automatic invitation is created, so multiple automatic invitations can coexist. The gateway claims the resolved name transactionally at redemption; existing fleet names, client names, and explicit invitation reservations cannot be taken over. A collision fails without consuming the invitation, rather than appending a suffix. Use an explicit name if the hostname is invalid or already in use.

Automatic naming requires both a gateway and a pinned installer binary that support `autoName`. Generated automatic-name scripts pass `enroll --auto-name`, so older binaries reject the unknown option before modifying a local installation or consuming the invitation. Upgrade and publish compatible installers before using it. Explicit named invitations retain their existing proof format and replacement behavior.

Each CLI command prints a copy-and-run command for the target machine. Windows invitation commands use `irm 'URL'|iex` directly in the intended user's PowerShell. They do not start another `powershell.exe`, so the caller's existing elevation is retained and policies blocking child PowerShell processes do not block the loader. URLs use literal single-quoted PowerShell strings, including doubled apostrophes. `irm` is the alias for `Invoke-RestMethod`, which returns the gateway's plain-text script as one string. `iex` evaluates that complete string, preserving multi-line blocks. Open PowerShell first if using CMD or Git Bash. Linux and macOS use Bash. The script detects `amd64` or `arm64` on the target, including Apple Silicon under Rosetta. The default lifetime is 15 minutes. Advanced CLI callers can still pin `OS/ARCH` and override `--ttl` from one minute to 24 hours. `darwin` remains an alias for `macos`. `--json` returns the invitation ID, expiry, URL, command, and pinned assets.

If an older Windows invitation command reports a missing closing brace at line 1 of a multi-line block, run the following directly in PowerShell using its installation URL. This avoids launching a nested shell and evaluates the whole downloaded script. Use a fresh invitation if the original has expired:

```powershell
irm 'YOUR_INSTALLATION_URL'|iex
```

Run the printed command on the target under the intended user account on Windows. It checks the platform, downloads the pinned binary, verifies its checksum, creates a local identity and credential, redeems the invitation, and starts the node. Windows invitation scripts without an explicit context default to user-login startup and pass `--service user` explicitly, including when replacing a profile that previously used system startup. Windows checks startup and migration privileges before redeeming the invitation. It reports success only after the node is registered and online. The machine then appears in `control machines` and the dashboard.

Generated machine installers first look for a matching local binary in the current directory, its `bin` subdirectory, the configured or default installation directory, and PATH. They accept both `control` or `control.exe` and the platform-specific release filename in the current directory or `bin`. A matching copy avoids the binary download during enrollment, re-enrollment, and installer-based startup-context changes. Copies are verified against the invitation's pinned SHA-256 before execution; a shared version label alone does not override a different checksum. Missing, unreadable, or mismatched candidates fall back to the pinned download.

Windows machine and release installers suppress PowerShell progress rendering only inside each download's child scope. The caller's progress preference remains unchanged after successful or failed requests; checksum verification and download errors are unchanged.

A new Windows user-login startup task needs no account password or elevation. Generated worker installers separately request UAC elevation for [firewall setup](#windows-firewall) before starting the node; user-mode nodes remain non-elevated. Switching an existing system service to user startup requires Administrator PowerShell under that same user account. The invitation's pinned binary must support user-login mode and the installer's `--firewall` enrollment option. Select System context in the wizard or use `machines add --service system` for boot-time startup. For invitations without an explicit context, setting `$env:CONTROL_SERVICE_MODE = 'auto'` before running the command in Administrator PowerShell also selects a system service; `user` or `process` environment selections are preserved. The script does not change that variable in the caller's session. Direct `control setup` retains its system-service default; direct `control enroll` without an override retains the saved startup mode.

On an already registered machine, a new invitation replaces the enrollment in the selected local profile, even when the invitation uses a different name. The installer stops the existing node, rotates its enrollment credential, updates its name, and restarts it. The gateway keeps one directory entry with the same identity and revokes previous invitation credentials. The profile's workspace, task/artifact state, providers, access rules, and local API port are retained. Stopping the node interrupts running work. Replacement requires the same gateway and fleet; use the same OS user and `CONTROL_HOME` or `CONTROL_CONFIG` as the existing installation.

If the machine was unregistered first, run a new invitation against the same local profile. The installer detects the retired identity using a signed policy inspection and creates a fresh identity in a sibling `state-<random ID>` directory. It retains the workspace and profile settings, and leaves the old state directory intact. Old task/artifact metadata remains in that retired directory; the new node starts with fresh state. A retired identity itself can never rejoin.

You can also create an invitation for the machine's current name. That invitation reserves the existing identity and can only be redeemed on that machine's profile. Creating it does not interrupt the existing node. Only one unredeemed invitation can reserve a name at a time. Re-enrollment requires a gateway and installer binary that support replacement.

To replace a waiting invitation, explicitly force creation:

```sh
control machines add render-01 --platform windows --force
```

The gateway retracts the old URL and creates the replacement in one transaction. The old URL immediately rejects new downloads and redemption. If creation fails before commit, the old invitation remains valid. Force preserves the existing-identity binding for registered names and does not revoke redeemed credentials. Automatic invitations have no name to retract at creation. In the dashboard, a pending-name conflict offers `f`, followed by an Enter confirmation before replacing the invitation.

Architecture-detecting invitations require both amd64 and arm64 binaries for the selected OS in one published release or development bundle. The gateway and installer binaries must support architecture selection. Publish a current bundle with `make update` before using the wizard on an older deployment. The invitation pins both assets from that bundle, so a later update cannot change either download. Redemption permanently binds the selected architecture.

For an explicitly pinned `OS/ARCH` invitation, the gateway can serve its own matching executable if no bundle is available. Other platforms need an operator-supplied bundle. Only the operator can trigger a release fetch or publish a bundle; ordinary invitations do not initiate a global software rollout.

Set `CONTROL_PUBLIC_URL` on the gateway if installation links must use a different public address, such as a reverse-proxy URL. Otherwise, links use the gateway address supplied by the host. Use HTTPS for a public gateway. Scripts contain neither the superuser key nor a shared pool token.

### Install through a worker proxy

When the target cannot reach the gateway, select a ready worker that advertises a CONNECT proxy the target can reach, either separately managed software or a [managed listener](gateway-proxy.md#managed-listener). Enable a managed listener through the machine's Gateway proxy setting before creating the invitation:

```sh
control machines proxies
control machines add render-01 --platform windows --via office-bridge
control machines add render-01 --platform linux --via office-bridge --proxy-url http://10.20.0.5:3128
```

The dashboard and web console offer the same **Connection → Through worker** step. The printed command fetches the gateway's HTTPS URL through that endpoint, and every later installer stage, enrollment request, and the installed node's gateway traffic uses it explicitly. The route is saved in the profile as `gatewayProxy`. Proxied invitations require an HTTPS gateway and compatible installers. See [install through a worker proxy](gateway-proxy.md) for advertising endpoints, readiness, recovery, and rollout.

### Choose a startup context

The dashboard wizard defaults to User context. User, System, and Hybrid are available through the CLI and web console too:

```sh
control machines add auto --platform linux --service user
control machines add auto --platform linux --service system
control machines add workstation --platform windows --service hybrid
```

User context uses the installing user's service manager, files, and application credentials. It can stop when that user logs out. On Linux, a `systemd --user` node can remain online through logout and start at boot if an administrator enables linger for that user:

```sh
sudo loginctl enable-linger "$USER"
```

This keeps the existing user identity and workspace and does not run the node as root. Reconnect and run `control service start --mode user` if needed. Linger does not preserve a desktop session or GUI access after logout.

System context installs boot-time startup independent of logins. On Linux it installs a profile-scoped systemd unit under `/etc/systemd/system`, with `multi-user.target`. On macOS it installs a profile-scoped LaunchDaemon under `/Library/LaunchDaemons` in launchd's system domain. Both run as root and require sudo. Generated commands pipe the installer into `sudo bash`, default the executable directory to `/usr/local/bin`, and use `/var/lib/control` on Linux or `/Library/Application Support/control` on macOS for the profile, state, and workspace. Commands and unrestricted providers therefore have root authority. Use this only for a trusted fleet. System startup has no access to your interactive desktop session.

Because the service runs as root, `control setup`, `control enroll` and a first `control service start` refuse System startup when a user other than root could change what it runs. Control checks every directory above the launcher, the profile and `<dataDir>/runtime/control`, following symbolic links. Each must belong to root and must not be writable by other users or by a group other than group 0. The error names the first directory that fails, before anything is written, a key is issued or an invitation is used. The default paths of generated commands pass on a standard system. These do not:

- `~/.local/bin`, the default of a manual `sudo control setup --service system` on macOS. Set `CONTROL_INSTALL_DIR=/usr/local/bin` and `CONTROL_HOME="/Library/Application Support/control"`.
- `/usr/local/bin` on Intel Macs where Homebrew has given it to your account. Set `CONTROL_INSTALL_DIR` to a root-owned directory, for example `/usr/local/lib/control`.
- A directory that is writable by the macOS `admin` group, such as `/Applications`.

An installation that is already registered keeps working: starting it again prints a warning instead, and stop, uninstall and managed updates do not check. The check reads owners and permission bits, not access control lists.

Windows System context uses the existing automatic LocalService service and requires Administrator PowerShell. User context uses the installing user's login task. Windows retains its existing profile-preserving migration behavior.

Explicit invitation context takes precedence over `CONTROL_SERVICE_MODE`. Omitting `--service` in `machines add` keeps the previous defaults and environment overrides: Windows scripts select user startup, while Unix scripts reuse the saved mode or automatic per-user startup. Unix system profiles save `system` in `<node-config>.startup.json`, so subsequent service commands and direct re-enrollment retain it. For Linux service logs, use `journalctl -u control-node-<profile hash>.service`; macOS logs remain in the profile's `node.log`. `node.log` is rotated at 16 MiB, keeping one previous file as `node.log.1`; rotation copies and truncates because service managers keep their own append handles.

Unix system installation uses a separate root-owned profile. It does not migrate a user installation's identity or files automatically. Stop and uninstall the old user startup before installing a replacement to avoid competing on the local API port. A same-name invitation reserves the old identity and cannot be redeemed by a new root profile. Use linger to retain the existing Linux installation, or unregister the old machine before creating a new system installation for that name. Old files remain intact. To manage a generated system profile, supply its configuration path, for example `sudo control --config /var/lib/control/node.json service stop`.

Upgrade the gateway and publish installer binaries with system-mode support before using this option. The client rejects an older gateway that does not confirm `serviceMode`; it does not retry the invitation. Older Unix installers reject `--service system` before redeeming it.

### Hybrid User and System contexts

`machines add NAME --platform linux|windows|macos --service hybrid` creates two invitations in one gateway transaction. The generated command obtains the pinned binary, runs an unprivileged preflight, installs an isolated System companion, then installs a User profile. `NAME` remains the User target; `NAME-system` is the explicit System target. Names and automatic hostnames must leave room for that suffix, so their maximum is 56 characters. CLI lists and JSON retain each execution context. The [terminal dashboard](dashboard.md) and web console group paired contexts into one host row and count the host once. The web console provides selectable User/System chips. The gateway derives `hybridId` and `hybridRole` from redeemed invitations, not name suffixes. They have independent identities, credentials, workspaces, tasks, startup registrations, and managed updates. There is no shared writable runtime or privileged API credential in the User profile.

Run the Unix command from the intended user's shell, not `sudo bash`. Only the companion installer uses sudo. Its root-owned profile is `/var/lib/control/hybrid/ID` on Linux or `/Library/Application Support/control/hybrid/ID` on macOS. Its executable is under `/usr/local/lib/control/ID` or `/Library/PrivilegedHelperTools/Control/ID`. Linux uses a systemd system unit; macOS uses a LaunchDaemon. The User profile retains the normal user service manager and desktop-session requirements.

The installer obtains the binary before any privileged install. A fresh pair downloads it once, or reuses a verified local copy, and the System installer then copies it from the installer's staging folder after checking the same pinned checksum. On recovery the User installer copies the installed System binary and verifies it; if a recovered companion has a different binary, it downloads its pinned version instead. Each context still installs its own executable; neither uses a writable runtime shared with the other.

The preflight is `control enroll --preflight`. It writes no configuration and keeps the ticket. It checks the invitation and platform, the existing profile's identity and startup mode, the login-session service manager (the systemd user manager on Linux, the desktop session on macOS), the local API port, and whether the gateway would accept the redemption, including a companion name for automatic pairs. A failure stops the command before sudo or an elevated install changes anything. Enrollment repeats the port check for each context immediately before redemption. Older gateways have no check route, so the preflight skips that step and redemption still enforces the same rules.

Subsequent automatic and development rollouts also [reuse one machine-wide binary download](updates.md#machine-wide-download-reuse) across these profiles. The shared cache is untrusted byte storage only. Both contexts retain separately verified private staging and runtime files, maintenance reservations, and restarts.

On Windows, run the command in Administrator PowerShell from the intended user's desktop. Both User preflight and enrollment run in a separate process that inherits the desktop shell's limited primary token through an explicitly selected parent process, not the installer's administrator token. The installer verifies that the shell is non-elevated and belongs to the installing account and Windows session before launch. A missing shell, another account's shell, or an elevated shell, including UAC-disabled configurations, stops installation without a fallback. The child rechecks non-elevation before loading the User profile. The User task also uses the limited interactive token. Unlike ordinary System mode's LocalService service, the Hybrid companion runs as LocalSystem. Its executable, profile, and state are under `%ProgramFiles%\Control Hybrid\ID`, with write access restricted to Administrators and SYSTEM. Installation rejects writable privileged paths and reparse points, including before executing an existing companion during recovery. Verified staging bytes stay there too. The limited child receives read/execute access only to staging, with no inherited access to the System profile or its credentials. Local candidates are copied as bytes, without copying their security descriptors. Existing installation checks read checksums and Go build metadata instead of executing the destination binary.

Older pinned installers can fail at User preflight with `Either a required impersonation level was not provided, or the provided impersonation level is invalid`. They pass Windows' identification-only linked token to process creation. Publish installer binaries containing the desktop-parent fix and create a new invitation; rerunning an old invitation still selects its original binary. Do not disable UAC or run the User phase elevated to bypass this error.

Before actual User enrollment, the protected elevated installer removes an existing Control login task for that exact profile and installing-user SID. Older elevated User installers can leave an administrator-owned task that the limited replacement cannot unregister. The parent validates the root-folder task name, profile description, and principal SID before removal; a missing task is a no-op, conflicts or scheduler failures stop enrollment, and no task action runs with elevation. It does not reset ACLs or edit other tasks. Preflight never removes startup. If later enrollment fails, User startup may remain absent until recovery completes; the ordinary incomplete-Hybrid deadline still applies. An older pinned installer reporting `remove User login task ... Unregister-ScheduledTask: Access is denied` needs a newly published installer binary and invitation containing this preparation step, not an elevated User enrollment or broad task-permission changes.

On Windows 10, querying the root Task Scheduler folder when no tasks are visible to the installing account can itself report `Get-ScheduledTask: No MSFT_ScheduledTask objects found with property 'TaskPath' equal to '\'`. An administrator or SYSTEM may still see other tasks there. User startup treats only that cmdlet's exact task-path-not-found error with the `ObjectNotFound` category as an absent task. Access-denied, provider failures, and ownership conflicts still stop installation. If an older pinned installer fails with `read User login task state` at this step, publish a fixed Windows installer and create a fresh Hybrid invitation; repeating the old command still selects its original binary. Do not disable UAC, elevate the User phase, or change unrelated task permissions.

The protected elevated installer configures the User profile's firewall rules after limited enrollment succeeds. The limited phase never requests UAC by launching its user-writable installed CLI. If firewall setup fails after both contexts register, their completed installation link remains spent. Use the protected System companion executable with `--config` pointing to the User profile and `service firewall` from Administrator PowerShell to repair those rules without replaying enrollment. Hybrid does not grant the User process administrator privileges. Over-the-shoulder UAC using another account fails the same-user shell check; sign into the intended installing account's desktop instead. An active ordinary System service must be stopped and uninstalled locally before installing that profile's limited User startup.

The User API uses its normal port, usually `127.0.0.1:7331`; the System companion uses `127.0.0.1:7332`. An occupied port fails readiness rather than replacing another node. Only the privileged account can read the System profile's local API credential. The System companion requires an exact destination-owned instruction grant even from account clients. Current CLI and MCP clients obtain that grant before sending explicitly targeted System work, preserving its original owner, arguments, cancellation, and task ID. Workers can reach it only through an orchestrator-prepared `peers.call` or workflow grant. Coordinate workflows on the User profile, with explicit System steps, rather than using the companion as a workflow coordinator.

On SELinux-enabled Linux hosts, System service installation labels its launcher `bin_t` before starting systemd. This also applies to each new Hybrid companion's private executable, whose `/usr/local/lib` location would otherwise default to a library label and can leave the service in `init_t` with gateway connections denied. The host needs `chcon`; label failures stop startup with an error. SELinux enforcement and policy are not disabled or changed. Older installers need the current attempt's executable relabeled and its service restarted locally, not just a previous attempt's path. A persistent file-context rule alone does not relabel newly copied files.

System retirement also labels its verified cleanup helper `bin_t` before launching the separate systemd cleanup unit. This runs for both newly copied and reused helpers, which would otherwise retain a non-executable state-directory label such as `var_lib_t`. Labeling failures prevent the systemd launch; User and process-mode cleanup are unchanged. The change does not relabel directories, alter SELinux policy, or run cleanup by itself. Existing failed attempts need a node executable containing the fix or an explicitly approved local repair.

```sh
control exec workstation -- whoami
control exec workstation-system -- whoami
control call workstation peers.call '{"target":"workstation-system","method":"exec.run","params":{"command":"whoami"}}'
```

Automatic worker selection excludes instruction-only companions. A failed or unavailable User operation never retries as System. After logout the User context follows the OS session lifecycle; System remains available only by explicit targeting. System startup does not preserve the user's desktop session. Providers still have their execution account's full OS authority, not a sandbox.

On Linux, `machines add --service hybrid --linger` also runs `sudo loginctl enable-linger` for the installing user, so the User context survives logout and starts at boot instead of waiting for a login. It is opt-in because it changes that account's login behavior for everything in its user manager. A failure only prints a warning. The flag requires `--service hybrid` and a Linux platform, and a gateway that cannot confirm it fails invitation creation.

If either context fails, fix the reported problem and rerun the same command. The gateway keeps both installation scripts and binaries available while the pair is incomplete, including after a context redeems, so a failure during service startup is recoverable the same way as one before redemption. The rerun starts an existing companion or resumes its persisted enrollment without creating another identity. Recovery must finish before the original invitation expiry, 15 minutes by default. Redemption alone does not complete a Hybrid pair: both contexts must register successfully with the gateway. The second registration commits completion for both invitations atomically. After completion, expiry does not remove either context, even when one goes offline or is independently unregistered.

An incomplete pair expires as a unit. At gateway startup and every 30 seconds, cleanup atomically removes both invitation records and their partial directory entries, revokes their credentials, and retires identities still owned by that attempt. Fresh enrollment superseding the attempt is preserved. Creating an invitation or clearing the invitation list also runs this cleanup; clearing cannot discard pending recovery records early. Expired partial links cannot recover or register between cleanup passes. Connected partial nodes disconnect after the cleanup commits. Installed nodes use the normal retirement mechanism to stop and remove startup and unshared executables when they next contact the gateway. Configuration, identity, task state, and work files remain. Local service installation is not an OS-wide transaction, and offline local cleanup waits for gateway contact. After timeout, create a new Hybrid invitation rather than reusing the expired command.

Clear history hides revoked incomplete Hybrid invitations immediately, but retains their internal records through expiry so timeout retirement can still remove an installed half. This does not restore revoked credentials or hide usable pending invitations.

Later invitations never reuse a companion's pair-specific paths, so a retired companion also removes its managed binaries (`updates`, `runtime`, the uninstall helper, and its now-empty launcher directory) instead of keeping several copies of the executable. On Windows the running helper is deleted at the next restart. The web console's Unregister dialog names the paired context left running and offers to remove both.

Completed installation links retain the normal single-use behavior. Revoking the Hybrid User invitation also revokes its companion, including an extended System worker's original credential; force-replacing pending Hybrid invitations retracts both pending tickets. Renaming the User node automatically renames its registered System companion to `NEW_NAME-system` in the same transaction, through any client. An [extended System worker](#extend-an-installed-system-worker) is the exception: it keeps its own name. This also repairs previously mismatched names. Both destination names must be available; a conflict or failed write leaves both unchanged. Pairing uses fleet-owned `hybridId`, never a name suffix. Renaming System directly remains independent, as do disable, unregister, update, and stop. A companion name already enrolled is not replaced automatically. Use the System profile's explicit path and elevation for its service commands.

Hybrid is a composite invitation installation, not a single-profile `service --mode` value. Use `machines add --service hybrid`, not `setup --service hybrid` or a startup-mode migration. Upgrade the gateway and publish matching new installers first. The System script passes `--hybrid-system`, which older binaries reject before consuming its invitation; the gateway also rejects a companion registration without instruction-only System execution.

The [web console's Startup context action](console.md#change-an-installed-user-nodes-startup-context) first requests a fixed, idle-only startup change through the gateway. An installed Windows User node that already runs elevated can prepare a verified detached helper, acknowledge admission, shut down, and migrate to LocalService startup with its existing identity. Normal limited User nodes cannot elevate themselves and return a local command instead. The helper's errors are written to `startup-change.log` in the original data directory. Hybrid and Unix System require local installation, so they return that fallback without changing the running node. Hybrid creates a same-name User replacement plus a new protected companion. Unix System asks for an unused routing name and prepares a command to uninstall User startup before installing a separate root profile. It does not migrate User data or unregister the original identity. Installation generation alone does not interrupt the node, and an uncertain migration is never automatically replayed.

#### Extend an installed System worker

Linux and macOS only. A standalone System worker can become the System context of a new Hybrid pair without re-enrolling. In the console choose **Startup context** on that worker, or request an invitation from the CLI:

```sh
control machines add workstation-user --platform macos --service hybrid --extend-system workstation
```

`workstation` keeps its routing name, identity, credential, configuration, workspace and task history. The gateway issues only the new User ticket. The User name must be unused and may use all 63 characters, because no `-system` name is created. The existing worker must be enabled, not already paired, and enrolled with an installation invitation. For a managed gateway proxy, select it with `--via`. Creating the invitation makes no service changes.

Run the printed command in the intended user's login session with sudo available, not with `sudo bash`. For a nondefault System profile, export `CONTROL_SYSTEM_CONFIG` with its absolute path first. The installer runs the unprivileged User preflight, copies the verified binary into root-owned staging, and checks its checksum again before running the System preparation as root. Preparation requires the following:

- The profile, identity key and executable directory are root-owned and not writable by group or others.
- The profile has installed System startup and no pending enrollment.
- Its identity matches the invitation.
- The running worker is idle. Preparation reads its local activity and refuses to stop it while tasks, sessions, transfers, tunnels or a lease are active. It also refuses when a running worker's activity cannot be read.

The idle check is not a reservation, so run the command while the worker is idle. Preparation then installs a private executable in the profile's `hybrid-bin` directory and restarts System in instruction-only mode on loopback port 7332. Finally the installer enrolls a separate User worker.

**The User profile must be fresh.** Extension never adopts or replaces an existing User profile, including a retired one. It also rejects a profile directory holding a pending installation from another invitation. If the login already has a Control User profile, export `CONTROL_CONFIG` with an unused absolute path before running the command:

```sh
export CONTROL_CONFIG="$HOME/control-user/node.json"
```

Each login has one User startup registration. Unregister any User worker still installed for the login first. Its retirement removes that registration and keeps its files.

The gateway pairs the workers when User registers while System is online in instruction-only mode. The System binding is committed only together with completion of the User invitation, in one SQLite transaction. If the command is interrupted, inspect the workers, then rerun the same command before it expires. A prepared System profile restarts without another stop or idle check, and a pending User enrollment resumes. Expiry of an incomplete extension retires only the new User enrollment. The System worker keeps its credential and tightened settings and remains explicitly targetable.

After pairing, the contexts follow the Hybrid lifecycle above, with two differences:

- Renaming the User worker never renames the extended System worker. The web console renames each context separately.
- **Revoking the paired extension invitation also revokes the original System credential** and disconnects both workers, as for any Hybrid User invitation. To retire only the new context, unregister the User worker instead.

Windows ordinary System uses LocalService and can use a user-writable profile. This in-place Unix procedure does not promote that profile to LocalSystem; use a new Hybrid installation on Windows.

## Single use and recovery

The owning user can create invitations for their fleet. For an explicit name, the gateway reserves that name within the fleet. Automatic invitations defer the name claim to redemption. New installation URLs use an 8-character base64url ticket generated from six cryptographically random bytes, with 48 bits of entropy. The gateway checks for collisions across all retained invitations before committing and persists only the ticket hash in SQLite. Existing 43-character links and derived Hybrid companion tickets remain supported. A live ticket permits script, metadata, and binary downloads until expiry or redemption, or for a Hybrid pair until expiry or completion. Fetching a URL does not consume it.

The target generates its Ed25519 identity and a separate 256-bit random credential locally, encoded as `ctl_` followed by 43 base64url characters. The short URL ticket never becomes the node's registration or local API credential. Signed redemption binds the credential hash to the inviting user, one identity, name, OS, and architecture. Concurrent redemption by a second identity fails. Existing identities cannot change fleet ownership. After redemption, script and download requests return HTTP 410, except while a redeemed Hybrid invitation's pair is still incomplete.

The target saves pending enrollment before redeeming. If the response is lost, the same identity and credential can repeat the signed request, including after the original expiry. Incomplete Hybrid pairs are the exception: both contexts must register before that deadline or the pair is retired. This recovers the same installation. Revocation prevents recovery. Resume with the existing executable and original URL:

```sh
control enroll --url https://control.example.com/install/TICKET
```

If startup fails, inspect `node.log` or the service logs. Retry enrollment with the original URL, or use `control service start` once the new profile has been written. Replacement saves its pending profile before stopping the existing node, and writes the active profile only after successful redemption. A lost response can be recovered with the same URL and identity.

On Unix, older Hybrid scripts can report `flag provided but not defined: -x` if sudo finds an unrelated program named `test` on PATH. Current scripts use `/bin/test` explicitly for protected-file checks. A later `node did not become available` error still requires inspecting the reported `node.log`; the file-check error alone does not diagnose node startup. The gateway must run a build containing the script fix before fetching the command again. An incomplete Hybrid pair can recover only before its original expiry.

A new valid invitation from the same gateway and fleet replaces an unfinished enrollment, including one whose ticket expired or was revoked. The installer validates the new invitation and pinned executable before replacing pending recovery state. It retains the profile settings and selected identity, including a fresh identity saved during replacement of a retired node. A new invitation rotates the credential; repeating the same invitation keeps the saved credential and resolved name. Invalid invitations leave the previous pending enrollment and active profile intact. This requires an installer binary with pending-replacement support; publish a current bundle and create a new invitation to use it.

Treat installation links as temporary bearer credentials and avoid recording them in reverse-proxy access logs. Short tickets have less guessing resistance than permanent credentials. Keep the default 15-minute lifetime unless a longer installation window is necessary.

## Manage registrations

```sh
control machines invites
control machines revoke INVITATION_ID
control machines invites clear
control machines rename worker render-01
control machines disable worker
control machines enable worker
control machines unregister worker
```

`invites` lists only your fleet's metadata and redeemed identity IDs, without ticket or credential hashes. `revoke` disables your invitation and its issued credential, then disconnects the gateway session. It does not terminate work or an established direct peer session.

Names and stable IDs are accepted. In the dashboard, press `m`, select a machine, and choose `r` to rename, `e` to enable, `d` to disable, or `u` to unregister. The unregister screen confirms which installation will be removed.

If a pending invitation reserves the new alias, use `control machines rename worker render-01 --force`. In the dashboard's conflict dialog, press `f`, then Enter to confirm. This retracts the pending URL and renames the machine atomically, without interrupting running work. Registered machines, redeemed enrollments, and client names remain protected. A failed commit leaves the alias and invitation unchanged. If the response is lost, inspect the directory and `machines invites` rather than replaying the request.

Rename sets a gateway-owned routing alias immediately, including while offline. Names must start with a letter or digit and contain 1..63 letters, digits, dots, hyphens, or underscores. Names already registered or reserved by an invitation or client identity in your fleet are rejected. The alias survives gateway and node restarts without editing the node's local configuration or rotating its credential. The identity, tasks, artifacts, and active streams remain unchanged. The former name is no longer a routing alias; update name-based access rules and scripts, or use stable IDs. Compatible peers invalidate cached names after a gateway notification; older peers may retain the former name until restarted. A new enrollment invitation replaces the alias with that invitation's name.

CLI and dashboard renames also migrate this working directory's `.control/runbooks/machines/OLD/` folder for the explicitly selected node to the new alias and update supported Markdown/JSON routing references. Destination conflicts stop before the gateway request; uncertain responses leave local files unchanged. Migration does not rewrite a companion's separate runbook folder, shared runbooks, stable-ID folders, global stores, other hosts, or arbitrary scripts. See [runbooks](runbooks.md) for approved storage locations, supported references, and partial-failure recovery.

Disable keeps the node connected and observable, excludes it from `nodes.select`, and blocks new work at the destination, including through existing direct connections. Running and queued accepted tasks can finish. Their status, cancellation, lease cleanup, and idempotent submission recovery remain available. Enable restores admission after the node acknowledges the new policy. `disabling` and `enabling` indicate a pending acknowledgement.

Unregister removes the directory entry, revokes its invitation credential, disconnects its gateway session, and permanently retires that identity. It works for online and offline machines, including older nodes that never reported lifecycle support. A current installed node learns the policy through a signed identity query even after its credential is revoked, persists it, cancels work, and exits cleanly. An independent helper then removes that profile's startup registration and installed executable. A stopped or unreachable node does this when it next contacts the gateway. A previously saved retirement policy triggers cleanup even if the gateway is unavailable at the next startup.

Configuration, identities, task/artifact state, runtime state, work files, MCP entries, skills, and Windows firewall rules are retained. An executable shared with another installed profile is also retained. Cleanup waits for node/runtime locks and rechecks the identity under the enrollment lock, so delayed cleanup cannot remove a replacement installation. Failures are recorded in `node.log`. Running a new invitation against the retained profile installs a fresh identity while preserving its workspace and settings. Shared common keys remain valid for other machines.

Installations created before self-uninstall support need a current installed CLI and one `control service start` to record their launcher and startup mode. Stop and start Windows system services from Administrator PowerShell to apply the profile-specific service SID and self-removal permissions to their running token. Updating only the managed child cannot grant these OS permissions. Older lifecycle-capable nodes only stop, and nodes without lifecycle support require a local stop if still running. Their existing direct peer sessions can continue until then. Manually launched nodes without an installation record stop without deleting their executable.

Policy changes are durable before the command returns. Compatible nodes check them at startup and whenever the gateway hints at a change over their connection, and poll every 30 seconds as a fallback, or every two seconds while disconnected or connected to an older gateway. Commands report a request, not a guarantee that an unreachable node has applied it. Enable and disable require lifecycle support; upgrade and reconnect older nodes before using those controls. Unregister requires no node upgrade or reconnection. The legacy `machines forget ID` also remains available for offline registrations.

## MCP and skills

The regular stdio MCP server exposes Control tools, server instructions, and the embedded Control skill. The instructions hold only the rules for all work, because Claude Code cuts them off after 4096 characters. `control_guide` returns the rest by topic: `tasks`, `network`, `secrets`, `runbooks`, `browser`, `desktop` and `events`. Tools that only read carry `readOnlyHint`, which a host can use to decide what needs approval. Long command output is [shortened](protocol.md#command-output-in-mcp-results) unless a call sets `fullOutput`. Hosts that support [Skills over MCP](https://modelcontextprotocol.io/extensions/skills/overview) can load the skill and its references without a local skill installation. Other hosts can use the tools alone or load a local copy with `install-skill`. Run these commands on the orchestrator; no local node is required.

Choose the pair for your client. Each command requires an explicit client selector and installs globally by default:

```sh
# OpenCode
control install-mcp opencode
control install-skill opencode

# OpenAI Codex
control install-mcp codex
control install-skill codex

# Claude Code
control install-mcp claude
control install-skill claude

# Generic agents
control install-mcp agents
control install-skill agents
```

Other selectors are `cursor`, `copilot`, `windsurf`, and `antigravity`. For example, `control install-mcp cursor` and `control install-skill cursor` configure Cursor. The complete set is `opencode`, `claude`, `cursor`, `copilot`, `codex`, `windsurf`, `antigravity`, and `agents`. Control does not support an `all` selector or automatic client selection.

Add `--project DIR` to either command for project-local installation:

```sh
control install-mcp claude --project .
control install-skill claude --project .
control install-mcp agents --project .
control install-skill agents --project .
```

Restart the AI client after installation so it reloads MCP configuration and skill definitions.

| Client | Selector | Global MCP config | Project MCP config |
| --- | --- | --- | --- |
| OpenCode V2 | `opencode` | `~/.config/opencode/opencode.json` | `opencode.json` |
| Claude Code | `claude` | `~/.claude.json` | `.mcp.json` |
| Cursor | `cursor` | `~/.cursor/mcp.json` | `.cursor/mcp.json` |
| GitHub Copilot | `copilot` | `~/.copilot/mcp-config.json` | `.vscode/mcp.json` |
| OpenAI Codex | `codex` | `~/.codex/config.toml` | `.codex/config.toml` |
| Windsurf | `windsurf` | `~/.codeium/windsurf/mcp_config.json` | `.windsurf/mcp_config.json` |
| Antigravity | `antigravity` | `~/.gemini/antigravity/mcp_config.json` | `.agents/mcp_config.json` |
| Generic agents | `agents` | `~/.agents/mcp.json` | `.agents/mcp.json` |

OpenCode uses its native `mcp add` command when available. The file-editor fallback uses V2's `mcp.servers` structure and honors `XDG_CONFIG_HOME`. JSON/JSONC edits preserve unrelated configuration and comments. Codex TOML retains unrelated values but is reformatted. Before changing an existing file, the editor saves its original contents once as `.control-backup`.

Skills install as a `skills/control/` bundle containing `SKILL.md` and `references/*.md`. Project OpenCode uses `.opencode/skills`, Copilot uses `.github/skills`, and Antigravity and generic clients use `.agents/skills`. The installer checks every bundled destination before writing, refuses unmanaged core or reference files, and writes references before publishing the core. Reinstallation refreshes managed files and restores missing references without deleting unrelated files. Generic MCP configuration may need importing into the chosen client.

The core keeps discovery, authorization, credential safety and basic durable execution in context. Its routing table directs the AI client to read only the references needed for runbooks, advanced execution, browser work, desktop work, transfers, networking or administration. The host resolves those references relative to the skill's root on the originating MCP server or in the local installation. Copy the whole bundle when installing manually; a lone `SKILL.md` is incomplete. Ordinary command and file tasks do not load or probe agent-desktop or agent-browser. MCP schemas and server instructions remain independent of this skill-file loading.

For named discovery, the skill uses `control machines --compact --node NAME`; full `control machines` JSON remains available for existing consumers. MCP offers matching `control_nodes` options. Within a sequence, reuse `node.describe` capability schemas, cached resources and the combined runbook catalog. Fetch a separate catalog only when missing or incomplete, with exact-source reads still required for omitted content. A source error does not authorize a retry or bypass. Use `system.info` only for missing details or a newer cached sample, and explicit refresh only when a new sample is needed. Recheck availability for a new sequence.

Both integrations direct agents to read the target worker's `system.os` and `system.arch` before installing or building software and prefer native assets, toolchains and build targets over emulation. These fields describe the Control node runtime, so a node running under emulation needs a native OS check before selecting a host build. Missing native releases require an explicit fallback decision, not a silent x64 installation on ARM64. Downloads need checksum verification and installed executables need architecture verification. Diagnostics must check the actual running executable before claiming emulation; a "64-bit" label or high memory use is not evidence of an architecture mismatch.

For the generic `agents` target, the skill is `~/.agents/skills/control/SKILL.md` globally or `.agents/skills/control/SKILL.md` in the selected project. A generic runtime must support that layout or load the skill manually. If it does not read `.agents/mcp.json`, import the generated `control` server entry into its own settings, or configure a stdio server with command `/absolute/path/to/control` and argument `mcp`.

MCP entries contain an absolute executable path and `--config PATH mcp`. Credentials stay in the local profile. The [Control skill](../skills/control/SKILL.md) covers discovery, durable tasks, reconciliation after uncertain submission, and direct artifact delivery. MCP also works without the skill.

For GUI tasks only, both teach the client to load [agent-desktop guidance on demand](desktop.md#use-agent-desktop-on-a-worker). No separate harness skill installation is required to read the CLI's embedded desktop/platform skills. The opt-in [native adapter](desktop.md) uses Control's isolated Go helper mode and an installed FFI library configured by absolute `desktop.library` path. No separate helper build, C++, Python, or CGO is required. It provides secret-reference value setting and masked observations through `desktop.run`. Managed updates ship helper code but do not install the library, enable access, or grant OS permissions. Legacy `rpa` configuration is rejected; see [migration and feature differences](desktop.md#migrate-from-rpa). Missing protected input requires manual login or approved setup, not literal credentials passed to a CLI. Installation and OS permission changes need user approval.

For full upstream functionality, additionally install the verified native CLI and companions and configure its absolute executable path as `desktop.cli`. CLI-only profiles are also supported. The `desktop.run` CLI request forwards all installed upstream commands with the same desktop admission, locking and text redaction; the native library is retained for protected credential entry. Both use the profile's private default state. A library-only installation is not a full agent-desktop installation. See [full command setup, discovery and output artifacts](desktop.md#full-upstream-command-surface).

Both integrations prefer a [cursor overlay at size 0.75](desktop.md#cursor-overlay-for-visible-ui) for user-visible UI actions when supported, not for background-only accessibility work. This guidance does not enable tracing, authorize physical input, or require changing an unsupported desktop session.

### One skill per client

OpenCode and Claude Code can load the skill from disk as `control` and from the MCP server as `control:control`. To avoid showing both, the server leaves its skill out of the list when the client already has the identical bundle in a global skill directory. OpenCode reads `~/.config/opencode/skills`, `~/.agents/skills` and `~/.claude/skills`; Claude Code reads `~/.claude/skills`. An outdated, edited or incomplete copy does not count, and neither does a project-local one, so both entries can still appear. Run `control install-skill CLIENT` to refresh a global copy. To use the MCP skill instead, delete the `control` folder from each of those directories. `control install-self` and new releases install the OpenCode copy again. Reconnect the MCP server or restart the client after a change.

### Check server-delivered skills in Claude Code

1. Use an empty project and a clean host profile with no Control skill in user, project or plugin skill directories. Use an [interactive Claude Code session with MCP Skills enabled](https://code.claude.com/docs/en/mcp#use-skills-from-mcp-servers). Use regular Control mode, not Vault.
2. Run `control install-mcp claude --project .` with the binary under test. Skip `install-skill`. Start Claude Code in that project, approve the project server, and confirm `/mcp` lists `control` as connected.
3. Select `/control:control`, approving the server-provided skill if prompted. Ask: “Read the transfers reference. What are the file and directory count limits for a recursive upload? Only explain; do not contact a worker.”
4. Verify the skill origin is the `control` MCP server. The host should list the manifest without fetching Markdown on connection, read `skill://control/SKILL.md` on activation, then read `skill://control/references/transfers.md` for the question. Check the reference read in the host's activity or MCP trace; an answer of 512 files and 512 directories alone does not prove it used the server. No other reference or Control execution tool is needed.

## Files and startup

For web automation, opt into [agent-browser](browser.md) with absolute `browser.cli` and optional trusted `browser.config`. Install the CLI/Chrome only after approval; managed Control updates do not supply them. The worker uses a private default browser home per stable caller owner, so ordinary browser profiles and Chrome downloads are not implicitly reused. `control browser view` forwards an explicitly started upstream dashboard to a local loopback URL for human viewing/input, including manual login/2FA. It does not start a desktop session or forward security keys. See [setup and cleanup](browser.md#setup).

To open a worker's real desktop in your browser, install the [loopback BloodDesk build](../examples/blooddesk/README.md) or [TailRemote](screen.md) on the worker and set the absolute `screen.cli`. Control does not include or update either program.

Configuration defaults to the OS user config directory under `control`: `~/.config/control` on Linux, `~/Library/Application Support/control` on macOS, and `%APPDATA%\control` on Windows. Files include `node.json`, `state/identity.key`, `work/`, `node.log`, and the saved gateway login in `admin.json`. Superuser login also saves separate update authorization in `update-admin.json`, which remains available after a later fleet-account login. Only update administration uses that file; see [development updates](updates.md#push-from-a-development-machine). Keep both credential profiles outside node work and state directories. Pending installations also have `pending-enrollment.json`, removed after verified startup. Service startup records the launcher, profile, identity, and mode in `<dataDir>/installation.json` and registers that profile under `<binary>.profiles/`. Retirement cleanup copies its helper into `<dataDir>/uninstall-*`; these files remain with retained runtime state, except for retired Hybrid companions.

`CONTROL_HOME` selects another installation directory. `CONTROL_CONFIG` or global `--config PATH` selects a node profile for CLI/MCP. Starting a node directly instead uses `control node --config PATH`; that subcommand defaults to `control.json`. `CONTROL_API` or global `--api` explicitly selects local-API routing. Its token comes from global `--token`, then nonempty `CONTROL_TOKEN`, then the selected node profile, never the saved account login.

Gateway commands and default account-client routing select their URL from `CONTROL_GATEWAY`, the selected node profile, or the saved login. Credentials use explicit global `--token`, then `CONTROL_USER_KEY`, `CONTROL_SUPERUSER_KEY`, `CONTROL_TOKEN`, a matching saved login, or the matching node profile token. Saved keys are not reused for a different gateway URL. A worker profile token can discover peers but does not replace an account key for remote execution.

| Platform | Background startup |
| --- | --- |
| Linux | `systemd --user`, `control-node.service` |
| Linux, `system` | System systemd unit, `control-node-<profile hash>.service`, running as root |
| macOS | LaunchAgent, `one.varro.control.node` |
| macOS, `system` | LaunchDaemon, `one.varro.control.<profile hash>`, running as root |
| Windows, `auto` | Automatic Windows service, `ControlNode-<profile hash>`, running as LocalService |
| Windows, `user` | Login scheduled task, `ControlUser-<profile hash>`, running as the installing user |

Linux has one managed User systemd unit per login. Control refuses to replace or remove that unit for another `--config` profile or if the unit file was edited. Use a separate OS user or `--mode process` to run an additional profile without taking over the unit. Before rebooting a worker after startup maintenance, check both `systemctl --user is-active control-node.service` and `systemctl --user is-enabled control-node.service` as the installing user. A running node can remain connected even after its startup registration is removed. If the unit is missing but the original profile and identity are intact, run `control --config PATH service start --mode user` with the installed CLI after the old process has stopped. No new invitation is needed. Check managed Linux logs with `journalctl --user -u control-node.service`; there may be no `node.log`.

Signed macOS releases register `~/Applications/Control.app` for user jobs and `/Applications/Control.app` for System jobs. This lets **Background App Activity** show **Control**. Opening the app opens Login Items settings on macOS 13 and later. The app is shared across profiles and remains when a service is uninstalled. An existing app with a different signing identity or bundle ID blocks installation at that path.

Older installations and unsigned builds use `com.koltyakov.control` for User and `com.koltyakov.control.<profile hash>` for System. The next service installation with the signed CLI migrates the label. Updating an already running node alone leaves its login registration unchanged. For an existing User node, stop it when idle with `control --config PATH service stop`, then run `control --config PATH service start --mode user` with the installed signed CLI. Keep the existing profile and enrollment.

macOS has one managed User LaunchAgent per login, `~/Library/LaunchAgents/com.koltyakov.control.plist`. Control refuses to replace or remove it for another `--config` profile, or if the plist differs from the definition Control generates, and leaves the existing agent and its running node untouched. Explicit `--service user` installation checks this before redeeming an invitation, so Hybrid and System-extension preflights stop before sudo or a spent ticket. With `auto`, the conflict is reported and the profile falls back to a background process, as for other unavailable User startup. The error names the profile that owns the agent. To replace it, run `control --config OWNER_PATH service uninstall` or unregister that machine first. If the owning profile no longer exists, the error gives the `launchctl bootout` and file removal commands to run after you confirm nothing still uses the agent. Use a separate macOS user or process startup to run an additional profile.

Standard legacy macOS LaunchAgents/LaunchDaemons and Linux User/System systemd units migrate to single-process startup during a managed upgrade. Before admitting work, the new child verifies the installed identity, selected bytes, exact job definition and running supervisor. With existing file authority it refreshes the bound startup executable atomically, retaining original bytes, permissions and extended attributes, including SELinux labels. The old supervisor then exits with a deliberate failure so the unchanged restart-on-failure policy starts the direct runtime. Custom jobs and insufficient permissions remain explicit blockers; the migration does not request sudo, change accounts or replace profile state. See [legacy migration](updates.md#migrate-an-existing-supervisor).

Windows `auto` nodes start at boot and remain running after logout. SCM directly hosts the stable runtime process and restarts failures after 5 seconds, then 15 seconds, then 60 seconds on subsequent failures. System-service setup, enrollment, and service start/stop/uninstall require Administrator PowerShell. Status and ordinary CLI commands do not require elevation. Automatic mode fails if service installation fails; it does not fall back to login startup or a detached process.

The Windows service runs under the restricted `NT AUTHORITY\LocalService` account. Setup grants that account read access to the executable and node config, and write access to node state, work files, `node.log`, and the profile's installation lock. It enables a profile-specific service SID and grants that SID delete/start/query access to its own service, delete access to the installed CLI and its own binary-registration file, read access to the binary-registration directory, and write access to its coordination lock. This permits retirement cleanup and a temporary updater's restart without Administrator or SYSTEM execution, but does not grant control over unrelated services or files. State and work directories must not contain the node or administration profiles. Setup does not grant access to `admin.json`. Providers use the service account's environment and permissions, so configure executable paths and credentials for that account. User desktop applications require a separate desktop-session provider.

Windows `user` mode registers a scheduled task with an interactive token and limited privileges for the installing user's SID. It starts immediately and at that user's login, without storing an account password. The task directly starts the GUI-subsystem stable runtime, with no persistent bootstrap, supervisor, PowerShell or console window. Output remains in `node.log`; Task Scheduler retries failures up to three times at one-minute intervals. The node uses the user's filesystem permissions, profile, credentials, and desktop session. It is unavailable before login or after logout. Login/logout behavior and console visibility require a Windows runtime smoke test. Unrestricted providers have that user's authority, so use this mode only for a trusted fleet and configure `allow` as needed.

Registration preserves the task's existing ACL and ensures its installing SID has read/write/execute maintenance access to this task only. It does not grant ownership or ACL-change rights, alter the Limited principal, or change SCM permissions. This also covers creation by an elevated installer, whose default task ACL otherwise grants the Limited user read-only access and blocks future startup migration. Already-installed administrator-owned read-only tasks require an explicitly authorized privileged repair of that exact task, not an elevated User node or a broad folder/service permission grant.

Installation-time PowerShell helpers use the operating system's Windows PowerShell executable by absolute path and its built-in module directory. They do not inherit PowerShell 7's `PSModulePath`, which can make `Get-Acl`, Task Scheduler, or firewall module loading fail in Windows PowerShell. This changes only the helper's environment; it does not alter the caller's module paths or execution policy. If an older installer fails to load `Microsoft.PowerShell.Security` when launched from PowerShell 7, use Administrator Windows PowerShell 5.1 as a temporary workaround. Publish a fixed installer bundle and create a fresh invitation to use the fix; existing invitations pin their original binary.

Login-task lookup enumerates only Task Scheduler's root folder, where Control registers its profile-scoped task. It does not inspect protected Windows task subfolders. A missing task remains a successful lookup; scheduler access errors and task ownership mismatches still stop installation. Startup failures identify the read, registration, start, stop, or removal step and include the failing PowerShell command when available. An `Access is denied` error can also mean an existing task or local policy denies the requested operation; the installer does not elevate User enrollment, reset task permissions, or replace an unrelated task to bypass it. Older pinned installers need a newly published binary and invitation to receive this lookup fix.

New Windows startup registrations point to `<dataDir>\runtime\control.exe`. Installation pins an original verified source in private update storage before publishing this stable copy, so updating the installed CLI cannot change a managed selection. User startup changes only the copy's PE Subsystem field. The running User process verifies that exact full-image derivation before reporting the original release checksum. Updates replace the copy only after it exits. Old content-addressed bootstrap files under `<dataDir>\startup` remain with retained runtime state and continue supporting legacy task registrations until refreshed.

Known legacy bootstrap login tasks migrate automatically under their installing user's existing maintenance authority. Unsupported definitions or administrator-owned read-only tasks require an authorized startup refresh or scoped permission repair. For manual refresh, deploy a managed binary with single-process support, install a current CLI, and run `service stop`, then `service start` with the installed executable's absolute path. Use the same Windows user and profile. Do not switch to `auto` merely to hide a window, since that changes execution to LocalService. See [runtime migration](updates.md#migrate-an-existing-supervisor).

On all platforms, a node that starts before its network or gateway is ready keeps retrying transient policy-query and connection failures within the running process. Retries use jittered delays, initially 0.5–1.5 seconds, backing off after ten failures to at most 30 seconds. `node.log` records the first failure, every tenth failure, and recovery. No execution API opens until startup policy checks and gateway authentication succeed. A rejected credential or proof, invalid TLS certificate, protocol error, or local-state failure still stops startup. A saved retirement policy is applied immediately without waiting for connectivity.

Setup, enrollment, and `service start` still wait only 30 seconds for readiness. A readiness timeout is not installation success and does not stop the background node's connectivity retries. Once connectivity returns, it can become online without another login or manual start. This recovery is in the managed child, so a managed node update can add it without changing the installed Windows launcher or scheduled task.

Native GUI automation is separately opt-in through `desktop.library`. Run in the intended user's graphical session with the upstream platform dependencies and permissions. Setup does not install GUI dependencies or grant OS permissions. The native adapter has no screenshots or physical input; broader upstream CLI operations are separate. See [native setup](desktop.md#enable-on-a-worker).

For application passwords and HTTP tokens, enter [worker-local secrets](secrets.md) with `control secrets set NAME` on the worker, `control secrets set NAME --node WORKER` in your logged-in orchestrator terminal, or the web console's machine Secrets action. Remote entry encrypts values before relay and requires updated nodes, HTTPS or loopback development, and destination `secrets.manage` permission. AI calls use only names. Storage must remain outside `workDir`; Windows uses the profile directory's inherited ACLs. These credentials are separate from the gateway login and are not synchronized across machines.

Windows saves the chosen `auto` or `user` mode in `<node-config>.startup.json`. `control service start|stop|uninstall` and re-enrollment reuse it unless `--mode`, `--service`, or `CONTROL_SERVICE_MODE` overrides it. Restore a missing node configuration before uninstalling user startup so the local API can stop the node gracefully.

Linux and macOS automatic/user modes use per-user startup and follow the login/session lifecycle. Linux user nodes that must outlive logout need user-manager/linger configuration. Automatic mode reports an unavailable user service manager and starts a detached process; `--service user` requires user startup. Explicit `--service system` requires root and never falls back to a detached process or user startup. On all platforms, `--service process` explicitly selects process-only startup. `CONTROL_SERVICE_MODE` supplies the default for invitation scripts without an explicit context.

```sh
control service start
control service stop
control service uninstall
```

`stop` stops the local node. Windows system mode uses SCM; user mode uses the local API and completes the scheduled task after the runtime stops. `uninstall` also removes the selected startup registration while retaining state. `scripts/uninstall.sh` and `scripts/uninstall.ps1` additionally remove the executable. Remove MCP `control` entries and installed skills manually when no longer needed.

### Linux commands that run out of memory

Both Linux units set `OOMPolicy=continue`. When the kernel kills one command because memory ran out, the node and its other tasks keep running. With systemd's default, `stop`, that one kill ends the whole service.

- The command is still lost. If only a child process of it was killed, the command can go on and even report success.
- The kernel can also pick the node itself. systemd then restarts it, and its running tasks are interrupted.
- `systemd-oomd`, where it watches the service, ends the whole service at once. This setting does not change that.
- It sets no memory limit and does not keep the machine responsive. Give heavy commands a [limit of their own](../skills/agent-machine-setup/references/catalog.md#limitsoom-policy).
- It needs systemd 243 or newer. Older versions ignore the line.

A managed update does not rewrite existing units, so an installation from an earlier version keeps the old policy. To see it, run `systemctl --user show control-node.service -p OOMPolicy`, or without `--user` for a System unit. To refresh it, use an executable that has this change. Check it with its `version` command, because a managed update can leave an older launcher in place:

- **User:** when the node is idle, run `control --config PATH service stop`, then `control --config PATH service start --mode user`. While the node runs, `start` leaves the unit as it is. Do this from a terminal on the machine or over SSH, not in a Control task, because the first command ends that task.
- **System:** `service start --mode system` with the same `--config`, as root and with the executable that the unit names in `ExecStart`, rewrites the unit and reloads systemd. The running node is not restarted.
- **Without a new unit:** set the default of the service manager, as in the [setup catalog](../skills/agent-machine-setup/references/catalog.md#limitsoom-policy).

Control accepts its earlier units without the line for start, uninstall, retirement and migration, but no other edits to a User unit. An older CLI treats the new User unit as customized and refuses to change it, so use the current CLI after a downgrade.

### Windows firewall

Generated Windows worker scripts pass `enroll --firewall`. After verified installation and redemption, enrollment adds or refreshes profile-scoped firewall rules before starting the node. If not already elevated, it requests UAC for a separate `service firewall` invocation with absolute executable and profile paths. Approving that prompt does not elevate enrollment or the user-login node. Cancellation or firewall errors fail installation visibly and retain pending enrollment for recovery. Publish a bundle with `--firewall` support before serving the new scripts; an older installer rejects the flag before redeeming the invitation.

For an existing installation or a directly configured host, use the installed CLI explicitly to avoid Windows' unrelated `System32\control.exe`:

```powershell
& "$env:LOCALAPPDATA\Programs\control\control.exe" service firewall
```

Use global `--config PATH` for a custom profile and the corresponding executable path for a custom installation. This operation requests UAC if needed and does not restart the node or change startup mode.

Each profile has six persistent allow rules: inbound UDP, outbound UDP, and outbound TCP to the configured gateway port, for both the installed launcher and `<dataDir>\runtime\control.exe`. UDP uses dynamically selected ICE ports, so the rules restrict executable paths rather than opening a machine-wide port range. Rules apply to Domain, Private, and Public profiles and block edge traversal. No inbound TCP rule is added, port 7331 remains loopback-only, and no firewall profile or unrelated rule is disabled or removed. Explicit block rules and organization policy can still prevent traffic; relay fallback remains available when direct WebRTC is blocked.

Installation and temporary Windows updaters publish verified binaries to the stable runtime path only while the previous process is stopped, preserving the selected versioned source and runtime-selection record. User startup derives a GUI image only at that path. After successful node startup, [node binary cleanup](updates.md#node-binary-retention) removes obsolete sources and the previous recovery selection. Managed updates therefore keep the same firewall-covered execution path without new UAC prompts. Older launchers need a [one-time startup refresh](updates.md#migrate-an-existing-supervisor). `service firewall` does not remove its rules on service stop or uninstall, so restored installations can reuse them. Remove the profile's `ControlFirewall-<profile hash>-*` rules separately when permanently removing the installation.

### Migrate an older Windows installation

Stop the old node with `control service stop`, then install a current CLI. In Administrator PowerShell, run `control service start`. This installs the automatic service using the existing profile and identity, gracefully stops any remaining detached supervisor, and removes the matching legacy `Run\ControlNode` entry. Use global `--config PATH` if the existing profile is in a custom location. A managed node update alone does not replace the installed CLI or register an SCM service.

### Switch Windows to user-login startup

Install a CLI built with user-login support. In Administrator PowerShell under the intended user account, run:

```powershell
control service start --mode user
```

This registers login startup, gracefully stops and disables the old system service, and starts the node under the user's non-elevated interactive token. The profile, identity, workspace, and task/artifact state are retained. Running work is interrupted by this explicit migration, so migrate while idle. The disabled SCM registration remains available for rollback. Later starts and stops need no elevation. To return to boot-time LocalService startup, run `control service start --mode auto` in Administrator PowerShell. That removes this user's login task before starting SCM. Do not run either migration remotely from LocalService or elevate as a different user.

## API reference

| Endpoint | Permission | Purpose |
| --- | --- | --- |
| `POST /v1/fleet/installations` | Fleet owner | JSON `name` or `autoName: true` with an empty `name`, plus `os`, `gateway`, optional `arch`, `ttlSeconds`, `serviceMode: "user"` or `"system"`, and `force` to retract pending explicit-name invitations |
| `GET /v1/fleet/installations` | Fleet owner | List own metadata |
| `DELETE /v1/fleet/installations` | Fleet owner | Delete own revoked invitations and unredeemed ones past expiry; hide redeemed invitations and revoked incomplete Hybrid records needed for credentials or timeout retirement; pending invitations stay; return `removed` and `hidden` |
| `DELETE /v1/fleet/installations/{id}` | Fleet owner | Revoke own invitation and credential |
| `PATCH /v1/fleet/nodes/{id}` | Fleet owner | JSON `disabled` boolean or `name` string, not both; optional `force` only with `name` retracts pending destination-name invitations; return durable machine policy |
| `DELETE /v1/fleet/nodes/{id}?stop=true` | Fleet owner | Unregister own machine and retire its identity, including connected older nodes |
| `DELETE /v1/fleet/nodes/{id}` | Fleet owner | Legacy removal of an offline registration |
| `POST /v1/node/state` | Fresh Ed25519 identity proof | Read and acknowledge only that identity's policy, including after credential revocation |
| `GET /install/{ticket}` | Live unredeemed ticket, or incomplete Hybrid pair | Platform script |
| `GET /install/{ticket}/info` | Live unredeemed ticket, or incomplete Hybrid pair | Pinned metadata; `?arch=amd64` or `arm64` selects `asset` |
| `GET /install/{ticket}/binary` | Live unredeemed ticket, or incomplete Hybrid pair | Stream executable; architecture-detecting invitations require `?arch=amd64` or `arm64` |
| `POST /install/{ticket}/redeem` | Ticket and signed identity proof | Bind machine credential and selected architecture |
| `POST /install/{ticket}/check` | Live ticket; identity proof when a key is supplied | Report whether redemption would be accepted, without using the ticket or reserving a name |

API OS names are `darwin`, `windows`, and `linux`. Omitted `arch` pins both supported architectures in `assets`; `asset` holds the first candidate until selected by `/info?arch=...` or redemption. Architecture-detecting redemption includes `arch` in both the request and signed proof. Recovery must repeat the same architecture, identity, and credential. Legacy pinned invitations retain their original proof format when `arch` is omitted.

Automatic invitation metadata has `autoName: true` and initially an empty `name`. Redemption adds the resolved hostname as `name`; `enrollment.Message` includes this optional lowercase `name` field in the signed JSON. Fixed-name redemption omits it, retaining legacy signature bytes. The gateway persists the selected name in invitation metadata and binds registration credentials to it. Recovery must repeat the same signed name as well as architecture, identity, and credential.

An invitation for an existing name includes `replaceId`, which restricts redemption to that identity. A signed redemption from an existing identity can also adopt a new, available name within its own fleet. The gateway commits the rename, new credential, and revocation of previous installation credentials in one transaction. Installed identities must register using their current bound installation credential. Retired identities cannot be reused.

Installers query `/v1/node/state` with signed `inspectOnly: true` before replacing an existing profile. This reads the policy without acknowledging it or advertising lifecycle support on behalf of the old node. Upgrade the gateway before using installers that send this proof field.

Each fleet can hold at most 4,096 invitation records, including redeemed installation credentials. Creating an invitation prunes that fleet's expired unredeemed records. Local service stop uses authenticated `POST /v1/service/stop` on the node API, with no peer RPC or MCP exposure. Legacy `/v1/admin/` aliases remain superuser-only and operate only on the legacy fleet.
