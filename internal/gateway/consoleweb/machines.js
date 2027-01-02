// @ts-check
/** @import { DiskUsage, GPUInfo, SystemInfo, Machine, MachineGroup, FleetSnapshot } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { state, requestRender } from "./state.js";
import { $, find, esc, icon, bytes, capacity, percent, known, age, osName, plural, badge, meter, empty, panel, clock } from "./ui.js";

const noReport = "No health report";

/** @param {Machine} node @returns {string} */
export function machineState(node) {
  if (node.contexts && node.contexts.length > 1) node = hostStatusContext(node);
  if (node.controlPending) return node.disabled ? "Disabling" : "Enabling";
  if (node.disabled) return "Disabled";
  if (node.status === "update") return "Updating";
  if (!node.online) return "Offline";
  if (node.status !== "summary" && node.status !== "ready") return "Online";
  if (node.leased) return "Reserved";
  return node.activeCount > 0 ? "Busy" : "Idle";
}
/** @type {Record<string, string>} */
const updateStates = {
  "awaiting-status": "Awaiting status", "reconnecting": "Reconnecting", "waiting-idle": "Waiting for idle",
  "waiting-gateway": "Waiting for gateway", "waiting-proxy": "Waiting for proxy", "checking-cache": "Checking local cache",
  "downloading": "Downloading", "staged": "Staged", "reserved": "Restart reserved", "restarting": "Restarting",
  "startup-refresh-required": "Startup refresh required", "offline-pending": "Offline", "applied": "Updated", "complete": "Updated", "error": "Failed",
};
/** @param {string | undefined} value @returns {string} */
export function updateStateText(value) {
  return updateStates[value || ""] || value || "";
}
// A connected machine without fresh health: its work and resources are unknown.
/** @param {Machine} node @returns {boolean} */
function reportsHealth(node) {
  return node.online && ["summary", "ready"].includes(node.status);
}
/** @param {Machine} node @returns {string} */
export function statusDetail(node) {
  if (node.contexts && node.contexts.length > 1) node = hostStatusContext(node);
  if (node.status === "update")
    return updateStateText(node.updateState);
  if (!node.online)
    return age(node.lastSeen) === "Unknown"
      ? ""
      : "Seen " + age(node.lastSeen).split(" ")[0] + " ago";
  if (!["summary", "ready"].includes(node.status)) return noReport;
  if (node.activeCount > 0) return workSummary(node);
  if (node.leased && known(node.leaseExpires))
    return "Until " + clock(node.leaseExpires);
  return known(node.lastActive)
    ? "Active " + age(node.lastActive).split(" ")[0] + " ago"
    : "";
}
// Host status includes connected contexts and gateway-confirmed restart grace,
// not just the context selected for metrics and actions. For idle contexts,
// compare work timestamps before connection recency.
/** @param {Machine} node @returns {Machine} */
function hostStatusContext(node) {
  const contexts = node.contexts || [node];
  const active = contexts.filter((context) => context.online || machineState(context) === "Updating"),
    candidates = active.length ? active : contexts,
    priority = ["Updating", "Busy", "Reserved", "Enabling", "Online", "Idle", "Disabling", "Disabled", "Offline"];
  /** @param {Machine} context @returns {number} */
  function lastWorkTime(context) {
    const time = known(context.lastActive) ? Date.parse(context.lastActive) : NaN;
    return Number.isNaN(time) ? -Infinity : time;
  }
  return [...candidates].sort((a, b) => {
    const aState = machineState(a), bState = machineState(b);
    return priority.indexOf(aState) - priority.indexOf(bState) ||
      (aState === "Idle" ? lastWorkTime(b) - lastWorkTime(a) : 0) ||
      (Date.parse(b.lastSeen) || 0) - (Date.parse(a.lastSeen) || 0);
  })[0];
}

// Older nodes report only a total, so fall back to it without a breakdown.
/** @param {Machine} node @returns {string} */
export function workSummary(node) {
  const w = node.work;
  if (!w) return node.activeCount + " active";
  const tunnels = tunnelCount(node);
  const parts = [
    w.tasks && plural(w.tasks, "task"),
    w.exec && plural(w.exec, "exec session"),
    w.transfers && plural(w.transfers, "transfer"),
    w.other && plural(w.other, "operation"),
    tunnels && plural(tunnels, "tunnel"),
  ].filter(Boolean);
  return parts.join(", ") || node.activeCount + " active";
}
/** @param {Machine} node @returns {number} */
export function tunnelCount(node) {
  return (node.tunnels?.forward || 0) + (node.tunnels?.reverse || 0);
}
/** @param {Machine} node @returns {number | null} */
export function peerCount(node) {
  const r = node.connectionRoutes;
  return r ? r.direct + r.turn + r.relay + r.unknown : null;
}
/** @param {Machine} node @returns {string} */
export function routeText(node) {
  const r = node.connectionRoutes;
  return r
    ? [
        r.direct && r.direct + " direct",
        r.turn && r.turn + " TURN",
        r.relay && r.relay + " relay",
        r.unknown && r.unknown + " unknown",
      ]
        .filter(Boolean)
        .join(" · ")
    : "";
}
/** @param {Machine} node @returns {string} */
export function tunnelText(node) {
  const t = node.tunnels;
  if (!t || !tunnelCount(node)) return "";
  return (
    [t.forward && t.forward + " forward", t.reverse && t.reverse + " reverse"]
      .filter(Boolean)
      .join(" · ") + (tunnelCount(node) === 1 ? " tunnel" : " tunnels")
  );
}
// Peers and tunnels have independent totals. Unknown routes count toward
// the peer sort, but never appear as direct or relayed connections.
/** @param {Machine} node @returns {string} */
function connectionCells(node) {
  const r = node.online ? node.connectionRoutes : null,
    t = node.online ? node.tunnels : null;
  /** @param {string} label @param {number | null} value @param {string} title @returns {string} */
  const counter = (label, value, title) =>
    `<span class="counter${value ? "" : " zero"}" title="${esc(title)}"><span class="sr-only">${label} </span>${value ?? "–"}</span>`;
  return `<td class="peers-column"><div class="counters">
    ${counter("Direct peers", r ? r.direct : null, r ? `Direct peers: ${r.direct}` : "Direct peers: not reported")}
    ${counter("Relayed peers", r ? r.turn + r.relay : null, r ? `Relayed peers: ${r.turn} TURN, ${r.relay} gateway relay` : "Relayed peers: not reported")}
    </div>${r?.unknown ? `<small>${plural(r.unknown, "unknown route")}</small>` : ""}</td>
    <td class="tunnels-column">${counter("Tunnels", t ? tunnelCount(node) : null, t ? `Tunnels: ${t.forward} forward, ${t.reverse} reverse` : "Tunnels: not reported")}</td>`;
}
/** @param {Machine} node @returns {string} */
export function platformText(node) {
  const sys = node.system || /** @type {Partial<SystemInfo>} */ ({}),
    version = sys.platformVersion || "",
    distro = sys.platform && sys.platform !== node.os ? sys.platform : "";
  return [
    distro ? osName(node.os) : (osName(node.os) + " " + version).trim(),
    distro && (distro + " " + version).trim(),
    sys.arch || node.software?.arch,
  ]
    .filter(Boolean)
    .join(" · ");
}
/** @param {Partial<SystemInfo> | null | undefined} sys @returns {DiskUsage | undefined} */
function diskUsage(sys) {
  return sys?.disks?.find((disk) => disk.totalBytes > 0);
}
// Older nodes do not report their execution context, so they get no icon.
/** @type {Record<string, [string, string]>} */
export const runAsLabels = {
  system: ["System", "System service, starts at boot"],
  user: ["User", "User session, runs while signed in"],
};
// How Control is installed on this host: a User session, a System service, or
// both. These only describe it. Choosing a context for actions happens in the
// details drawer, next to those actions.
/** @param {MachineGroup} node @returns {string} */
function installIcons(node) {
  // The gateway's pairing record decides a Hybrid context's role.
  const typeOf = /** @param {Machine} context */ (context) => context.hybridRole || context.runAs || "";
  // The status column already says when the whole host is offline.
  const available = node.contexts.some((context) => context.online || context.status === "update");
  return [...node.contexts]
    .sort((a, b) => (typeOf(a) === "user" ? -1 : 1) - (typeOf(b) === "user" ? -1 : 1))
    .map((context) => {
      const label = runAsLabels[typeOf(context)];
      if (!label) return "";
      const detail = context.status === "update"
        ? ["Updating", statusDetail(context)].filter(Boolean).join(" · ")
        : context.online ? "" : "Offline";
      const text = label[1] + (detail ? " · " + detail : "");
      return `<span class="install-icon${detail === "Offline" && available ? " offline" : ""}" role="img" data-context="${esc(context.id)}" aria-label="${esc(text)}" title="${esc(text)}">${icon(typeOf(context) === "user" ? "user" : "shield")}</span>`;
    })
    .join("");
}
// Configuration chips do not imply that a proxy or its gateway is reachable.
// Grouped rows include every context; drawers describe only their exact target.
/** @param {Machine} node @returns {string} */
export function proxyChips(node) {
  const contexts = node.contexts || [node],
    gateway = state.snapshot?.gateway?.url,
    target = gateway ? "gateway " + gateway : "the gateway",
    hosts = contexts.filter((context) => context.proxyEndpoints?.length),
    clients = contexts.filter((context) => context.gatewayProxy?.url);
  /** @param {string} label @param {string[]} descriptions @returns {string} */
  const chip = (label, descriptions) => descriptions.length
    ? `<span class="proxy-tag" tabindex="0" title="${esc(descriptions.join("\n"))}">${label}</span>`
    : "";
  return chip("Proxy", hosts.map((context) =>
    `${context.name}: Proxy hosting configured for ${target} at ${(context.proxyEndpoints || []).map((endpoint) => endpoint.url).join(", ")}`,
  )) + chip("Via proxy", clients.map((context) => {
    const proxy = context.gatewayProxy;
    if (!proxy) return "";
    const worker = state.snapshot?.nodes.find((entry) => entry.id === proxy.worker);
    return `${context.name}: Connection to ${target} configured through ${worker ? worker.name + " at " : ""}${proxy.url}`;
  }));
}

/** @type {[string, string, string?][]} */
const machineColumns = [
  ["Machine", "name"],
  ["Status", "status"],
  ['<span class="counters"><span>Direct</span><span>Relays</span></span>', "peers"],
  ["Tunnels", "tunnels"],
  ["CPU", "cpu", "cpu"],
  ["GPU/NPU", "gpu", "cpu"],
  ["Memory", "memory", "memory"],
  ["Disk", "disk", "disk"],
  ["Actions", "actions"],
];
/** @param {string} key @returns {boolean} */
function defaultDescending(key) {
  return key !== "name" && key !== "status";
}
/** @param {string[]} rows @param {boolean} showGPUs @returns {string} */
function machineTable(rows, showGPUs) {
  const columns = machineColumns.filter(([, key]) => key !== "gpu" || showGPUs),
    tracks = columns.map(([, key]) => `<col class="${key}-track">`).join(""),
    head = columns
    .map(([label, key, resourceIcon]) => {
      if (key === "actions") return `<th scope="col"><span class="sr-only">${label}</span></th>`;
      const selected = state.sort === key,
        descending = selected ? state.descending : defaultDescending(key);
      return `<th scope="col" aria-sort="${selected ? (descending ? "descending" : "ascending") : "none"}">
        <button class="sort-button${selected ? " sorted" : ""}" data-action="sort" data-sort="${key}"${key === "peers" ? ' title="Sort by total peers"' : ""}>${resourceIcon ? icon(resourceIcon) : ""}${label}<span class="sort-arrow ${descending ? "down" : "up"}">${icon("arrow")}</span></button></th>`;
    })
    .join("");
  return `<div id="machine-table" class="table-wrap machine-table${showGPUs ? " has-gpus" : ""}" role="region" aria-label="Machines" tabindex="0"><table><colgroup>${tracks}</colgroup><thead><tr>${head}</tr></thead><tbody>${rows.join("")}</tbody></table></div>`;
}

const machineViewport = $(".content-scroll");
// On narrow screens the horizontal scroller becomes the sticky container.
// Offset the same header inside it so the columns still scroll sideways together.
/** @returns {void} */
function pinOverflowHeader() {
  const wrap = find(".machine-table:not(.fits)", machineViewport);
  if (!wrap) return;
  const top = machineViewport.getBoundingClientRect().top - wrap.getBoundingClientRect().top;
  $("thead", wrap).style.top = Math.max(0, top) + "px";
}
/** @param {number} [scrollLeft] Horizontal position before a refresh. @returns {void} */
export function layoutMachineTable(scrollLeft) {
  const wrap = find(".machine-table", machineViewport);
  if (!wrap) return;
  const fits = wrap.scrollWidth <= wrap.clientWidth;
  wrap.classList.toggle("fits", fits);
  if (fits) $("thead", wrap).style.removeProperty("top");
  else {
    if (scrollLeft) wrap.scrollLeft = scrollLeft;
    pinOverflowHeader();
  }
}
machineViewport.addEventListener("scroll", pinOverflowHeader);
new ResizeObserver(() => layoutMachineTable()).observe($("#content"));

// An offline User selection can still show its online System companion's
// telemetry. Keep the selected identity for details, actions, and routing.
/** @param {Machine} node @returns {Machine} */
function machineMetricsContext(node) {
  if (!node.online && node.hybridRole === "user")
    return node.contexts?.find((context) => context.hybridRole === "system" && context.online) || node;
  return node;
}
/** @param {GPUInfo[] | undefined} gpus @returns {GPUInfo[]} */
export function visibleGPUs(gpus) {
  return (gpus || []).filter((gpu) => ["discrete", "npu"].includes(gpu.kind || ""));
}
/** @param {GPUInfo[] | undefined} gpus @returns {number | null} */
function gpuMemoryUsage(gpus) {
  const values = visibleGPUs(gpus).map((gpu) => gpu.memoryUsedBytes == null ? null : percent(gpu.memoryUsedBytes, gpu.memoryTotalBytes)).filter(/** @returns {value is number} */ (value) => value != null && Number.isFinite(value));
  return values.length ? Math.max(...values) : null;
}
/** @param {GPUInfo[] | undefined} gpus @param {boolean} online @param {boolean} [metadata] @returns {string} */
export function gpuResources(gpus, online, metadata = false) {
  gpus = visibleGPUs(gpus);
  // The report leaves out an empty list, so this cannot claim there is none.
  if (!gpus.length) return '<span class="unknown" title="No discrete GPU or NPU reported">—<span class="sr-only">No discrete GPU or NPU reported</span></span>';
  return gpus.map((gpu) => {
    const used = online ? gpu.memoryUsedBytes : null,
      kind = gpu.kind === "npu" ? "NPU" : "GPU",
      memory = percent(used, gpu.memoryTotalBytes);
    /** @type {string} */
    let reading;
    if (memory != null && used != null) {
      const bar = meter(memory, kind + " memory usage for " + gpu.name);
      reading = metadata
        ? `${bar}<small>${bytes(used)} of ${bytes(gpu.memoryTotalBytes)}</small>`
        : `<div class="reading">${bar}<small>${capacity(used, gpu.memoryTotalBytes)}</small></div>`;
    } else {
      const detail = gpu.memoryTotalBytes ? bytes(gpu.memoryTotalBytes) + " total" : used == null ? "Memory unavailable" : bytes(used) + " used";
      reading = `<span class="muted">${kind} detected</span><small>${detail}</small>`;
    }
    const compute = online && gpu.usagePercent != null ? `<small class="gpu-compute">Compute ${Math.round(gpu.usagePercent)}%</small>` : "";
    const resource = `<div class="gpu-usage" title="${esc(gpu.name)}">${reading}${compute}</div>`;
    return metadata ? `<dt>${kind} memory usage</dt><dd>${resource}</dd>` : resource;
  }).join("");
}
/** @template {Machine} T @param {T[]} nodes @returns {T[]} */
export function sortedMachines(nodes) {
  if (state.sort === "custom") return customSortedMachines(nodes);
  /** @param {Machine} n @returns {string | number | null | undefined} */
  const value = (n) => {
    const metrics = machineMetricsContext(n);
    switch (state.sort) {
      case "status":
        return machineState(n);
      case "cpu":
        return metrics.online ? metrics.system?.cpuUsagePercent : null;
      case "gpu":
        return metrics.online ? gpuMemoryUsage(metrics.system?.gpus) : null;
      case "memory":
        return metrics.online
          ? percent(metrics.system?.memoryUsedBytes, metrics.system?.memoryTotalBytes)
          : null;
      case "peers":
        return metrics.online ? peerCount(metrics) : null;
      case "tunnels":
        return metrics.online && metrics.tunnels ? tunnelCount(metrics) : null;
      case "disk": {
        const disk = metrics.online ? diskUsage(metrics.system) : null;
        return percent(disk?.usedBytes, disk?.totalBytes);
      }
      default:
        return n.name;
    }
  };
  return [...nodes].sort((a, b) => {
    const av = value(a),
      bv = value(b);
    if (av == null && bv != null) return 1;
    if (bv == null && av != null) return -1;
    const order =
      av == null
        ? 0
        : typeof av === "string"
          ? av.localeCompare(String(bv), undefined, { sensitivity: "base" })
          : av - Number(bv);
    return (state.descending ? -order : order) || a.name.localeCompare(b.name);
  });
}

/** @returns {string} */
export function machineOrderStorageKey() {
  return "control-machine-order:" + state.session?.role + ":" + state.session?.userId;
}
/** @returns {string[]} */
export function loadMachineOrder() {
  try {
    const value = /** @type {unknown} */ (JSON.parse(localStorage.getItem(machineOrderStorageKey()) || "[]"));
    if (Array.isArray(value) &&
        value.every(/** @returns {key is string} */ (key) => typeof key === "string" && key.length <= 128 &&
          /^(node|hybrid):[a-zA-Z0-9_-]+$/.test(key)))
      return [...new Set(value)];
  } catch {
    /* Missing, invalid, or unavailable storage falls back to name order. */
  }
  return [];
}
/** @param {Machine} node @returns {string} */
export function machineOrderKey(node) {
  return node.hybridId && ["user", "system"].includes(node.hybridRole || "")
    ? "hybrid:" + node.hybridId : "node:" + node.id;
}
/** @template {Machine} T @param {T[]} nodes @returns {T[]} */
export function customSortedMachines(nodes) {
  const positions = new Map(state.machineOrder.map((key, index) => [key, index]));
  return [...nodes].sort((a, b) =>
    (positions.get(machineOrderKey(a)) ?? positions.size) - (positions.get(machineOrderKey(b)) ?? positions.size) ||
    a.name.localeCompare(b.name, undefined, { sensitivity: "base" }) ||
    a.name.localeCompare(b.name) || a.id.localeCompare(b.id),
  );
}

/** @param {"CPU" | "Memory" | "Disk"} name @param {number | null | undefined} value @param {string} detail @returns {string} */
function resourceCell(name, value, detail) {
  return `<td class="resource-column ${name.toLowerCase()}-column"><div class="reading">
    <span class="metric-label">${name}</span>${meter(value, name + " utilization", name === "Disk")}
    ${detail ? `<small>${esc(detail)}</small>` : ""}
  </div></td>`;
}
/** @param {MachineGroup[]} nodes @param {boolean} showGPUs @returns {string[]} */
function machineRows(nodes, showGPUs) {
  return nodes.map((n) => {
    const metrics = machineMetricsContext(n),
      sys = (metrics.online ? metrics.system : null) || /** @type {Partial<SystemInfo>} */ ({}),
      memory = percent(sys?.memoryUsedBytes, sys?.memoryTotalBytes),
      disk = diskUsage(sys) || {usedBytes: 0, totalBytes: 0},
      diskPercent = percent(disk?.usedBytes, disk?.totalBytes),
      gpuColumn = showGPUs ? `<td class="resource-column gpu-column" data-label="GPU/NPU">${gpuResources(metrics.system?.gpus, metrics.online)}</td>` : "",
      detail = statusDetail(n),
      version = n.software?.version || "Unknown version";
    const platformIcon =
      (/** @type {Record<string, string>} */ ({ darwin: "mac", windows: "windows", linux: "linux" }))[n.os] ||
      "machine";
    return `<tr data-id="${esc(n.id)}" data-order-key="${esc(machineOrderKey(n))}">
      <td class="name-column"><div class="machine-cell">
        <button type="button" class="os-icon machine-drag-handle" data-action="drag-machine" data-order-key="${esc(machineOrderKey(n))}" aria-label="Reorder ${esc(n.name)}" aria-keyshortcuts="Alt+ArrowUp Alt+ArrowDown" title="Drag to reorder. Keyboard: Alt+Up or Alt+Down.">${icon(platformIcon)}</button>
        <div class="machine-text"><div class="machine-title"><button class="machine-name" data-action="details" data-id="${esc(n.id)}" title="${esc(n.targetName || n.name)}">${esc(n.name)}</button>${installIcons(n)}${proxyChips(n)}</div>
          <small class="machine-platform"><span>${metrics.id === n.id ? "" : "Metrics from System · "}${esc(osName(n.os))} · ${esc(n.system?.arch || n.software?.arch || "Unknown")}</span><span class="machine-version" title="${esc(version)}"> · ${esc(version)}</span></small>
        </div></div></td>
      <td class="status-column">${badge(machineState(n))}${detail ? `<small${detail === noReport ? ' class="warn-text"' : ""}>${esc(detail)}</small>` : ""}</td>
      ${connectionCells(metrics)}
      ${resourceCell("CPU", sys.cpuUsagePercent, metrics.system?.logicalCPUs ? plural(metrics.system.logicalCPUs, "core") : "")}
      ${gpuColumn}
      ${resourceCell("Memory", memory, memory == null ? "" : capacity(sys.memoryUsedBytes, sys.memoryTotalBytes))}
      ${resourceCell("Disk", diskPercent, diskPercent == null ? "" : capacity(disk.usedBytes, disk.totalBytes))}
      <td class="machine-actions"><button class="icon-button machine-menu-button" data-action="machine-menu" data-id="${esc(n.id)}" aria-label="Actions for ${esc(n.name)}" aria-haspopup="menu" aria-controls="machine-menu" aria-expanded="false">${icon("more")}</button></td>
    </tr>`;
  });
}
/** @param {Machine[]} nodes @returns {MachineGroup[]} */
export function groupedMachines(nodes) {
  /** @type {Map<string, Machine[]>} */
  const groups = new Map();
  for (const node of nodes) {
    const paired = node.hybridId && ["user", "system"].includes(node.hybridRole || ""),
      key = paired ? "hybrid:" + node.hybridId : "node:" + node.id;
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key)?.push(node);
  }
  return [...groups.values()].map((contexts) => {
    const user = contexts.find((n) => n.hybridRole === "user"),
      selected = contexts.find((n) => n.id === state.contexts.get(n.hybridId || "")) || user || contexts[0];
    return { ...selected, targetName: selected.name, name: user?.name || contexts[0].name, contexts };
  });
}
// Rename, Disable and the other actions apply to the selected context.
/** @param {Machine} node @returns {string} */
export function contextSwitch(node) {
  if (!node.hybridId) return "";
  const choices = [...(node.contexts || [node])]
    .sort((a, b) => (a.hybridRole === "user" ? -1 : 1) - (b.hybridRole === "user" ? -1 : 1))
    .map((context) => {
      const detail = context.status === "update"
        ? ["Updating", statusDetail(context)].filter(Boolean).join(" · ")
        : context.online ? "Online" : "Offline";
      return `<button class="context-choice" data-action="context" data-id="${esc(context.id)}" aria-pressed="${node.id === context.id}" aria-description="${esc(detail)}" title="${esc(context.name)} · ${esc(detail)}${context.hybridRole === "system" ? " · For operations requiring elevation" : " · Default execution context"}"><span>${context.hybridRole === "user" ? "User" : "System"}</span>${detail === "Offline" ? '<small aria-hidden="true">Offline</small>' : ""}</button>`;
    })
    .join("");
  return `<span class="context-switch" role="group" aria-label="Context for ${esc(node.name)}">${choices}</span>`;
}
/** @param {Machine} n @returns {boolean} */
function machineMatches(n) {
  const text = [
    n.name,
    n.os,
    osName(n.os),
    ...(n.contexts || []).map((context) => context.name),
    ...Object.entries(n.labels || {}).flat(),
  ]
    .join(" ")
    .toLowerCase();
  return (
    text.includes(state.search.trim().toLowerCase()) && inState(n, state.filter)
  );
}
// An updating host may still be connected. During restart grace it belongs
// in Updating without being counted as either connected or an outage.
const stateFilters = [
  ["all", "All"],
  ["online", "Online"],
  ["work", "With work"],
  ["reserved", "Reserved"],
  ["idle", "Idle"],
  ["updating", "Updating"],
  ["offline", "Offline"],
  ["disabled", "Disabled"],
];
/** @param {Machine} n @param {string} filter @returns {boolean} */
function inState(n, filter) {
  if (n.contexts && n.contexts.length > 1)
    return filter === "offline"
      ? n.contexts.every((context) => inState(context, filter))
      : n.contexts.some((context) => inState(context, filter));
  switch (filter) {
    case "online":
      return n.online;
    case "offline":
      return !n.online && n.status !== "update";
    case "updating":
      return n.status === "update";
    // The same machines that Overview counts operations on.
    case "work":
      return reportsHealth(n) && n.activeCount > 0;
    case "reserved":
      return machineState(n) === "Reserved";
    case "idle":
      return machineState(n) === "Idle";
    case "disabled":
      return !!n.disabled;
    default:
      return true;
  }
}
/** @param {Machine[]} nodes @returns {string} */
function stateFilter(nodes) {
  const filters = stateFilters.map(([key, label]) => ({
    key, label, count: nodes.filter((n) => inState(n, key)).length,
  })).filter(({key, count}) => !["reserved", "updating"].includes(key) || count || state.filter === key);
  const options = filters.map(({key, label, count}) =>
    `<option value="${key}"${state.filter === key ? " selected" : ""}>${label} ${count}</option>`,
  ).join("");
  return `<select id="machine-state" aria-label="Filter machines by state">${options}</select>
    <div class="state-filter" role="group" aria-label="Filter machines by state">${filters
    .map(({key, label, count}) => {
      return `<button data-action="filter-state" data-filter="${key}" aria-pressed="${state.filter === key}"${count || key === "all" ? "" : ' class="empty-state"'}>${label}<span>${count}</span></button>`;
    })
    .join("")}</div>`;
}
/** @param {boolean} overview @returns {string} */
function machinePanel(overview) {
  const all = groupedMachines(state.snapshot?.nodes || []);
  const nodes = overview
    ? all.filter((node) => node.contexts.some((context) => !context.disabled && (context.online || context.status === "update")))
    : all.filter(machineMatches);
  const rows = sortedMachines(nodes);
  const showGPUs = all.some((node) => (node.contexts || [node]).some((context) => visibleGPUs(context.system?.gpus).length));
  // Before the first snapshot there is no fleet to describe, empty or not.
  const loading = !state.snapshot;
  const body = loading
    ? empty("Loading your fleet", "Waiting for the gateway snapshot.")
    : rows.length
    ? machineTable(machineRows(rows, showGPUs), showGPUs)
    : empty(
        all.length ? overview ? "No online enabled machines" : "No matching machines" : "No machines registered",
        all.length
          ? overview ? "Offline and disabled machines are available under All machines." : "Try another search or state filter."
          : "Add a machine to see its availability and resources.",
        all.length
          ? overview ? '<a class="secondary" href="#machines" data-action="filter-machines" data-filter="all">All machines</a>' : '<button class="secondary" data-action="clear-filters">Clear filters</button>'
          : `<button class="primary" data-action="add">${icon("plus")}Add machine</button>`,
      );
  if (overview)
    return panel(
      `Online machines <span class="machine-count">${rows.length}</span>`,
      body,
      all.length
        ? `<a href="#machines" data-action="filter-machines" data-filter="all">All ${plural(all.length, "machine")}${icon("arrow")}</a>`
        : "",
    );
  const count = loading
    ? ""
    : nodes.length === all.length
      ? plural(all.length, "machine")
      : `${nodes.length} of ${all.length}`;
  return `<section class="panel"><div class="table-tools"><label class="search">${icon("search")}<input id="machine-search" type="search" aria-label="Search machines" placeholder="Search machines" title="Search names, platforms, or labels" value="${esc(state.search)}"></label>${stateFilter(all)}</div>${body}<div class="result-count">${count}</div></section>`;
}
/** @returns {string} */
function gatewayPanel() {
  const g = state.snapshot?.gateway || /** @type {Partial<NonNullable<FleetSnapshot['gateway']>>} */ ({}),
    sys = g?.system || /** @type {Partial<SystemInfo>} */ ({}),
    disk = sys.disks?.[0],
    sampled = age(sys.sampledAt),
    uptime = age(g?.startedAt);
  const sampleStale =
    sampled !== "Unknown" && Date.now() - Date.parse(sys.sampledAt || "") > 60000;
  const facts = [
    g?.software?.version && esc(g.software.version),
    uptime !== "Unknown" && "Up " + esc(uptime),
    sampleStale && `<span class="warn-text">Sampled ${esc(sampled)} ago</span>`,
  ].filter(Boolean);
  /** @param {string} name @param {number | null | undefined} value @param {string} [text] @param {boolean} [limited] @returns {string} */
  const metric = (name, value, text, limited) =>
    `<div class="gateway-metric"><span class="resource-label">${esc(name)}</span>
      ${value == null ? '<div class="resource"><span>Unknown</span><div class="metric-empty" aria-hidden="true"></div></div>' : meter(value, name, limited, text)}</div>`;
  return `<section class="gateway-card" aria-label="Gateway health">
    <div class="summary-title" title="${esc(g.url || location.host)}">${icon("gateway")}Gateway<small>${facts.join(" · ")}</small></div>
    <div class="gateway-metrics" title="${sampled === "Unknown" ? "Sample time unknown" : "Sampled " + esc(sampled) + " ago"}">
      ${metric("CPU", sys.cpuUsagePercent)}
      ${metric("Memory", percent(sys.memoryUsedBytes, sys.memoryTotalBytes), capacity(sys.memoryUsedBytes, sys.memoryTotalBytes))}
      ${metric("State disk", percent(disk?.usedBytes, disk?.totalBytes), capacity(disk?.usedBytes, disk?.totalBytes), true)}
    </div></section>`;
}
// Individual segments are readable for small fleets. For larger ones keep
// proportional groups so even a single outage remains visible.
/** @param {number} online @param {number} restarting @param {number} offline @returns {string} */
function availabilityBar(online, restarting, offline) {
  const total = online + restarting + offline;
  /** @param {number} count @param {string} state @returns {string} */
  const segment = (count, state) => {
    if (!count) return "";
    if (total <= 16) return `<span class="${state}"></span>`.repeat(count);
    return `<svg width="${percent(count, total)}%" class="${state}"></svg>`;
  };
  return `<div class="availability-bar" aria-hidden="true">${segment(online, "online")}${segment(restarting, "restarting")}${segment(offline, "offline")}</div>`;
}
/** @returns {string} */
export function renderOverview() {
  const raw = state.snapshot?.nodes || [],
    nodes = groupedMachines(raw),
    online = nodes.filter((n) => inState(n, "online")).length,
    offline = nodes.filter((n) => inState(n, "offline")).length,
    updating = nodes.filter((n) => inState(n, "updating")).length,
    reported = raw.filter(reportsHealth);
  const work = reported.reduce((sum, n) => sum + n.activeCount, 0),
    active = groupedMachines(reported.filter((n) => n.activeCount > 0)).length;
  // A connected host can also be updating. Only offline hosts count as outages.
  const restarting = nodes.length - online - offline;
  return `<div class="overview-summary">
    <section class="fleet-summary" aria-label="Fleet status">
      <div class="availability">
        <div class="summary-title">
          ${icon("machine")}Availability
          ${updating ? `<a class="stat badge held" href="#machines" data-action="filter-machines" data-filter="updating">${icon("refresh")}<span><span class="stat-value">${updating}</span> updating</span></a>` : ""}
        </div>
        <div class="availability-links">
          <a class="stat online" href="#machines" data-action="filter-machines" data-filter="online"><span class="stat-value">${online}</span> online${icon("next")}</a>
          <a class="stat" href="#machines" data-action="filter-machines" data-filter="offline"><span class="stat-value">${offline}</span> offline${icon("next")}</a>
        </div>
        ${availabilityBar(online, restarting, offline)}
      </div>
      <a class="stat workload" href="#machines" data-action="filter-machines" data-filter="work">
        <span class="summary-title">${icon("activity")}Active operations</span>
        <span class="stat-value">${work}</span>
        <small>Across ${plural(active, "machine")}${icon("next")}</small>
      </a>
    </section>
    ${gatewayPanel()}
  </div>${machinePanel(true)}`;
}

/** @param {HTMLElement} content @returns {void} */
export function renderMachinesPage(content) {
  if (!find("#machine-search", content)) content.innerHTML = machinePanel(false);
  else {
    // Keep native inputs alive during both typing and background polling.
    // Replacing an input can lose keystrokes, selection, or an open dropdown.
    const template = document.createElement("template");
    template.innerHTML = machinePanel(false);
    const filter = $("#machine-state", content),
      next = $("#machine-state", template.content);
    // Moving individual options out of a single-select changes its selection.
    if (filter.innerHTML !== next.innerHTML) filter.innerHTML = next.innerHTML;
    for (const selector of [
      ".table-wrap, .empty",
      ".result-count",
      ".state-filter",
    ]) {
      $(selector, content).replaceWith($(selector, template.content));
    }
  }
}

document.addEventListener("input", (event) => {
  if (!(event.target instanceof HTMLInputElement) || event.target.id !== "machine-search") return;
  state.search = event.target.value;
  const start = event.target.selectionStart;
  requestRender();
  $("#machine-search").focus();
  $("#machine-search").setSelectionRange(start, start);
});
document.addEventListener("change", (event) => {
  if (event.target instanceof HTMLSelectElement && event.target.id === "machine-state") {
    state.filter = event.target.value;
    requestRender();
  }
});

/** @satisfies {ConsoleActions} */
export const tableActions = {
  sort({ button }) {
    const key = button.dataset.sort || "name";
    state.descending = state.sort === key ? !state.descending : defaultDescending(key);
    state.sort = key;
    requestRender();
  },
  "filter-machines"({ button }) {
    state.search = "";
    state.filter = button.dataset.filter || "all";
  },
  "filter-state"({ button }) {
    state.filter = button.dataset.filter || "all";
    requestRender();
  },
  "clear-filters"() {
    state.search = "";
    state.filter = "all";
    $("#machine-search").value = "";
    requestRender();
    $("#machine-search").focus();
  },
  context({ node }) {
    if (!node?.hybridId) return;
    state.contexts.set(node.hybridId, node.id);
    state.details = node.id;
    requestRender();
    find(`#dialog .context-choice[data-id="${CSS.escape(node.id)}"]`)?.focus({ preventScroll: true });
  },
};
