// @ts-check
/** @import { KeyPermission, FleetKey, FleetLock, FleetUser, UpdateResult, KeyRequest } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { api } from "./api.js";
import { state } from "./state.js";
import { esc, icon, date, when, percent, plural, badge, empty, table, toast } from "./ui.js";
import { updateStateText } from "./machines.js";
import { allowanceExpired } from "./access-lock.js";
import { accountAvatar, renderAvatarSettings } from "./avatar.js";
import { appearanceChoices, backgroundChoices } from "./appearance.js";
import { formDialog, showSecret, confirmAction, accessKeyName } from "./dialogs.js";

/** @param {FleetKey[]} keys @returns {string} */
export function keyPageActions(keys) {
  const needsAccountKey = state.session?.role === "user" && !keys.some((k) => k.role === "user" && !k.revoked);
  return `${needsAccountKey ? '<button class="secondary" data-action="replace-account-key">Issue account key</button>' : ""}<button class="primary" data-action="create-key">${icon("plus")}Create key</button>`;
}
// What a key may still do once a lock is on. Shown only when that can differ
// from its permissions.
/** @param {FleetKey} key @param {FleetLock | null} lock @returns {string} */
function lockReach(key, lock) {
  if (!lock || key.revoked || !lock.keys.some((k) => k.id === key.id)) return "";
  const allowances = lock.allowances.filter((a) => a.keyId === key.id && !allowanceExpired(a));
  if (!lock.enabled && !lock.globalEnabled && !allowances.length) return "";
  const workers = new Set(allowances.flatMap((a) => a.machineIds)).size,
    reach = allowances.some((a) => a.allMachines) ? "all workers" : workers ? plural(workers, "worker") : "no workers";
  return `<small class="muted cell-detail">While locked: <a class="inline-link" href="#lock">${reach}</a></small>`;
}
/** @param {FleetKey[]} keys @param {FleetLock | null} lock @returns {string} */
export function renderKeys(keys, lock) {
  return `<section class="panel">${
    keys.length
      ? table(
          ["Name", "Permissions", "Status", "Last used", "Created", "Key ID", ""],
          keys.map((k) => {
            const name = esc(accessKeyName(k));
            const permissions = k.permissions.filter((p) => p !== "discover").map((p) => permissionLabel[p] || p).join(", ");
            const actions = k.gatewayConfigured ? "" : `<button type="button" class="icon-button row-menu-button" data-action="key-menu" data-id="${esc(k.id)}" aria-label="Actions for ${name}" aria-haspopup="menu" aria-controls="machine-menu" aria-expanded="false">${icon("more")}</button>`;
            return `<tr><td><strong>${name}</strong>${k.gatewayConfigured ? '<small class="muted cell-detail">Gateway configuration</small>' : ""}</td><td data-label="Permissions">${esc(permissions || "No additional permissions")}${lockReach(k, lock)}</td><td data-label="Status">${badge(k.revoked ? "Revoked" : "Active")}</td><td data-label="Last used">${k.lastUsed ? when(k.lastUsed) : '<span class="muted">No record</span>'}</td><td data-label="Created">${when(k.createdAt)}</td><td class="mono muted" data-label="Key ID">${esc(k.id)}</td><td class="action-column">${actions}</td></tr>`;
          }),
          "keys-table",
        )
      : empty("No fleet keys", "Installed machines normally use invitation-bound keys.")
  }</section>`;
}
/** @type {Record<Exclude<KeyPermission, 'discover'>, string>} */
const permissionLabel = {
  enroll: "Enroll machines", run: "Run work",
  "manage-fleet": "Manage fleet", "manage-gateway": "Manage gateway",
};

/** @param {FleetUser[]} items @returns {string} */
export function renderUsers(items) {
  if (!items.length) return `<section class="panel">${empty("No accounts yet", "Each account has its own private fleet.")}</section>`;
  return `<section class="panel">${table(
      ["Account", "Status", "Created", ""],
      items.map(
        (u) =>
          `<tr><td><div class="account-cell">${accountAvatar(u)}<div><strong>${esc(u.name)}</strong>${u.admin && !u.disabled ? '<small class="muted cell-detail">Administrator</small>' : ""}</div></div></td><td>${badge(u.disabled ? "Disabled" : "Enabled")}</td><td>${when(u.createdAt)}</td><td class="action-column">${u.id === state.session?.userId && u.id !== "legacy" ? '<span class="muted">Your account</span>' : !u.disabled && u.id !== "legacy" ? `<div class="row-actions"><button class="secondary compact" data-action="${u.admin ? "remove-admin" : "make-admin"}" data-id="${esc(u.id)}" data-name="${esc(u.name)}">${u.admin ? "Remove administrator" : "Make administrator"}</button><button class="secondary compact" data-action="reset-password" data-name="${esc(u.name)}">Set browser password</button><button class="secondary compact" data-action="disable-user" data-id="${esc(u.id)}" data-name="${esc(u.name)}">Disable</button></div>` : u.id === "legacy" ? '<span class="muted">Superuser key’s fleet</span>' : ""}</td></tr>`,
      ),
    )}</section>`;
}
/** @returns {string} */
export function userPageActions() {
  return `<button class="primary" data-action="create-user">${icon("plus")}Create account</button>`;
}
/** @returns {string} */
export function updatePageActions() {
  return '<button class="secondary" data-action="check-release">Check for release</button>';
}
/** @param {UpdateResult} result @param {string} id @returns {string} */
function updateName(result, id) {
  return result.nodeNames?.[id] || state.snapshot?.nodes.find((n) => n.id === id)?.name || "";
}

// The operator's snapshot covers only their own fleet.
/** @param {string} id @returns {boolean} */
function ownMachine(id) {
  return !!state.snapshot?.nodes.some((n) => n.id === id);
}
/** @param {UpdateResult} result @returns {string} */
function updateAlerts(result) {
  const d = result.deployment, failure = result.releaseFailure;
  const gateway = result.gatewayUpdate, phase = gateway?.state || d?.gatewayState;
  /** @type {string[]} */
  const messages = [];
  if (result.publicationBlocker) {
    if (d?.inFlight?.length) {
      messages.push("<strong>New releases are blocked.</strong> The gateway is waiting for restart confirmation.");
      for (const id of d.inFlight) {
        const name = updateName(result, id), deadline = result.offlineCommitDeadlines?.[id];
        const detail = deadline
          ? `Offline. If it stays offline, other machines can update after ${date(deadline)}.`
          : `${updateStateText(result.nodeProgress?.[id] || result.nodes[id]?.state || "awaiting-status")}.`;
        messages.push(`<strong>${esc(name || id)}</strong> ${name ? `<span class="mono">(${esc(id.slice(0, 12))})</span> ` : ""}${esc(detail)}${ownMachine(id) ? ` <button class="inline-link" data-action="details" data-id="${esc(id)}">View machine</button>` : ""}`);
      }
    } else {
      messages.push(`<strong>New releases are blocked.</strong> ${esc(result.publicationBlocker)}`);
    }
  }
  if (failure) messages.push(`<strong>Release check failed at ${esc(date(failure.at))}.</strong> ${esc(failure.error)}`);
  if (d?.error) messages.push(`<strong>Rollout ${d.phase === "error" ? "error" : "blocked"}.</strong> ${esc(d.error)}`);
  if (phase === "waiting-recovery") messages.push("Gateway restart blocked. An interrupted update may leave a machine unable to connect to the new gateway protocol. Reconnect the machines marked for recovery first.");
  if (phase === "waiting-proxy") messages.push("Gateway restart pending while a proxy and its connected machines finish maintenance.");
  if (phase === "waiting-compatibility") messages.push("Gateway restart blocked. A connected machine must update first to support the new gateway protocol.");
  if (phase === "waiting-downloads") messages.push("Gateway restart pending while machines download the update.");
  if (phase === "waiting-relays") messages.push(`Gateway restart pending while traffic drains. Relay connections: ${esc(gateway?.relayCarriers ?? "not reported")}. Active requests: ${esc(gateway?.activeRequests ?? "not reported")}.`);
  const failed = !!failure || !!d?.error;
  return messages.length ? `<div class="notice update-alert${failed ? " failed" : ""}" role="status">${messages.map(m => `<p>${m}</p>`).join("")}</div>` : "";
}

/** @type {Record<string, string>} */
const gatewayStates = {
  applied: "Updated", complete: "Updated", staging: "Staging", draining: "Draining", switching: "Restarting", error: "Failed",
  "waiting-nodes": "Waiting for machines", "waiting-proxy": "Waiting for a proxy", "waiting-recovery": "Waiting for recovery",
  "waiting-compatibility": "Waiting for a machine to update", "waiting-downloads": "Waiting for downloads", "waiting-relays": "Waiting for relay traffic",
};
// Rows that hold up a rollout come first, finished ones last.
const updateGroups = ["Blocking releases", "Failed", "Recovery pending", "In progress", "Deferred", "Skipped", "Updated"];

/** @param {UpdateResult} result @returns {string} */
export function renderUpdates(result) {
  const d = result.deployment,
    recovery = d?.recoveryPending || {},
    deferred = d?.deferred || [],
    progressOf = /** @param {string} id */ (id) => result.nodeProgress?.[id] || result.nodes[id]?.state || "",
    // Skipped machines may never have reported a status, and none of them will
    // update on reconnecting.
    skipped = Object.keys(result.nodeProgress || {}).filter((id) => progressOf(id) === "unsupported-platform"),
    ids = [...new Set([...Object.keys(result.nodes), ...deferred, ...Object.keys(recovery), ...skipped])];
  /** @param {string} id @returns {[string, string]} The group, then the state in words. */
  const place = (id) => {
    const progress = progressOf(id),
      text = updateStateText(progress || "awaiting-status");
    if (skipped.includes(id)) return ["Skipped", "Unsupported platform. The selected bundle has no build for this machine, so it keeps its current version."];
    if (recovery[id]) return ["Recovery pending", `Recovery pending for ${recovery[id].target.version}. This machine does not block publication.`];
    if (result.publicationBlocker && d?.inFlight?.includes(id)) return ["Blocking releases", text];
    if (deferred.includes(id)) return ["Deferred", "Offline. Updates when it reconnects."];
    if (progress === "error") return ["Failed", text];
    return [["applied", "complete"].includes(progress) ? "Updated" : "In progress", text];
  };
  /** @type {Map<string, string[]>} */
  const groups = new Map(updateGroups.map((name) => [name, []]));
  for (const id of ids) {
    const s = result.nodes[id] || {},
      name = updateName(result, id),
      [group, detail] = place(id);
    // The operator's fleet snapshot omits other fleets. Use the same global
    // observation as progress, even when the machine has no visible name.
    const admission = group === "Deferred" ? "unknown" : result.nodeAdmission?.[id];
    const label = admission === "paused" ? "Paused" : admission === "open" ? "Open" : "Unknown";
    const title = name ? `<strong>${esc(name)}</strong><small class="mono muted id-line">${esc(id.slice(0, 16))}</small>` : `<span class="mono">${esc(id)}</span>`;
    groups.get(group)?.push(`<tr data-node="${esc(id)}"><td>${ownMachine(id) ? `<button class="row-link" data-action="details" data-id="${esc(id)}">${title}</button>` : title}</td><td data-label="Version">${esc(s.software?.version || "Not reported")}</td><td data-label="State">${esc(detail)}${s.error ? `<small class="error-text cell-detail">${esc(s.error)}</small>` : ""}</td><td data-label="Admission"${label === "Unknown" ? ' class="muted"' : ""}>${label}</td></tr>`);
  }
  const count = /** @param {string} name */ (name) => groups.get(name)?.length || 0,
    updated = count("Updated"),
    stuck = count("Failed") + count("Recovery pending"),
    active = count("Blocking releases") + count("In progress"),
    waiting = count("Deferred"),
    total = updated + stuck + active + waiting;
  /** @param {number} value @param {string} kind @returns {string} */
  const bar = (value, kind) => value ? `<svg width="${percent(value, total)}%" class="${kind}"></svg>` : "";
  /** @param {number} value @param {string} label @returns {string} */
  const legend = (value, label) => value ? `<span><strong>${value}</strong> ${label}</span>` : "";
  const gateway = result.gatewayUpdate?.state || d?.gatewayState || "staging",
    version = esc(d?.manifest?.version);
  const body = d
    ? `<div class="rollout">
        <div class="rollout-heading"><h2>${d.phase === "complete" ? `${version} is rolled out` : d.error ? `Rollout of ${version} stopped` : `Rolling out ${version}`}</h2><span class="muted">${esc(d.source)} · Last change ${when(d.updatedAt)}</span></div>
        ${total ? `<div class="availability-bar" aria-hidden="true">${bar(updated, "online")}${bar(active, "active")}${bar(stuck, "failed")}${bar(waiting, "offline")}</div>` : ""}
        <div class="rollout-legend">${legend(updated, "updated")}${legend(active, "in progress")}${legend(stuck, "need a look")}${legend(waiting, "deferred until they reconnect")}${legend(count("Skipped"), "skipped, no build in this bundle")}<span>Gateway <strong>${esc((gatewayStates[gateway] || gateway).toLowerCase())}</strong></span></div>
      </div>
      <details class="disclosure" id="deployment-details"><summary>Deployment details</summary><dl class="metadata"><dt>Deployment ID</dt><dd class="mono">${esc(d.id)}</dd><dt>Phase</dt><dd>${esc(d.phase)}</dd><dt>Last change</dt><dd>${esc(date(d.updatedAt))}</dd><dt>How it rolls out</dt><dd>Idle machines update on their own, up to two contexts at a time. Busy ones wait. The gateway waits separately for relay traffic to drain.</dd><dt>Development builds</dt><dd>Publish a bundle with <code>control update push DIR</code>. Browser access does not bypass binary verification or maintenance admission.</dd></dl></details>`
    : empty(
        "No selected deployment",
        "Publish a bundle through the CLI or check for a stable release.",
      );
  const rows = [...groups].filter(([, list]) => list.length).map(([name, list]) =>
    `<tbody><tr class="group-row"><th scope="colgroup" colspan="4">${name} <span>${list.length}</span></th></tr>${list.join("")}</tbody>`);
  return (
    updateAlerts(result) +
    `<section class="panel">${body}</section>` +
    (rows.length
      ? `<section class="panel"><div class="table-wrap" role="region" aria-label="Machines" tabindex="0"><table class="updates-table"><thead><tr><th scope="col">Machine</th><th scope="col">Version</th><th scope="col">State</th><th scope="col">Admission</th></tr></thead>${rows.join("")}</table></div></section>`
      : "")
  );
}

/** @returns {string} */
export function renderAccount() {
  if (!state.session) return "";
  return `${renderAvatarSettings()}
    <section class="panel content-card"><h2>Appearance</h2><p>Saved for this account in this browser.</p>
      ${appearanceChoices()}<h3>Background</h3>${backgroundChoices()}
    </section>
    <section class="panel content-card"><h2>Browser password</h2><p>Signed in as ${esc(state.session.username)}. Changing your password signs out every browser session for this login. CLI keys stay unchanged.</p><form id="account-form"><label>Current password<input name="currentPassword" type="password" autocomplete="current-password" required maxlength="1024"></label><label>New password<input name="password" type="password" autocomplete="new-password" required minlength="12" maxlength="1024"></label><label>Confirm new password<input name="confirm" type="password" autocomplete="new-password" required minlength="12" maxlength="1024"></label><p class="field-help">Use at least 12 characters. Spaces and password managers are supported.</p><p class="form-error" role="alert"></p><button class="primary" type="submit">Change password</button></form></section>`;
}

/** @satisfies {ConsoleActions} */
export const accountActions = {
  "create-key"() {
    formDialog(
      "Create fleet key",
      `<label>Name<input name="name" required maxlength="128"></label><fieldset class="choice-list"><legend>Permissions</legend>
      <label class="choice"><input type="checkbox" name="enroll" checked><span>${permissionLabel.enroll}</span></label>
      <label class="choice"><input type="checkbox" name="run" checked><span>${permissionLabel.run}</span></label>
      <label class="choice"><input type="checkbox" name="fleetManager"><span>${permissionLabel["manage-fleet"]}</span></label></fieldset>
      <p class="field-help">The secret is shown once.</p>`,
      async (fields, current) => {
        /** @type {KeyRequest} */
        const request = { name: fields.name, permissions: ["discover"] };
        if (fields.enroll === "on") request.permissions.push("enroll");
        if (fields.run === "on") request.permissions.push("run");
        if (fields.fleetManager === "on") request.permissions.push("manage-fleet");
        const issued = await api("fleet/keys/issue", "POST", request);
        if (!current()) return false;
        showSecret(
          "Save your new key",
          issued.token,
          "Store this credential securely. It cannot be retrieved after closing this dialog.",
        );
        return false;
      },
      "Create key",
      false, "", true,
    );
  },
  "rename-key"({ id, name }) {
    formDialog(
      "Rename key",
      `<p>The name only labels this key. Its secret and access are unchanged.</p><label>Name<input name="name" value="${esc(name)}" required maxlength="128"></label>`,
      async (fields, current) => {
        await api(`fleet/keys/${encodeURIComponent(id)}`, "PATCH", {
          name: fields.name,
        });
        if (current()) toast("Key renamed");
      },
      "Rename key",
    );
  },
  "revoke-key"({ id, name, button }) {
    confirmAction(
      "Revoke " + name + "?",
      "New authentication with this key will fail and its gateway sessions will disconnect. Existing direct sessions and accepted work are not cancelled." +
        (button.dataset.role === "user" ? " Your browser login stays active. You can issue a replacement account key here." : ""),
      () => api(`fleet/keys/${encodeURIComponent(id)}`, "DELETE"),
      "Revoke key",
    );
  },
  "remove-key"({ id, name }) {
    confirmAction(
      "Remove " + name + "?",
      `Permanently remove revoked key ${id}? It cannot be reactivated after removal. Its audit history will remain.`,
      () => api(`fleet/keys/${encodeURIComponent(id)}/record`, "DELETE"),
      "Remove key",
    );
  },
  "reactivate-key"({ id, name }) {
    confirmAction(
      "Reactivate " + name + "?",
      `Every copy of the original secret for key ${id} will work again, with its current permissions and any still-valid allowances. If the secret was compromised, issue a new key instead.`,
      () => api(`fleet/keys/${encodeURIComponent(id)}/reactivate`, "POST"),
      "Reactivate key",
    );
  },
  "replace-account-key"() {
    formDialog(
      "Issue fleet account key",
      "<p>This key can administer your fleet. It gets a new ID and does not inherit the revoked key's Access lock allowances.</p>",
      async (_fields, current) => {
        const issued = await api("fleet/account-key", "POST");
        if (current()) showSecret("Save your fleet account key", issued.token, "Update clients that used your old key. This secret is shown only once.");
        return false;
      }, "Issue account key", false, "", true,
    );
  },
  "create-user"() {
    formDialog(
      "Create private fleet",
      '<p>Provision an account with its own isolated fleet. Its CLI account key is shown once. Set a separate browser password from the accounts table.</p><label>Account name<input name="name" required maxlength="63" pattern="[a-zA-Z0-9]([a-zA-Z0-9._]|-){0,62}"></label>',
      async (fields, current) => {
        const issued = await api("admin/users", "POST", {
          name: fields.name,
        });
        if (!current()) return false;
        showSecret(
          "Save " + fields.name + "'s account key",
          issued.token,
          "Give this account key only to its owner for CLI login. It is not a browser password.",
        );
        return false;
      },
      "Create account",
      false, "", true,
    );
  },
  "make-admin"({ id, name }) {
    confirmAction(
      "Make " + name + " an administrator?",
      "They can manage every account, set browser passwords, start updates, change the lock for every fleet and read all activity. This applies when they are signed in to this console. Their CLI keys still reach only their own fleet.",
      () => api(`admin/users/${encodeURIComponent(id)}`, "PATCH", { admin: true }),
      "Make administrator",
    );
  },
  "remove-admin"({ id, name }) {
    confirmAction(
      "Remove " + name + " as administrator?",
      "They keep their account and their own fleet. Open browser sessions lose administration immediately.",
      () => api(`admin/users/${encodeURIComponent(id)}`, "PATCH", { admin: false }),
      "Remove administrator",
    );
  },
  "disable-user"({ id, name }) {
    confirmAction(
      "Disable " + name,
      "Disable this account, invalidate browser access, and disconnect its gateway sessions. Accepted work and established direct sessions may continue.",
      () => api(`admin/users/${encodeURIComponent(id)}`, "DELETE"),
      "Disable account",
    );
  },
  "reset-password"({ name }) {
    formDialog(
      "Browser password for " + name,
      '<p>Setting a password revokes all existing browser sessions for this account. The CLI key stays unchanged.</p><label>New password<input name="password" type="password" autocomplete="new-password" required minlength="12" maxlength="1024"></label><label>Confirm password<input name="confirm" type="password" autocomplete="new-password" required minlength="12" maxlength="1024"></label>',
      async (fields, current) => {
        if (fields.password !== fields.confirm)
          throw new Error("Passwords do not match.");
        await api("console/password", "PUT", {
          username: name,
          password: fields.password,
        });
        if (current()) toast("Browser password saved");
      },
      "Set password",
    );
  },
  "check-release"() {
    confirmAction(
      "Check for a stable release",
      "A newer verified release can start a gateway-wide managed rollout across every fleet. Nodes wait for idle reservations before restarting.",
      () => api("admin/updates/check", "POST"),
      "Check and apply release",
    );
  },
};
