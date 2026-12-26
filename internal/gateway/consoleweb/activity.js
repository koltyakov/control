// @ts-check
/** @import { AuditPage } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { api } from "./api.js";
import { state, administers, requestRender } from "./state.js";
import { $, find, esc, date, plural, toneBadge, empty, table, toast } from "./ui.js";
import { formDialog } from "./dialogs.js";

/** @type {Record<string, string>} */
const auditActions = {
  "session.signin": "Signed in",
  "session.signin_failed": "Sign-in failed",
  "session.signout": "Signed out",
  "key.create": "Created key",
  "key.rename": "Renamed key",
  "key.revoke": "Revoked key",
  "key.reactivate": "Reactivated key",
  "key.remove": "Removed revoked key",
  "invitation.create": "Created invitation",
  "invitation.revoke": "Revoked invitation",
  "invitation.clear": "Cleared invitation history",
  "audit.clear": "Cleared activity log",
  "machine.enroll": "Enrolled machine",
  "machine.rename": "Renamed machine",
  "machine.labels": "Changed machine labels",
  "machine.enable": "Enabled machine",
  "machine.disable": "Disabled machine",
  "machine.unregister": "Unregistered machine",
  "machine.wake": "Sent wake packet",
  "machine.startup": "Requested startup context",
  "machine.secrets.set": "Set worker secret",
  "machine.secrets.delete": "Deleted worker secret",
  "machine.proxy.configure": "Requested proxy change",
  "proxy.dependency.retire": "Confirmed proxy retirement",
  "proxy.dependency.release": "Released proxy dependency",
  "account.create": "Created account",
  "account.disable": "Disabled account",
  "account.password": "Set browser password",
  "account.admin": "Made administrator",
  "account.admin_remove": "Removed administrator",
  "update.publish": "Published update",
  "update.check": "Checked for release",
  "gateway.backup": "Backed up gateway database",
  "vault.enable": "Enabled fleet lock",
  "vault.lock": "Locked fleet",
  "vault.disable": "Disabled fleet lock",
  "vault.unlock": "Disabled fleet lock",
  "vault.pause": "Paused fleet lock",
  "vault.allow": "Added lock allowance",
  "vault.revoke": "Revoked lock allowance",
  "vault.profile_label": "Changed saved client name",
  "vault.gateway": "Changed operator lock",
};
/** @param {number} [before] @returns {`audit?${string}`} */
export function auditPath(before = 0) {
  const query = new URLSearchParams({ limit: "100" });
  if (state.auditCategory) query.set("category", state.auditCategory);
  if (before) query.set("before", String(before));
  return `audit?${query}`;
}

// Polling adds newer events above the pages already loaded.
/** @param {AuditPage} data @returns {AuditPage} */
export function mergeAudit(data) {
  const current = state.auxiliary?.page === "activity" ? state.auxiliary.data : null;
  if (!current?.events?.length) return data;
  const newest = current.events[0].id;
  // No overlap: keep a continuous page with its own cursor, not a hidden gap.
  if (data.next && data.next > newest) {
    state.generation++;
    return data;
  }
  return {
    events: [...data.events.filter((e) => e.id > newest), ...current.events],
    next: current.next,
  };
}
/** @param {string} value @returns {string} */
function stamp(value) {
  return new Date(value).toLocaleString([], {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}
/** @returns {string} */
function renderActivity() {
  const operator = administers(state.session),
    data = state.auxiliary?.page === "activity" ? state.auxiliary.data : null,
    categories = [
      ["", "All activity"],
      ["session", "Sign-ins"],
      ["key", "Keys"],
      ["invitation", "Invitations"],
      ["machine", "Machines"],
      ["account", "Accounts"],
      ["vault", "Access lock"],
      ["proxy", "Proxies"],
      ["audit", "Log clearing"],
      ...(operator ? [["update", "Updates"], ["gateway", "Gateway"]] : []),
    ];
  const rows = (data?.events || []).map((e) => {
    const label = auditActions[e.action] || e.action,
      failed = e.action === "session.signin_failed";
    return `<tr><td class="muted" title="${esc(date(e.at))}">${esc(stamp(e.at))}</td><td>${failed ? toneBadge(label, "bad", "warning") : `<span>${esc(label)}</span>`}${e.detail ? `<small class="muted cell-detail">${esc(e.detail)}</small>` : ""}</td><td${e.targetId ? ` title="${esc(e.targetId)}"` : ""}>${e.target ? `<strong>${esc(e.target)}</strong>` : '<span class="muted">—</span>'}</td><td><span>${esc(e.actor || "Unknown")}</span><small class="muted cell-detail">${esc(e.via)}${e.keyId && e.keyId !== "superuser" ? " · " + esc(e.keyId.slice(0, 12)) : ""}</small></td><td class="mono muted">${esc(e.sourceIp || "—")}</td>${operator ? `<td class="muted">${esc(e.userId === "legacy" ? "Operator" : e.fleet || e.userId)}</td>` : ""}</tr>`;
  });
  const body = !data
    ? empty("Loading activity", "Reading the audit log from the gateway.")
    : rows.length
      ? table(
          [
            "Time",
            "Action",
            "Target",
            "Actor",
            "Source IP",
            ...(operator ? ["Fleet"] : []),
          ],
          rows,
        )
      : empty(
          state.auditCategory ? "No matching activity" : "No activity yet",
          "Sign-ins and management changes appear here as they happen.",
        );
  return `<section class="panel"><div class="table-tools"><select id="audit-category" class="filter" aria-label="Filter activity">${categories.map(([value, text]) => `<option value="${value}" ${value === state.auditCategory ? "selected" : ""}>${text}</option>`).join("")}</select><span class="result-count">${data ? plural(data.events.length, "event") + (data.next ? " loaded" : "") : ""}</span></div>${body}<div class="audit-footer">${data?.next ? '<button class="secondary compact" data-action="audit-more">Load older</button>' : ""}</div></section>`;
}

/** @param {AuditPage} data @returns {string} */
export function activityPageActions(data) {
  return data.events.length || state.auditCategory ? '<button class="secondary" data-action="clear-audit">Clear activity…</button>' : "";
}

/** @param {HTMLElement} content @returns {void} */
export function renderActivityPage(content) {
  if (!find("#audit-category", content)) content.innerHTML = renderActivity();
  else {
    // Keep the filter control alive across polling, as on the Machines page.
    const template = document.createElement("template");
    template.innerHTML = renderActivity();
    for (const selector of [
      ".table-wrap, .empty",
      ".result-count",
      ".audit-footer",
    ]) {
      $(selector, content).replaceWith($(selector, template.content));
    }
  }
}

/** @param {string} days @returns {string} */
function clearLabel(days) {
  return days ? `Remove events older than ${days} days` : "Remove all events";
}

/** @satisfies {ConsoleActions} */
export const activityActions = {
  async "audit-more"({ button, session }) {
    if (!(button instanceof HTMLButtonElement) || state.auxiliary?.page !== "activity" || !state.auxiliary.data.next) return;
    const generation = state.generation;
    button.disabled = true;
    const before = state.auxiliary.data.next;
    try {
      const older = await api(auditPath(before));
      if (session === state.session && generation === state.generation && state.page === "activity" && state.auxiliary?.page === "activity" && state.auxiliary.data.next === before) {
        const events = state.auxiliary.data.events,
          seen = new Set(events.map((e) => e.id));
        state.auxiliary = {
          page: "activity",
          data: {events: [...events, ...older.events.filter((e) => !seen.has(e.id))], next: older.next},
        };
        requestRender();
      }
    } finally {
      button.disabled = false;
    }
  },
  "clear-audit"() {
    const operator = administers(state.session);
    formDialog(
      operator ? "Clear activity for all fleets" : "Clear activity",
      `<p>This removes events from ${operator ? "every fleet on this gateway" : "this fleet"}. The filter on the page does not limit it. ${operator ? "Each affected fleet" : "The log"} keeps a record that it was cleared.</p><label>Remove<select name="keep"><option value="30">Events older than 30 days</option><option value="7">Events older than 7 days</option><option value="">All events</option></select></label>`,
      async (fields, current) => {
        const days = Number(fields.keep);
        const result = await api(
          `audit${days
              ? "?before=" +
                encodeURIComponent(
                  new Date(Date.now() - days * 86400000).toISOString(),
                )
              : ""}`,
          "DELETE",
        );
        if (!current()) return;
        state.generation++;
        state.auxiliary = null;
        toast("Removed " + plural(result.removed, "event"));
      },
      clearLabel("30"),
      true,
    );
    const keep = $('#modal-form select[name="keep"]');
    keep.addEventListener("change", () => {
      $("#modal-form button[type=submit]").textContent = clearLabel(keep.value);
    });
  },
};
