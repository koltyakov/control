// @ts-check
/** @import { Machine, Invitation, InstallationLink, StartupResult, InstallationRequest } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { api } from "./api.js";
import { state } from "./state.js";
import { $, find, errorMessage, esc, icon, date, when, timeLeft, osName, plural, badge, empty, table, enhanceSelects, toast } from "./ui.js";
import { formDialog, showSecret, confirmAction, canChangeStartup } from "./dialogs.js";
import { proxyWorkers, readyEndpoints, proxyFields, proxyWorkerName } from "./proxy.js";

// Clear history without deleting credentials or incomplete Hybrid retirement state.
/** @param {Invitation[]} items @returns {Invitation[]} */
function clearable(items) {
  return items.filter(
    (i) =>
      i.revoked || i.redeemedId || Date.now() > new Date(i.expiresAt).getTime(),
  );
}
// A redeemed invitation is managed through its machine, not revoked here.
/** @param {Invitation} i @param {string} status @returns {string} */
function inviteAction(i, status) {
  if (status === "Redeemed")
    return state.snapshot?.nodes.some((n) => n.id === i.redeemedId)
      ? `<button class="secondary compact" data-action="details" data-id="${esc(i.redeemedId)}">View machine</button>`
      : "";
  return status === "Pending"
    ? `<button class="secondary compact" data-action="revoke-invite" data-id="${esc(i.id)}">Revoke</button>`
    : "";
}
// Pairing comes from invitation metadata, never from a machine-name suffix.
/** @param {Invitation[]} items @returns {Invitation[]} */
export function groupInvitations(items) {
  /** @type {Map<string, Invitation[]>} */
  const groups = new Map();
  for (const item of items) {
    const key = item.hybridId ? `hybrid:${item.hybridId}` : `single:${item.id}`;
    const contexts = groups.get(key);
    if (contexts) contexts.push(item);
    else groups.set(key, [item]);
  }
  /** @type {Invitation[]} */
  const rows = [];
  for (const contexts of groups.values()) {
    const primary = contexts.find((i) => i.hybridRole === "user") || contexts[0];
    if (!primary) continue;
    rows.push(primary.hybridId ? {
      ...primary,
      serviceMode: "hybrid",
      revoked: contexts.some((i) => i.revoked),
      redeemedId: primary.extendSystem || (contexts.length === 2 && contexts.every((i) => i.redeemedId))
        ? primary.redeemedId : undefined,
    } : primary);
  }
  return rows;
}
/** @param {Invitation[]} items @returns {string} */
export function renderInvitations(items) {
  /** @type {Record<string, string>} */
  const startup = { user: "User", system: "System", hybrid: "Hybrid", "": "" };
  const groups = groupInvitations(items);
  const rows = groups.map((item) => {
    const i = {...item, serviceMode: item.serviceMode || ""};
    const status = i.revoked
      ? "Revoked"
      : i.redeemedId
        ? "Redeemed"
        : Date.now() > new Date(i.expiresAt).getTime()
          ? "Expired"
          : "Pending";
    return `<tr><td><strong>${esc(i.name || "Target hostname")}</strong>${i.autoName ? '<small class="muted"> · Automatic name</small>' : ""}${i.gatewayProxy ? `<small class="muted"> · Via ${esc(proxyWorkerName(i.gatewayProxy))} at ${esc(i.gatewayProxy.url)}</small>` : ""}</td><td>${badge(status)}</td><td>${status === "Pending" ? when(i.expiresAt, timeLeft(i.expiresAt)) : status === "Expired" ? when(i.expiresAt) : '<span class="muted">—</span>'}</td><td>${esc(osName(i.asset?.os))}</td><td>${esc(startup[i.serviceMode] || i.serviceMode || "Platform default")}</td><td class="action-column">${inviteAction(i, status)}</td></tr>`;
  });
  return `<section class="panel">${
    rows.length
      ? table(["Machine", "Status", "Expires", "Platform", "Startup", ""], rows)
      : empty(
          "No invitations yet",
          "Create a one-time command to install a worker.",
        )
  }</section>`;
}
/** @param {Invitation[]} items @returns {string} */
export function invitationPageActions(items) {
  return clearable(groupInvitations(items)).length ? '<button class="secondary" data-action="clear-invites">Clear history</button>' : "";
}

/** @param {string} value @param {boolean} windows @returns {string} */
function commandQuote(value, windows) {
  return "'" + value.replaceAll("'", windows ? "''" : "'\\''") + "'";
}
/** @param {Machine} node @returns {void} */
function changeStartup(node) {
  state.invitation = null;
  state.startupChange = null;
  if (node.runAs === "system") {
    formDialog(
      "Extend " + node.name + " to Hybrid",
      `<p>Keep ${esc(node.name)} as the System worker and add a separate User worker. Run the installer while the machine is idle; it refuses to stop System while work or a lease is active. It restarts System in instruction-only mode on port 7332. ${esc(node.name)} keeps its name, including when the User worker is renamed later.</p><p class="field-help">The User worker needs a fresh profile. If this login already has a Control User profile, unregister any User worker still installed for the login, then export CONTROL_CONFIG with an unused absolute path before running the command. Once paired, revoking this invitation also revokes ${esc(node.name)}'s original credential.</p><label>New User routing name<input name="name" required maxlength="63" pattern="[a-zA-Z0-9]([a-zA-Z0-9._]|-){0,62}" value="${esc(node.name.slice(0, 58) + "-user")}"></label>`,
      async (fields, currentDialog) => {
        const current = state.snapshot?.nodes.find((n) => n.id === node.id);
        if (!current || current.runAs !== "system" || !canChangeStartup(current) || current.name !== node.name)
          throw new Error("The machine changed. Close this dialog and inspect its current state.");
        const link = await api("fleet/installations", "POST", {
          name: fields.name.trim(), os: node.os, serviceMode: "hybrid", extendSystem: node.id,
          ttlSeconds: 900, gateway: location.origin, force: false,
          proxyWorker: node.gatewayProxy?.worker, proxyUrl: node.gatewayProxy?.worker ? node.gatewayProxy.url : undefined,
        });
        if (!currentDialog()) return false;
        if (link.extendSystem !== node.id) throw new Error("System extension was not confirmed. Inspect Invitations before retrying.");
        showInstallationCommand(link, link.command, `Run from the intended user's login session on ${node.name}, with sudo available. Use CONTROL_SYSTEM_CONFIG for a nondefault System profile. If this login already has a Control User profile, export CONTROL_CONFIG with an unused absolute path first. The original System identity, credential, workspace and settings are retained. Once paired, revoking this invitation also revokes the original System credential. Treat this command as a temporary credential.`);
        return false;
      }, "Create Hybrid invitation",
    );
    return;
  }
  const windows = node.os === "windows";
  /** @type {Map<string, StartupResult>} */
  const attempts = new Map();
  formDialog(
    "Change startup context for " + node.name,
    `<p>Request a startup change on ${esc(node.name)} while it is idle. If the node lacks permission or needs a local installer, the console shows a command to run on that machine. No UAC or sudo prompt is opened remotely.</p><label>Startup context<select name="serviceMode"><option value="system">System context</option><option value="hybrid">Hybrid</option></select></label><div id="startup-guidance" class="notice"></div><label id="system-name-field"${windows ? " hidden" : ""}>New System routing name<input name="systemName" value="${esc(node.name.slice(0, 56) + "-system")}" maxlength="63" pattern="[a-zA-Z0-9]([a-zA-Z0-9._]|-){0,62}"></label><label>Existing node configuration, optional<input name="config" placeholder="Absolute path on the target machine" autocomplete="off"></label><p class="field-help">The remote attempt always uses the running node's profile. This path applies only to the local fallback command. Leave blank for the installing user's default profile. System startup has no interactive desktop access.</p>`,
    async (fields, currentDialog) => {
      const current = state.snapshot?.nodes.find((n) => n.id === node.id);
      if (
        !current ||
        !canChangeStartup(current) ||
        current.runAs !== node.runAs ||
        current.name !== node.name ||
        current.os !== node.os
      )
        throw new Error("The machine changed. Close this dialog and inspect its current state.");
      const mode = fields.serviceMode,
        config = fields.config.trim(),
        cli = "control" + (config ? " --config " + commandQuote(config, windows) : "");
      const name = mode === "hybrid" ? node.name : windows ? node.name : fields.systemName.trim();
      if (mode === "hybrid" && name.length > 56)
        throw new Error("Hybrid names allow at most 56 characters. Rename this machine first.");
      if (mode === "system" && !windows && (!name || state.snapshot?.nodes.some((n) => n.name === name)))
        throw new Error("Choose an unused System routing name. Unix System installation cannot reuse the User identity.");
      if (mode === "hybrid" && state.snapshot?.nodes.some((n) => n.name === name + "-system"))
        throw new Error("The System companion name is already registered. Manage that context separately.");
      if (!attempts.has(mode)) {
        try {
          attempts.set(mode, await api(`fleet/nodes/${encodeURIComponent(node.id)}/startup`, "POST", { mode }));
        } catch (error) {
          if (error instanceof Error && "status" in error && (error.status === 401 || error.status === 403)) throw error;
          attempts.set(mode, { status: "unknown", reason: errorMessage(error) });
        }
      }
      if (!currentDialog()) return false;
      const attempt = attempts.get(mode);
      if (!attempt) throw new Error("Startup request has no recorded outcome.");
      const outcome = attempt.status === "accepted"
        ? "The machine accepted the change. Wait for System context to reconnect. The displayed command is for local recovery only; do not run it while the change is in progress. "
        : (attempt.reason || "The node could not apply the change remotely.") + " No automatic retry was made. ";
      if (mode === "system" && windows) {
        showSecret(
          attempt.status === "accepted" ? "Changing startup on " + node.name : "Run on " + node.name,
          cli + " service start --mode auto",
          outcome + "For local recovery, run in Administrator PowerShell under the same installing user, not through the node's exec provider. This switches to boot-time LocalService startup and retains the identity, profile, workspace, and task history. Use a current installed Control CLI.",
        );
        state.startupChange = { id: node.id, startedAt: Date.now() };
        const note = document.createElement("p");
        note.id = "startup-progress";
        note.className = "progress-note";
        note.setAttribute("role", "status");
        note.textContent = "Waiting for the machine to report System context…";
        $("#dialog-body").append(note);
        return false;
      }
      const link = await api("fleet/installations", "POST", {
        name,
        os: node.os,
        serviceMode: mode,
        ttlSeconds: 900,
        gateway: location.origin,
        force: fields.force === "on",
      });
      if (!currentDialog()) return false;
      if (link.serviceMode !== mode)
        throw new Error("The gateway did not confirm the requested startup context. Inspect Invitations before creating another command.");
      let command = link.command;
      if (mode === "system") command = cli + " service uninstall --mode user &&\n" + command;
      else if (config) {
        command = windows
          ? `& { $previousConfig = $env:CONTROL_CONFIG; try { $env:CONTROL_CONFIG = ${commandQuote(config, true)}; ${command} } finally { $env:CONTROL_CONFIG = $previousConfig } }`
          : "CONTROL_CONFIG=" + commandQuote(config, false) + " bash -c " + commandQuote(command, false);
      }
      showInstallationCommand(
        link,
        command,
        outcome + (mode === "hybrid"
          ? `Run on ${node.name} ${windows ? "in Administrator PowerShell under the installing user's account" : "from the installing user's shell with sudo available, not sudo bash"}. This re-enrolls the existing User profile and adds ${name}-system as a separate protected companion. Explicitly target the companion for System work. Treat this command as a temporary credential.`
          : `Run on ${node.name} from the installing user's shell with sudo available. This first stops and removes User startup, then installs a new root-owned profile as ${name}. Identity, credentials, files, and task history are not migrated. The old registration and files remain; unregister the old machine separately only after verifying System startup. Treat this command as a temporary credential.`),
      );
      return false;
    },
    "Apply startup context",
    false, "", true,
  );
  const sync = () => {
    const hybrid = $('#modal-form select[name="serviceMode"]').value === "hybrid";
    $("#system-name-field").hidden = windows || hybrid;
    $('#modal-form input[name="systemName"]').required = !windows && !hybrid;
    $('#modal-form input[name="systemName"]').disabled = windows || hybrid;
    $("#startup-guidance").textContent = hybrid
      ? `Keep ${node.name} for User work and add ${node.name}-system for explicit System work. Both have independent state and startup. The gateway needs published installers. No automatic elevation or fallback occurs.`
      : windows
        ? "Try switching the running profile to boot-time LocalService startup. This requires the node itself to already have administrator rights. Otherwise, run the fallback in Administrator PowerShell. No invitation is needed."
        : "Unix System startup requires a separate root-owned profile and an unused routing name. The command removes User startup but keeps its files and registration. Use Hybrid instead to keep both contexts available.";
  };
  $('#modal-form select[name="serviceMode"]').addEventListener("change", sync);
  sync();
}
/** @param {InstallationLink} link @param {string} [command] @param {string} [description] @returns {void} */
function showInstallationCommand(
  link,
  command = link.command,
  description = "Run this command on the intended machine. Treat it as a temporary credential. It is shown only here and cannot be retrieved later.",
) {
  state.invitation = link;
  if (link.gatewayProxy)
    description += ` The target reaches the gateway through ${proxyWorkerName(link.gatewayProxy)} at ${link.gatewayProxy.url}, and must be able to reach that address.`;
  if (link.proxyActivation === "pending")
    description += " The managed proxy listener is not confirmed active yet; check the worker's Gateway proxy state before running the command.";
  showSecret("Install on the target machine", command, description);
  const note = document.createElement("p");
  note.id = "enrollment-progress";
  note.className = "progress-note";
  note.setAttribute("role", "status");
  note.textContent = "Waiting for installation · Expires " + date(link.expiresAt);
  $("#dialog-body").append(note);
}

/** @returns {void} */
export function addMachine() {
  state.invitation = null;
  const workers = proxyWorkers(),
    ready = workers.filter((n) => readyEndpoints(n).length);
  formDialog(
    "Add a machine",
    `<p>Create a one-time installation command for the target machine.</p><label>Machine name<input name="name" placeholder="Use target hostname" maxlength="63" pattern="[a-zA-Z0-9]([a-zA-Z0-9._]|-){0,62}"></label><p class="field-help">Leave blank to use the target's hostname. Existing names create a replacement enrollment.</p><div class="form-grid"><label>Platform<select name="os"><option value="linux">Linux</option><option value="darwin">macOS</option><option value="windows">Windows</option></select></label><label>Startup context<select name="serviceMode"><option value="user">User context</option><option value="system">System context</option><option value="hybrid">Hybrid</option></select></label></div><p class="field-help">User uses your files and desktop session and may stop at logout. System starts at boot as root on Unix or LocalService on Windows. Hybrid installs both as isolated profiles, with a NAME-system companion running as root or Windows LocalSystem. Explicit System work requires an instruction grant; failures never trigger elevation. Hybrid names allow 56 characters. Run Hybrid as your user on Unix, or in Administrator PowerShell on Windows.</p><div id="installation-proxies">${proxyFields(workers, ready)}</div><p id="installation-proxy-status" class="field-help" role="status" hidden></p><div class="notice">The gateway needs published amd64 and arm64 installers for the selected platform. This invitation expires after 15 minutes.</div>`,
    async (fields, current) => {
      const name = fields.name.trim(),
        automatic = !name || name === "auto",
        via = fields.connection === "proxy",
        proxyWorker = via ? fields.proxyWorker || "" : "",
        proxyUrl = via ? fields.proxyUrl || "" : "";
      if (via && !proxyWorker) throw new Error("Select a ready proxy worker in this fleet.");
      if (via && !proxyUrl) throw new Error("Select the address the target machine can reach.");
      if (via && !proxyWorkers().some((worker) => worker.id === proxyWorker && readyEndpoints(worker).some((endpoint) => endpoint.url === proxyUrl)))
        throw new Error("The selected proxy is not ready. Wait for a fresh check or explicitly choose Direct. No invitation was created.");
      /** @type {InstallationRequest} */
      const request = {
        name: automatic ? "" : name,
        autoName: automatic,
        os: fields.os,
        serviceMode: fields.serviceMode,
        ttlSeconds: 900,
        gateway: location.origin,
        force: fields.force === "on",
      };
      if (via) Object.assign(request, { proxyWorker, proxyUrl });
      const link = await api("fleet/installations", "POST", request);
      if (!current()) return false;
      // Never retry: an unconfirmed selection must be checked in invitations.
      if (via && (link.gatewayProxy?.worker !== proxyWorker || link.gatewayProxy?.url !== proxyUrl))
        throw new Error("The gateway did not confirm the requested proxy. Check invitations before creating another command.");
      showInstallationCommand(link);
      return false;
    },
    "Create installation command",
    false, "", true,
  );
  $("#installation-proxies").addEventListener("change", () => {
    syncInstallationProxyFields();
    updateInstallationProxies();
  });
  updateInstallationProxies();
}
/** @returns {void} */
function syncInstallationProxyFields() {
  const connection = find('#installation-proxies select[name="connection"]');
  if (!connection) return;
  const via = connection.value === "proxy",
    worker = $('#installation-proxies select[name="proxyWorker"]');
  $("#proxy-worker-field").hidden = !via;
  $("#proxy-guidance").hidden = !via;
  worker.disabled = !via;
  /** @type {NodeListOf<HTMLLabelElement>} */ (document.querySelectorAll("#installation-proxies .proxy-address")).forEach((label) => {
    const active = via && label.dataset.worker === worker.value;
    label.hidden = !active;
    $("select", label).disabled = !active;
  });
}
// Refresh eligibility without replacing the form or silently downgrading an
// explicit proxy choice to Direct. An invalid selected route stays visible and
// is refused before submission; the gateway independently validates readiness.
/** @returns {void} */
export function updateInstallationProxies() {
  const root = find("#installation-proxies"),
    form = find("#modal-form");
  if (!root || !form || $('button[type="submit"]', form).disabled) return;
  const workers = proxyWorkers(),
    ready = workers.filter((worker) => readyEndpoints(worker).length),
    signature = JSON.stringify(ready.map((worker) => [worker.id, worker.name, readyEndpoints(worker).map((endpoint) => [endpoint.url, endpoint.interface, endpoint.managed])])),
    connection = find('#installation-proxies select[name="connection"]'),
    via = connection?.value === "proxy";
  if (root.dataset.choices !== signature && !via) {
    const hadFocus = root.contains(document.activeElement);
    root.innerHTML = proxyFields(workers, ready);
    root.dataset.choices = signature;
    enhanceSelects(root);
    syncInstallationProxyFields();
    if (hadFocus) (find("button", root) || find('#modal-form input[name="name"]'))?.focus();
  }
  let message = "";
  if (via) {
    const worker = $('#installation-proxies select[name="proxyWorker"]'),
      address = [...root.querySelectorAll(".proxy-address")].find((label) => label instanceof HTMLElement && label.dataset.worker === worker.value),
      url = address ? $("select", address).value : "";
    if (!ready.some((entry) => entry.id === worker.value && readyEndpoints(entry).some((endpoint) => endpoint.url === url)))
      message = "The selected proxy is not ready. Your choice is preserved; wait for a fresh check or explicitly choose Direct.";
  } else if (workers.length && !ready.length) {
    message = "Configured proxies are not ready yet: " + workers.map((worker) => worker.name).join(", ") +
      ". Choices appear automatically after a successful check. The Proxy chip shows configuration, not readiness.";
  }
  const status = $("#installation-proxy-status");
  status.textContent = message;
  status.hidden = !message;
}

/** @returns {Promise<void>} */
export async function updateInvitation() {
  const link = state.invitation;
  if (!link) return;
  const records = await api("fleet/installations");
  if (state.invitation !== link) return;
  const record = records.find((i) => i.id === link.id),
    note = find("#enrollment-progress");
  if (!record || !note) return;
  if (record.revoked)
    note.textContent = "Invitation revoked. This command is no longer valid.";
  else if (record.redeemedId) {
    // This status fetch starts after observing redemption, not before it.
    const current = await api("status");
    if (state.invitation !== link || !find("#enrollment-progress")) return;
    const node = current.nodes.find(
      (n) => n.id === record.redeemedId && n.online,
    );
    if (link.serviceMode === "hybrid") {
      const companion = records.find(
          (i) => i.hybridId === link.hybridId && i.hybridRole === "system",
        ),
        system = current.nodes.find(
          (n) => n.id === (link.extendSystem || companion?.redeemedId) && (!link.extendSystem || n.hybridId === link.hybridId) && n.online && n.runAs === "system",
        );
      note.textContent = node?.runAs === "user" && system
        ? node.name + " and " + system.name + " are online in User and System contexts. You can close this dialog."
        : "Invitation redeemed. Waiting for both User and System contexts to connect…";
      return;
    }
    const ready = node && (!link.serviceMode || node.runAs === link.serviceMode);
    note.textContent = ready
      ? node.name + " is online. You can close this dialog."
      : "Invitation redeemed. Waiting for the machine to connect…";
  } else if (Date.now() > new Date(record.expiresAt).getTime())
    note.textContent =
      "Invitation expired. Close this dialog and create a new command.";
}

/** @satisfies {ConsoleActions} */
export const invitationActions = {
  add() {
    addMachine();
  },
  startup({ node }) {
    if (node && canChangeStartup(node)) changeStartup(node);
  },
  "clear-invites"() {
    const count = clearable(groupInvitations(state.auxiliary?.page === "invitations" ? state.auxiliary.data : [])).length;
    formDialog(
      "Clear invitation history",
      `<p>Clear ${esc(plural(count, "invitation"))} from this list. Enrolled machines keep working; manage them from Machines. Records needed for machine credentials or incomplete Hybrid cleanup are retained internally. Pending invitations stay.</p>`,
      async (_fields, current) => {
        await api("fleet/installations", "DELETE");
        if (current()) toast("Cleared invitation history");
      },
      "Clear history",
      true,
    );
  },
  "revoke-invite"({ id }) {
    confirmAction(
      "Revoke invitation",
      "This also revokes an already redeemed installation credential and disconnects its gateway session. Existing direct sessions and accepted work may continue.",
      () => api(`fleet/installations/${encodeURIComponent(id)}`, "DELETE"),
      "Revoke invitation",
    );
  },
};
