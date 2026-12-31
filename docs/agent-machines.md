# Machines for agents

[README](../README.md) · [Runbooks](runbooks.md) · [Installation](installation.md) · [Desktop automation](desktop.md) · [Browser](browser.md)

What in the setup of an Ubuntu machine makes agents fail, what to do about it, and what Control itself could do better. To apply this to a machine, use the [setup skill](#check-your-machine).

The research is from December 2026. It has three sources: the code and documentation of [t3os](https://github.com/pingdotgg/t3os) 0.0.9, an audit of a real Ubuntu 26.10 worker in a VM, and tests in disposable Ubuntu 24.04 and 26.04 systems. The main case is an agent on another computer that drives the machine through Control.

## Check your machine

[`skills/agent-machine-setup`](../skills/agent-machine-setup/SKILL.md) is a skill for your agent. It audits the machine, asks how you use it, shows a plan and applies what you approve. It is not part of the Control binary and nothing installs it. From a checkout of this repository, tell your agent:

```text
Follow skills/agent-machine-setup/SKILL.md for my worker NAME.
```

To see only the audit, which changes no settings:

```sh
control exec NAME --raw --stdin -- bash -s < skills/agent-machine-setup/scripts/audit.sh
```

## Why there is no single right setup

t3os turns a spare computer into a machine that only agents use. It erases the disk, gives agents `sudo` without a password, turns off sleep and the user namespace restriction, and asks the owner almost nothing. That is consistent, because it assumes that nothing else is on the machine.

Most Control workers are different. People work on them, they hold personal logins, or other services run there. The same change can then be a repair on one machine and a security hole on the next. So the skill asks who uses the machine before it proposes anything.

Control also removes some reasons for the broad changes. An agent does not need `sudo` on the worker if a Hybrid machine has a System context that takes individually authorized commands. It does not need open ports, because node connections go out and [tunnels](tunnels.md) reach local servers.

## What we found

| Finding | Evidence | What to do |
| --- | --- | --- |
| **One job that runs out of memory can end the node and all its tasks.** systemd's default `OOMPolicy=stop` ends the whole service when the kernel kills one child. | Reproduced with a 60 MB limit on 26.04 and 26.10. With `continue`, or with the job in its own scope, the service survives. | Set the default of the user manager. `daemon-reload` is enough. |
| **`systemd-oomd` can be active and do nothing.** | Ubuntu 26.10 ships `52-oomd-relax.conf`, which turns its pressure rule off for user sessions. `oomctl` listed no monitored group. | Give heavy jobs a memory limit. |
| **The same tool has different versions, depending on how a command starts.** | A login shell found Node 24.24, the node service still had 24.21, and a plain SSH-style shell found a third one. | An absolute path, or `PATH` with the task |
| **`environment.d` files with names such as `90-…` cannot change `PATH`.** | Ubuntu links `/etc/environment` as `99-environment.conf`, which sets `PATH` and wins. A name that starts with `99-z-` works. | See the catalog. |
| **`apt-get` does not wait for a lock.** | It failed after 0 seconds, while `apt` waited. The 120 seconds that `apt-config dump` shows apply only to `apt`. | Set `DPkg::Lock::Timeout`. |
| **A `sudo` rule for only `apt-get` is full root.** | An option of `apt-get` ran a command as user 0. | Do not offer it as the safe middle. |
| **The tested Playwright Chromium cannot use its sandbox.** Playwright turns the sandbox off by default, so nobody notices. | Started with the sandbox, it stopped with `No usable sandbox!`. Installed Chrome worked. Ubuntu ships an AppArmor profile for it. | Use installed Chrome with the sandbox on. |
| **Commands without a window inherit the person's desktop.** | `DISPLAY` and `WAYLAND_DISPLAY` were set in every `exec.run`. | `env -u DISPLAY -u WAYLAND_DISPLAY` |
| **High load does not mean a busy machine.** | 16 kernel tasks were stuck in a graphics driver for 3 days. Load 16, CPU use under 1%. | Check health before tuning. |
| **`/tmp` is in memory on 26.04 and 26.10,** and on the disk on 24.04. | Package contents and both test systems. | `TMPDIR` for large jobs |

The [catalog](../skills/agent-machine-setup/references/catalog.md) has the commands, checks and undo steps, and says which of them were tested.

## Lessons for Control

Proposals. None of this is implemented.

### Adopt

**1. `OOMPolicy=continue` in the generated Linux units.** Both templates in [`service_linux.go`](../internal/installation/service_linux.go) leave the policy to systemd, so a worker needs a manual setting to protect other tasks. Cost: for User services, and when it migrates an older installation, Control compares the whole unit text. Those checks must accept the old and the new text, and existing units need a refresh while the node is idle. A command that loses one child can also continue and report success.

**2. Readiness facts on demand.** `control doctor` checks the login, the gateway, versions, clocks and whether a worker answers. The doctor of t3os also checks the machine itself. `diagnostics.get` could add a pending restart, memory and I/O pressure, blocked kernel tasks, the effective OOM policy, linger, and whether the node's environment is older than the last login. An agent would then not take a load of 16 for a busy machine. Keep it out of the periodic sample, which must not enumerate processes ([D154](decisions.md#d154-in-process-resource-sampling)), and report no process names or paths.

**3. An example runbook that describes the machine.** t3os puts a note for agents on each PC. Control has a better place for it, because `control_describe` returns worker runbooks to every client. What is missing is a good example. The skill has a [template](../skills/agent-machine-setup/references/catalog.md#agentmanifest).

**4. Document the inherited environment.** `exec.run` gets the environment that the node started with. A managed update on Linux and macOS replaces the process but keeps that environment, so a new `PATH` arrives only after systemd restarts the service. The protocol reference explains the search order for `PATH`, but not this.

### Consider

**5. Make commands a likelier victim than the node.** On the audited worker, the node and its commands had the same `oom_score_adj` of 100, and the desktop shell had -500. When the machine runs out of memory, the kernel can therefore pick the node. An unprivileged process may raise its own value, so the helper that starts a command could raise it first. This is small and needs no cgroups. Not tested. It also makes commands likelier victims than other programs of the same user.

**6. An optional memory limit for each command.** t3os limits each agent screen to 6 GB, so that a runaway browser dies alone. [D183](decisions.md#d183-per-invocation-command-resource-accounting) leaves such limits to future work. On Linux, a systemd scope for each command would do it, and cancelling a task ended its scope in our test. As today, a program that leaves the session on purpose survives. Open points are workers without a user manager, limits that the owner has set on the service, and an answer other than ignoring the request where limits are not available.

**7. A way to remove variables from a command.** `exec.run` can set variables but not remove them. An optional `unsetEnv` would replace `env -u DISPLAY`. Keep inheritance as the default, because desktop commands rely on it. This prevents accidents. It is not isolation, since the command can still find the desktop's sockets.

**8. A private temporary folder for each task,** on the disk and removed at the end. It would avoid a full `/tmp` in memory. But programs that a task leaves running on purpose would lose their files, and long paths break Unix sockets. Do it only on request, if at all.

### Already there

t3os learned some things the hard way that Control handles: commands as argument arrays instead of quoted shell text, cleanup of everything that a command started ([D263](decisions.md#d263-command-cleanup-covers-the-whole-session)), a search in the command's own `PATH` ([D243](decisions.md#d243-a-commands-own-path-finds-it)), a private browser home for each owner, a check for free disk space before it accepts a task, and updates that wait until the node is idle.

### Do not adopt

Control should not change the machine by itself: no `sudo` rules, kernel settings, firewall, sleep policy, automatic login or restarts of the operating system. A wrong default would reach every machine of a fleet and could remove the way to repair it. These choices belong in the skill, where the owner decides. The same goes for a timer that restarts the network after failed pings, and for usage pings to a vendor.

## Not verified

- The author of t3os reports about 70% fewer errors caused by the machine than on Macs. The repository has no data for that.
- The AppArmor profile for Playwright's Chromium passes the parser. We have not run a browser with it.
- Moving `/tmp` to the disk was not tested across a restart.
- Settings for physical hardware, such as CPU governors and watchdogs, come from t3os and the documentation. Both test systems were virtual.
