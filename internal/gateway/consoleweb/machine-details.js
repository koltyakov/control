// @ts-check
/** @import { SystemInfo, Machine, LabelPatch } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { api } from "./api.js";
import { state } from "./state.js";
import { $, find, errorMessage, esc, icon, bytes, percent, known, date, plural, badge, meter, clock, toast } from "./ui.js";
import { machineState, statusDetail, workSummary, tunnelCount, peerCount, routeText, tunnelText, platformText, runAsLabels, proxyChips, contextSwitch, gpuResources, visibleGPUs } from "./machines.js";
import { dialog, formDialog, confirmAction } from "./dialogs.js";
import { proxySection } from "./proxy.js";

// Owner health only: counts and times, never operation names or peers.
/** @param {Machine} n @returns {string} */
function activitySection(n) {
  if (!n.online || !["summary", "ready"].includes(n.status)) return "";
  const peers = peerCount(n),
    rows = [
      ["Work", n.activeCount > 0 ? workSummary(n) : "Idle"],
      n.leased && [
        "Reserved",
        known(n.leaseExpires) ? "Until " + clock(n.leaseExpires) : "Yes",
      ],
      known(n.lastActive) && ["Last active", date(n.lastActive)],
      peers != null && [
        "Connections",
        peers ? plural(peers, "peer") + " · " + routeText(n) : "No peers",
      ],
      tunnelCount(n) > 0 && ["Tunnels", tunnelText(n)],
    ].filter((row) => Array.isArray(row));
  return `<section class="drawer-section"><h3>Activity</h3><dl class="metadata">${rows.map(([label, value]) => `<dt>${label}</dt><dd>${esc(value)}</dd>`).join("")}</dl></section>`;
}
// Labels come from the node's signed configuration or from the fleet owner's
// gateway overlay. Origin is shown as text, not only color.
/** @param {Machine} n @returns {Record<string, string>} */
function reportedLabels(n) {
  return (n.ownerLabels || n.removedLabels ? n.nodeLabels : n.labels) || {};
}
/** @param {Machine} n @returns {string} */
function labelChips(n) {
  const owner = n.ownerLabels || {},
    reported = reportedLabels(n),
    chips = Object.entries(n.labels || {}).map(([key, value]) => {
      const set = Object.hasOwn(owner, key),
        overridden = set && Object.hasOwn(reported, key) && reported[key] !== value,
        title = set ? "Set by the fleet owner" + (overridden ? "; the node reports " + key + "=" + reported[key] : "") : "Reported by the node";
      return `<span class="label-chip${set ? " owner" : ""}" title="${esc(title)}">${esc(key)}=${esc(value)}${set ? '<span class="label-origin">owner</span>' : ""}</span>`;
    }),
    removed = (n.removedLabels || []).map(
      (key) =>
        `<span class="label-chip removed" title="Removed by the fleet owner"><s>${esc(key)}${Object.hasOwn(reported, key) ? "=" + esc(reported[key]) : ""}</s><span class="label-origin">removed</span></span>`,
    );
  return `<span class="labels">${chips.length || removed.length ? chips.join("") + removed.join("") : "None"}</span>`;
}
const labelKeyPattern = /^[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$/,
  labelValuePattern = /^[A-Za-z0-9._:/@+-]{1,128}$/;
// Preserve untouched overrides and send only differences from the opening snapshot.
/** @param {Machine} node @param {HTMLElement} rows @returns {LabelPatch | null} */
function labelPatch(node, rows) {
  const owner = node.ownerLabels || {},
    removed = node.removedLabels || [],
    reported = reportedLabels(node),
    set = new Map(Object.entries(owner)),
    hide = new Set(removed);
  /** @type {Set<string>} */
  const seen = new Set();
  for (const row of rows.children) {
    const keyField = $("input[data-key]", row),
      valueField = $("input[data-value]", row),
      key = keyField.value.trim(),
      value = valueField.value.trim();
    if (!keyField.readOnly && !key && !value) continue;
    if (seen.has(key)) throw new Error(key + " is listed more than once.");
    seen.add(key);
    if (keyField.readOnly && !row.hasAttribute("data-label-change") && valueField.value === valueField.defaultValue) continue;
    if (!labelKeyPattern.test(key))
      throw new Error("Use 1–63 letters, digits, dots, hyphens or underscores for the key. Start and end with a letter or digit.");
    set.delete(key);
    hide.delete(key);
    if (row.classList.contains("is-removed")) {
      // Owner-only labels disappear on reset. Node labels need a persistent removal.
      if (Object.hasOwn(reported, key) || removed.includes(key)) hide.add(key);
      continue;
    }
    if (Object.hasOwn(reported, key) ? valueField.value === reported[key] : removed.includes(key) && !value) continue;
    if (!labelValuePattern.test(value)) throw new Error(`Enter a value for ${key} using 1–128 letters, digits or . _ : / @ + -`);
    set.set(key, value);
  }
  if (set.size + hide.size > 32) throw new Error("A machine may have at most 32 owner label entries, including removals.");
  /** @type {Record<string, string>} */
  const changed = {};
  for (const [key, value] of set) if (!Object.hasOwn(owner, key) || owner[key] !== value) changed[key] = value;
  const remove = [...hide].filter((key) => !removed.includes(key)),
    reset = [...Object.keys(owner), ...removed].filter((key) => !set.has(key) && !hide.has(key));
  /** @type {LabelPatch} */
  const patch = {};
  if (Object.keys(changed).length) patch.set = changed;
  if (remove.length) patch.remove = remove;
  if (reset.length) patch.reset = reset;
  return patch.set || patch.remove || patch.reset ? patch : null;
}
/** @param {string} [key] @param {string} [value] @param {boolean} [removed] @param {string} [original] @returns {string} */
function labelRow(key = "", value = "", removed = false, original) {
  const locked = key && !labelKeyPattern.test(key),
    action = removed ? "Restore" : "Remove";
  return `<div class="label-row${removed ? " is-removed" : ""}">
    <input data-key aria-label="Label key" placeholder="Key" value="${esc(key)}" ${key ? "readonly" : ""} spellcheck="false" autocomplete="off" autocapitalize="off">
    <input data-value aria-label="${key ? `Value for ${esc(key)}` : "Label value"}" placeholder="${removed && !value ? "Hidden" : "Value"}" value="${esc(value)}" ${removed || locked ? "disabled" : ""} spellcheck="false" autocomplete="off" autocapitalize="off">
    ${locked ? `<span title="Edit this key in the node configuration">${icon("lock")}</span>` :
      `<button type="button" class="icon-button" data-toggle-label title="${action} label" aria-label="${action} ${key ? esc(key) : "new label"}">${icon(removed ? "undo" : "trash")}</button>`}
    ${original !== undefined ? `<button type="button" class="text-button" data-reset-label>Use node value: ${esc(original)}</button>` : ""}
  </div>`;
}
/** @param {Machine} node @returns {void} */
function editLabels(node) {
  const reported = reportedLabels(node),
    owner = node.ownerLabels || {},
    removed = new Set(node.removedLabels || []),
    labels = { ...reported, ...node.labels, ...owner },
    keys = new Set([...Object.keys(labels), ...removed]);
  formDialog(
    "Labels for " + node.name,
    `<p>Saving changes which machines match your fleet filters.</p>
    <div class="label-columns" aria-hidden="true"><span>Key</span><span>Value</span></div>
    <div id="label-rows">${keys.size ? [...keys].map((key) => labelRow(key,
      Object.hasOwn(labels, key) ? labels[key] : "", removed.has(key),
      Object.hasOwn(owner, key) && Object.hasOwn(reported, key) ? reported[key] : undefined,
    )).join("") : labelRow()}</div>
    <button type="button" class="text-button" id="add-label">${icon("plus")}Add label</button>`,
    async (_, current) => {
      const patch = labelPatch(node, rows);
      if (!patch) return;
      await api(`fleet/nodes/${encodeURIComponent(node.id)}`, "PATCH", { labels: patch });
      if (!current()) return;
      toast("Labels saved");
    },
    "Save labels",
  );
  const rows = $("#label-rows"),
    add = $("#add-label");
  add.addEventListener("click", () => {
    rows.insertAdjacentHTML("beforeend", labelRow());
    $(".label-row:last-child input[data-key]", rows).focus();
  });
  rows.addEventListener("click", (event) => {
    const button = event.target instanceof Element && event.target.closest("button");
    if (!button) return;
    const row = button.closest(".label-row");
    if (!(row instanceof HTMLElement)) return;
    const keyField = $("input[data-key]", row),
      key = keyField.value,
      value = $("input[data-value]", row);
    if (!keyField.readOnly) {
      row.remove();
      add.focus();
      return;
    }
    if (button.hasAttribute("data-reset-label")) {
      value.value = reported[key];
      row.dataset.labelChange = "reset";
      button.hidden = true;
      value.focus();
      return;
    }
    const hidden = row.classList.toggle("is-removed");
    if (row.dataset.labelChange !== "reset") row.toggleAttribute("data-label-change", hidden !== removed.has(key));
    value.disabled = hidden;
    button.title = hidden ? "Restore label" : "Remove label";
    button.setAttribute("aria-label", (hidden ? "Restore " : "Remove ") + key);
    button.innerHTML = icon(hidden ? "undo" : "trash");
  });
  rows.addEventListener("input", (event) => {
    if (!(event.target instanceof HTMLInputElement)) return;
    const row = event.target.closest(".label-row");
    if (row instanceof HTMLElement && row.dataset.labelChange === "reset") {
      delete row.dataset.labelChange;
      const reset = find("[data-reset-label]", row);
      if (reset) reset.hidden = false;
    }
  });
}
/** @param {Machine} n @returns {string} */
function machineDetailsHTML(n) {
  const sys = n.system || /** @type {Partial<SystemInfo>} */ ({}),
    live = n.online ? sys : /** @type {Partial<SystemInfo>} */ ({}),
    memory = percent(live.memoryUsedBytes, live.memoryTotalBytes),
    detail = statusDetail(n),
    proxyTags = proxyChips(n),
    contexts = n.hybridId ? (state.snapshot?.nodes || []).filter((node) => node.hybridId === n.hybridId) : [];
  return (
    `<div class="drawer-status">${badge(machineState(n))}${detail ? `<span class="muted">${esc(detail)}</span>` : ""}</div>${contexts.length > 1 ? `<div class="drawer-context"><span class="muted">Acting on</span>${contextSwitch({ ...n, contexts })}</div>` : ""}${proxyTags ? `<div class="proxy-tags">${proxyTags}</div>` : ""}<section class="drawer-section"><h3>Resources</h3><dl class="metadata"><dt>CPU utilization</dt><dd>${meter(live.cpuUsagePercent, "CPU utilization")}</dd>${visibleGPUs(sys.gpus).length ? gpuResources(sys.gpus, n.online, true) : ""}<dt>Memory usage</dt><dd>${meter(memory, "Memory utilization")}${sys.memoryTotalBytes ? `<small class="muted">${memory == null ? bytes(sys.memoryTotalBytes) + " total" : bytes(live.memoryUsedBytes) + " of " + bytes(live.memoryTotalBytes)}</small>` : ""}</dd><dt>Disk usage</dt><dd>${
      (live.disks || [])
        .filter((disk) => disk.totalBytes > 0)
        .map(
          (disk, _, disks) => {
            const showPath = disks.length > 1 || disk.path !== "/";
            return `<div class="disk-usage">${meter(percent(disk.usedBytes, disk.totalBytes), "Disk utilization for " + disk.path, true)}<small class="muted">${bytes(disk.usedBytes)} of ${bytes(disk.totalBytes)}${showPath && disk.path ? ` · ${esc(disk.path)}` : ""}</small></div>`;
          },
        )
        .join("") || meter(null, "Disk utilization")
    }</dd><dt>Processor</dt><dd>${esc(sys.cpuModel || "Unknown")}${sys.logicalCPUs ? " · " + esc(sys.logicalCPUs) + " cores" : ""}</dd><dt>Sampled</dt><dd>${esc(date(sys.sampledAt))}${n.online ? "" : `<small class="muted">Cached while offline</small>`}</dd></dl></section>
    ${activitySection(n)}${proxySection(n)}
    <section class="drawer-section"><h3>System</h3><dl class="metadata">
      <dt>Platform</dt><dd>${esc(platformText(n) || "Unknown")}</dd>
      ${n.runAs ? `<dt>Runs as</dt><dd>${runAsLabels[n.runAs][1]}</dd>` : ""}
      <dt>Version</dt><dd>${esc(n.software?.version || "Unknown")}</dd>
      <dt>Labels</dt><dd class="metadata-action">
        ${labelChips(n)}
        <button type="button" class="icon-button" data-action="labels" data-id="${esc(n.id)}" aria-label="Edit labels for ${esc(n.name)}" title="Edit labels">${icon("edit")}</button>
      </dd>
      ${n.online ? "" : `<dt>Last seen</dt><dd>${esc(date(n.lastSeen))}</dd>`}
      <dt>Identity</dt><dd class="metadata-action">
        <span class="mono" id="machine-identity" title="${esc(n.id)}">${esc(n.id)}</span>
        <button type="button" class="icon-button" data-action="copy" data-copy="#machine-identity" aria-label="Copy machine identity" title="Copy machine identity">${icon("copy")}</button>
      </dd>
    </dl></section>
    ${!n.online && n.wakeVia ? `<p class="drawer-note">Wake sends a Wake-on-LAN packet from ${esc(n.wakeVia)}, an online machine on the same LAN. The machine appears online once its node starts.</p>` : ""}<div class="drawer-actions">${!n.online && n.wakeVia ? `<button class="primary" data-action="wake" data-id="${esc(n.id)}">Wake</button>` : ""}<button class="secondary" data-action="rename" data-id="${esc(n.id)}">Rename</button><button class="secondary" data-action="toggle" data-id="${esc(n.id)}">${n.disabled ? "Enable" : "Disable"}</button><button class="secondary square machine-menu-button" data-action="machine-menu" data-id="${esc(n.id)}" aria-label="More actions for ${esc(n.name)}" aria-haspopup="menu" aria-controls="machine-menu" aria-expanded="false">${icon("more")}</button></div>`
  );
}
/** @param {string | undefined} id @returns {void} */
export function machineDetails(id) {
  const n = state.snapshot?.nodes.find((node) => node.id === id);
  if (!n) return;
  dialog(n.name, machineDetailsHTML(n), "machine-drawer");
  state.details = n.id;
}
/**
 * Re-renders an open details drawer from the latest snapshot, so polling and
 * changes made elsewhere, such as labels set through the CLI, appear without
 * reopening it. Unchanged markup is left alone; changed markup keeps the
 * drawer's scroll position and keyboard focus. A menu opened from the drawer
 * is anchored to its button, so the drawer waits until that menu closes. A
 * machine missing from the snapshot keeps its last view.
 * @returns {void}
 */
export function refreshMachineDetails() {
  const drawer = $("#dialog"),
    body = $("#dialog-body"),
    title = $("#dialog-title");
  if (!state.details || !drawer.open || $("#machine-menu").matches(":popover-open")) return;
  const n = state.snapshot?.nodes.find((node) => node.id === state.details);
  if (!n) return;
  const template = document.createElement("template");
  template.innerHTML = machineDetailsHTML(n);
  if (template.innerHTML === body.innerHTML && title.textContent === n.name) return;
  const active = document.activeElement,
    scroll = drawer.scrollTop;
  let focus = "";
  if (active instanceof HTMLElement && body.contains(active)) {
    focus = "#dialog-title";
    if (active.dataset.action) {
      focus = `[data-action="${CSS.escape(active.dataset.action)}"]`;
      if (active.dataset.id) focus += `[data-id="${CSS.escape(active.dataset.id)}"]`;
    }
  }
  title.textContent = n.name;
  body.replaceChildren(template.content);
  drawer.scrollTop = scroll;
  if (focus) (find(focus, body) || title).focus({ preventScroll: true });
}

/** @satisfies {ConsoleActions} */
export const machineActions = {
  details({ id }) {
    machineDetails(id);
  },
  async wake({ button, node, id, session }) {
    if (!node || !(button instanceof HTMLButtonElement)) return;
    button.disabled = true;
    try {
      const result = await api(
        `fleet/nodes/${encodeURIComponent(id)}/wake`,
        "POST",
      );
      if (session !== state.session || !button.isConnected) return;
      toast(
        `Wake packet sent from ${result.source}. ${node.name} appears online once it starts.`,
      );
    } finally {
      button.disabled = false;
    }
  },
  rename({ id, node }) {
    if (!node) return;
    const contexts = node.hybridId
      ? (state.snapshot?.nodes || []).filter((n) => n.hybridId === node.hybridId)
      : [];
    const user = contexts.find((n) => n.hybridRole === "user"),
      system = contexts.find((n) => n.hybridRole === "system"),
      // An extended System keeps its original name, so rename each context alone.
      renameHost = contexts.length === 2 && !!user && !!system && !node.hybridExtended,
      initialName = renameHost && user ? user.name : node.name;
    formDialog(
      "Rename " + initialName,
      `<p>${renameHost ? "This renames both Hybrid contexts together. User uses the new name; System uses the new name plus -system." : "This changes its routing name."} Nodes are not restarted. Project-local scenario files on CLI hosts are not updated.</p><label>New name<input name="name" value="${esc(initialName)}" required maxlength="${renameHost ? 56 : 63}" pattern="[a-zA-Z0-9]([a-zA-Z0-9._]|-){0,${renameHost ? 55 : 62}}"></label>`,
      async (fields, current) => {
        await api(`fleet/nodes/${encodeURIComponent(renameHost && user ? user.id : id)}`, "PATCH", {
          name: fields.name,
          force: fields.force === "on",
        });
        if (!current()) return;
        toast("Machine renamed");
      },
    );
  },
  labels({ node }) {
    if (node) editLabels(node);
  },
  toggle({ id, node }) {
    if (!node) return;
    confirmAction(
      (node.disabled ? "Enable " : "Disable ") + node.name,
      node.disabled
        ? "Allow new work after the node acknowledges this change."
        : "Block new work. Already accepted tasks can finish.",
      () =>
        api(`fleet/nodes/${encodeURIComponent(id)}`, "PATCH", {
          disabled: !node.disabled,
        }),
      node.disabled ? "Enable machine" : "Disable machine",
    );
  },
  unregister({ id, node }) {
    if (!node) return;
    const companion = node.hybridId
      ? (state.snapshot?.nodes || []).find((n) => n.hybridId === node.hybridId && n.id !== node.id)
      : null;
    const companionField = companion
      ? `<p class="notice">${esc(companion.name)} is this host's other Hybrid context${companion.runAs === "system" ? ", running with full system privileges" : ""}. It stays registered and running unless you also remove it.</p><label class="force-confirm"><input name="companion" type="checkbox">Also unregister ${esc(companion.name)}</label>`
      : "";
    formDialog(
      "Unregister " + node.name,
      `<p>This permanently retires this identity. Current installations cancel work and uninstall startup and their unshared launcher when they receive the policy. Local data is retained. Older nodes may need local cleanup.</p>${companionField}<label>Type ${esc(node.name)} to confirm<input name="confirmation" required autocomplete="off"></label>`,
      async (fields, current) => {
        if (fields.confirmation !== node.name)
          throw new Error("The machine name does not match.");
        await api(
          `fleet/nodes/${encodeURIComponent(id)}?stop=true`,
          "DELETE",
        );
        if (!current()) return;
        if (companion && fields.companion) {
          try {
            await api(
              `fleet/nodes/${encodeURIComponent(companion.id)}?stop=true`,
              "DELETE",
            );
          } catch (error) {
            throw new Error(`${node.name} was unregistered, but ${companion.name} was not: ${errorMessage(error)}`);
          }
        }
        if (!current()) return;
        toast(companion && fields.companion ? "Both contexts unregistered" : "Machine unregistered");
      },
      "Unregister machine",
      true,
    );
  },
};
