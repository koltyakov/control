// @ts-check
/** @import { ConsoleSession, LockIdentity, LockAllowance, FleetLock, GlobalLock, LockRequest, AllowanceRequest, LockView, LockSetting, LockStatus, MutationGuard } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { api } from "./api.js";
import { state, requestRefresh } from "./state.js";
import { $, find, errorMessage, esc, icon, known, date, plural, empty, panel, toast } from "./ui.js";
import { formDialog, accessKeyName } from "./dialogs.js";

// Access lock. Enforcement is evaluated against the browser clock between
// polls so an elapsed pause is never presented as still lifting the lock. The
// gateway remains authoritative; this view only explains its reported state.
/** @param {ConsoleSession} session @returns {Promise<LockView>} */
export async function loadLockView(session) {
  const fleet = await api("fleet/vault");
  /** @type {GlobalLock | null} */
  let global = null;
  let globalError = "";
  if (session.role === "superuser") {
    // The operator minimum is optional to this page; a failed read must not
    // hide the fleet's own enforcement state.
    try {
      global = await api("admin/vault");
    } catch (error) {
      globalError = errorMessage(error);
    }
  }
  return { fleet, global, globalError };
}
/** @returns {LockView | null} */
function currentLockView() {
  return state.auxiliary?.page === "lock" ? state.auxiliary.data : null;
}
/** @param {string | undefined} value @returns {boolean} */
function inFuture(value) {
  return known(value) && Date.parse(value) > Date.now();
}
/** @param {string} value @returns {string} */
function timeLeft(value) {
  const seconds = (Date.parse(value) - Date.now()) / 1000;
  if (!Number.isFinite(seconds) || seconds <= 0) return "";
  if (seconds < 60) return "in under a minute";
  if (seconds < 3600) return "in " + Math.floor(seconds / 60) + "m";
  if (seconds < 86400) return "in " + Math.floor(seconds / 3600) + "h " + Math.floor((seconds % 3600) / 60) + "m";
  return "in " + Math.floor(seconds / 86400) + "d " + Math.floor((seconds % 86400) / 3600) + "h";
}
/** @param {LockSetting | null} setting @returns {LockStatus} */
function lockStatus(setting) {
  if (!setting || typeof setting.enabled !== "boolean")
    return { known: false, active: false, paused: false, label: "Not reported", tone: "" };
  if (!setting.enabled)
    return { known: true, active: false, paused: false, label: "Off", tone: "" };
  if (setting.pausedUntil && inFuture(setting.pausedUntil))
    return { known: true, active: false, paused: true, label: "Paused", tone: "warn", detail: `Resumes automatically ${date(setting.pausedUntil)} (${timeLeft(setting.pausedUntil)}).` };
  return { known: true, active: true, paused: false, label: "Locked", tone: "good" };
}
/** @param {LockView} view @returns {LockSetting | null} */
function globalSetting(view) {
  if (view.global) return view.global;
  return typeof view.fleet.globalEnabled === "boolean"
    ? { enabled: view.fleet.globalEnabled, pausedUntil: view.fleet.globalPausedUntil }
    : null;
}
/** @param {LockAllowance} allowance @returns {boolean} */
function allowanceExpired(allowance) {
  return !!allowance.expiresAt && !inFuture(allowance.expiresAt);
}
/** @param {string} label @param {string} tone @returns {string} */
function toneBadge(label, tone) {
  return `<span class="badge ${esc(tone)}"><span class="status-dot"></span>${esc(label)}</span>`;
}
/** @param {LockIdentity[]} items @param {string} id @returns {string} */
function identityName(items, id) {
  return items.find((item) => item.id === id)?.name || "";
}
/** @param {LockAllowance} a @param {FleetLock} fleet @returns {string} */
function allowanceCaller(a, fleet) {
  const key = fleet.keys.find((k) => k.id === a.keyId);
  return `<span class="lock-identity">${key ? `<strong>${esc(accessKeyName(key))}</strong>` : '<strong class="warn-text">Key no longer available</strong>'}<small class="mono muted id-line">${esc(a.keyId)}</small></span>`;
}
/** @param {LockAllowance} a @param {FleetLock} fleet @returns {string} */
function allowanceWorkers(a, fleet) {
  if (a.allMachines) return "<strong>All workers</strong>";
  if (!a.machineIds.length) return '<span class="warn-text">No workers</span>';
  return `<ul class="lock-workers">${a.machineIds.map((id) => {
    const name = identityName(fleet.machines, id);
    return `<li title="${esc(id)}">${name ? esc(name) : `<span class="mono">${esc(id)}</span> <small class="warn-text">Not registered</small>`}</li>`;
  }).join("")}</ul>`;
}
/** @param {LockAllowance} a @returns {string} */
function allowanceExpiry(a) {
  if (!a.expiresAt) return '<span>No expiration</span><small class="muted cell-detail">Until revoked</small>';
  if (allowanceExpired(a)) return `${toneBadge("Expired", "bad")}<small class="muted cell-detail">${esc(date(a.expiresAt))}</small>`;
  return `<span>${esc(date(a.expiresAt))}</span><small class="muted cell-detail">${esc(timeLeft(a.expiresAt))}</small>`;
}
/** @param {string} value @returns {string} */
function pausedUntil(value) {
  return `paused until ${date(value)} (${timeLeft(value)})`;
}
/**
 * Buttons for one lock switch. `enableLabel` names the scope when the actions
 * stand alone in the panel heading, where enabling is a secondary action like
 * other heading actions; `describedBy` names the scope for each button of a
 * labelled switch row, where enabling stays primary.
 * @param {'fleet' | 'global'} scope @param {LockStatus} status
 * @param {string} enableLabel @param {string} [describedBy]
 * @returns {string}
 */
function lockActions(scope, status, enableLabel, describedBy = "") {
  const described = describedBy ? ` aria-describedby="${esc(describedBy)}"` : "";
  /** @param {string} action @param {string} label @param {string} [kind] @returns {string} */
  const button = (action, label, kind = "secondary") =>
    `<button class="${kind} compact" data-action="${action}" data-id="${scope}"${described}>${action === "lock-enable" && !describedBy ? icon("lock") : ""}${esc(label)}</button>`;
  const actions = [];
  if (!status.active) actions.push(button("lock-enable", status.paused ? "Lock now" : enableLabel, describedBy ? "primary" : "secondary"));
  if (status.active) actions.push(button("lock-pause", "Pause"));
  if (status.known && (status.active || status.paused)) actions.push(button("lock-disable", "Disable", "danger"));
  return `<div class="row-actions lock-actions">${actions.join("")}</div>`;
}
// Workers on versions without lock checks never block a lock. The gateway
// refuses new sessions to and from them while a lock is configured, and they
// enforce it once a managed update reaches them.
/** @param {LockIdentity[]} workers @param {boolean} configured @returns {string} */
function lockUpdates(workers, configured) {
  if (!workers.length) return "";
  const shown = workers.slice(0, 6).map((w) => esc(w.name)).join(", ");
  const more = workers.length > 6 ? ` and ${workers.length - 6} more` : "";
  const subject = `${plural(workers.length, "worker")} ${workers.length === 1 ? "needs" : "need"} an update to enforce the lock`;
  const effect = configured
    ? "Until then they accept no new work. Managed workers update automatically when they next connect."
    : "While a lock is on, they accept no new work until then. Managed workers update automatically when they next connect.";
  return `<p class="notice lock-updates" title="${esc(workers.map((w) => w.name).join(", "))}"><strong>${esc(subject)}:</strong> ${shown}${esc(more)}. ${esc(effect)}</p>`;
}
// The headline states the effective result for this fleet's workers, then
// which switch causes it. A switch the gateway did not report is never
// presented as off.
/** @param {LockView} view @returns {string} */
export function renderLock(view) {
  const fleet = view.fleet,
    operator = state.session?.role === "superuser",
    global = globalSetting(view),
    fleetStatus = lockStatus(fleet),
    globalStatus = lockStatus(global),
    enforced = fleetStatus.active || globalStatus.active,
    unknown = !enforced && (!fleetStatus.known || !globalStatus.known),
    current = fleet.allowances.filter((a) => !allowanceExpired(a));
  const headline = enforced ? "Locked" : unknown ? "Not confirmed" : "Unlocked";
  let effect = "";
  if (enforced)
    effect = current.length
      ? `New work on this fleet's workers needs a matching allowance. ${plural(current.length, "allowance")} ${current.length === 1 ? "is" : "are"} active.`
      : "New work on this fleet's workers is refused: no allowance is active.";
  else if (unknown) effect = "A lock setting was not reported, so new work may still need an allowance.";
  else
    effect = `Keys that can run work may start it on this fleet's workers, within each worker's allow rules.${fleet.allowances.length ? " Allowances apply only while locked." : ""}`;
  /** @type {string[]} */
  const notes = [];
  if (fleetStatus.active && globalStatus.active) notes.push("Enforced by the operator minimum and this fleet's lock.");
  else if (fleetStatus.active)
    notes.push(`Enforced by this fleet's lock.${globalStatus.paused && global?.pausedUntil ? ` The operator minimum is ${pausedUntil(global.pausedUntil)}.` : ""}`);
  else if (globalStatus.active) {
    const own = fleetStatus.paused && fleet.pausedUntil ? pausedUntil(fleet.pausedUntil) : fleetStatus.known ? "off" : "";
    notes.push(`Enforced by the operator minimum${operator ? "" : ", which only the gateway operator can change"}.${own ? ` This fleet's own lock is ${own}.` : ""}`);
  } else {
    const resumes = [fleetStatus.paused && fleet.pausedUntil, globalStatus.paused && global?.pausedUntil]
      .filter((value) => typeof value === "string")
      .sort((a, b) => Date.parse(a) - Date.parse(b))[0];
    const which = fleetStatus.paused && globalStatus.paused ? "Both locks are" : fleetStatus.paused ? "This fleet's lock is" : "The operator minimum is";
    if (resumes) notes.push(`${which} paused. Enforcement resumes automatically ${date(resumes)} (${timeLeft(resumes)}).`);
  }
  if (!fleetStatus.known) notes.push("The gateway did not report this fleet's lock.");
  if (view.globalError)
    notes.push(`Operator settings could not be read: ${view.globalError.replace(/\.?$/, ".")}${globalStatus.known ? " Showing the operator minimum as reported for this fleet." : ""}`);
  else if (!globalStatus.known) notes.push("The gateway did not report the operator minimum.");
  // Two switches get labelled rows; a single switch puts its actions in the
  // panel heading, like other panel actions. Controls stay outside the live
  // status region.
  const rows = operator && view.global;
  const status = `<div class="lock-status" role="status"><strong id="lock-enforcement">${headline}</strong><p class="lock-effect">${esc(effect)}</p>${notes.map((note) => `<p>${esc(note)}</p>`).join("")}</div>`;
  const tone = enforced ? "locked" : unknown ? "unknown" : "";
  const summary = `<div class="lock-summary padded"><span class="lock-icon ${tone}">${icon(enforced ? "lock" : "unlock")}</span><div class="lock-summary-body">${status}${lockUpdates(fleet.updateRequired || [], fleetStatus.active || fleetStatus.paused || globalStatus.active || globalStatus.paused)}</div></div>`;
  /** @param {'fleet' | 'global'} scope @param {string} name @param {string} reach @param {LockStatus} status @returns {string} */
  const scopeRow = (scope, name, reach, status) =>
    `<li class="lock-scope" data-lock-scope="${scope}"><div class="lock-scope-name"><strong id="lock-scope-${scope}">${name}</strong><small class="muted">${reach}</small></div><div class="lock-scope-state">${toneBadge(status.label, status.tone)}${status.detail ? `<small class="muted">${esc(status.detail)}</small>` : ""}</div>${lockActions(scope, status, "Enable", "lock-scope-" + scope)}</li>`;
  const switches = rows
    ? `<ul class="lock-scopes" aria-label="Lock switches">${scopeRow("global", "Operator minimum", "Every fleet on this gateway", globalStatus)}${scopeRow("fleet", "Fleet lock", "This fleet only", fleetStatus)}</ul>`
    : "";
  const allowanceRows = fleet.allowances.map((a) =>
    `<tr${allowanceExpired(a) ? ' class="expired"' : ""} data-allowance="${esc(a.id)}"><td>${allowanceCaller(a, fleet)}</td><td>${allowanceWorkers(a, fleet)}</td><td>${allowanceExpiry(a)}</td><td class="action-column"><button class="secondary compact" data-action="allowance-revoke" data-id="${esc(a.id)}">Revoke</button></td></tr>`);
  return (
    panel("Enforcement", summary + switches, rows ? "" : lockActions("fleet", fleetStatus, "Lock this fleet")) +
    panel(
      "Allowances",
      allowanceRows.length
        ? `<div class="table-wrap lock-allowances" role="region" aria-label="Allowances" tabindex="0"><table><thead><tr><th scope="col">Access key</th><th scope="col">Workers</th><th scope="col">Expires</th><th scope="col"><span class="sr-only">Actions</span></th></tr></thead><tbody>${allowanceRows.join("")}</tbody></table></div>`
        : empty("No allowances", "Add an allowance to let an access key run work while the lock is on."),
      `<button class="secondary compact" data-action="allowance-add">${icon("plus")}Add allowance</button>`,
    )
  );
}
// The gateway accepts pauses and allowance lifetimes of up to 365 days.
const maxLockSeconds = 365 * 86400;
/** @param {string} name @param {string} label @param {[string, string][]} choices @param {string} selected @returns {string} */
function durationField(name, label, choices, selected) {
  return `<label>${esc(label)}<select name="${name}">${choices.map(([value, text]) => `<option value="${esc(value)}"${value === selected ? " selected" : ""}>${esc(text)}</option>`).join("")}<option value="custom">Custom duration</option></select></label><div class="form-grid" data-custom-duration="${name}" hidden><label>Amount<input name="${name}Amount" type="number" min="1" step="1" inputmode="numeric" disabled></label><label>Unit<select name="${name}Unit" disabled><option value="60">Minutes</option><option value="3600" selected>Hours</option><option value="86400">Days</option></select></label></div>`;
}
/** @param {HTMLFormElement} form @returns {void} */
function bindDurations(form) {
  const sync = () => {
    /** @type {NodeListOf<HTMLElement>} */ (form.querySelectorAll("[data-custom-duration]")).forEach((group) => {
      const choice = find(`select[name="${CSS.escape(group.dataset.customDuration || "")}"]`, form);
      const custom = choice instanceof HTMLSelectElement && choice.value === "custom";
      group.hidden = !custom;
      /** @type {NodeListOf<HTMLInputElement | HTMLSelectElement>} */ (group.querySelectorAll("input, select")).forEach((field) => {
        field.disabled = !custom;
      });
    });
  };
  form.addEventListener("change", sync);
  sync();
}
/** @param {Record<string, string>} fields @param {string} name @returns {number | undefined} Undefined selects no expiration. */
function durationSeconds(fields, name) {
  const choice = fields[name];
  if (choice === "never") return undefined;
  if (choice === "custom") {
    const amount = Number(fields[name + "Amount"]),
      unit = Number(fields[name + "Unit"]);
    if (!Number.isSafeInteger(amount) || amount < 1)
      throw new Error("Enter a whole number of at least 1 for the custom duration.");
    if (![60, 3600, 86400].includes(unit)) throw new Error("Select a duration unit.");
    const seconds = amount * unit;
    if (seconds > maxLockSeconds) throw new Error("Choose a duration of at most 365 days.");
    return seconds;
  }
  const seconds = Number(choice);
  if (!Number.isSafeInteger(seconds) || seconds < 1) throw new Error("Select a duration.");
  return seconds;
}
// Lock changes carry the revision shown when the dialog opened. A conflict or
// lost response leaves the outcome to inspect, never a request to repeat.
/** @param {string} [subject] @returns {MutationGuard} */
function mutationGuard(subject = "access lock") {
  let blocked = "";
  return {
    check() {
      if (blocked) throw new Error(blocked);
    },
    async run(request) {
      try {
        return await request();
      } catch (error) {
        const status = error instanceof Error && "status" in error ? error.status : undefined;
        // Other conflicts, such as workers that cannot enforce a lock, are
        // definite rejections whose reason the gateway explains.
        if (status === 409 && error instanceof Error && /changed; reload/.test(error.message)) {
          blocked = `Close this dialog and review the refreshed ${subject} before submitting another change.`;
          requestRefresh();
          throw new Error(`The ${subject} changed after this dialog opened, so nothing was applied. Close this dialog and review the current settings before trying again.`);
        }
        if (status === undefined)
          blocked = "Reload the access lock to check whether the previous change was applied before submitting another change.";
        throw error;
      }
    },
  };
}
/** @param {'fleet' | 'global'} scope @param {'enable' | 'pause' | 'disable'} mode @returns {void} */
function changeLock(scope, mode) {
  const view = currentLockView();
  if (!view) throw new Error("The access lock is still loading.");
  const operatorScope = scope === "global";
  if (operatorScope && (!view.global || state.session?.role !== "superuser"))
    throw new Error("Only the gateway operator can change the operator minimum.");
  const setting = operatorScope && view.global ? view.global : view.fleet,
    revision = setting.revision,
    path = operatorScope ? "admin/vault" : "fleet/vault",
    subject = operatorScope ? "the operator minimum" : "this fleet's lock",
    other = operatorScope ? lockStatus(view.fleet) : lockStatus(globalSetting(view)),
    guard = mutationGuard();
  const otherNote = operatorScope
    ? "Fleets that enabled their own lock stay locked."
    : other.active
      ? "The operator minimum is active and still locks this fleet."
      : "";
  const scopeText = operatorScope ? "every fleet on this gateway" : "this fleet's workers";
  /** @type {Record<typeof mode, [string, string, string]>} */
  const copy = {
    enable: [
      operatorScope ? "Lock every fleet now?" : "Lock this fleet now?",
      `Account clients can start work on ${scopeText} only within an unexpired allowance. The lock stays on until someone pauses or disables it.`,
      "Lock now",
    ],
    pause: [
      operatorScope ? "Pause the operator minimum" : "Pause this fleet's lock",
      `Pausing lifts ${subject} until the selected time, then it is enforced again automatically. ${otherNote}`,
      "Pause lock",
    ],
    disable: [
      operatorScope ? "Disable the operator minimum?" : "Disable this fleet's lock?",
      `${subject[0].toUpperCase() + subject.slice(1)} stays off until someone enables it again. ${otherNote}`,
      "Disable lock",
    ],
  };
  const [title, message, label] = copy[mode];
  formDialog(
    title,
    `<p>${esc(message.trim())}</p>${mode === "pause" ? durationField("pause", "Pause for", [["900", "15 minutes"], ["3600", "1 hour"], ["14400", "4 hours"], ["86400", "24 hours"]], "3600") : ""}`,
    async (fields, current) => {
      guard.check();
      /** @type {LockRequest} */
      const request = { revision, enabled: mode !== "disable" };
      if (mode === "pause") {
        const seconds = durationSeconds(fields, "pause");
        if (seconds === undefined) throw new Error("Select a pause duration.");
        request.pauseSeconds = seconds;
      }
      await guard.run(() => api(path, "PUT", request));
      if (current())
        toast(mode === "enable" ? "Lock enforced" : mode === "pause" ? "Lock paused" : "Lock disabled");
    },
    label,
    mode === "disable",
  );
  if (mode === "pause") bindDurations($("#modal-form"));
}
/** @returns {void} */
function addAllowance() {
  const view = currentLockView();
  if (!view) throw new Error("The access lock is still loading.");
  const fleet = view.fleet,
    revision = fleet.revision,
    keys = new Set(fleet.keys.map((k) => k.id)),
    machines = new Set(fleet.machines.map((m) => m.id)),
    guard = mutationGuard();
  formDialog(
    "Add allowance",
    `<label>Access key<select name="keyId"><option value="">Choose an access key</option>${fleet.keys.map((k) => `<option value="${esc(k.id)}">${esc(accessKeyName(k))} · ${esc(k.id.slice(0, 12))}</option>`).join("")}</select></label>
    <p class="field-help">Choose an active key with permission to run work.</p>
    <label>Workers<select name="scope"><option value="all">All workers in this fleet</option><option value="selected">Selected workers</option></select></label><fieldset id="allowance-machines" class="choice-list" hidden><legend>Selected workers</legend>${fleet.machines.map((m) => `<label class="choice"><input type="checkbox" value="${esc(m.id)}" data-machine disabled><span>${esc(m.name)}</span><small class="mono muted">${esc(m.id.slice(0, 16))}</small></label>`).join("") || '<p class="field-help">No registered workers were reported.</p>'}</fieldset><p class="field-help">Workers are matched by immutable ID, so renaming a machine keeps its allowance.</p>${durationField("expiry", "Expires after", [["3600", "1 hour"], ["28800", "8 hours"], ["86400", "24 hours"], ["604800", "7 days"], ["never", "No expiration"]], "86400")}<p id="allowance-indefinite" class="notice" hidden>This allowance stays in effect until someone revokes it.</p>`,
    async (fields, current) => {
      guard.check();
      const form = $("#modal-form"),
        keyId = fields.keyId || "",
        allMachines = fields.scope !== "selected",
        machineIds = allMachines
          ? []
          : [.../** @type {NodeListOf<HTMLInputElement>} */ (form.querySelectorAll("input[data-machine]:checked"))].map((input) => input.value);
      if (!keys.has(keyId)) throw new Error("Choose an access key.");
      if (!allMachines && !machineIds.length) throw new Error("Select at least one worker.");
      if (machineIds.some((id) => !machines.has(id))) throw new Error("Select workers reported by the gateway.");
      const ttlSeconds = durationSeconds(fields, "expiry");
      /** @type {AllowanceRequest} */
      const request = { revision, keyId, allMachines, machineIds };
      if (ttlSeconds !== undefined) request.ttlSeconds = ttlSeconds;
      await guard.run(() => api("fleet/vault/allowances", "POST", request));
      if (current()) toast("Allowance added");
    },
    "Add allowance",
  );
  const form = $("#modal-form"),
    scope = $('#modal-form select[name="scope"]'),
    expiry = $('#modal-form select[name="expiry"]'),
    list = $("#allowance-machines", form);
  const sync = () => {
    const selected = scope.value === "selected";
    list.hidden = !selected;
    /** @type {NodeListOf<HTMLInputElement>} */ (list.querySelectorAll("input[data-machine]")).forEach((input) => {
      input.disabled = !selected;
    });
    $("#allowance-indefinite", form).hidden = expiry.value !== "never";
  };
  form.addEventListener("change", sync);
  bindDurations(form);
  sync();
}
/** @param {string} id @returns {void} */
function revokeAllowance(id) {
  const view = currentLockView();
  if (!view) throw new Error("The access lock is still loading.");
  const allowance = view.fleet.allowances.find((a) => a.id === id);
  if (!allowance) throw new Error("This allowance is no longer listed. Refresh to review the current settings.");
  const fleet = view.fleet,
    revision = fleet.revision,
    guard = mutationGuard(),
    key = fleet.keys.find((k) => k.id === allowance.keyId),
    caller = "key " + (key ? accessKeyName(key) : allowance.keyId);
  formDialog(
    "Revoke allowance",
    `<p>Revoke the allowance for ${esc(caller || "this caller")} on ${allowance.allMachines ? "all workers" : esc(plural(allowance.machineIds.length, "selected worker"))}. While a lock is enforced, a caller matching no other allowance cannot start new work.</p>`,
    async (_fields, current) => {
      guard.check();
      await guard.run(() => api(`fleet/vault/allowances/${encodeURIComponent(id)}`, "DELETE", { revision }));
      if (current()) toast("Allowance revoked");
    },
    "Revoke allowance",
    true,
  );
}

/** @satisfies {ConsoleActions} */
export const lockActionsByName = {
  "lock-enable"({ id }) {
    changeLock(id === "global" ? "global" : "fleet", "enable");
  },
  "lock-pause"({ id }) {
    changeLock(id === "global" ? "global" : "fleet", "pause");
  },
  "lock-disable"({ id }) {
    changeLock(id === "global" ? "global" : "fleet", "disable");
  },
  "allowance-add"() {
    addAllowance();
  },
  "allowance-revoke"({ id }) {
    revokeAllowance(id);
  },
};
