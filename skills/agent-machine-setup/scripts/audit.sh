#!/usr/bin/env bash
# Read-only audit of a Linux machine that runs AI agents.
#
#   control exec NODE --raw --stdin -- bash -s < audit.sh      a Control worker
#   ssh HOST 'bash -s' < audit.sh                              over SSH
#   bash audit.sh                                              on the machine
#
# Run it as the account that runs the agents, through the same route that starts
# them. A login terminal has a different PATH, limits and display.
#
# It changes no setting, never asks for a password and makes no network request.
# Its only privileged command is `sudo -n true`, which does nothing and leaves a
# line in the log. It prints ports and the names of units and packages, but no
# addresses, host names, account names, configuration lines or secrets.
#
# With --shells it also compares PATH in a plain and a login shell. That runs the
# startup files of the account, which can do anything, so ask first:
#   ... bash -s -- --shells < audit.sh
#
# Output: STATUS  id  detail. The ids match references/catalog.md.
#   OK     nothing to do
#   GAP    can stop or mislead an agent
#   RISK   exposure or data loss to raise with the owner
#   INFO   a fact that a choice depends on
#   SKIP   not applicable, or not readable from this account

# Everything is in functions, because the script itself can arrive on stdin.
export LC_ALL=C SYSTEMD_PAGER=cat PAGER=cat

say() { printf '%-5s %-22s %s\n' "$1" "$2" "$3"; }
have() { command -v "$1" >/dev/null 2>&1; }
value() { sysctl -n "$1" 2>/dev/null; }
join() { paste -sd' ' -; }
user_ctl() { XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)} timeout 10 systemctl --user "$@" 2>/dev/null; }

# The default target alone is not enough: servers have graphical.target too.
desktop_at_boot() {
  [[ $(systemctl get-default 2>/dev/null) == graphical.target ]] && systemctl cat display-manager.service >/dev/null 2>&1
}

facts() {
  local people sessions gui=no battery=no
  # shellcheck disable=SC1091
  say INFO facts.os "$(. /etc/os-release && echo "$PRETTY_NAME"), kernel $(uname -r), $(uname -m)"
  virt=$(systemd-detect-virt 2>/dev/null || true)
  say INFO facts.hardware "$(nproc) CPUs, $(awk '/^MemTotal/{printf "%.0f GiB RAM", $2/1048576}' /proc/meminfo), virtualization: ${virt:-unknown}"
  desktop_at_boot && gui=yes
  compgen -G '/sys/class/power_supply/BAT*' >/dev/null && battery=yes
  people=$(awk -F: '$3>=1000 && $3<60000 && $7 !~ /(nologin|false)$/' /etc/passwd | wc -l)
  sessions=$(loginctl list-sessions --no-legend 2>/dev/null | while read -r id _; do
    loginctl show-session "$id" -p Class -p Type -p Remote --value 2>/dev/null | join
  done | grep -v manager | sort | uniq -c | awk '{$1=$1; print}' | paste -sd';' -)
  say INFO facts.people "$people local login accounts, desktop at boot: $gui, battery: $battery, sessions now (count, remote, type, class): ${sessions:-none}"
  say INFO facts.services "control: $( (systemctl list-units 'control-node*' --no-legend --plain; user_ctl list-units 'control-node*' --no-legend --plain) 2>/dev/null | awk '{print $1"="$3}' | join), sshd: $(systemctl is-active ssh.socket ssh.service sshd.service 2>/dev/null | grep -qx active && echo active || echo not running)"
  [[ $(id -u) != 0 ]] || say INFO facts.account "this audit runs as root. Repeat it as the account that runs the agents"
}

health() {
  local stuck hung failed kills limited used mount up
  if ! have apt-get; then
    say SKIP health.reboot "only known on Debian and Ubuntu"
  elif [[ -e /run/reboot-required ]]; then
    up=$(awk '{printf "%d", $1/86400}' /proc/uptime)
    say GAP health.reboot "restart pending after updates ($(sort -u /run/reboot-required.pkgs 2>/dev/null | join)), up $up days"
  else
    say OK health.reboot "no restart pending"
  fi
  # A blocked task adds to the load average but uses no CPU. Agents then think the machine is busy.
  # One look proves nothing, because every disk access blocks for a moment. So look twice.
  if ! have ps; then
    say SKIP health.stuck-tasks "no ps command"
  else
    stuck=$(comm -12 <(ps -eLo stat=,tid= | awk '$1 ~ /^D/ {print $2}' | sort) <(sleep 3; ps -eLo stat=,tid= | awk '$1 ~ /^D/ {print $2}' | sort) | wc -l)
    hung=$(journalctl -k -b -q -o cat 2>/dev/null | grep -c 'blocked for more than')
    [[ -n $(journalctl -k -n 1 -q 2>/dev/null) ]] || hung=unknown
    if [[ $hung == unknown ]] && ((stuck)); then
      say INFO health.stuck-tasks "$stuck tasks stayed blocked for 3 seconds. This account cannot read the kernel journal, so the cause is unknown"
    elif ((stuck && hung)); then
      say GAP health.stuck-tasks "$stuck tasks stayed blocked for 3 seconds, and the kernel reported $hung hung tasks since the start. Load average $(cut -d' ' -f1 /proc/loadavg) does not show real use"
    elif ((stuck)); then
      say INFO health.stuck-tasks "$stuck tasks stayed blocked for 3 seconds. Could be slow storage. Look again later"
    else
      say OK health.stuck-tasks "none now, load $(cut -d' ' -f1-3 /proc/loadavg), hung-task reports since the start: $hung"
    fi
  fi
  failed=$( (systemctl --failed --no-legend --plain; user_ctl --failed --no-legend --plain) 2>/dev/null | awk '{print $1}' | join)
  if [[ -n $failed ]]; then say GAP health.failed-units "$failed"; else say OK health.failed-units "none"; fi
  if journalctl -k -n 1 -q >/dev/null 2>&1 && [[ -n $(journalctl -k -n 1 -q 2>/dev/null) ]]; then
    # A kill inside a memory-limited unit means that the limit worked. Only the others mean a full machine.
    kills=$(journalctl -k -q --since -30d -o cat 2>/dev/null | grep -c '^Out of memory: Killed')
    limited=$(journalctl -k -q --since -30d -o cat 2>/dev/null | grep -c '^Memory cgroup out of memory: Killed')
    if ((kills)); then say GAP health.oom "the machine ran out of memory: $kills kills since the last boot, 30 days at most (and $limited inside limited units)"; else say OK health.oom "no report of a full machine in the kernel journal of this boot ($limited kills inside limited units)"; fi
  else
    say SKIP health.oom "this account cannot read the kernel journal"
  fi
  while read -r used mount; do
    used=${used%\%}
    if ((used >= 80)); then say GAP health.disk "$mount $used% used"; else say INFO health.disk "$mount $used% used, $(df -h --output=avail "$mount" | tail -1 | tr -d ' ') free"; fi
  done < <(df --output=pcent,target / "$HOME" /tmp /var 2>/dev/null | tail -n +2 | sort -uk2)
}

access() {
  local groups linger ports active='' tool auto
  if [[ $(id -u) == 0 ]]; then
    say INFO access.sudo "already root"
  elif ! have sudo; then
    say GAP access.sudo "no sudo"
  elif sudo -n true 2>/dev/null; then
    say INFO access.sudo "sudo works without a password, or its login is still cached"
  else
    say GAP access.sudo "sudo needs a password, so an unattended agent cannot install a missing package here"
  fi
  groups=$(id -nG | tr ' ' '\n' | grep -xE 'docker|lxd|incus-admin|libvirt|disk' | join)
  [[ -z $groups ]] || say RISK access.root-groups "member of $groups, which gives root without sudo"
  linger=$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null)
  if [[ $linger == yes ]]; then
    say OK access.linger "user services run without a login"
  else
    say GAP access.linger "user services stop at logout and do not start at boot"
  fi
  if desktop_at_boot; then
    auto=$(grep -qhsiE '^[[:space:]]*(AutomaticLoginEnable[[:space:]]*=[[:space:]]*true|User[[:space:]]*=|autologin-user[[:space:]]*=)' /etc/gdm3/custom.conf /etc/gdm/custom.conf /etc/sddm.conf /etc/sddm.conf.d/*.conf /etc/lightdm/lightdm.conf /etc/lightdm/lightdm.conf.d/*.conf && echo 'automatic desktop login may be configured. Look at the display manager settings')
    say INFO access.autologin "${auto:-no automatic desktop login: after a restart there is no desktop until a person signs in}"
  fi
  if ports=$(ss -tlnH 2>/dev/null); then
    ports=$(awk '{print $4}' <<<"$ports" | grep -vE '^(127\.|\[::1\]|\[::ffff:127\.)' | sed 's/.*://' | sort -un | join)
  else
    ports=unknown
  fi
  # ufw.service counts as active even while ufw is turned off.
  grep -qs '^ENABLED=yes' /etc/ufw/ufw.conf && active+='ufw '
  for tool in nftables firewalld; do
    systemctl is-active -q "$tool" 2>/dev/null && active+="$tool "
  done
  if [[ $ports == unknown ]]; then
    say SKIP access.exposure "ss failed, so open ports are unknown"
  elif [[ -z $ports ]]; then
    say OK access.exposure "no TCP port listens beyond loopback, firewall service: ${active:-none}"
  elif [[ -z $active ]]; then
    say RISK access.exposure "TCP ports beyond loopback: $ports. Neither ufw, nftables nor firewalld is enabled. Other rules and filters outside the machine were not checked"
  else
    say INFO access.exposure "TCP ports beyond loopback: $ports. Firewall service: ${active% }. Its rules need root to read. Ports that Docker publishes bypass ufw"
  fi
  if systemctl is-active ssh.socket ssh.service sshd.service 2>/dev/null | grep -qx active; then
    say INFO access.ssh "an SSH server runs. Which logins it allows needs root: sshd -T"
  else
    say SKIP access.ssh "no SSH server runs"
  fi
}

power() {
  local masked idle lock ac
  masked=$(systemctl is-enabled sleep.target suspend.target hibernate.target 2>/dev/null | sort -u | join)
  if [[ $masked == masked ]]; then say OK power.sleep "sleep targets masked"; else say INFO power.sleep "sleep targets not masked, so a person, the lid or an idle timer can suspend the machine"; fi
  if [[ -S ${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/bus ]] && have gsettings && pgrep -xu "$(id -u)" gnome-shell >/dev/null; then
    export DBUS_SESSION_BUS_ADDRESS=${DBUS_SESSION_BUS_ADDRESS:-unix:path=/run/user/$(id -u)/bus}
    idle=$(gsettings get org.gnome.desktop.session idle-delay 2>/dev/null | awk '{print $NF}')
    lock=$(gsettings get org.gnome.desktop.screensaver lock-enabled 2>/dev/null)
    ac=$(gsettings get org.gnome.settings-daemon.plugins.power sleep-inactive-ac-type 2>/dev/null)
    if [[ $idle == 0 && $ac == "'nothing'" ]]; then
      say OK power.desktop "GNOME does not blank or suspend when idle, lock enabled: $lock"
    else
      say GAP power.desktop "GNOME idle delay ${idle}s, suspend on mains: $ac, lock enabled: $lock. Desktop automation fails on a locked screen"
    fi
  fi
  if compgen -G '/sys/devices/system/cpu/cpu*/cpufreq/scaling_governor' >/dev/null; then
    say INFO power.cpu "governor $(cat /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor | sort -u | join), $(cat /sys/devices/system/cpu/cpu*/cpufreq/energy_performance_preference 2>/dev/null | sort -u | join)"
  else
    say SKIP power.cpu "no frequency control here, usually a VM. The host decides"
  fi
  say INFO power.recovery "panic restart $(value kernel.panic)s, runtime watchdog $(systemctl show -p RuntimeWatchdogUSec --value), device: $(compgen -G '/dev/watchdog?*' | head -1 | grep . || echo none)"
}

browsers() {
  local err playwright system why='user namespaces are blocked here'
  [[ $(value kernel.apparmor_restrict_unprivileged_userns) == 1 ]] && why='user namespaces are blocked for programs without an AppArmor profile'
  playwright=$(compgen -G "${PLAYWRIGHT_BROWSERS_PATH:-$HOME/.cache/ms-playwright}/chromium*" | wc -l)
  system=$(for b in google-chrome chromium microsoft-edge brave-browser firefox; do
    p=$(command -v $b) || continue
    if [[ $(readlink -f "$p") == */snap* || -d /snap/$b ]]; then echo "$b(snap)"; else echo "$b"; fi
  done | join)
  if err=$(unshare -Ur true 2>&1); then
    say INFO browser.sandbox "nothing blocks user namespaces for ordinary programs. Not tested with a browser. Browsers: ${system:-none}, Playwright Chromium builds: $playwright"
  elif ((playwright)); then
    say GAP browser.sandbox "$why, so Playwright's own Chromium ($playwright builds found) probably runs only without its sandbox. Not tested. Browsers: ${system:-none}"
  else
    say INFO browser.sandbox "$why (${err##*: }). Browsers: ${system:-none}"
  fi
  if have bwrap; then
    if bwrap --ro-bind / / --unshare-user true 2>/dev/null; then say OK agent.sandbox "bwrap works"; else say GAP agent.sandbox "bwrap cannot create a sandbox, so agent command sandboxes fail"; fi
  else
    say INFO agent.sandbox "no bwrap. Some agents need it for their command sandbox"
  fi
  say INFO browser.display "virtual display programs: $(for b in Xvfb Xvnc sway weston; do have $b && echo $b; done | join | grep . || echo none)"
  if [[ -n ${DISPLAY:-}${WAYLAND_DISPLAY:-} ]]; then
    say INFO shell.display "commands started this way inherit a desktop (DISPLAY ${DISPLAY:+set}, WAYLAND_DISPLAY ${WAYLAND_DISPLAY:+set}), so any graphical program opens there"
  else
    say OK shell.display "commands started this way have no display"
  fi
}

agent_units='control-node|t3code|opencode|claude|codex|code-server|openclaw|actions.runner'
oom_policy() { # unit, scope, policy
  case $3 in
    stop | kill) say GAP limits.oom-policy "$1 ($2): OOMPolicy=$3, so one out-of-memory child ends the service and all work in it" ;;
    continue) say OK limits.oom-policy "$1 ($2): survives an out-of-memory child. The kernel can still pick the service itself" ;;
    *) say SKIP limits.oom-policy "$1 ($2): policy not readable" ;;
  esac
}

limits() {
  local watches instances soft tmpfs ram swap unit groups
  watches=$(value fs.inotify.max_user_watches) instances=$(value fs.inotify.max_user_instances)
  if ((watches >= 524288 && instances >= 512)); then
    say OK limits.inotify "$watches watches, $instances instances"
  else
    say GAP limits.inotify "$watches watches, $instances instances per user, shared by editors, dev servers and agents (ENOSPC, EMFILE)"
  fi
  soft=$(ulimit -Sn)
  if [[ $soft == unlimited ]] || ((soft >= 65536)); then say OK limits.files "soft limit $soft"; else say GAP limits.files "soft limit $soft open files, hard $(ulimit -Hn). Raise it for processes that hit EMFILE"; fi
  tmpfs=$(findmnt -no FSTYPE --target /tmp)
  if [[ $tmpfs == tmpfs ]]; then
    say GAP limits.tmp "/tmp is in memory, at most $(df -h --output=size /tmp | tail -1 | tr -d ' '), and is lost at restart"
  else
    say OK limits.tmp "/tmp is on $tmpfs"
  fi
  ram=$(awk '/^MemTotal/{print int($2/1048576+0.5)}' /proc/meminfo) swap=$(awk '/^SwapTotal/{print int($2/1048576+0.5)}' /proc/meminfo)
  if ((swap == 0)); then say GAP limits.swap "no swap with $ram GiB RAM"; else say INFO limits.swap "$swap GiB swap with $ram GiB RAM, zram: $(grep -c zram /proc/swaps)"; fi
  if ! systemctl is-active -q systemd-oomd; then
    say INFO limits.oomd "systemd-oomd does not run, so only the kernel acts when memory runs out"
  elif ! groups=$(oomctl 2>/dev/null); then
    say SKIP limits.oomd "systemd-oomd runs, but oomctl failed"
  elif grep -q 'Path:' <<<"$groups"; then
    say OK limits.oomd "systemd-oomd watches $(grep -c 'Path:' <<<"$groups") groups"
  else
    say INFO limits.oomd "systemd-oomd runs, but oomctl lists no group that it watches"
  fi
  # OOMPolicy=stop ends the whole service, with every agent in it, when the kernel kills one child.
  for unit in $(user_ctl list-units --type=service --state=running --no-legend --plain | awk '{print $1}' | grep -iE "$agent_units"); do
    oom_policy "$unit" user "$(user_ctl show "$unit" -p OOMPolicy --value)"
  done
  for unit in $(systemctl list-units --type=service --state=running --no-legend --plain | awk '{print $1}' | grep -iE "$agent_units"); do
    oom_policy "$unit" system "$(systemctl show "$unit" -p OOMPolicy --value)"
  done
  say INFO limits.filesystem "home is on $(findmnt -no FSTYPE --target "$HOME"). btrfs, xfs and zfs can share file copies between worktrees, ext4 cannot"
}

tools() {
  local missing='' entry group
  local -A sets=(
    [core]='git curl jq rg fd|fdfind tmux rsync unzip zip xz file make gcc|clang pkg-config python3 sqlite3 ssh'
    [helpful]='gh uv shellcheck tree yq strace lsof git-lfs cmake hyperfine'
    [media]='ffmpeg magick|convert pdftotext'
    [containers]='docker|podman'
  )
  for group in core helpful media containers; do
    missing=''
    for entry in ${sets[$group]}; do
      have "${entry%%|*}" || have "${entry##*|}" || missing+="$entry "
    done
    if [[ -z $missing ]]; then say OK "tools.$group" "complete"
    elif [[ $group == core ]]; then say GAP "tools.$group" "missing: $missing"
    else say INFO "tools.$group" "missing: $missing"; fi
  done
  if have fdfind && ! have fd; then say GAP tools.names "fd is installed as fdfind, which agents do not expect"; fi
  if have batcat && ! have bat; then say INFO tools.names "bat is installed as batcat"; fi
  have python || say INFO tools.python "there is no 'python' command, only python3"
  if have python3; then
    if python3 -I -B -c 'import ensurepip, venv' 2>/dev/null; then say OK tools.venv "python3 can create virtual environments"; else say GAP tools.venv "python3 cannot create virtual environments (python3-venv missing)"; fi
  fi
  say INFO tools.variants "ls: $(ls --version 2>/dev/null | head -1), sudo: $(sudo -V 2>/dev/null | head -1)"
  if have git; then
    if [[ -n $(git config --global user.email) && -n $(git config --global user.name) ]]; then say OK tools.git-identity "set"; else say INFO tools.git-identity "no global git name or email, so commits made here fail"; fi
  fi
}

# What a command finds now, against what the service manager would give a new process.
# A difference means that the service still has the environment of an older login.
service_path() {
  local manager tool diff=''
  manager=$(user_ctl show-environment | sed -n 's/^PATH=//p')
  if [[ -z $manager ]]; then
    say SKIP shell.path "no user service manager to compare with"
    return
  fi
  for tool in $path_tools; do
    [[ $(type -P "$tool") == "$(PATH=$manager type -P "$tool")" ]] || diff+="$tool "
  done
  if [[ -z $diff ]]; then
    say OK shell.path "commands started this way and new services find the same tools"
  else
    say GAP shell.path "commands started this way and new services find different versions of: $diff"
  fi
}

path_tools='node npm bun go cargo uv python3 gh rg claude codex opencode'
shells() {
  local login plain_path login_path tool a b c diff=''
  # shellcheck disable=SC2016 # the inner shell expands it
  local probe='echo "PATH_IS=$PATH"' base=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
  login=$(getent passwd "$(id -u)" | cut -d: -f7)
  # SSH_CLIENT makes Bash read ~/.bashrc, as it does for `ssh host command`.
  plain_path=$(timeout 15 env -i HOME="$HOME" USER="$(id -un)" SSH_CLIENT='127.0.0.1 0 22' PATH=$base "$login" -c "$probe" 2>/dev/null </dev/null | sed -n 's/^PATH_IS=//p')
  login_path=$(timeout 15 env -i HOME="$HOME" USER="$(id -un)" PATH=$base "$login" -lc "$probe" 2>/dev/null </dev/null | sed -n 's/^PATH_IS=//p')
  if [[ -z $plain_path || -z $login_path ]]; then
    say SKIP shell.startup "the login shell did not answer"
    return
  fi
  for tool in $path_tools; do
    a=$(PATH=$plain_path type -P "$tool") b=$(PATH=$login_path type -P "$tool") c=$(type -P "$tool")
    [[ $a == "$b" && $b == "$c" ]] || diff+="$tool "
  done
  if [[ -z $diff ]]; then
    say OK shell.startup "plain shells, login shells and this route find the same tools"
    return
  fi
  say GAP shell.startup "the version depends on how a command starts, for: $diff"
  for tool in $diff; do
    printf '      %-10s plain=%s login=%s here=%s\n' "$tool" "$(PATH=$plain_path type -P "$tool" || echo -)" "$(PATH=$login_path type -P "$tool" || echo -)" "$(type -P "$tool" || echo -)"
  done | sed "s|$HOME|~|g"
}

upkeep() {
  local reboot wait size found f
  if have apt-config; then
    wait=$(apt-config dump 2>/dev/null | sed -nE 's/^(Binary::apt-get::)?DPkg::Lock::Timeout "([^"]*)";$/\2/pI' | tail -1)
    if [[ -n $wait && $wait != 0 ]]; then say OK upkeep.apt-lock "apt-get waits ${wait}s for a lock"; else say GAP upkeep.apt-lock "apt-get fails at once when another install or the daily update holds the lock"; fi
    reboot=$(apt-config dump 2>/dev/null | sed -nE 's/^Unattended-Upgrade::Automatic-Reboot "([^"]*)";$/\1/p')
    say INFO upkeep.updates "daily unattended upgrades: $(apt-config dump 2>/dev/null | sed -nE 's/^APT::Periodic::Unattended-Upgrade "([^"]*)";$/\1/p' | sed 's/^0$/off/;s/^1$/on/'), automatic restart: ${reboot:-false}, needrestart: $(have needrestart && echo installed || echo not installed)"
  fi
  if [[ $(timedatectl show -p NTPSynchronized --value 2>/dev/null) == yes ]]; then say OK upkeep.clock "synchronized, timezone $(timedatectl show -p Timezone --value)"; else say GAP upkeep.clock "clock not synchronized. TLS and tokens can fail"; fi
  size=$(journalctl --disk-usage 2>/dev/null | grep -oE '[0-9.]+[KMGT]' | tail -1)
  say INFO upkeep.journal "journal uses ${size:-unknown}"
  found=$(for f in ~/.claude/CLAUDE.md ~/.codex/AGENTS.md ~/.config/opencode/AGENTS.md ~/.gemini/GEMINI.md /etc/claude-code/CLAUDE.md "${XDG_STATE_HOME:-$HOME/.local/state}/control/runbooks" /var/lib/control/runbooks; do [[ -f $f && -s $f || -d $f && -n $(ls -A "$f" 2>/dev/null) ]] && echo "$f"; done | sed "s|$HOME|~|" | join)
  if [[ -n $found ]]; then say INFO agent.manifest "found, not read: $found"; else say GAP agent.manifest "no agent instructions or Control runbooks for this machine, so each session has to find out again how it works"; fi
  if [[ -r /dev/kvm && -w /dev/kvm ]]; then say INFO agent.kvm "usable"
  elif [[ -e /dev/kvm ]]; then say INFO agent.kvm "/dev/kvm exists, but this account cannot use it"
  else say SKIP agent.kvm "no /dev/kvm"; fi
}

main() {
  if [[ $(uname -s) != Linux ]]; then
    echo "This audit covers Linux only." >&2
    return 2
  fi
  if [[ ! -d /run/systemd/system ]]; then
    echo "This audit needs a machine that runs systemd. It does not cover containers." >&2
    return 2
  fi
  local virt
  facts; health; access; power; browsers; limits; tools; service_path; upkeep
  [[ ${1:-} != --shells ]] || shells
}

main "$@" </dev/null
