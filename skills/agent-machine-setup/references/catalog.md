# Catalog of changes

Ids match the output of `scripts/audit.sh`. Each entry says what goes wrong, what the options cost, how to check the effect and how to undo it.

"Root" means the System worker of a Hybrid machine, `sudo`, or the owner. "Tested" means that the commands ran on disposable Ubuntu systems (26.04, some also 24.04) or on a real 26.10 worker, not on your machine.

**Undo restores what was there, not a default.** Before each change, record the old value or file, and whether it was set at all. "Delete the file" applies only to a file that this plan created and nobody has changed since.

## Profiles

Defaults, not rules. **Yes** goes into the plan. **Ask** needs a question first. **No** stays out unless the user brings it up.

| Item | Agents only | Agents and people | Somebody's computer | Runs a service |
| --- | --- | --- | --- | --- |
| `health.*` | Yes | Yes | Yes | Report, owner decides |
| `access.sudo` without a password | Ask | No | No | No |
| `access.linger` | Yes | Yes | Ask | Yes, for the node |
| `access.exposure`, firewall | Ask | Ask | Ask | Report |
| `access.autologin` | Ask, if it needs a desktop | No | No | No |
| `power.sleep` | Yes, Ask with a battery | Yes, Ask with a battery | Ask | Yes |
| `power.desktop`, no lock | Ask, if it needs a desktop | No | No | No |
| `power.cpu` performance | Ask | Ask | No | No |
| `power.recovery` | Ask | Ask | No | Report |
| `browser.sandbox` | Ask | Ask, narrow option | Ask, narrow option | No |
| `limits.inotify` | Yes | Yes | Yes | Yes |
| `limits.files` | If something hits it | If something hits it | If something hits it | No |
| `limits.oom-policy` | Yes | Yes | Yes | Ask |
| `limits.tmp` on disk | Ask | Ask | No | No |
| `limits.swap` | Ask | Ask | No | Report |
| `tools.core` | Yes | Yes | Yes | Ask |
| `shell.path` | Yes | Yes | Ask | Ask |
| `upkeep.apt-lock` | Yes | Yes | Yes | Yes |
| `upkeep.updates`, restart policy | Ask | Ask | No | Report |
| `agent.manifest` | Yes | Yes | Yes | Yes |

## Health

**`health.reboot`.** Updates wait for a restart, so the machine runs an old kernel or libraries. Ask when it can restart. First read [the last step of the order](../SKILL.md#order-and-hazards).

**`health.stuck-tasks`.** A task in kernel state `D` uses no CPU, but adds 1 to the load average. An agent that reads the load thinks the machine is busy, and `make -l` holds jobs back. The audit calls it a problem only if tasks stay blocked and the kernel reported hung tasks. Read the reports with `journalctl -k -b --no-pager -o cat | grep -A 25 'blocked for more than'`. Tasks that wait for network storage continue when it returns. Tasks stuck in a driver usually need a restart. A newer kernel may fix the cause or not. If they come back, report the driver in the trace.

**`health.failed-units`.** Read `systemctl status UNIT`. Repair or disable only what the owner recognizes.

**`health.oom`.** The whole machine ran out of memory. Find out what was killed, then look at `limits.oom-policy`, job limits and `limits.swap`, in this order.

**`health.disk`.** Show the largest folders under `~/.cache`, `~/.npm`, `~/go`, `/var/log` and container storage. Delete nothing without a yes for each item. A cache can be the only copy of something slow to build.

## Access

### `access.sudo`

An agent that cannot install a missing tool works around it, often badly and without telling anyone.

- **Approve each time.** A Hybrid machine has a second worker that runs as root. Find it through `control_nodes`: the same `hybridId` as the User worker, and `hybridRole: "system"`. Do not guess it from the name. Then send the approved command there, such as `control exec SYSTEM_NODE -- apt-get install -y ripgrep`. Each command is a separate, recorded instruction, and no standing right remains. Prefer this for Control workers. Without such a pair, the owner installs packages.
- **`sudo` without a password.** Every program that runs as this account controls the whole machine, with all accounts and logins on it. That includes one that a web page tricked an agent into starting. This needs its own yes, also on a machine for agents only. Keep a root session open while you do it.

  ```sh
  set -e
  test ! -e /etc/sudoers.d/90-agent-machine
  f=$(mktemp)
  echo 'ACCOUNT ALL=(root) NOPASSWD: ALL' >"$f"
  visudo -cf "$f"
  install -m 440 -o root -g root "$f" /etc/sudoers.d/90-agent-machine
  rm -f "$f"
  visudo -c
  ```

  Run it as a script, so that `set -e` stops at the first error. If the last `visudo -c` fails, delete the new file at once. Check as that account in a new session: `sudo -n true`. Undo: delete the file, then `visudo -c`. Tested.

Do not offer a rule for only `apt-get`. It looks narrow but is full root: `apt-get` runs any command that an option names. Tested.

### `access.root-groups`

Members of `docker`, `lxd`, `incus-admin` or `disk` can become root. That can be fine, but then the answer "nothing as root" is not true. Tell the owner. Removing the account from a group (`gpasswd -d ACCOUNT lxd`) takes effect at the next login. Rootless Podman gives agents containers without this.

### `access.linger`

Without linger, a user service such as `control-node.service` starts at the first login and stops at the last logout.

`loginctl enable-linger ACCOUNT`, as root. Check: `loginctl show-user ACCOUNT -p Linger`. Undo: `loginctl disable-linger ACCOUNT`. Cost: everything in that user manager also runs without a login. Tested.

### `access.autologin`

After a restart, a user service runs, but there is no desktop until somebody signs in. Desktop automation then fails, while commands and headless browsers work.

- **No automatic login.** A person signs in after each restart. Right for every machine that people can touch.
- **Automatic login.** In `/etc/gdm3/custom.conf`, under `[daemon]`: `AutomaticLoginEnable=true` and `AutomaticLogin=ACCOUNT`. Whoever stands at the machine has the session. The login keyring stays locked, so apps can ask for its password. Copy the file first. Undo: restore it.
- **A separate virtual display.** See `browser.display`. Often better, because it needs no login at the screen.

### `access.exposure`

Development servers often listen on all addresses. Without a firewall, everybody on the network reaches what an agent starts.

First ask who should reach the machine. Over Control, usually nobody has to: node connections go out, and `control tunnel` or `control forward` opens a remote port on the user's own computer. So the cheapest fix is a habit, to bind servers to `127.0.0.1`. Put it into the machine note.

If the owner wants a firewall, list the ports in use with `ss -tulpn` and ask about each one. Keep the manager that is there. With `ufw` or `firewalld`, use its own commands and its own way back, and do not add a second set of rules next to it. Docker publishes ports past `ufw`, so bind published ports to `127.0.0.1` as well.

Only on a machine without a manager, use an nftables table of your own. The owner needs another way in, such as a console. Allow established connections, loopback, ICMP and ICMPv6, DHCPv6 replies (UDP 546 from `fe80::/10`), and each port that the owner named. Ask whether devices must find the machine by name (mDNS, UDP 5353). Choose names that do not exist yet for `$TABLE` and `$REVERT`, and run this as one command, so that no rule loads without its revert:

```sh
nft -c -f "$RULES" &&
  ! nft list table inet "$TABLE" 2>/dev/null &&
  systemd-run --unit="$REVERT" --on-active=300 --timer-property=AccuracySec=1s "$(command -v nft)" delete table inet "$TABLE" &&
  systemctl is-active --quiet "$REVERT.timer" &&
  nft -f "$RULES"
```

Then prove new connections from outside, over IPv4 and IPv6, and check that containers still work. Only then stop the timer: `systemctl stop "$REVERT.timer"`. Never use `flush ruleset`. It deletes the rules of Docker and others. The rules are gone after a restart. To keep them is a second change with its own yes. Tested on 24.04 and 26.04, but not with a real remote connection.

### `access.ssh`

The audit cannot see the effective settings. As root, `sshd -T` shows them, and `sshd -T -C user=NAME,host=HOST,addr=ADDRESS` shows them for one login, with `Match` blocks.

If passwords work and strangers can reach the port, offer keys only. This can lock out people and programs that you do not know of, so first ask the owner who logs in and how. The owner also needs another way in.

1. Prove a key login for each account that must keep access.
2. Write `/etc/ssh/sshd_config.d/00-agent-machine.conf` with `PasswordAuthentication no`. The name starts with `00` because sshd keeps the first value that it reads, and cloud images ship a `50-cloud-init.conf`. Add `KbdInteractiveAuthentication no` only if nobody uses one-time codes.
3. Run `sshd -t`. Schedule a revert that deletes the file and reloads `ssh`, in the way shown for the firewall.
4. Reload. Open a new connection for each account while the old one stays open. Then stop the revert.

Undo: delete the file and reload. The change and the revert were tested on 24.04 and 26.04 through `sshd -T`, not with real logins.

## Power and recovery

### `power.sleep`

Work stops when the machine sleeps, and nobody is there to wake it.

- **Never sleep:** `systemctl mask sleep.target suspend.target hibernate.target hybrid-sleep.target suspend-then-hibernate.target`. For laptops, also write `/etc/systemd/logind.conf.d/90-agent-machine.conf` with `[Login]`, `HandleLidSwitch=ignore` and `HandleLidSwitchExternalPower=ignore`, then run `systemctl reload systemd-logind`. Undo: unmask only the targets that were not masked before, delete the file, reload. Tested. On a laptop this also stops the emergency sleep at low battery, so offer it only for one that stays plugged in and has air.
- **Only during a job.** `systemd-inhibit --what=sleep:idle --why='agent job' COMMAND`. Nothing stays behind. It may need an administrator, and closing the lid can still win.
- **Only while plugged in.** Set it in the desktop's power settings. Better for a personal laptop: a closed one that keeps running in a bag gets hot.
- **Leave it,** and wake it when needed. Control has Wake-on-LAN.

### `power.desktop`

Only for desktop automation on a machine without people. A locked or blanked screen hides the apps from the agent. As the desktop account:

```sh
gsettings set org.gnome.desktop.session idle-delay 0
gsettings set org.gnome.desktop.screensaver lock-enabled false
gsettings set org.gnome.settings-daemon.plugins.power sleep-inactive-ac-type nothing
```

Note the old values first. Undo: set them back, or `gsettings reset` those that were not set. Cost: an open session for whoever is at the screen. With people around, keep the lock.

### `power.cpu`

`powersave` with `balance_performance` slows some builds. On a VM the host decides, so skip it. On hardware, compare one real build under `powerprofilesctl set performance` first, and keep the setting only if the time drops. Cost: heat, noise and power.

### `power.recovery`

- **Restart after a kernel panic.** `kernel.panic = 10` in `/etc/sysctl.d/90-agent-machine.conf`. It cannot help with a disk that waits for a passphrase, and a panic at every start becomes a loop. Do not add `kernel.panic_on_oops` on a machine that people use: it turns many survivable errors into restarts with data loss.
- **Hardware watchdog.** Only for hardware that hangs in practice, and with somebody near it for the first start. Some watchdogs are broken and restart the machine again and again.
- **Power returns.** Only the firmware can turn the machine on after a power cut. The owner sets it.
- **Encrypted disk.** It waits for a passphrase at every start. Say so before you promise that the machine comes back.

## Browsers and screens

### `browser.sandbox`

Ubuntu blocks user namespaces for programs without an AppArmor profile. Chrome from Google's package has one. The Chromium that Playwright downloads has none. Started with its sandbox, it stops with `No usable sandbox!`.

Playwright's own API hides this, because `chromiumSandbox` is `false` by default. The browser then works, but without protection from hostile web pages. So the question for the owner is not only "does it start" but "does it visit pages that you do not control". For tests of your own app, no sandbox can be acceptable.

1. **Use installed Chrome.** No system change. In Playwright, `channel: "chrome"` with `chromiumSandbox: true`. Put it into the machine note. Recommended where Chrome is installed and tests do not pin a Chromium version.
2. **Allow one more browser.** Root writes a profile such as `/etc/apparmor.d/agent-machine-playwright`:

   ```text
   abi <abi/4.0>,
   include <tunables/global>
   profile agent-machine-playwright /home/ACCOUNT/.cache/ms-playwright/chromium*/chrome-*/{chrome,chrome-headless-shell} flags=(unconfined) {
     userns,
   }
   ```

   Load it with `apparmor_parser -r FILE`. Undo: `apparmor_parser -R FILE`, then delete it. Be honest about what it allows: the account can write to this path, so any program that it puts there gets the same right. It stops accidents and other accounts, not this account. A browser in a folder that only root can write is stricter, but then root has to install each version. The parser accepts the profile. Nobody has run a browser with it, so test that first.
3. **Lift the restriction for everything.** `kernel.apparmor_restrict_unprivileged_userns = 0` in `/etc/sysctl.d/90-agent-machine.conf`. It fixes most browsers and Electron apps at once. It also lets every program of every account reach kernel code that has had many privilege bugs. Its own yes, and only for "agents only". Undo: remove the line and set the recorded value.

Check with the browser that failed, with its sandbox on. A page that loads is not proof. `chrome://sandbox` in that browser shows the state. A failed start can leave a crash report in `/var/crash`.

Chrome inside `bwrap` failed on the audited worker, although Chrome alone worked. `bwrap` has its own profile, which option 3 may not lift either. If an agent's command sandbox uses `bwrap`, the browser has to start outside of it. That is a decision for the owner.

Snap browsers cannot see hidden folders in the home folder or `/tmp`, so profiles and downloads placed there fail. Prefer a package from the browser's maker for automation.

### `browser.display`

- **Headless.** Enough for most websites, tests and screenshots. No change.
- **A display of its own.** `xvfb-run -a COMMAND` for programs that insist on a window. Install `xvfb`. Agents and people then do not fight over one mouse.
- **The person's desktop.** Needed for apps that are signed in there. Only one agent at a time, with a lease, and with the person's consent.

### `shell.display`

A command that inherits `DISPLAY` opens its windows on somebody's desktop. In one t3os incident, a line of Python that reached Bash by mistake (`import ...`) started a screenshot tool with the same name, which held the screen for days. Start headless work without a display: `env -u DISPLAY -u WAYLAND_DISPLAY COMMAND`. Put it into the machine note. Do not remove the variables from the whole user manager, because desktop automation needs them.

## Limits

### `limits.inotify`

Editors, dev servers and test watchers fail with `ENOSPC: System limit for number of file watchers reached` or `EMFILE`, although the disk has space. The limit counts for the account, so a person's editor and an agent's servers share it.

`/etc/sysctl.d/90-agent-machine.conf`:

```text
fs.inotify.max_user_watches = 524288
fs.inotify.max_user_instances = 1024
```

Only raise a limit. The kernel scales the default with RAM, so a large machine can already have more. `sysctl --dry-run -p FILE`, then `sysctl -p FILE`. Check: `sysctl fs.inotify`. Undo: delete the lines and set the old values. Cost: about 1 KB of kernel memory for each watch in use, none for unused ones. Read other files in `/etc/sysctl.d` first, because a later name wins.

### `limits.files`

Services start with a soft limit of 1024 open files and a much higher hard limit. Most runtimes raise it by themselves. Change it only if a tool fails with `too many open files`, because old programs that use `select()` break above 1024.

- **One command:** `bash -c 'ulimit -Sn 65536 && exec "$@"' bash COMMAND ARG`. Prefer this. `-S` matters: without it, the hard limit drops as well.
- **All services of the account:** `DefaultLimitNOFILE=65536:HARD`, with the present hard limit from `ulimit -Hn`, in the file from `limits.oom-policy`. It reaches a service only after that service restarts. Tested.

### `limits.oom-policy`

With `OOMPolicy=stop`, the systemd default, the kernel kills one process that used too much memory, and systemd then ends the whole service. For `control-node.service`, that is every task on the node. `Restart=` brings the node back, but not the work.

First look at the unit: `systemctl --user cat control-node.service`. If it has the line `OOMPolicy=continue`, there is nothing to do, and a default of the manager would not count for it. Units from older versions of Control lack it. If this Control version writes the line, refreshing the service adds it, but that restarts a User node. The default of the manager works without a restart.

Set the default of the manager. Do not add a drop-in to `control-node.service`: when Control migrates an older installation, it refuses a unit with custom drop-ins.

- **User services:** `~/.config/systemd/user.conf.d/90-agent-machine.conf`, no root needed:

  ```ini
  [Manager]
  DefaultOOMPolicy=continue
  ```

  Then run `systemctl --user daemon-reload`. Running services get it at once, without a restart. It applies to all services of this account: one that loses a child process keeps running, possibly in a broken state. That is why it is not the systemd default.
- **The System worker:** the same lines in `/etc/systemd/system.conf.d/90-agent-machine.conf`, then `systemctl daemon-reload`. This changes the default of every system service, databases included. It needs its own yes, and is seldom worth it, because heavy work should not run there.

Check: `systemctl --user show control-node.service -p OOMPolicy`. Undo: delete the line and reload. Tested with real out-of-memory kills.

`systemd-oomd` may not help, even when it is active. Ubuntu 26.10 turns its pressure rule off for user sessions, to protect the desktop. `oomctl` lists what it watches. An empty list means that only the kernel acts, and it acts late.

`continue` keeps the service alive. It does not keep the machine responsive, and the kernel can still pick the node itself. For that, give heavy jobs a limit of their own:

```sh
systemd-run --user --scope -q --expand-environment=no -p MemoryMax=8G -p MemorySwapMax=1G COMMAND
```

At the limit, the kernel kills processes inside this job and nothing outside it. The exit code is often 137. But if only a child dies, the main command can go on and even report success, so read its output. Cancelling the Control task still ends it. Tested. Such a job leaves the limits of the service that started it, so do not use this where the owner has capped that service. Choose the value so that all jobs that run together, the node and the desktop fit into RAM. Suggest near 60% of RAM if there is one heavy job at a time, and put it into the machine note.

### `limits.tmp`

Ubuntu 26.04 keeps `/tmp` in memory, at most half of RAM. 24.04 keeps it on the disk. In memory, large builds, browser profiles and downloads fill it, and that memory is missing elsewhere. On 26.04, systemd also deletes files there after about 10 days without use.

- **Leave it,** and set `TMPDIR=$HOME/.cache/tmp` for large jobs. Nothing cleans that folder. The smallest change, and enough for most machines. Create the folder and mention it in the machine note.
- **Put it on the disk:** `systemctl mask tmp.mount` and restart. Only if `systemctl cat tmp.mount` shows the file from systemd and `/etc/fstab` has no line for `/tmp`. Otherwise somebody chose this on purpose. `/tmp` is then a folder on `/`. Cost: slower for small files, and old files stay until the cleanup. Undo: `systemctl unmask tmp.mount` and restart. The commands are tested, the restart is not.

### `limits.swap`

Without swap, a short peak kills a job. With too much on a slow disk, the machine crawls instead. Suggest 4 to 8 GiB if there is none, and job limits before more swap. Swap can write secrets from memory to the disk. Check the file system, encryption and hibernation first. btrfs needs special steps. Adding a swap file changes `/etc/fstab`, so show the line first. Do not resize partitions here.

### `limits.filesystem`

On btrfs and xfs, `cp --reflink=auto` and some package managers share file contents between worktrees. ext4 cannot. That matters with many worktrees of large projects. Do not convert a file system in this wizard. For a new disk or a reinstall, suggest xfs or btrfs for the projects.

## Tools and shells

### `tools.core`

On Ubuntu and Debian:

```sh
apt-get install -y ripgrep fd-find tmux sqlite3 python3-venv python3-pip git curl jq unzip zip file build-essential pkg-config
test -e /usr/local/bin/fd || ln -s /usr/bin/fdfind /usr/local/bin/fd
```

First run `apt-get install -s` with the same names, which only simulates. Stop if it removes or upgrades something else. If `needrestart` is installed, it can restart services after the install, also `control-node`. Install what is missing, not everything. `fd` has another name on Debian and Ubuntu, so agents do not find it without the link. Add `shellcheck`, `uv`, `ffmpeg`, ImageMagick or containers only if the user's work needs them. Prefer the distribution's packages. Say so when a tool needs an install script from a website, and let the user decide. Check: `command -v` through the route that agents use. Undo: `apt-get remove` the names that you added. Upgraded dependencies stay.

### `tools.variants`

Since 25.10, Ubuntu uses the Rust versions of `sudo` and the core utilities by default. Most commands work the same. If a rarely used option fails, look at the version before you doubt the script. Nothing to change. A line in the machine note helps.

### `shell.path`

One tool, up to three versions. A plain `ssh host command`, a login shell and a user service each build `PATH` in their own way. Ubuntu's `~/.bashrc` returns before its end when the shell is not interactive, so lines at the bottom do nothing for agents. A user service keeps the `PATH` that it started with. An upgrade of Node reaches it only after a new login and a restart of the service by systemd. An update of Control does not count: the new version takes over the old environment.

- **One task.** An absolute path, or `PATH` in `env` of `exec.run`. Works at once, no change on the machine.
- **One stable link** in `~/.local/bin`, such as `ln -s /path/to/node/bin/node ~/.local/bin/node`. Then an upgrade changes one link. Refuse to replace a file that exists. A plain SSH command may not search this folder.
- **A link in `/usr/local/bin`.** Every kind of shell finds it. Tested. But root finds it too. If the target is in a folder that the account can write, as with nvm or `~/.local`, then that account can run code as root. Use it only for programs that root installed.
- **`PATH` for user services.** `~/.config/environment.d/99-z-agent-machine.conf` with `PATH=$HOME/.local/bin:$PATH`, then `systemctl --user daemon-reload` and a restart of the service. The name matters: `99-environment.conf` sets `PATH` from `/etc/environment` and wins over earlier names such as `90-…`. A desktop login can still replace the value. Tested.

If a versioned folder comes earlier in `PATH`, that one still wins, so clean that up as well.

Check: the `shell.path` line of the audit, through the route that agents use. `--shells` adds the comparison with plain and login shells.

### `tools.git-identity`

Only if agents commit on this machine. Ask for the name and address. Do not copy them from another computer without asking.

### `tools.containers`

Rootless Podman needs no root group. Docker is more compatible, but its group is root without a password. Ask which one, and only if the work needs containers.

### `agent.kvm`

Only for VMs and Android emulators. `usermod -aG kvm ACCOUNT`, then sign in again. A user manager with linger keeps the old groups until it restarts. In a VM, the host must allow nested virtualization.

## Upkeep

### `upkeep.apt-lock`

`apt-get` fails at once while another install or the daily update holds the lock. `apt` already waits 120 seconds on Ubuntu, but scripts and agents use `apt-get`. `apt-config dump` shows a timeout of 120 and hides the difference.

`/etc/apt/apt.conf.d/90-agent-machine`: `DPkg::Lock::Timeout "600";`. Undo: remove the line. Tested.

### `upkeep.updates`

Keep security updates on. The question is who restarts the machine for a new kernel.

- **A person restarts it.** The audit shows when it is due. The default.
- **Automatic, at a fixed hour.** In `/etc/apt/apt.conf.d/90-agent-machine`:

  ```text
  Unattended-Upgrade::Automatic-Reboot "true";
  Unattended-Upgrade::Automatic-Reboot-Time "04:30";
  Unattended-Upgrade::Automatic-Reboot-WithUsers "false";
  ```

  Write each name in full. Without a valid time, the default is `now`. Check all three with `apt-config dump | grep Automatic-Reboot`. The last line spares people who are logged in, but not Control tasks. It needs its own yes, and a machine that starts without a person. Undo: remove the lines, and cancel a planned restart with `shutdown -c`.

Also update tools that apt does not know, such as Node in a folder or agent programs. List them in the machine note with the way to update them.

### `upkeep.journal`

If the journal takes space that the machine needs: `SystemMaxUse=500M` in `/etc/systemd/journald.conf.d/90-agent-machine.conf`, then restart `systemd-journald`. Keep enough to look back some weeks.

### `upkeep.clock`

Repair the time service that is installed. Do not add a second one.

### Backups

Ask whether anything on the machine exists only there. Agents delete things by mistake. If a VM host or a cloud provider offers snapshots, one before the changes is the best undo there is. The owner takes it.

## `agent.manifest`

Agents repeat the same discovery in each session, and repeat the same mistakes. A short note ends that.

- **Control worker.** A runbook in the worker's store, `~/.local/state/control/runbooks/machines/WORKER_ID/this-machine/RUNBOOK.md`, or below `$XDG_STATE_HOME/control/runbooks/` if that is set. `WORKER_ID` is the stable ID from `control_nodes`, so a new name changes nothing. `control_describe` returns it to every client that may read the worker. No client needs a setup.
- **Agents that run on the machine.** The global instruction file of each one, such as `~/.claude/CLAUDE.md` or `~/.codex/AGENTS.md`. Keep one text and link or import it.

Keep it under 60 lines. Write facts that an agent cannot see at a glance, and rules that the owner stated. No secrets, addresses or account names. Fill this template with what the audit and the answers showed:

```markdown
---
title: How to work on this machine
description: Limits, tools and house rules of this worker. Read before the first command.
---

# How to work on this machine

- Used by: agents and people. Ask before you restart it or use the desktop.
- Root: not in this account. Ask the user to approve each command on the System worker.
- Missing tool: ask to install it. Do not work around it.
- Heavy jobs: `systemd-run --user --scope -q --expand-environment=no -p MemoryMax=8G COMMAND`. 16 GB RAM, 8 CPUs.
- Large temporary files: `TMPDIR=$HOME/.cache/tmp`. `/tmp` is in memory.
- Websites: headless Chrome, in Playwright `channel: "chrome"` and `chromiumSandbox: true`.
- Commands without a window: `env -u DISPLAY -u WAYLAND_DISPLAY COMMAND`.
- Servers: bind to `127.0.0.1` and open them with a Control tunnel.
- Work that outlives a task: ask first, then `systemd-run --user --unit=NAME COMMAND`. Say who stops it and when.
- Node is linked in `~/.local/bin`. Update it with: ...
```

Check: `control runbooks --node NODE` lists it, without source errors. Undo: delete the file.

## Restart the node

Needed only for `limits.files` and a new `PATH`. It ends every task, tunnel and view on that node, so it needs its own yes. Check `control_activities` and the leases just before.

- **From the other worker of a Hybrid pair.** Best, because you keep a way in. Find the pair as in `access.sudo`. As root: `systemctl --user -M ACCOUNT@ restart control-node.service`.
- **From the same node, with a delay.** The task has to end before the restart:

  ```sh
  systemd-run --user --on-active=5 --timer-property=AccuracySec=1s systemctl --user restart control-node.service
  ```

  Without `AccuracySec`, it can take a minute longer. If the node does not come back, somebody has to go to the machine. Without a second way in, leave the restart to the owner.

Then wait for the same stable ID to come online, and check the new value in a task. Both forms were tested with a stand-in service, not with a real node.

## Leave out

These come up in guides or in [t3os](https://github.com/pingdotgg/t3os), which targets a freshly erased computer that only agents use. On a machine that already has an owner, do not propose them:

- New partitions, volumes or file systems.
- A kernel from another Ubuntu release, or removing `snapd` and the apps that came with it.
- Turning off mitigations, AppArmor or automatic security updates.
- Preferring IPv4 for all programs without a measured IPv6 problem.
- A timer that restarts the network after failed pings. It cuts connections during a short outage.
- A Python alias, another shell or another `sudo` for everybody.
- Permission modes of agent programs. They belong to the user of that program, not to the machine.
