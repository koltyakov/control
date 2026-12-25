// @ts-check
/** @import { KeyPermission, FleetKey, FleetUser, UpdateResult, KeyRequest } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { api } from "./api.js";
import { state } from "./state.js";
import { esc, icon, date, badge, empty, panel, table, toast } from "./ui.js";
import { formDialog, showSecret, confirmAction, accessKeyName } from "./dialogs.js";

/** @param {FleetKey[]} keys @returns {string} */
export function renderKeys(keys) {
  const hasAccountKey = keys.some((k) => k.role === "user" && !k.revoked);
  const needsAccountKey = state.session?.role === "user" && !hasAccountKey;
  return panel(
    "Fleet keys",
    keys.length
      ? table(
          ["Name", "Permissions", "Status", "Created", "Last used", "Key ID", ""],
          keys.map((k) => {
            const name = esc(accessKeyName(k));
            const permissions = k.permissions.filter((p) => p !== "discover").map((p) => permissionLabel[p] || p).join(", ");
            const actions = k.gatewayConfigured ? "" : `<button type="button" class="icon-button row-menu-button" data-action="key-menu" data-id="${esc(k.id)}" aria-label="Actions for ${name}" aria-haspopup="menu" aria-controls="machine-menu" aria-expanded="false">${icon("more")}</button>`;
            return `<tr><td><strong>${name}</strong>${k.gatewayConfigured ? '<small class="muted cell-detail">Gateway configuration</small>' : ""}</td><td data-label="Permissions">${esc(permissions || "No additional permissions")}</td><td data-label="Status">${badge(k.revoked ? "Revoked" : "Active")}</td><td class="muted" data-label="Created">${esc(date(k.createdAt))}</td><td class="muted" data-label="Last used">${k.lastUsed ? esc(date(k.lastUsed)) : "No record"}</td><td class="mono muted" data-label="Key ID">${esc(k.id)}</td><td class="action-column">${actions}</td></tr>`;
          }),
          "keys-table",
        )
      : empty("No fleet keys", "Installed machines normally use invitation-bound keys."),
    `<div class="row-actions">${needsAccountKey ? '<button class="secondary compact" data-action="replace-account-key">Issue account key</button>' : ""}<button class="secondary compact" data-action="create-key">${icon("plus")}Create key</button></div>`,
  );
}
/** @type {Record<Exclude<KeyPermission, 'discover'>, string>} */
const permissionLabel = {
  enroll: "Enroll machines", run: "Run work",
  "manage-fleet": "Manage fleet", "manage-gateway": "Manage gateway",
};

/** @param {FleetUser[]} items @returns {string} */
export function renderUsers(items) {
  return panel(
    "Private fleet accounts",
    table(
      ["Account", "Status", "Created", ""],
      items.map(
        (u) =>
          `<tr><td><strong>${esc(u.name)}</strong></td><td>${badge(u.disabled ? "Disabled" : "Enabled")}</td><td class="muted">${esc(date(u.createdAt))}</td><td class="action-column">${!u.disabled && u.id !== "legacy" ? `<div class="row-actions"><button class="secondary compact" data-action="reset-password" data-name="${esc(u.name)}">Set browser password</button><button class="secondary compact" data-action="disable-user" data-id="${esc(u.id)}" data-name="${esc(u.name)}">Disable</button></div>` : u.id === "legacy" ? '<span class="muted">Operator fleet</span>' : ""}</td></tr>`,
      ),
    ),
    `<button class="secondary compact" data-action="create-user">${icon("plus")}Create account</button>`,
  );
}
/** @param {UpdateResult} result @param {string} id @returns {string} */
function updateName(result, id) {
  return result.nodeNames?.[id] || state.snapshot?.nodes.find((n) => n.id === id)?.name || "";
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
          : `Last reported state: ${result.nodeProgress?.[id] || result.nodes[id]?.state || "awaiting status"}.`;
        messages.push(`<strong>${esc(name || id)}</strong> ${name ? `<span class="mono">(${esc(id.slice(0, 12))})</span> ` : ""}${esc(detail)}`);
      }
    } else {
      messages.push(`<strong>New releases are blocked.</strong> ${esc(result.publicationBlocker)}`);
    }
  }
  if (failure) messages.push(`<strong>Release check failed at ${esc(date(failure.at))}.</strong> ${esc(failure.error)}`);
  if (d?.error) messages.push(`<strong>Rollout ${d.phase === "blocked" ? "blocked" : "error"}.</strong> ${esc(d.error)}`);
  if (phase === "waiting-recovery") messages.push("Gateway restart blocked. An interrupted update may leave a machine unable to connect to the new gateway protocol. Reconnect the machines marked for recovery first.");
  if (phase === "waiting-proxy") messages.push("Gateway restart pending while a proxy and its connected machines finish maintenance.");
  if (phase === "waiting-compatibility") messages.push("Gateway restart blocked. A connected machine must update first to support the new gateway protocol.");
  if (phase === "waiting-downloads") messages.push("Gateway restart pending while machines download the update.");
  if (phase === "waiting-relays") messages.push(`Gateway restart pending while traffic drains. Relay connections: ${esc(gateway?.relayCarriers ?? 0)}. Active requests: ${esc(gateway?.activeRequests ?? 0)}.`);
  return messages.length ? `<div class="notice update-alert" role="status">${messages.map(m => `<p>${m}</p>`).join("")}</div>` : "";
}

/** @type {Record<string, string>} */
const progressLabel = {
  "unsupported-platform": "Unsupported platform. The selected bundle has no build for this machine, so it keeps its current version.",
};

/** @param {UpdateResult} result @returns {string} */
export function renderUpdates(result) {
  const d = result.deployment;
  const body = d
    ? `<dl class="metadata padded"><dt>Selected version</dt><dd>${esc(d.manifest?.version)}</dd><dt>Phase</dt><dd>${badge(d.phase === "complete" ? "Complete" : d.phase === "failed" ? "Failed" : d.phase)}</dd><dt>Gateway</dt><dd>${esc(result.gatewayUpdate?.state || d.gatewayState || "Staging")}</dd><dt>Source</dt><dd>${esc(d.source)}</dd><dt>Updated</dt><dd>${esc(date(d.updatedAt))}</dd><dt>Deployment ID</dt><dd class="mono">${esc(d.id)}</dd></dl>`
    : empty(
        "No selected deployment",
        "Publish a bundle through the CLI or check for a stable release.",
      );
  const deferred = new Set(d?.deferred || []);
  const recovery = d?.recoveryPending || {};
  const acknowledgments = { ...result.nodes };
  for (const id of deferred) acknowledgments[id] ||= {};
  for (const id of Object.keys(recovery)) {
    acknowledgments[id] ||= {};
    deferred.delete(id);
  }
  const unsupported = Object.entries(result.nodeProgress || {}).filter(([, progress]) => progress === "unsupported-platform");
  // Skipped machines may never have reported a status, and none of them will
  // update on reconnecting.
  for (const [id] of unsupported) {
    acknowledgments[id] ||= {};
    deferred.delete(id);
  }
  const rows = Object.entries(acknowledgments).map(([id, s]) => {
    const name = updateName(result, id);
    const progress = result.nodeProgress?.[id] || s.state;
    const pending = recovery[id];
    const detail = pending ? `Recovery pending for ${pending.target.version}. This machine does not block publication.`
      : deferred.has(id) ? "Deferred, awaiting confirmation" : progressLabel[progress || ""] || progress || "Awaiting status";
    // The operator's fleet snapshot omits other fleets. Use the same global
    // observation as progress, even when the machine has no visible name.
    const admission = deferred.has(id) ? "unknown" : result.nodeAdmission?.[id];
    const label = admission === "paused" ? "Paused" : admission === "open" ? "Open" : "Unknown";
    return `<tr><td>${name ? `<strong>${esc(name)}</strong><small class="mono muted id-line">${esc(id.slice(0, 16))}</small>` : `<span class="mono">${esc(id)}</span>`}</td><td>${esc(s.software?.version)}</td><td>${esc(detail)}</td><td>${label}</td><td${s.error ? "" : ' class="muted"'}>${esc(s.error || "None")}</td></tr>`;
  });
  return (
    updateAlerts(result) +
    panel(
      "Managed software",
      body,
      '<button class="secondary compact" data-action="check-release">Check for release</button>',
    ) +
    `<p class="notice">Idle nodes update independently, up to two contexts at a time. Busy nodes remain pending. The gateway separately waits for relay traffic to drain. ${deferred.size ? `${deferred.size} offline participant(s) deferred; they will update when they reconnect. ` : ""}${unsupported.length ? `${unsupported.length} machine(s) have no build in this bundle and are skipped. ` : ""}Publish development bundles with <code>control update push DIR</code>. Browser access does not bypass binary verification or maintenance admission.</p>` +
    (rows.length
      ? panel(
          "Node acknowledgments",
          table(["Machine", "Version", "State", "Admission", "Error"], rows),
        )
      : "")
  );
}

/** @returns {string} */
export function renderAccount() {
  if (!state.session) return "";
  return `<section class="panel content-card"><h2>Browser password</h2><p>Signed in as ${esc(state.session.username)}. Changing your password signs out every browser session for this login. CLI keys stay unchanged.</p><form id="account-form"><label>Current password<input name="currentPassword" type="password" autocomplete="current-password" required maxlength="1024"></label><label>New password<input name="password" type="password" autocomplete="new-password" required minlength="12" maxlength="1024"></label><label>Confirm new password<input name="confirm" type="password" autocomplete="new-password" required minlength="12" maxlength="1024"></label><p class="field-help">Use at least 12 characters. Spaces and password managers are supported.</p><p class="form-error" role="alert"></p><button class="primary" type="submit">Change password</button></form></section>`;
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
