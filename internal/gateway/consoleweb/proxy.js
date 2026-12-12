// @ts-check
/** @import { Machine, ProxyDependents, ProxyEndpointStatus, GatewayProxy, ProxySetup, ProxySetupRequest } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { api } from "./api.js";
import { state } from "./state.js";
import { $, errorMessage, esc, age, toast } from "./ui.js";
import { dialog, formDialog } from "./dialogs.js";

/** @param {Machine} node @returns {Promise<void>} */
async function workerProxy(node) {
  const title = "Gateway proxy on " + node.name,
    session = state.session;
  if (!node.online || node.disabled) {
    dialog(title, '<p>Bring this machine online and enable it before changing its gateway proxy.</p><div class="form-actions"><button data-action="close" class="secondary">Close</button></div>');
    return;
  }
  dialog(title, '<p id="proxy-settings-loading" role="status">Reading network interfaces and proxy settings from the machine…</p>');
  const loading = $("#proxy-settings-loading");
  /** @type {ProxySetup} */
  let result;
  try {
    result = await api(`fleet/nodes/${encodeURIComponent(node.id)}/proxy`);
  } catch (error) {
    if (session !== state.session || !loading.isConnected) return;
    dialog(title, `<p role="alert">${esc(errorMessage(error))}</p><div class="form-actions"><button data-action="close" class="secondary">Close</button><button data-action="worker-proxy" data-id="${esc(node.id)}" class="primary">Reload settings</button></div>`);
    return;
  }
  if (session !== state.session || !loading.isConnected) return;
  if (!result.supported) {
    dialog(title, '<p>This machine does not allow gateway proxy management. Use a node version with this feature and allow proxy.manage for account owners in its profile. Proxy hosting also requires an HTTPS gateway.</p><div class="form-actions"><button data-action="close" class="secondary">Close</button></div>');
    return;
  }
  const choices = result.interfaces,
    settings = result.settings,
    selected = choices.findIndex((entry) => entry.name === settings?.interface && entry.address === settings.address),
    dependents = result.dependents,
    inUse = dependents.invitations + dependents.children + dependents.retiring > 0;
  let submitted = false;
  formDialog(
    title,
    `<p>Let machines on this LAN or VPN reach the gateway through ${esc(node.name)}. The proxy stays enabled until you explicitly disable it, even after its last dependent is removed.</p><label class="force-confirm"><input type="checkbox" name="enabled"${result.enabled ? " checked" : ""}>Enable gateway proxy</label><div id="proxy-settings-fields"><label>Network interface and address<select name="interfaceAddress" required><option value="">Select a network interface</option>${choices.map((entry, index) => `<option value="${index}"${index === selected ? " selected" : ""}>${esc(entry.name)} · ${esc(entry.address)}</option>`).join("")}</select></label><label>Port<input name="port" type="number" min="1" max="65535" required value="${settings?.port || 3128}"></label><label>Allowed source addresses or CIDRs<textarea name="sources" rows="3" required maxlength="1024" spellcheck="false">${esc(settings?.sources.join("\n") || "")}</textarea></label><p class="field-help">Only active private LAN or VPN addresses reported by this machine are listed. Select the address the new machines can reach. The selected network is suggested as an allowed source; review it and enter the new machines' addresses or subnet. Allow up to 16 private addresses or CIDRs, separated by commas or new lines.</p>${choices.length ? "" : '<p class="notice">This machine has no active private LAN or VPN address available for proxy hosting.</p>'}</div>${inUse ? `<p class="notice">${esc(proxyDependencyNotice(dependents))}</p>` : ""}<p class="field-help">No firewall rules or elevation are applied. Allow the selected TCP port through the host firewall if required. Saving is sent once; a lost response must be checked with Reload settings before another change.</p><button type="button" data-action="worker-proxy" data-id="${esc(node.id)}" class="secondary">Reload settings</button>`,
    async (fields, current) => {
      if (submitted) throw new Error("Reload settings to check whether the previous change was applied before submitting another change.");
      const enabled = fields.enabled === "on";
      /** @type {ProxySetupRequest} */
      const request = { enabled };
      if (enabled) {
        const entry = choices[Number(fields.interfaceAddress)],
          port = Number(fields.port),
          sources = fields.sources.split(/[\n,]+/).map((s) => s.trim()).filter(Boolean)
            .map((source) => source.includes("/") ? source : source + (source.includes(":") ? "/128" : "/32"));
        if (!fields.interfaceAddress || !entry) throw new Error("Select a network interface.");
        if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error("Port must be between 1 and 65535.");
        if (!sources.length || sources.length > 16) throw new Error("Enter 1 to 16 allowed source addresses or CIDRs.");
        Object.assign(request, { interface: entry.name, address: entry.address, port, sources });
      }
      submitted = true;
      const applied = await api(`fleet/nodes/${encodeURIComponent(node.id)}/proxy`, "PUT", request);
      if (!current()) return false;
      if (applied.enabled !== enabled)
        throw new Error("The machine did not confirm the requested setting. Reload settings before changing it again.");
      toast(enabled ? "Gateway proxy enabled on " + node.name + ". Waiting for its readiness check." : "Gateway proxy disabled on " + node.name + ".");
    },
    result.enabled ? "Save proxy settings" : "Enable proxy",
    false, "", true,
  );
  const form = $("#modal-form"),
    enabled = $('input[name="enabled"]', form),
    fields = $("#proxy-settings-fields"),
    address = $("select", fields),
    port = $('input[name="port"]', fields),
    sources = $("textarea", fields),
    save = $("button[type=submit]", form);
  const sync = () => {
    fields.hidden = !enabled.checked;
    address.disabled = port.disabled = sources.disabled = !enabled.checked || inUse;
    enabled.disabled = inUse || (!result.enabled && choices.length === 0);
    save.disabled = inUse || (!enabled.checked && !result.enabled) || (enabled.checked && choices.length === 0);
    save.textContent = enabled.checked ? (result.enabled ? "Save proxy settings" : "Enable proxy") : "Disable proxy";
  };
  address.addEventListener("change", () => {
    const choice = choices[Number(address.value)];
    if (address.value !== "" && choice) sources.value = choice.prefix;
  });
  enabled.addEventListener("change", sync);
  sync();
}

/** @returns {Machine[]} */
export function proxyWorkers() {
  return (state.snapshot?.nodes || []).filter((n) => n.proxyEndpoints?.length);
}
// A managed listener on standby is selectable: the invitation activates it.
/** @param {Machine} n @returns {ProxyEndpointStatus[]} */
export function readyEndpoints(n) {
  return n.online && !n.disabled ? (n.proxyEndpoints || []).filter((e) => e.state === "ready" || (e.managed === true && e.state === "standby")) : [];
}
/** @param {ProxyDependents | undefined} d @returns {string} */
export function dependentsText(d) {
  if (!d) return "";
  const parts = [];
  if (d.machines !== undefined) {
    if (d.machines) parts.push(`${d.machines} ${d.machines === 1 ? "machine" : "machines"}`);
  } else if (d.children) {
    parts.push(`${d.children} ${d.children === 1 ? "context" : "contexts"}`);
  }
  if (d.invitations) parts.push(`${d.invitations} pending ${d.invitations === 1 ? "invitation" : "invitations"}`);
  return parts.length ? " · " + parts.join(", ") : "";
}

/** @param {ProxyDependents} d @returns {string} */
function proxyDependencyNotice(d) {
  const usage = dependentsText(d).replace(/^ · /, ""),
    removal = d.retiring
      ? `${d.retiring} removed ${d.retiring === 1 ? "context has" : "contexts have"} not yet acknowledged removal. The proxy must stay available so each can receive its removal notice. If a context will never reconnect, its owner can release the wait with control machines proxies release CHILD_ID.`
      : "";
  return [usage ? "In use by " + usage + "." : "", removal, "Move or remove these dependencies before disabling or changing the proxy."].filter(Boolean).join(" ");
}
/** @param {GatewayProxy} proxy @returns {string} */
export function proxyWorkerName(proxy) {
  const worker = state.snapshot?.nodes.find((n) => n.id === proxy.worker);
  return worker?.name || (proxy.worker ? proxy.worker.slice(0, 12) : "worker");
}
/** @param {ProxyEndpointStatus} e @returns {string} */
function endpointText(e) {
  const checked = e.checkedAt ? " · checked " + age(e.checkedAt) + " ago" : "";
  return e.url + (e.interface ? " (" + e.interface + ")" : "") + (e.managed ? " · managed" : "") + " · " + e.state + checked + (e.error ? " · " + e.error : "") + dependentsText(e.dependents);
}
// Stable IDs are submitted; names are display only. Each worker has its own
// address select, so ambiguous workers require an explicit choice.
/** @param {Machine[]} workers @param {Machine[]} ready @returns {string} */
export function proxyFields(workers, ready) {
  if (!ready.length) return "";
  const unavailable = workers.filter((n) => !readyEndpoints(n).length);
  const addresses = ready.map((n) => {
    const endpoints = readyEndpoints(n),
      ambiguous = (n.proxyEndpoints || []).length > 1;
    return `<label class="proxy-address" data-worker="${esc(n.id)}" hidden>Address<select name="proxyUrl" disabled${ambiguous ? " required" : ""}>${ambiguous ? '<option value="">Select an address</option>' : ""}${endpoints.map((e) => `<option value="${esc(e.url)}">${esc(endpointText(e))}</option>`).join("")}</select></label>`;
  });
  return `<div class="form-grid"><label>Connection<select name="connection"><option value="direct">Direct</option><option value="proxy">Through worker</option></select></label><label id="proxy-worker-field" hidden>Worker<select name="proxyWorker" disabled>${ready.length ? ready.map((n) => `<option value="${esc(n.id)}">${esc(n.name)}</option>`).join("") : '<option value="">No ready proxy workers</option>'}</select></label></div>${addresses.join("")}<div id="proxy-guidance" class="field-help" hidden><p>The target reaches the gateway, its scripts, and binaries through a CONNECT proxy on the selected worker. The target must be able to reach the selected LAN or VPN address; readiness proves only the proxy-to-gateway path.</p>${unavailable.length ? `<p>Not ready: ${unavailable.map((n) => esc(n.name + (n.online ? "" : " (offline)") + ": " + (n.proxyEndpoints || []).map(endpointText).join(", "))).join("; ")}</p>` : ""}</div>`;
}
// Advertised proxies with the worker's own fresh readiness checks.
/** @param {Machine} n @returns {string} */
export function proxySection(n) {
  const endpoints = n.proxyEndpoints || [];
  if (!endpoints.length) return "";
  return `<section class="drawer-section"><h3>Gateway proxy</h3><dl class="metadata">${endpoints.map((e) => `<dt>${esc(e.interface || "Endpoint")}</dt><dd><span class="mono">${esc(e.url)}</span><small class="muted">${e.managed ? "managed · " : ""}${esc(e.state)}${e.checkedAt ? " · checked " + esc(age(e.checkedAt)) + " ago" : ""}${e.error ? " · " + esc(e.error) : ""}${esc(dependentsText(e.dependents))}</small></dd>`).join("")}</dl><button class="secondary" data-action="worker-proxy" data-id="${esc(n.id)}">Proxy settings</button></section>`;
}

/** @satisfies {ConsoleActions} */
export const proxyActions = {
  "worker-proxy"({ node }) {
    if (node) return workerProxy(node);
  },
};
