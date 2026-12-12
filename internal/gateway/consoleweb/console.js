// @ts-check
"use strict";
// All shipped JavaScript is checked by tests/console/tsconfig.json.
/**
 * API projections follow internal/model, internal/gateway and internal/update.
 * Optional readings stay unknown rather than becoming zero in the UI.
 * @typedef {{username: string, role: string, userId: string, csrf: string}} ConsoleSession
 * @typedef {{version: string, arch: string, os: string}} Software
 * @typedef {{path: string, totalBytes: number, usedBytes: number, freeBytes: number, error?: string}} DiskUsage
 * @typedef {{name: string, kind?: string, vendor?: string, memoryTotalBytes?: number, memoryUsedBytes?: number, usagePercent?: number}} GPUInfo
 * @typedef {object} SystemInfo
 * @property {string} os
 * @property {string} arch
 * @property {string} [platform]
 * @property {string} [platformVersion]
 * @property {string} [cpuModel]
 * @property {number} logicalCPUs
 * @property {number} [cpuUsagePercent]
 * @property {number} memoryUsedBytes
 * @property {number} memoryTotalBytes
 * @property {DiskUsage[]} disks
 * @property {GPUInfo[]} [gpus]
 * @property {string} sampledAt
 * @typedef {object} Machine
 * @property {string} id
 * @property {string} name
 * @property {string} os
 * @property {boolean} online
 * @property {string} lastSeen
 * @property {string} status
 * @property {Software} [software]
 * @property {SystemInfo} [system]
 * @property {Record<string, string>} [labels] Effective labels used for discovery and selection.
 * @property {Record<string, string>} [ownerLabels] Fleet-owner values; present only with an owner overlay.
 * @property {string[]} [removedLabels] Keys the fleet owner removed, including node-reported ones.
 * @property {Record<string, string>} [nodeLabels] Node-reported labels; present only with an owner overlay.
 * @property {boolean} [disabled]
 * @property {boolean} [controlPending]
 * @property {string} [updateState]
 * @property {number} activeCount
 * @property {boolean} [leased]
 * @property {string} [leaseExpires]
 * @property {string} [lastActive]
 * @property {{tasks: number, exec: number, transfers: number, other: number}} [work]
 * @property {{forward: number, reverse: number}} [tunnels]
 * @property {{direct: number, turn: number, relay: number, unknown: number}} [connectionRoutes]
 * @property {string} [runAs]
 * @property {string} [hybridId]
 * @property {string} [hybridRole]
 * @property {boolean} [hybridExtended] The pair extended an installed System worker; contexts keep separate names.
 * @property {string} [wakeVia]
 * @property {ProxyEndpointStatus[]} [proxyEndpoints] Owner-visible advertised gateway proxies.
 * @property {GatewayProxy} [gatewayProxy] Configured gateway route, independent of connectivity.
 * @property {EventPosition} [consoleEvents] Newest event shared with the console; absent without a share or connection.
 * @property {Machine[]} [contexts] Presentation-only grouping, never sent to the API.
 * @property {string} [targetName]
 * @typedef {Machine & {contexts: Machine[]}} MachineGroup
 * @typedef {{element: HTMLElement, key: string, top: number, height: number}} MachineDragRow
 * @typedef {object} MachineDrag
 * @property {number} pointerId
 * @property {HTMLButtonElement} handle
 * @property {string} key
 * @property {number} startX
 * @property {number} startY
 * @property {number} x
 * @property {number} y
 * @property {boolean} active
 * @property {HTMLElement | null} target
 * @property {boolean} after
 * @property {HTMLElement | null} preview
 * @property {HTMLElement | null} placeholder
 * @property {MachineDragRow[]} rows
 * @property {number} index
 * @property {number} frame
 * @property {string[]} visible
 * @property {string[]} order
 * @typedef {{observedAt: string, nodes: Machine[], gateway?: {url: string, startedAt: string, software: Software, system?: SystemInfo}}} FleetSnapshot
 * @typedef {{invitations: number, children: number, retiring: number, machines?: number}} ProxyDependents
 * @typedef {{url: string, interface?: string, managed?: boolean, state: string, checkedAt?: string, error?: string, dependents?: ProxyDependents}} ProxyEndpointStatus
 * @typedef {{url: string, worker?: string, managed?: boolean}} GatewayProxy
 * @typedef {{name: string, address: string, prefix: string}} ProxyInterface
 * @typedef {{interface: string, address: string, port: number, sources: string[]}} ProxySettings
 * @typedef {{supported: boolean, enabled: boolean, interfaces: ProxyInterface[], settings?: ProxySettings, dependents: ProxyDependents}} ProxySetup
 * @typedef {{enabled: boolean, interface?: string, address?: string, port?: number, sources?: string[]}} ProxySetupRequest
 * @typedef {{id: string, name: string, autoName?: boolean, expiresAt: string, revoked?: boolean, redeemedId?: string, serviceMode?: string, hybridId?: string, hybridRole?: string, extendSystem?: string, asset?: {os: string}, gatewayProxy?: GatewayProxy}} Invitation
 * @typedef {Invitation & {command: string, proxyActivation?: string}} InstallationLink
 * @typedef {'discover' | 'enroll' | 'run'} WorkerPermission
 * @typedef {WorkerPermission | 'manage-fleet' | 'manage-gateway'} KeyPermission
 * @typedef {{id: string, name: string, role: string, permissions: KeyPermission[], createdAt?: string, lastUsed?: string, revoked?: boolean, gatewayConfigured?: boolean}} FleetKey
 * @typedef {{id: string, name: string, createdAt: string, disabled?: boolean}} FleetUser
 * @typedef {{id: number, at: string, userId: string, fleet?: string, actor: string, via: string, keyId?: string, action: string, target?: string, targetId?: string, detail?: string, sourceIp?: string}} AuditEvent
 * @typedef {{events: AuditEvent[], next?: number}} AuditPage
 * @typedef {{state?: string, software?: Software, paused?: boolean, error?: string}} UpdateStatus
 * @typedef {{deployment?: {id: string, manifest: {version: string}, phase: string, source: string, updatedAt: string, error?: string, gatewayState?: string, deferred?: string[]}, gatewayUpdate?: {state: string, relayCarriers?: number}, nodes: Record<string, UpdateStatus>, nodeProgress?: Record<string, string>, nodeAdmission?: Record<string, "open" | "paused" | "unknown">}} UpdateResult
 * @typedef {{status: string, reason?: string}} StartupResult
 * @typedef {{key: string, secrets: {name: string, updatedAt: string}[]}} SecretList
 * @typedef {{id: string, expiresAt: number, key: string, nonce: string, ciphertext: string}} SecretEnvelope
 * @typedef {{removed: number, hidden?: number}} ClearResult
 * @typedef {{token: string}} IssuedKey
 * @typedef {{name: string, permissions: Exclude<KeyPermission, 'manage-gateway'>[]}} KeyRequest
 * @typedef {{id: string, name: string}} LockIdentity Gateway-reported identity; IDs are immutable.
 * @typedef {LockIdentity & {role?: string}} LockCredential
 * @typedef {object} LockAllowance
 * @property {string} id
 * @property {string} keyId Access key the orchestrator must use.
 * @property {boolean} allMachines
 * @property {string[]} machineIds Immutable worker IDs when allMachines is false.
 * @property {string} [expiresAt] Absent for an allowance that lasts until revoked.
 * @typedef {object} FleetLock
 * @property {boolean} enabled
 * @property {string} [pausedUntil]
 * @property {number} revision
 * @property {boolean} [globalEnabled] Operator minimum; unknown when an older gateway omits it.
 * @property {string} [globalPausedUntil]
 * @property {LockAllowance[]} allowances
 * @property {LockCredential[]} keys
 * @property {LockIdentity[]} machines
 * @property {LockIdentity[]} [updateRequired] Workers that do not enforce a lock until they update; older gateways omit it.
 * @typedef {{enabled: boolean, pausedUntil?: string, revision: number}} GlobalLock
 * @typedef {{revision: number, enabled: boolean, pauseSeconds?: number}} LockRequest
 * @typedef {{revision: number, keyId: string, allMachines: boolean, machineIds: string[], ttlSeconds?: number}} AllowanceRequest
 * @typedef {{fleet: FleetLock, global: GlobalLock | null, globalError: string}} LockView
 * @typedef {{enabled?: boolean, pausedUntil?: string}} LockSetting
 * @typedef {{known: boolean, active: boolean, paused: boolean, label: string, tone: string, detail?: string}} LockStatus
 * @typedef {{check: () => void, run: <T>(request: () => Promise<T>) => Promise<T>}} MutationGuard
 * @typedef {{name: string, autoName?: boolean, os: string, serviceMode: string, ttlSeconds: number, gateway: string, force: boolean, extendSystem?: string, proxyWorker?: string, proxyUrl?: string}} InstallationRequest
 * @typedef {{login: {username: string, password: string}, logout: never, 'fleet/installations': InstallationRequest, 'fleet/keys/issue': KeyRequest, 'fleet/account-key': never, 'admin/users': {name: string}, 'admin/updates/check': never, 'fleet/vault/allowances': AllowanceRequest} & Record<`fleet/nodes/${string}/startup`, {mode: string}> & Record<`fleet/nodes/${string}/wake` | `fleet/keys/${string}/reactivate`, never>} PostBody
 * @typedef {{'console/password': {username?: string, currentPassword?: string, password: string}, 'fleet/vault': LockRequest, 'admin/vault': LockRequest} & Record<`fleet/nodes/${string}/secrets/${string}`, SecretEnvelope> & Record<`fleet/nodes/${string}/proxy`, ProxySetupRequest>} PutBody
 * @typedef {Record<`fleet/nodes/${string}/proxy`, ProxySetup>} PutAPI
 * @typedef {{set?: Record<string, string>, remove?: string[], reset?: string[]}} LabelPatch
 * @typedef {Record<`fleet/nodes/${string}`, {name?: string, force?: boolean, disabled?: boolean, labels?: LabelPatch}> & Record<`fleet/keys/${string}`, {name: string}>} PatchBody
 * @typedef {{session: ConsoleSession, status: FleetSnapshot, 'fleet/installations': Invitation[], 'fleet/keys': FleetKey[], 'admin/users': FleetUser[], 'admin/updates': UpdateResult, 'fleet/vault': FleetLock, 'admin/vault': GlobalLock} & Record<`audit?${string}`, AuditPage> & Record<`fleet/nodes/${string}/secrets`, SecretList> & Record<`fleet/nodes/${string}/proxy`, ProxySetup> & Record<`fleet/nodes/${string}/events?${string}`, SealedEvents>} GetAPI
 * @typedef {{login: ConsoleSession, logout: null, 'fleet/installations': InstallationLink, 'fleet/keys/issue': IssuedKey, 'fleet/account-key': IssuedKey, 'admin/users': IssuedKey, 'admin/updates/check': unknown, 'fleet/vault/allowances': unknown} & Record<`fleet/nodes/${string}/startup`, StartupResult> & Record<`fleet/nodes/${string}/wake`, {source: string}> & Record<`fleet/keys/${string}/reactivate`, null>} PostAPI
 * @typedef {{'fleet/installations': ClearResult} & Record<`audit${string}`, ClearResult> & Record<`fleet/nodes/${string}` | `fleet/keys/${string}` | `fleet/installations/${string}` | `admin/users/${string}`, unknown>} DeleteAPI
 * @typedef {Record<`fleet/vault/allowances/${string}`, {revision: number}>} DeleteBody
 * @typedef {{page: 'invitations', data: Invitation[]} | {page: 'keys', data: FleetKey[]} | {page: 'users', data: FleetUser[]} | {page: 'updates', data: UpdateResult} | {page: 'activity', data: AuditPage} | {page: 'lock', data: LockView}} Auxiliary
 * @typedef {object} ConsoleState
 * @property {ConsoleSession | null} session
 * @property {FleetSnapshot | null} snapshot
 * @property {string} page
 * @property {string} auditCategory
 * @property {string} search
 * @property {string} filter
 * @property {string} sort
 * @property {boolean} descending
 * @property {string[]} machineOrder
 * @property {boolean} busy
 * @property {Auxiliary | null} auxiliary
 * @property {InstallationLink | null} invitation
 * @property {{id: string, startedAt: number} | null} startupChange
 * @property {string | null} details Machine ID shown by the open details drawer
 * @property {Map<string, string>} contexts
 * @property {boolean} stale
 * @property {string | null} updatedAt
 * @typedef {[number, number]} Point
 * @typedef {{a: number, b: number, length: number}} MeshEdge
 * @typedef {Record<string, string>} MeshTiming
 * @typedef {[SVGElement, MeshTiming]} AnimatedPeer
 * @typedef {HTMLSelectElement & {syncListbox?: () => void}} EnhancedSelect
 * @typedef {{'#dialog': HTMLDialogElement, '#login-form': HTMLFormElement, '#modal-form': HTMLFormElement, '#machine-search': HTMLInputElement, '#entry-reference': HTMLTextAreaElement, '#entry-content': HTMLTextAreaElement}} ConsoleElements
 */
/**
 * @template {string} S
 * @typedef {S extends keyof ConsoleElements ? ConsoleElements[S] : S extends `input[${string}` | `${string} input[${string}` ? HTMLInputElement : S extends `button[${string}` ? HTMLButtonElement : S extends `${string} select[${string}` ? HTMLSelectElement : S extends keyof HTMLElementTagNameMap ? HTMLElementTagNameMap[S] : HTMLElement} SelectedElement
 */

/**
 * Required DOM lookup. Use find() for elements that may be absent.
 * @template {string} S
 * @param {S} selector
 * @param {ParentNode} [root]
 * @returns {SelectedElement<S>}
 */
function $(selector, root = document) {
  const element = find(selector, root);
  if (!element) throw new Error("Missing console element: " + selector);
  return element;
}
/**
 * @template {string} S
 * @param {S} selector
 * @param {ParentNode} [root]
 * @returns {SelectedElement<S> | null}
 */
function find(selector, root = document) {
  return /** @type {SelectedElement<S> | null} */ (root.querySelector(selector));
}
/** @param {unknown} error @returns {string} */
function errorMessage(error) {
  return error instanceof Error ? error.message : "Unexpected console error.";
}
/** @param {HTMLFormElement} form @returns {Record<string, string>} */
function formFields(form) {
  /** @type {Record<string, string>} */
  const fields = {};
  for (const [name, value] of new FormData(form)) {
    if (typeof value !== "string") throw new Error("File fields are not supported.");
    fields[name] = value;
  }
  return fields;
}
/** @param {unknown} value @returns {string} */
const esc = (value) =>
  String(value ?? "").replace(
    /[&<>"']/g,
    (c) =>
      (/** @type {Record<string, string>} */ ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }))[
        c
      ],
  );
// Static paths only. Fleet-provided values never select SVG markup.
/** @type {Record<string, string>} */
const icons = {
  overview: '<rect x="3" y="3" width="7" height="7" rx="1"/><rect x="14" y="3" width="7" height="7" rx="1"/><rect x="3" y="14" width="7" height="7" rx="1"/><rect x="14" y="14" width="7" height="7" rx="1"/>',
  sidebar: '<rect x="2" y="3" width="20" height="18" rx="2"/><path d="M9 3v18"/>',
  menu: '<path d="M2 5h20M2 12h20M2 19h20"/>',
  eye: '<path d="M1 12Q12 -5 23 12Q12 29 1 12Z"/><circle cx="12" cy="12" r="3"/>',
  hidden: '<path d="M3 3l18 18M9 4.5Q16 2 23 12l-3 4M5 7l-4 5q7 10 15 7M9 9a4 4 0 0 0 6 6"/>',
  terminal: '<rect x="2" y="4" width="20" height="16" rx="2"/><path d="m6 9 3 3-3 3m6 0h5"/>',
  moon: '<path d="M21 13A9 9 0 1 1 11 3a9 9 0 0 0 10 10Z"/>',
  sun: '<circle cx="12" cy="12" r="4"/><path d="M12 2v2m0 16v2M2 12h2m16 0h2M5 5l1.5 1.5m11 11L19 19M5 19l1.5-1.5m11-11L19 5"/>',
  machine:
    '<rect x="3" y="4" width="18" height="13" rx="2"/><path d="M8 21h8m-4-4v4"/>',
  laptop:
    '<rect x="5" y="3" width="14" height="13" rx="1"/><path d="m5 16-3 4h20l-3-4"/>',
  windows: '<path d="M3 4h8v7H3zm10 0h8v7h-8zM3 13h8v7H3zm10 0h8v7h-8z"/>',
  invitation:
    '<rect x="3" y="5" width="18" height="14" rx="2"/><path d="m3 6 9 7 9-7"/>',
  key: '<circle cx="8" cy="8" r="5"/><path d="m12 12 9 9m-3-3 3-3m-6 0 3-3"/>',
  users:
    '<circle cx="9" cy="7" r="3"/><path d="M3 21v-3a6 6 0 0 1 12 0v3m2-17a3 3 0 0 1 0 6m1 5a5 5 0 0 1 3 5v1"/>',
  update: '<path d="M12 16V3m-5 5 5-5 5 5M4 15v6h16v-6"/>',
  settings:
    '<path d="M4 7h16M4 17h16"/><circle cx="9" cy="7" r="3"/><circle cx="15" cy="17" r="3"/>',
  gateway:
    '<rect x="3" y="3" width="18" height="7" rx="2"/><rect x="3" y="14" width="18" height="7" rx="2"/><path d="M7 6.5h.01M7 17.5h.01M16 6.5h2M16 17.5h2"/>',
  cpu:
    '<rect x="5" y="5" width="14" height="14" rx="2"/><rect x="9" y="9" width="6" height="6" rx="1"/><path d="M9 2v3m6-3v3M9 19v3m6-3v3M2 9h3m-3 6h3m14-6h3m-3 6h3"/>',
  memory:
    '<rect x="3" y="6" width="18" height="12" rx="2"/><path d="M7 10v4m5-4v4m5-4v4M7 18v3m5-3v3m5-3v3"/>',
  disk:
    '<rect x="3" y="5" width="18" height="14" rx="2"/><path d="M3 14h18m-5 2.5h.01m2.99 0h.01"/>',
  refresh:
    '<path d="M3 12a9 9 0 0 1 9-9c2.52 0 4.93 1 6.74 2.74L21 8M21 3v5h-5M21 12a9 9 0 0 1-9 9c-2.52 0-4.93-1-6.74-2.74L3 16M8 16H3v5"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  edit: '<path d="m16 3 5 5M4 20l4-1L21 6a2.1 2.1 0 0 0-3-3L5 16l-1 4Z"/>',
  trash: '<path d="M3 6h18M9 6V3h6v3M5 6l1 15h12l1-15M10 10v7m4-7v7"/>',
  undo: '<path d="m9 4-6 6 6 6M3 10h12a6 6 0 0 1 0 12h-2"/>',
  close: '<path d="m6 6 12 12M6 18 18 6"/>',
  arrow: '<path d="M4 12h16m-6-6 6 6-6 6"/>',
  copy: '<rect x="9" y="9" width="12" height="12" rx="2"/><path d="M5 15H4a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1h10a1 1 0 0 1 1 1v1"/>',
  more: '<circle cx="5" cy="12" r="1"/><circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/>',
  search: '<circle cx="10" cy="10" r="6"/><path d="m15 15 6 6"/>',
  chevron: '<path d="m7 10 5 5 5-5"/>',
  check: '<path d="m5 12 5 5 9-10"/>',
  direct: '<path d="M4 8h15m-3-3 3 3-3 3M20 16H5m3-3-3 3 3 3"/>',
  relay:
    '<circle cx="12" cy="12" r="3"/><path d="M3 12h6m6 0h6M12 3v6m0 6v6"/>',
  tunnel: '<path d="M4 20V11a8 8 0 0 1 16 0v9M9 20v-5a3 3 0 0 1 6 0v5"/>',
  activity: '<path d="M3 12h4l3-8 4 16 3-8h4"/>',
  events: '<path d="M13 3 5 14h6l-1 7 8-11h-6z"/>',
  bell: '<path d="M6 9a6 6 0 0 1 12 0c0 6 2 7 2 8H4c0-1 2-2 2-8m4 12h4"/>',
  code: '<path d="m8 7-5 5 5 5m8-10 5 5-5 5"/>',
  error: '<circle cx="12" cy="12" r="9"/><path d="m9 9 6 6m0-6-6 6"/>',
  warning: '<path d="M12 4 2.5 20h19zM12 10v4m0 3h.01"/>',
  info: '<circle cx="12" cy="12" r="9"/><path d="M12 11v5m0-8h.01"/>',
  lock: '<rect x="4" y="10" width="16" height="11" rx="2"/><path d="M8 10V7a4 4 0 0 1 8 0v3m-4 4v3"/>',
  unlock: '<rect x="4" y="10" width="16" height="11" rx="2"/><path d="M8 10V7a4 4 0 0 1 7.75-1.4M12 14v3"/>',
  logout:
    '<path d="M15 4h4a1 1 0 0 1 1 1v14a1 1 0 0 1-1 1h-4M10 17l5-5-5-5m5 5H3"/>',
};
/** @param {string | undefined} name @returns {string} */
function icon(name) {
  return `<svg class="icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${icons[name || "machine"] || icons.machine}</svg>`;
}
/** @type {NodeListOf<HTMLElement>} */ (document.querySelectorAll("[data-icon]")).forEach((element) => {
  element.innerHTML = icon(element.dataset.icon);
});
/** @type {ConsoleState} */
const state = {
  session: null,
  snapshot: null,
  page: "overview",
  auditCategory: "",
  search: "",
  filter: "all",
  sort: "name",
  descending: false,
  machineOrder: [],
  busy: false,
  auxiliary: null,
  invitation: null,
  startupChange: null,
  details: null,
  contexts: new Map(),
  stale: false,
  updatedAt: null,
};
/** @type {MachineDrag | null} */
let machineDrag = null;
let suppressMachineClick = false;
/** @type {Record<string, string>} */
const pages = {
  overview: "Fleet overview",
  machines: "Machines",
  invitations: "Invitations",
  keys: "Access keys",
  lock: "Access lock",
  account: "Account",
  events: "Events",
  activity: "Activity",
  users: "Accounts",
  updates: "Updates",
};
const lightScheme = matchMedia("(prefers-color-scheme: light)");
let themeChoice = "system";
let sidebarCollapsed = false;
try {
  themeChoice = localStorage.getItem("control-theme") || "system";
  sidebarCollapsed = localStorage.getItem("control-sidebar-collapsed") === "true";
} catch {
  /* Storage is optional. */
}
/** @returns {void} */
function applyTheme() {
  document.documentElement.dataset.theme =
    themeChoice === "system"
      ? lightScheme.matches
        ? "light"
        : "dark"
      : themeChoice;
  /** @type {NodeListOf<HTMLElement>} */ (document.querySelectorAll("[data-theme-choice]")).forEach((button) => {
    button.setAttribute(
      "aria-pressed",
      String(button.dataset.themeChoice === themeChoice),
    );
  });
}
applyTheme();
lightScheme.addEventListener("change", applyTheme);
// Chrome reveals focus on a mouse-focused element after any key press, so
// modifier shortcuts such as Cmd+Shift+4 screenshots would show a ring.
document.addEventListener("keydown", (event) => {
  if (
    event.metaKey ||
    event.ctrlKey ||
    ["Meta", "Control", "Shift", "Alt", "CapsLock"].includes(event.key)
  )
    return;
  document.documentElement.dataset.keyboard = "";
});
document.addEventListener("pointerdown", () => {
  delete document.documentElement.dataset.keyboard;
});
// Use the same links and notification trigger in the sidebar and phone header.
const narrowScreen = matchMedia("(max-width: 960px)");
/** @returns {void} */
function layoutNavigation() {
  const mobile = narrowScreen.matches;
  applySidebar(!mobile && sidebarCollapsed);
  $("#navigation").popover = mobile ? "auto" : null;
  $(mobile ? "#account-button" : ".heading-actions [data-action=add]").before(
    $("[data-action=refresh]"), $("#bell"),
  );
}
layoutNavigation();
narrowScreen.addEventListener("change", layoutNavigation);
/** @param {boolean} collapsed @returns {void} */
function applySidebar(collapsed) {
  $("#app").classList.toggle("collapsed", collapsed);
  $("#collapse-nav").setAttribute("aria-expanded", String(!collapsed));
  $("#collapse-nav").setAttribute("aria-label", collapsed ? "Expand sidebar" : "Collapse sidebar");
  for (const link of document.querySelectorAll("#navigation a")) {
    if (collapsed) link.setAttribute("title", pages[link.getAttribute("data-page") || ""]);
    else link.removeAttribute("title");
  }
}
$("#collapse-nav").addEventListener("click", () => {
  sidebarCollapsed = !sidebarCollapsed;
  applySidebar(sidebarCollapsed);
  try {
    localStorage.setItem("control-sidebar-collapsed", String(sidebarCollapsed));
  } catch {
    /* Storage is optional. */
  }
});
$("#login-host").textContent = location.host;
/** @param {boolean} visible @returns {void} */
function revealPassword(visible) {
  $("#login-password").setAttribute("type", visible ? "text" : "password");
  $("#show-password").setAttribute("aria-label", visible ? "Hide password" : "Show password");
  $("#show-password").innerHTML = icon(visible ? "hidden" : "eye");
}
$("#show-password").addEventListener("click", () => {
  revealPassword($("#login-password").getAttribute("type") === "password");
});

/**
 * @template {keyof GetAPI} P
 * @overload
 * @param {P} path
 * @returns {Promise<GetAPI[P]>}
 */
/**
 * @template {keyof PostAPI} PP
 * @overload
 * @param {PP} path
 * @param {'POST'} method
 * @param {PostBody[PP]} [body]
 * @returns {Promise<PostAPI[PP]>}
 */
/**
 * @template {keyof DeleteAPI} DP
 * @overload
 * @param {DP} path
 * @param {'DELETE'} method
 * @returns {Promise<DeleteAPI[DP]>}
 */
/**
 * @template {keyof DeleteBody} DB
 * @overload
 * @param {DB} path
 * @param {'DELETE'} method
 * @param {DeleteBody[DB]} body
 * @returns {Promise<unknown>}
 */
/**
 * @template {keyof PutBody} UP
 * @overload
 * @param {UP} path
 * @param {'PUT'} method
 * @param {PutBody[UP]} body
 * @returns {Promise<UP extends keyof PutAPI ? PutAPI[UP] : unknown>}
 */
/**
 * @template {keyof PatchBody} MP
 * @overload
 * @param {MP} path
 * @param {'PATCH'} method
 * @param {PatchBody[MP]} body
 * @returns {Promise<unknown>}
 */
/**
 * JSON is trusted only at this typed, authenticated API boundary.
 * @param {string} path
 * @param {string} [method]
 * @param {unknown} [body]
 * @returns {Promise<unknown>}
 */
async function api(path, method = "GET", body) {
  const session = state.session;
  /** @type {Record<string, string>} */
  const headers = { Accept: "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (method !== "GET") headers["X-CSRF-Token"] = state.session?.csrf || "";
  /** @type {Response} */
  let response;
  try {
    response = await fetch("/console/api/" + path, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      credentials: "same-origin",
      cache: "no-store",
      signal: AbortSignal.timeout(
        path === "admin/updates/check" ? 180000 : 20000,
      ),
    });
  } catch {
    throw new Error(
      method === "GET"
        ? "Gateway unreachable. Showing the last available snapshot."
        : "The response was lost. This action may have completed. Refresh and inspect its status before trying again.",
    );
  }
  if (!response.ok) {
    const message = (await response.text()).slice(0, 4096).trim();
    if (response.status === 401 && path !== "login" && session && session === state.session)
      showLogin();
    const error = /** @type {Error & {status?: number}} */ (new Error(message || "Request failed."));
    error.status = response.status;
    throw error;
  }
  if (response.status === 204) return null;
  return /** @type {Promise<unknown>} */ (response.json());
}

/** @returns {void} */
function showLogin() {
  cancelMachineDrag();
  auditGeneration++;
  clearTimeout(toastTimer);
  $("#toast").hidden = true;
  $("#toast").textContent = "";
  closeRowMenu();
  state.session = null;
  state.snapshot = null;
  resetNotices();
  state.auxiliary = null;
  state.invitation = null;
  state.contexts.clear();
  state.machineOrder = [];
  state.sort = "name";
  state.descending = false;
  state.search = "";
  state.filter = "all";
  state.auditCategory = "";
  state.stale = false;
  state.updatedAt = null;
  banner("");
  closeDialog(true);
  $("#page-content").replaceChildren();
  $("#app").hidden = true;
  $("#login").hidden = false;
  drawMesh();
  history.replaceState(null, "", "/login");
  $("input[name=password]", $("#login-form")).value = "";
  revealPassword(false);
  $("#login-form input[name=username]").focus();
}

/** @param {ConsoleSession} session @returns {void} */
function showApp(session) {
  state.session = session;
  state.machineOrder = loadMachineOrder();
  state.sort = state.machineOrder.length ? "custom" : "name";
  state.descending = false;
  $("#login").hidden = true;
  $("#app").hidden = false;
  $("#profile-name").textContent = session.username;
  $("#menu-name").textContent = session.username;
  $("#menu-role").textContent =
    session.role === "superuser" ? "Gateway operator" : "Fleet owner";
  $("#profile-role").textContent = $("#menu-role").textContent;
  $("#gateway-host").textContent = location.host;
  $("#avatar").textContent = session.username
    .replace("@", "")
    .slice(0, 1)
    .toUpperCase();
  $("#operator-nav").hidden = session.role !== "superuser";
  startNotices();
  history.replaceState(null, "", "/console" + (location.hash || "#overview"));
  navigate();
}

$("#login-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const form = $("#login-form"),
    button = $("button[type=submit]", form);
  const fields = formFields(form);
  button.disabled = true;
  form.setAttribute("aria-busy", "true");
  $(".login-submit", form).textContent = "Signing in…";
  form.classList.remove("rejected");
  $("#login-error").textContent = "";
  try {
    const session = await api("login", "POST", {
      username: fields.username,
      password: fields.password,
    });
    form.reset();
    showApp(session);
  } catch (error) {
    $("#login-error").textContent = errorMessage(error);
    form.classList.add("rejected");
  } finally {
    button.disabled = false;
    form.removeAttribute("aria-busy");
    $(".login-submit", form).textContent = "Sign in";
  }
});
$("#login-form").addEventListener("animationend", (event) => {
  if (event.animationName === "shake")
    $("#login-form").classList.remove("rejected");
});

// The sign-in backdrop is a new random peer mesh on every view. A few hubs are
// scattered away from the card; node density falls off from them as a sum of
// Gaussians. Variable-radius Poisson-disk sampling places nodes, dense near
// hubs and sparse between them, and links form their relative neighborhood
// graph, which is connected and planar, so sparse regions get long bridges.
// Packets favor busy links near hubs and stay outside the card.
const svgNS = "http://www.w3.org/2000/svg";
const meshFlows = 8;

/** @param {string} name @param {Record<string, string | number>} attributes @returns {SVGElement} */
function svgElement(name, attributes) {
  const element = document.createElementNS(svgNS, name);
  for (const [key, value] of Object.entries(attributes))
    element.setAttribute(key, String(value));
  return element;
}

// Dart throwing around active samples (Bridson) with a spacing that varies
// by position. Meshes stay under a few hundred nodes, so a direct scan is fast.
/** @param {number} width @param {number} height @param {(point: Point) => number} spacing @param {Point[]} seeds @returns {Point[]} */
function poissonDisk(width, height, spacing, seeds) {
  const points = [...seeds],
    active = [...seeds];
  /** @param {Point} point @returns {boolean} */
  const fits = (point) =>
    points.every(
      (other) =>
        Math.hypot(other[0] - point[0], other[1] - point[1]) >=
        (spacing(point) + spacing(other)) / 2,
    );
  while (active.length) {
    const index = Math.floor(Math.random() * active.length),
      [x, y] = active[index],
      radius = spacing([x, y]);
    let placed = false;
    for (let attempt = 0; attempt < 30 && !placed; attempt++) {
      const angle = Math.random() * 2 * Math.PI,
        distance = radius * (1 + Math.random()),
        point = /** @type {Point} */ ([
          x + distance * Math.cos(angle),
          y + distance * Math.sin(angle),
        ]);
      if (
        point[0] >= 0 &&
        point[0] < width &&
        point[1] >= 0 &&
        point[1] < height &&
        fits(point)
      ) {
        points.push(point);
        active.push(point);
        placed = true;
      }
    }
    if (!placed) active.splice(index, 1);
  }
  return points;
}

// An edge survives when no third node is closer to both of its endpoints.
/** @param {Point[]} points @returns {MeshEdge[]} */
function neighborhoodGraph(points) {
  /** @param {number} a @param {number} b @returns {number} */
  const distance = (a, b) =>
    Math.hypot(points[a][0] - points[b][0], points[a][1] - points[b][1]);
  /** @type {MeshEdge[]} */
  const edges = [];
  for (let a = 0; a < points.length; a++)
    for (let b = a + 1; b < points.length; b++) {
      const length = distance(a, b);
      let empty = true;
      for (let c = 0; c < points.length && empty; c++)
        if (
          c !== a &&
          c !== b &&
          Math.max(distance(a, c), distance(b, c)) < length
        )
          empty = false;
      if (empty) edges.push({ a, b, length });
    }
  return edges;
}

/** @returns {void} */
function drawMesh() {
  const [base, motion] = document.querySelectorAll(".login-backdrop");
  // Layout offsets ignore the entrance transforms still running on the layers
  // and card. The layers extend 16px past the page on every side.
  const page = $("#login"),
    main = $(".login-main", page),
    card = $(".login-card", page);
  if (!page.clientWidth || !page.clientHeight) return;
  const width = page.clientWidth + 32,
    height = page.clientHeight + 32;
  for (const layer of [base, motion])
    layer.setAttribute("viewBox", `0 0 ${width} ${height}`);
  const left = main.offsetLeft + card.offsetLeft + 16 - 24,
    top = main.offsetTop + card.offsetTop + 16 - 24,
    right = left + card.offsetWidth + 48,
    bottom = top + card.offsetHeight + 48;
  /** @param {Point} point @returns {boolean} */
  const underCard = ([x, y]) => x > left && x < right && y > top && y < bottom;

  const diagonal = Math.hypot(width, height),
    sigma = diagonal * 0.11,
    separation = Math.min(width, height) * 0.38;
  /** @type {Point[]} */
  const hubs = [];
  // Leave a clear cell for each device on either side of the form.
  const showDevices = left > 194 && height > 520;
  if (showDevices) {
    hubs.push([left * 0.38, height * 0.36], [left * 0.68, height * 0.71],
      [width - left * 0.56, height * 0.73], [width - left * 0.55, height * 0.30]);
  }
  for (let attempt = 0; attempt < 400 && hubs.length < 4; attempt++) {
    const hub = /** @type {Point} */ ([
      width * (0.06 + Math.random() * 0.88),
      height * (0.08 + Math.random() * 0.84),
    ]);
    if (
      !underCard(hub) &&
      hubs.every(
        (other) =>
          Math.hypot(other[0] - hub[0], other[1] - hub[1]) > separation,
      )
    )
      hubs.push(hub);
  }
  /** @param {Point} point @returns {number} */
  const influence = ([x, y]) =>
    Math.max(
      0,
      ...hubs.map(([hx, hy]) =>
        Math.exp(-((x - hx) ** 2 + (y - hy) ** 2) / (2 * sigma * sigma)),
      ),
    );
  const near = diagonal * 0.072,
    far = diagonal * 0.108,
    spacing = /** @param {Point} point */ (point) => far - (far - near) * influence(point);
  // Nodes may sit just outside the layer so links run off every edge.
  const margin = far,
    points = poissonDisk(
      width + margin * 2,
      height + margin * 2,
      ([x, y]) => spacing([x - margin, y - margin]),
      hubs.map(([x, y]) => [x + margin, y + margin]),
    ).map(([x, y]) => /** @type {Point} */ ([x - margin, y - margin]));
  const weight = points.map(influence),
    edges = neighborhoodGraph(points);

  // Packets prefer busy links near hubs; no two share an endpoint.
  /** @param {Point} point @returns {boolean} */
  const visible = ([x, y]) =>
    x > 24 && x < width - 24 && y > 24 && y < height - 24 && !underCard([x, y]);
  const candidates = edges
    .filter(({ a, b, length }) => {
      if (length < near * 1.2) return false;
      for (let t = 0; t <= 1; t += 0.1)
        if (
          !visible([
            points[a][0] + (points[b][0] - points[a][0]) * t,
            points[a][1] + (points[b][1] - points[a][1]) * t,
          ])
        )
          return false;
      return true;
    })
    .map((edge) => ({
      edge,
      key: Math.random() ** (1 / (0.15 + weight[edge.a] + weight[edge.b])),
    }))
    .sort((x, y) => y.key - x.key)
    .map(({ edge }) => edge);
  /** @type {Set<MeshEdge>} */
  const flows = new Set();
  /** @type {Set<number>} */
  const used = new Set();
  for (const edge of candidates) {
    if (flows.size === meshFlows) break;
    if (used.has(edge.a) || used.has(edge.b)) continue;
    flows.add(edge);
    used.add(edge.a);
    used.add(edge.b);
  }

  // Soft color pools and dot fields mark each hub's neighborhood.
  /** @type {SVGElement[]} */
  const pools = [];
  /** @type {SVGElement[]} */
  const fields = [];
  hubs.forEach(([x, y], index) => {
    const position = { cx: x.toFixed(1), cy: y.toFixed(1) };
    pools.push(
      svgElement("circle", {
        ...position,
        r: (sigma * 2.2).toFixed(1),
        fill: `url(#login-glow-${index % 2 ? "b" : "a"})`,
      }),
    );
    fields.push(
      svgElement("circle", {
        ...position,
        r: (sigma * 1.6).toFixed(1),
        fill: "url(#login-dot-fade)",
      }),
    );
  });

  /** @type {SVGElement[]} */
  const links = [];
  /** @type {SVGElement[]} */
  const nodes = [];
  /** @type {AnimatedPeer[]} */
  const packets = [];
  /** @type {AnimatedPeer[]} */
  const peers = [];
  /** @type {Map<number, MeshTiming[]>} */
  const targets = new Map();
  let order = 0;
  for (const edge of edges) {
    const from = points[edge.a],
      to = points[edge.b],
      strength = (weight[edge.a] + weight[edge.b]) / 2;
    links.push(
      svgElement("line", {
        x1: from[0].toFixed(1),
        y1: from[1].toFixed(1),
        x2: to[0].toFixed(1),
        y2: to[1].toFixed(1),
        "stroke-opacity": (0.14 + strength * 0.4).toFixed(2),
        class: edge.a < hubs.length || edge.b < hubs.length ? "spoke" : "",
      }),
    );
    if (!flows.has(edge)) continue;
    // Traffic mostly heads toward the busier end.
    const toward = weight[edge.b] > weight[edge.a] ? edge.b : edge.a,
      target = Math.random() < 0.7 ? toward : edge.a + edge.b - toward,
      source = edge.a + edge.b - target;
    // Staggered starts with independent periods keep packets out of step.
    const timing = {
      "--t": (5.5 + Math.random() * 4).toFixed(2) + "s",
      "--d": (0.8 + order++ * 0.7 + Math.random() * 0.6).toFixed(2) + "s",
    };
    const packet = svgElement("line", {
      pathLength: 100,
      x1: points[source][0].toFixed(1),
      y1: points[source][1].toFixed(1),
      x2: points[target][0].toFixed(1),
      y2: points[target][1].toFixed(1),
    });
    packets.push([packet, timing]);
    if (!targets.has(target)) targets.set(target, []);
    targets.get(target)?.push(timing);
  }
  points.forEach(([x, y], index) => {
    const position = { cx: x.toFixed(1), cy: y.toFixed(1) };
    if (index < hubs.length) {
      if (showDevices) {
        const device = svgElement("g", { class: "device", transform: `translate(${x} ${y})` });
        const shape = ["gateway", "laptop", "gateway", "machine"][index];
        device.innerHTML = `<circle r="44" class="halo"/><circle r="31" class="hub"/>
          <rect x="-21" y="-21" width="42" height="42" rx="12"/>
          <g transform="translate(-10 -10) scale(.833)" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round">${icons[shape]}</g>`;
        nodes.push(device);
        return;
      }
      nodes.push(svgElement("circle", { ...position, r: 6, class: "busy" }));
    }
    const timings = targets.get(index);
    if (timings) {
      for (const timing of timings)
        peers.push([
          svgElement("circle", { ...position, r: 5, class: "ping" }),
          timing,
        ]);
      peers.push([
        svgElement("circle", { ...position, r: 4.5, class: "peer" }),
        timings[0],
      ]);
    } else if (index >= hubs.length)
      nodes.push(
        svgElement("circle", {
          ...position,
          r: (2 + weight[index] * 2.5).toFixed(1),
          class: weight[index] > 0.55 ? "busy" : "",
        }),
      );
  });
  for (const [element, timing] of [...packets, ...peers])
    for (const [property, value] of Object.entries(timing))
      element.style.setProperty(property, value);
  $(".net-pools", base).replaceChildren(...pools);
  $("#login-dot-mask", base).replaceChildren(...fields);
  $(".net-links", base).replaceChildren(...links);
  $(".net-nodes", base).replaceChildren(...nodes);
  $(".net-flows", motion).replaceChildren(
    ...packets.map(([element]) => element),
  );
  $(".net-peers", motion).replaceChildren(
    ...peers.map(([element]) => element),
  );
}

let meshTimer = 0;
addEventListener("resize", () => {
  clearTimeout(meshTimer);
  meshTimer = setTimeout(() => {
    if (!$("#login").hidden) drawMesh();
  }, 250);
});

// The sign-in backdrop leans slightly toward the pointer. Moving the layers
// directly keeps style recalculation off the rest of the page.
const reducedMotion = matchMedia("(prefers-reduced-motion: reduce)");
let parallaxFrame = 0;
$("#login").addEventListener("pointermove", (event) => {
  if (reducedMotion.matches || event.pointerType !== "mouse" || parallaxFrame)
    return;
  parallaxFrame = requestAnimationFrame(() => {
    parallaxFrame = 0;
    const x = ((event.clientX / innerWidth) * 2 - 1) * -12,
      y = ((event.clientY / innerHeight) * 2 - 1) * -12;
    /** @type {NodeListOf<SVGElement>} */ (document.querySelectorAll(".login-backdrop")).forEach((layer) => {
      layer.style.transform = `translate3d(${x.toFixed(1)}px, ${y.toFixed(1)}px, 0)`;
    });
  });
});

/** @param {unknown} value @returns {string} */
function bytes(value) {
  if (value == null || !Number.isFinite(Number(value))) return "Unknown";
  let n = Number(value),
    i = 0;
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  while (n >= 1024 && i < 4) {
    n /= 1024;
    i++;
  }
  return (i ? n.toFixed(n < 10 ? 1 : 0) : n) + " " + units[i];
}
/** @param {number | undefined} used @param {number | undefined} total @returns {string} */
function capacity(used, total) {
  if (used == null || !total) return "Unknown";
  const [value, unit] = bytes(used).split(" ");
  const limit = bytes(total);
  return `${limit.endsWith(" " + unit) ? value : bytes(used)} / ${limit}`;
}
/** @param {number | null | undefined} used @param {number | null | undefined} total @returns {number | null} */
function percent(used, total) {
  return used != null && total != null && total > 0 ? Math.min(100, Math.max(0, (used / total) * 100)) : null;
}
/** @param {string | null | undefined} value @returns {string} */
function age(value) {
  if (!value || String(value).startsWith("0001")) return "Unknown";
  const seconds = Math.max(0, (Date.now() - new Date(value).getTime()) / 1000);
  if (!Number.isFinite(seconds)) return "Unknown";
  if (seconds < 60) return Math.floor(seconds) + "s";
  if (seconds < 3600) return Math.floor(seconds / 60) + "m";
  if (seconds < 86400)
    return (
      Math.floor(seconds / 3600) +
      "h " +
      Math.floor((seconds % 3600) / 60) +
      "m"
    );
  return Math.floor(seconds / 86400) + "d";
}
/** @param {string | null | undefined} value @returns {string} */
function date(value) {
  return !value || String(value).startsWith("0001")
    ? "Unknown"
    : new Date(value).toLocaleString();
}
/** @param {string | undefined} os @returns {string} */
function osName(os) {
  return (
    (/** @type {Record<string, string>} */ ({ darwin: "macOS", windows: "Windows", linux: "Linux" }))[os || ""] ||
    os ||
    "Unknown OS"
  );
}
/** @param {Machine} node @returns {string} */
function machineState(node) {
  if (node.contexts && node.contexts.length > 1) node = hostStatusContext(node);
  if (node.controlPending) return node.disabled ? "Disabling" : "Enabling";
  if (node.disabled) return "Disabled";
  if (node.status === "update") return "Updating";
  if (!node.online) return "Offline";
  if (node.status !== "summary" && node.status !== "ready") return "Online";
  if (node.leased) return "Reserved";
  return node.activeCount > 0 ? "Busy" : "Idle";
}
/** @param {Machine} node @returns {string} */
function statusDetail(node) {
  if (node.contexts && node.contexts.length > 1) node = hostStatusContext(node);
  if (node.status === "update")
    return (/** @type {Record<string, string>} */ ({ "awaiting-status": "Awaiting status", "reconnecting": "Reconnecting", "waiting-idle": "Waiting for idle", "waiting-gateway": "Waiting for gateway", "waiting-proxy": "Waiting for proxy", "checking-cache": "Checking local cache", "downloading": "Downloading", "staged": "Staged", "reserved": "Restart reserved", "restarting": "Restarting", "startup-refresh-required": "Startup refresh required" }))[node.updateState || ""] || "";
  if (!node.online)
    return age(node.lastSeen) === "Unknown"
      ? ""
      : "Seen " + age(node.lastSeen).split(" ")[0] + " ago";
  if (!["summary", "ready"].includes(node.status)) return "No health report";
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
/** @param {string | null | undefined} value @returns {value is string} */
function known(value) {
  return !!value && !String(value).startsWith("0001");
}
// Older nodes report only a total, so fall back to it without a breakdown.
/** @param {Machine} node @returns {string} */
function workSummary(node) {
  const w = node.work;
  if (!w) return node.activeCount + " active";
  const parts = [
    w.tasks && plural(w.tasks, "task"),
    w.exec && plural(w.exec, "exec session"),
    w.transfers && plural(w.transfers, "transfer"),
    w.other && plural(w.other, "operation"),
  ].filter(Boolean);
  return parts.join(" · ") || (tunnelCount(node) ? "Tunnels only" : "");
}
/** @param {Machine} node @returns {number} */
function tunnelCount(node) {
  return (node.tunnels?.forward || 0) + (node.tunnels?.reverse || 0);
}
/** @param {Machine} node @returns {number | null} */
function peerCount(node) {
  const r = node.connectionRoutes;
  return r ? r.direct + r.turn + r.relay + r.unknown : null;
}
/** @param {Machine} node @returns {string} */
function routeText(node) {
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
function tunnelText(node) {
  const t = node.tunnels;
  if (!t || !tunnelCount(node)) return "";
  return (
    [t.forward && t.forward + " forward", t.reverse && t.reverse + " reverse"]
      .filter(Boolean)
      .join(" · ") + (tunnelCount(node) === 1 ? " tunnel" : " tunnels")
  );
}
// Three fixed counters keep every row's shape stable as connections come and
// go: direct peers, relayed peers (TURN or gateway relay), and tunnels.
/** @param {Machine} node @returns {string} */
function connectionCell(node) {
  const r = node.online ? node.connectionRoutes : null,
    t = node.online ? node.tunnels : null;
  /** @param {string} iconName @param {string} label @param {number | null} value @param {string} title @returns {string} */
  const counter = (iconName, label, value, title) =>
    `<span class="counter${value ? "" : " zero"}" title="${esc(title)}">${icon(iconName)}<span class="sr-only">${label} </span>${value ?? "–"}</span>`;
  return `<div class="counters">${counter("direct", "Direct peers", r ? r.direct + r.unknown : null, r ? `Direct peers: ${r.direct}` + (r.unknown ? `, unknown route: ${r.unknown}` : "") : "Direct peers: not reported")}${counter("relay", "Relayed peers", r ? r.turn + r.relay : null, r ? `Relayed peers: ${r.turn} TURN, ${r.relay} gateway relay` : "Relayed peers: not reported")}${counter("tunnel", "Tunnels", t ? t.forward + t.reverse : null, t ? `Tunnels: ${t.forward} forward, ${t.reverse} reverse` : "Tunnels: not reported")}</div>`;
}
/** @param {Machine} node @returns {string} */
function platformText(node) {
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
// Older nodes do not report their execution context, so they get no tag.
/** @type {Record<string, [string, string]>} */
const runAsLabels = {
  system: ["System", "System service, starts at boot"],
  user: ["User", "User session, runs while signed in"],
};
/** @param {Machine} node @returns {string} */
function runAsTag(node) {
  const label = runAsLabels[node.runAs || ""];
  return label
    ? `<span class="context-tag" title="${label[1]}">${label[0]}</span>`
    : "";
}
// Configuration chips do not imply that a proxy or its gateway is reachable.
// Grouped rows include every context; drawers describe only their exact target.
/** @param {Machine} node @returns {string} */
function proxyChips(node) {
  const contexts = node.contexts || [node],
    gateway = state.snapshot?.gateway?.url,
    target = gateway ? "gateway " + gateway : "the gateway",
    hosts = contexts.filter((context) => context.proxyEndpoints?.length),
    clients = contexts.filter((context) => context.gatewayProxy?.url);
  /** @param {string} label @param {string[]} descriptions @returns {string} */
  const chip = (label, descriptions) => descriptions.length
    ? `<span class="context-tag proxy-tag" tabindex="0" title="${esc(descriptions.join("\n"))}">${label}</span>`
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
/** @param {number} count @param {string} noun @returns {string} */
function plural(count, noun) {
  return count + " " + noun + (count === 1 ? "" : "s");
}
/** @param {string} label @returns {string} */
function badge(label) {
  const kind = [
    "Idle",
    "Online",
    "Redeemed",
    "Active",
    "Enabled",
    "Complete",
  ].includes(label)
    ? "good"
    : [
          "Busy",
          "Reserved",
          "Updating",
          "Pending",
          "Disabling",
          "Enabling",
        ].includes(label)
      ? "warn"
      : ["Offline", "Revoked", "Disabled", "Failed"].includes(label)
        ? "bad"
        : "";
  return `<span class="badge ${kind}"><span class="status-dot"></span>${esc(label)}</span>`;
}
/** @param {number | null | undefined} value @param {string} label @returns {string} */
function meter(value, label) {
  if (value == null || !Number.isFinite(value))
    return '<span class="unknown">—<span class="sr-only">Unknown</span></span>';
  return `<div class="resource"><meter min="0" max="100" low="85" high="95" optimum="0" value="${Math.min(100, Math.max(0, value))}" aria-label="${esc(label)}"></meter><span>${Math.round(value)}%</span></div>`;
}
/** @param {string} title @param {string} description @param {string} [action] @returns {string} */
function empty(title, description, action = "") {
  return `<div class="empty"><strong>${esc(title)}</strong><p>${esc(description)}</p>${action}</div>`;
}
/** @param {string} title @param {string} body @param {string} [side] @returns {string} */
function panel(title, body, side = "") {
  return `<section class="panel"><div class="panel-heading"><h2>${title}</h2>${side}</div>${body}</section>`;
}
/** @param {string[]} headers @param {string[]} rows @param {string} [className] @returns {string} */
function table(headers, rows, className = "") {
  return `<div class="table-wrap" role="region" aria-label="Records" tabindex="0"><table class="${esc(className)}"><thead><tr>${headers
    .map((h) => `<th scope="col">${esc(h)}</th>`)
    .join("")}</tr></thead><tbody>${rows.join("")}</tbody></table></div>`;
}
/** @type {[string, string, string?][]} */
const machineColumns = [
  ["Machine", "name"],
  ["Actions", "actions"],
  ["Status", "status"],
  ["Connections", "peers"],
  ["CPU", "cpu", "cpu"],
  ["GPU/NPU", "gpu", "cpu"],
  ["Memory", "memory", "memory"],
  ["Disk", "disk", "disk"],
];
/** @param {string[]} rows @param {boolean} showGPUs @returns {string} */
function machineTable(rows, showGPUs) {
  const columns = machineColumns.filter(([, key]) => key !== "gpu" || showGPUs),
    tracks = columns.map(([, key]) => `<col class="${key}-track">`).join(""),
    head = columns
    .map(([label, key, resourceIcon]) => {
      if (key === "actions") return `<th scope="col"><span class="sr-only">${label}</span></th>`;
      const selected = state.sort === key;
      return `<th scope="col" aria-sort="${selected ? (state.descending ? "descending" : "ascending") : "none"}"><button class="sort-button${selected ? " sorted" : ""}" data-action="sort" data-sort="${key}">${resourceIcon ? icon(resourceIcon) : ""}${label}<span aria-hidden="true">${selected ? (state.descending ? "↓" : "↑") : "↕"}</span></button></th>`;
    })
    .join("");
  return `<div class="table-wrap machine-table${showGPUs ? " has-gpus" : ""}" role="region" aria-label="Machines" tabindex="0"><table><colgroup>${tracks}</colgroup><thead><tr>${head}</tr></thead><tbody>${rows.join("")}</tbody></table></div>`;
}

// An offline User selection can still show its online System companion's
// telemetry. Keep the selected identity for details, actions, and routing.
/** @param {Machine} node @returns {Machine} */
function machineMetricsContext(node) {
  if (!node.online && node.hybridRole === "user")
    return node.contexts?.find((context) => context.hybridRole === "system" && context.online) || node;
  return node;
}
/** @param {GPUInfo[] | undefined} gpus @returns {GPUInfo[]} */
function visibleGPUs(gpus) {
  return (gpus || []).filter((gpu) => ["discrete", "npu"].includes(gpu.kind || ""));
}
/** @param {GPUInfo[] | undefined} gpus @returns {number | null} */
function gpuMemoryUsage(gpus) {
  const values = visibleGPUs(gpus).map((gpu) => gpu.memoryUsedBytes == null ? null : percent(gpu.memoryUsedBytes, gpu.memoryTotalBytes)).filter(/** @returns {value is number} */ (value) => value != null && Number.isFinite(value));
  return values.length ? Math.max(...values) : null;
}
/** @param {GPUInfo[] | undefined} gpus @param {boolean} online @param {boolean} [metadata] @returns {string} */
function gpuResources(gpus, online, metadata = false) {
  gpus = visibleGPUs(gpus);
  if (!gpus.length) return meter(null, "GPU/NPU memory usage");
  return gpus.map((gpu) => {
    const used = online ? gpu.memoryUsedBytes : null,
      kind = gpu.kind === "npu" ? "NPU" : "GPU",
      memory = used == null ? null : percent(used, gpu.memoryTotalBytes),
      memoryText = gpu.memoryTotalBytes ? used == null ? bytes(gpu.memoryTotalBytes) + " total" : bytes(used) + " of " + bytes(gpu.memoryTotalBytes) : used == null ? "" : bytes(used) + " used";
    const reading = memory == null ? `<span class="muted">${kind} detected</span>` : meter(memory, kind + " memory usage for " + gpu.name);
    const resource = `<div class="gpu-usage" title="${esc(gpu.name)}">${reading}<small>${memoryText || "Memory unavailable"}</small>${online && gpu.usagePercent != null ? `<small class="gpu-compute">Compute ${Math.round(gpu.usagePercent)}%</small>` : ""}</div>`;
    return metadata ? `<dt>${kind} memory usage</dt><dd>${resource}</dd>` : resource;
  }).join("");
}
/** @template {Machine} T @param {T[]} nodes @returns {T[]} */
function sortedMachines(nodes) {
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
function machineOrderStorageKey() {
  return "control-machine-order:" + state.session?.role + ":" + state.session?.userId;
}
/** @returns {string[]} */
function loadMachineOrder() {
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
function machineOrderKey(node) {
  return node.hybridId && ["user", "system"].includes(node.hybridRole || "")
    ? "hybrid:" + node.hybridId : "node:" + node.id;
}
/** @template {Machine} T @param {T[]} nodes @returns {T[]} */
function customSortedMachines(nodes) {
  const positions = new Map(state.machineOrder.map((key, index) => [key, index]));
  return [...nodes].sort((a, b) =>
    (positions.get(machineOrderKey(a)) ?? positions.size) - (positions.get(machineOrderKey(b)) ?? positions.size) ||
    a.name.localeCompare(b.name, undefined, { sensitivity: "base" }) ||
    a.name.localeCompare(b.name) || a.id.localeCompare(b.id),
  );
}
/** @param {string[]} order @returns {void} */
function saveMachineOrder(order) {
  if (!state.session) return;
  try {
    if (order.length) localStorage.setItem(machineOrderStorageKey(), JSON.stringify(order));
    else localStorage.removeItem(machineOrderStorageKey());
  } catch {
    throw new Error("Browser storage is unavailable. The machine order was not saved.");
  }
  state.machineOrder = order;
  state.sort = order.length ? "custom" : "name";
  state.descending = false;
  render();
}
/** @returns {string[]} */
function visibleMachineKeys() {
  return [.../** @type {NodeListOf<HTMLElement>} */ (document.querySelectorAll(".machine-table tbody tr"))]
    .map((row) => row.dataset.orderKey || "");
}
/**
 * Reorder only the visible slots, retaining hidden hosts in their positions.
 * Reconcile the frozen display with the newest snapshot before saving.
 * @param {string} key @param {string} target @param {boolean} after
 * @param {string[]} visible @param {string[]} order @returns {void}
 */
function moveMachine(key, target, after, visible, order) {
  const current = customSortedMachines(groupedMachines(state.snapshot?.nodes || [])).map(machineOrderKey),
    present = new Set(current);
  if (key === target || !present.has(key) || !present.has(target)) return;
  const slots = visible.filter((entry) => present.has(entry)),
    moved = slots.filter((entry) => entry !== key),
    index = moved.indexOf(target);
  if (!slots.includes(key) || index < 0) return;
  moved.splice(index + Number(after), 0, key);
  if (moved.every((entry, i) => entry === slots[i])) return;
  const visibleSet = new Set(slots),
    original = new Set(order),
    full = [...order.filter((entry) => present.has(entry)), ...current.filter((entry) => !original.has(entry))];
  let next = 0;
  try {
    saveMachineOrder(full.map((entry) => visibleSet.has(entry) ? moved[next++] : entry));
    toast("Machine order saved");
  } catch (error) {
    toast(errorMessage(error));
    render();
  }
}
/** @returns {void} */
function cancelMachineDrag() {
  const drag = machineDrag;
  if (!drag) return;
  machineDrag = null;
  cancelAnimationFrame(drag.frame);
  drag.preview?.remove();
  drag.placeholder?.remove();
  for (const row of drag.rows) row.element.style.removeProperty("transform");
  drag.handle.closest("tr")?.classList.remove("machine-dragging");
  document.body.classList.remove("reordering-machines");
  if (drag.handle.hasPointerCapture(drag.pointerId))
    drag.handle.releasePointerCapture(drag.pointerId);
}
/** @returns {void} */
function positionMachineDrag() {
  const drag = machineDrag;
  if (!drag?.active) return;
  const scroller = $(".content-scroll"),
    viewport = scroller.getBoundingClientRect(),
    table = $(".machine-table").getBoundingClientRect(),
    source = drag.rows.find((row) => row.key === drag.key),
    first = drag.rows[0],
    last = drag.rows[drag.rows.length - 1];
  if (!source || !first || !last) return;
  const valid = drag.x >= Math.max(table.left, viewport.left) &&
    drag.x <= Math.min(table.right, viewport.right) &&
    drag.y >= Math.max(first.top - scroller.scrollTop, viewport.top) &&
    drag.y <= Math.min(last.top + last.height - scroller.scrollTop, viewport.bottom),
    remaining = drag.rows.filter((row) => row !== source);
  // Use the original row midpoints, not the shifted rows under the pointer.
  // Otherwise opening the gap can change its own target on the next frame.
  let index = valid ? remaining.findIndex((row) =>
    drag.y < row.top + row.height / 2 - scroller.scrollTop,
  ) : -1;
  if (valid && index < 0) index = remaining.length;
  drag.target = valid ? (remaining[index] || remaining[remaining.length - 1])?.element || null : null;
  drag.after = index === remaining.length;
  let top = first.top;
  for (let i = 0; i < index; i++) top += remaining[i].height;
  if (index !== drag.index) {
    if (valid) {
      const arranged = [...remaining];
      arranged.splice(index, 0, source);
      let nextTop = first.top;
      for (const row of arranged) {
        row.element.style.transform = `translateY(${nextTop - row.top}px)`;
        nextTop += row.height;
      }
    } else {
      for (const row of drag.rows) row.element.style.removeProperty("transform");
    }
    drag.index = index;
  }
  if (drag.placeholder) {
    drag.placeholder.hidden = !valid;
    drag.placeholder.style.left = Math.max(table.left, viewport.left) + "px";
    drag.placeholder.style.width = Math.min(table.right, viewport.right) - Math.max(table.left, viewport.left) + "px";
    drag.placeholder.style.top = top - scroller.scrollTop + "px";
    drag.placeholder.style.height = source.height + "px";
    // Keep the slot inside the scroll viewport, including during auto-scroll.
    drag.placeholder.style.clipPath = `inset(${Math.max(0, viewport.top - top + scroller.scrollTop)}px 0 ${Math.max(0, top - scroller.scrollTop + source.height - viewport.bottom)}px 0)`;
    drag.placeholder.dataset.position = String(index + 1);
    $("small", drag.placeholder).textContent = `Position ${index + 1} of ${drag.rows.length}`;
  }
  if (drag.preview) {
    drag.preview.style.left = Math.max(8, Math.min(drag.x + 16, innerWidth - drag.preview.offsetWidth - 8)) + "px";
    drag.preview.style.top = Math.max(8, Math.min(drag.y + 12, innerHeight - drag.preview.offsetHeight - 8)) + "px";
  }
}
/** @returns {void} */
function scrollMachineDrag() {
  const drag = machineDrag;
  if (!drag?.active) return;
  const scroller = $(".content-scroll"),
    box = scroller.getBoundingClientRect();
  if (drag.x >= box.left && drag.x <= box.right && drag.y >= box.top && drag.y <= box.bottom) {
    const distance = drag.y < box.top + 48 ? drag.y - box.top - 48 :
      drag.y > box.bottom - 48 ? drag.y - box.bottom + 48 : 0;
    scroller.scrollTop += Math.max(-16, Math.min(16, distance / 3));
  }
  positionMachineDrag();
  drag.frame = requestAnimationFrame(scrollMachineDrag);
}
document.addEventListener("pointerdown", (event) => {
  suppressMachineClick = false;
  if (!(event.target instanceof Element) || !event.isPrimary || event.button !== 0 || machineDrag) return;
  const handle = event.target.closest(".machine-drag-handle");
  if (!(handle instanceof HTMLButtonElement)) return;
  event.preventDefault();
  closeRowMenu();
  handle.focus({ preventScroll: true });
  handle.setPointerCapture(event.pointerId);
  const scrollTop = $(".content-scroll").scrollTop,
    rows = [.../** @type {NodeListOf<HTMLElement>} */ (document.querySelectorAll(".machine-table tbody tr"))]
      .map((element) => {
        const box = element.getBoundingClientRect();
        return { element, key: element.dataset.orderKey || "", top: box.top + scrollTop, height: box.height };
      });
  machineDrag = {
    pointerId: event.pointerId, handle, key: handle.dataset.orderKey || "",
    startX: event.clientX, startY: event.clientY, x: event.clientX, y: event.clientY,
    active: false, target: null, after: false, preview: null, placeholder: null, rows, index: -1, frame: 0,
    visible: visibleMachineKeys(),
    order: sortedMachines(groupedMachines(state.snapshot?.nodes || [])).map(machineOrderKey),
  };
});
document.addEventListener("pointermove", (event) => {
  const drag = machineDrag;
  if (!drag || drag.pointerId !== event.pointerId) return;
  drag.x = event.clientX;
  drag.y = event.clientY;
  if (!drag.active && Math.hypot(drag.x - drag.startX, drag.y - drag.startY) >= 5) {
    drag.active = true;
    drag.handle.closest("tr")?.classList.add("machine-dragging");
    document.body.classList.add("reordering-machines");
    const preview = document.createElement("div");
    preview.className = "machine-drag-preview";
    preview.setAttribute("aria-hidden", "true");
    preview.textContent = drag.handle.closest("tr")?.querySelector(".machine-name")?.textContent || "";
    document.body.append(preview);
    drag.preview = preview;
    const placeholder = document.createElement("div"),
      label = document.createElement("strong"),
      position = document.createElement("small");
    placeholder.className = "machine-drop-placeholder";
    placeholder.setAttribute("aria-hidden", "true");
    label.textContent = "Drop " + preview.textContent + " here";
    placeholder.append(label, position);
    document.body.append(placeholder);
    drag.placeholder = placeholder;
    drag.frame = requestAnimationFrame(scrollMachineDrag);
  }
  positionMachineDrag();
});
document.addEventListener("pointerup", (event) => {
  const drag = machineDrag;
  if (!drag || drag.pointerId !== event.pointerId) return;
  drag.x = event.clientX;
  drag.y = event.clientY;
  positionMachineDrag();
  const target = drag.target?.dataset.orderKey;
  suppressMachineClick = true;
  cancelMachineDrag();
  if (drag.active && target) moveMachine(drag.key, target, drag.after, drag.visible, drag.order);
  render();
  find(`.machine-drag-handle[data-order-key="${CSS.escape(drag.key)}"]`)?.focus({ preventScroll: true });
});
document.addEventListener("click", (event) => {
  if (!suppressMachineClick || event.detail === 0) return;
  suppressMachineClick = false;
  event.preventDefault();
  event.stopImmediatePropagation();
}, true);
document.addEventListener("pointercancel", (event) => {
  if (machineDrag?.pointerId !== event.pointerId) return;
  cancelMachineDrag();
  render();
});
document.addEventListener("lostpointercapture", (event) => {
  if (machineDrag?.pointerId !== event.pointerId) return;
  cancelMachineDrag();
  render();
});
document.addEventListener("keydown", (event) => {
  if (event.key === "Escape" && machineDrag) {
    event.preventDefault();
    suppressMachineClick = true;
    cancelMachineDrag();
    render();
    return;
  }
  if (!(event.target instanceof HTMLButtonElement) ||
      !event.target.matches(".machine-drag-handle") || !event.altKey ||
      !["ArrowUp", "ArrowDown"].includes(event.key)) return;
  event.preventDefault();
  const key = event.target.dataset.orderKey || "",
    visible = visibleMachineKeys(),
    index = visible.indexOf(key),
    after = event.key === "ArrowDown",
    target = visible[index + (after ? 1 : -1)];
  if (target) moveMachine(key, target, after, visible,
    sortedMachines(groupedMachines(state.snapshot?.nodes || [])).map(machineOrderKey));
  find(`.machine-drag-handle[data-order-key="${CSS.escape(key)}"]`)?.focus({ preventScroll: true });
});

/** @param {Machine[]} nodes @param {boolean} showGPUs @returns {string[]} */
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
      (/** @type {Record<string, string>} */ ({ darwin: "laptop", windows: "windows", linux: "gateway" }))[n.os] ||
      "machine";
    return `<tr data-id="${esc(n.id)}" data-order-key="${esc(machineOrderKey(n))}">
      <td class="name-column"><div class="machine-cell">
        <button type="button" class="os-icon machine-drag-handle" data-action="drag-machine" data-order-key="${esc(machineOrderKey(n))}" aria-label="Reorder ${esc(n.name)}" aria-keyshortcuts="Alt+ArrowUp Alt+ArrowDown" title="Drag to reorder. Keyboard: Alt+Up or Alt+Down.">${icon(platformIcon)}</button>
        <div class="machine-text"><div class="machine-title"><button class="machine-name" data-action="details" data-id="${esc(n.id)}" title="${esc(n.targetName || n.name)}">${esc(n.name)}</button>${contextChips(n)}${proxyChips(n)}</div>
          <small>${esc(osName(n.os))} · ${esc(n.system?.arch || n.software?.arch || "Unknown")}<span class="machine-version" title="${esc(version)}"> · ${esc(version)}</span></small>
        </div></div></td>
      <td class="machine-actions"><button class="icon-button machine-menu-button" data-action="machine-menu" data-id="${esc(n.id)}" aria-label="Actions for ${esc(n.name)}" aria-haspopup="menu" aria-controls="machine-menu" aria-expanded="false">${icon("more")}</button></td>
      <td class="status-column">${badge(machineState(n))}${detail ? `<small>${esc(detail)}</small>` : ""}</td>
      <td class="resource-column connection-column" data-label="Connections">${connectionCell(metrics)}</td>
      <td class="resource-column cpu-column" data-label="CPU">${meter(sys?.cpuUsagePercent, "CPU utilization")}${metrics.system?.logicalCPUs ? `<small>${plural(metrics.system.logicalCPUs, "core")}</small>` : ""}</td>
      ${gpuColumn}
      <td class="resource-column memory-column" data-label="Memory">${meter(memory, "Memory utilization")}${memory == null ? "" : `<small>${capacity(sys.memoryUsedBytes, sys.memoryTotalBytes)}</small>`}</td>
      <td class="resource-column disk-column" data-label="Disk">${meter(diskPercent, "Disk utilization")}${diskPercent == null ? "" : `<small>${capacity(disk.usedBytes, disk.totalBytes)}</small>`}</td>
    </tr>`;
  });
}
/** @param {Machine[]} nodes @returns {MachineGroup[]} */
function groupedMachines(nodes) {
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
/** @param {Machine} node @returns {string} */
function contextChips(node) {
  if (!node.hybridId) return runAsTag(node);
  return [...(node.contexts || [node])]
    .sort((a, b) => (a.hybridRole === "user" ? -1 : 1) - (b.hybridRole === "user" ? -1 : 1))
    .map((context) => {
      const detail = context.status === "update"
        ? ["Updating", statusDetail(context)].filter(Boolean).join(" · ")
        : context.online ? "Online" : "Offline";
      return `<button class="context-tag context-choice${detail === "Offline" ? " offline" : ""}" data-action="context" data-id="${esc(context.id)}" aria-pressed="${node.id === context.id}" aria-description="${esc(detail)}" title="${esc(context.name)} · ${esc(detail)}${context.hybridRole === "system" ? " · For operations requiring elevation" : " · Default execution context"}"><span>${context.hybridRole === "user" ? "User" : "System"}</span></button>`;
    })
    .join("");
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
  ["busy", "Busy"],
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
    case "busy":
      return ["Busy", "Reserved"].includes(machineState(n));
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
  })).filter(({key, count}) => key !== "updating" || count || state.filter === key);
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
      `Machines <span class="machine-count">${rows.length}</span>`,
      body,
      all.length
        ? `<a href="#machines" data-action="filter-machines" data-filter="all">${all.length > rows.length ? "View all " + all.length : "All machines"}${icon("arrow")}</a>`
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
  /** @param {string} name @param {string} resourceIcon @param {number | null | undefined} value @param {string} text @returns {string} */
  const metric = (name, resourceIcon, value, text) =>
    `<div class="gateway-metric"><div class="metric-heading"><span class="resource-label">${icon(resourceIcon)}${esc(name)}</span><strong>${esc(text)}</strong></div>${value == null ? '<div class="metric-empty" aria-hidden="true"></div>' : meter(value, name)}</div>`;
  return `<section class="gateway-card" aria-label="Gateway health">
    <div class="gateway-identity" title="${esc(g.url || location.host)}">${icon("gateway")}<strong>Gateway</strong><small>${facts.join(" · ")}</small></div>
    <div class="gateway-metrics" title="${sampled === "Unknown" ? "Sample time unknown" : "Sampled " + esc(sampled) + " ago"}">
      ${metric("CPU", "cpu", sys.cpuUsagePercent, sys.cpuUsagePercent == null ? "Unknown" : Math.round(sys.cpuUsagePercent) + "%")}
      ${metric("Memory", "memory", percent(sys.memoryUsedBytes, sys.memoryTotalBytes), capacity(sys.memoryUsedBytes, sys.memoryTotalBytes))}
      ${metric("State disk", "disk", percent(disk?.usedBytes, disk?.totalBytes), capacity(disk?.usedBytes, disk?.totalBytes))}
    </div></section>`;
}
/** @returns {string} */
function renderOverview() {
  const raw = state.snapshot?.nodes || [],
    nodes = groupedMachines(raw),
    online = nodes.filter((n) => inState(n, "online")).length,
    offline = nodes.filter((n) => inState(n, "offline")).length,
    updating = nodes.filter((n) => inState(n, "updating")).length,
    reported = raw.filter(
      (n) => n.online && ["summary", "ready"].includes(n.status),
    );
  const work = reported.reduce((sum, n) => sum + n.activeCount, 0),
    active = groupedMachines(reported.filter((n) => n.activeCount > 0)).length;
  // A connected host can also be updating. Only offline hosts count as outages.
  const restarting = nodes.length - online - offline;
  return `<div class="overview-summary">
    <section class="fleet-summary" aria-label="Fleet status">
      <div class="availability">
        <div class="availability-links">
          <a class="stat online" href="#machines" data-action="filter-machines" data-filter="online"><span class="stat-value">${online}</span> of ${nodes.length}<span class="sr-only"> machines</span> online</a>
          <a class="stat${offline ? " bad" : ""}" href="#machines" data-action="filter-machines" data-filter="offline"><span class="stat-value">${offline}</span> offline</a>
        </div>
        <div class="availability-bar" aria-hidden="true">
          ${online ? `<svg width="${percent(online, nodes.length)}%" class="online"></svg>` : ""}
          ${restarting ? `<svg width="${percent(restarting, nodes.length)}%" class="restarting"></svg>` : ""}
          ${offline ? `<svg width="${percent(offline, nodes.length)}%" class="offline"></svg>` : ""}
        </div>
        ${updating ? `<a class="stat warn-text" href="#machines" data-action="filter-machines" data-filter="updating"><span class="stat-value">${updating}</span> updating</a>` : ""}
      </div>
      <a class="stat workload" href="#machines" data-action="filter-machines" data-filter="busy">
        ${icon("activity")}<span>${work} active ${work === 1 ? "operation" : "operations"}<small>Across ${plural(active, "machine")}</small></span>
      </a>
    </section>
    ${gatewayPanel()}
  </div>${machinePanel(true)}`;
}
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
      ? `<button class="secondary compact" data-action="details" data-id="${esc(i.redeemedId)}">Open machine</button>`
      : "";
  return status === "Pending"
    ? `<button class="secondary compact" data-action="revoke-invite" data-id="${esc(i.id)}">Revoke</button>`
    : "";
}
// Pairing comes from invitation metadata, never from a machine-name suffix.
/** @param {Invitation[]} items @returns {Invitation[]} */
function groupInvitations(items) {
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
function renderInvitations(items) {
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
    return `<tr><td><strong>${esc(i.name || "Target hostname")}</strong>${i.autoName ? '<small class="muted"> · Automatic name</small>' : ""}${i.gatewayProxy ? `<small class="muted"> · Via ${esc(proxyWorkerName(i.gatewayProxy))} at ${esc(i.gatewayProxy.url)}</small>` : ""}</td><td>${esc(osName(i.asset?.os))}</td><td>${badge(status)}</td><td>${esc(startup[i.serviceMode] || i.serviceMode || "Platform default")}</td><td class="muted">${esc(date(i.expiresAt))}</td><td class="action-column">${inviteAction(i, status)}</td></tr>`;
  });
  return panel(
    "Installation invitations",
    rows.length
      ? table(["Machine", "Platform", "Status", "Startup", "Expires", ""], rows)
      : empty(
          "No invitations yet",
          "Create a one-time command to install a worker.",
        ),
    `<div class="row-actions">${clearable(groups).length ? '<button class="secondary compact" data-action="clear-invites">Clear history</button>' : ""}<button class="secondary compact" data-action="add">${icon("plus")}Add machine</button></div>`,
  );
}
/** @param {FleetKey[]} keys @returns {string} */
function renderKeys(keys) {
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
/** @param {LockCredential} key @returns {string} */
function accessKeyName(key) {
  return key.role === "user" && key.name === "account" ? "Fleet account key" : key.name;
}
/** @param {FleetUser[]} items @returns {string} */
function renderUsers(items) {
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
/** @param {UpdateResult} result @returns {string} */
function renderUpdates(result) {
  const d = result.deployment;
  const body = d
    ? `<dl class="metadata padded"><dt>Selected version</dt><dd>${esc(d.manifest?.version)}</dd><dt>Phase</dt><dd>${badge(d.phase === "complete" ? "Complete" : d.phase === "failed" ? "Failed" : d.phase)}</dd><dt>Gateway</dt><dd>${esc(result.gatewayUpdate?.state || d.gatewayState || "Staging")}${result.gatewayUpdate?.relayCarriers ? `, ${esc(result.gatewayUpdate.relayCarriers)} relay carrier(s) pending` : ""}</dd><dt>Source</dt><dd>${esc(d.source)}</dd><dt>Updated</dt><dd>${esc(date(d.updatedAt))}</dd><dt>Deployment ID</dt><dd class="mono">${esc(d.id)}</dd></dl>${d.error ? `<p class="form-error padded">${esc(d.error)}</p>` : ""}`
    : empty(
        "No selected deployment",
        "Publish a bundle through the CLI or check for a stable release.",
      );
  const deferred = new Set(d?.deferred || []);
  const acknowledgments = { ...result.nodes };
  for (const id of deferred) acknowledgments[id] ||= {};
  const rows = Object.entries(acknowledgments).map(([id, s]) => {
    const name = state.snapshot?.nodes.find((n) => n.id === id)?.name;
    const progress = result.nodeProgress?.[id] || s.state;
    // The operator's fleet snapshot omits other fleets. Use the same global
    // observation as progress, even when the machine has no visible name.
    const admission = deferred.has(id) ? "unknown" : result.nodeAdmission?.[id];
    const label = admission === "paused" ? "Paused" : admission === "open" ? "Open" : "Unknown";
    return `<tr><td>${name ? `<strong>${esc(name)}</strong><small class="mono muted id-line">${esc(id.slice(0, 16))}</small>` : `<span class="mono">${esc(id)}</span>`}</td><td>${esc(s.software?.version)}</td><td>${deferred.has(id) ? "Deferred, awaiting confirmation" : esc(progress || "Awaiting status")}</td><td>${label}</td><td${s.error ? "" : ' class="muted"'}>${esc(s.error || "None")}</td></tr>`;
  });
  return (
    panel(
      "Managed software",
      body,
      '<button class="secondary compact" data-action="check-release">Check for release</button>',
    ) +
    `<p class="notice">Idle nodes update independently, up to two contexts at a time. Busy nodes remain pending. The gateway separately waits for relay traffic to drain. ${deferred.size ? `${deferred.size} offline participant(s) deferred; they will update when they reconnect. ` : ""}Publish development bundles with <code>control update push DIR</code>. Browser access does not bypass binary verification or maintenance admission.</p>` +
    (rows.length
      ? panel(
          "Node acknowledgments",
          table(["Machine", "Version", "State", "Admission", "Error"], rows),
        )
      : "")
  );
}
// Access lock. Enforcement is evaluated against the browser clock between
// polls so an elapsed pause is never presented as still lifting the lock. The
// gateway remains authoritative; this view only explains its reported state.
/** @param {ConsoleSession} session @returns {Promise<LockView>} */
async function loadLockView(session) {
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
function renderLock(view) {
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
          if (state.busy) pendingRefresh = true;
          else refresh();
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
/** @type {Record<string, [string, string]>} */
const auditActions = {
  "session.signin": ["Signed in", "good"],
  "session.signin_failed": ["Sign-in failed", "bad"],
  "session.signout": ["Signed out", ""],
  "key.create": ["Created key", "good"],
  "key.rename": ["Renamed key", ""],
  "key.revoke": ["Revoked key", "bad"],
  "key.reactivate": ["Reactivated key", "warn"],
  "key.remove": ["Removed revoked key", ""],
  "invitation.create": ["Created invitation", "good"],
  "invitation.revoke": ["Revoked invitation", "bad"],
  "invitation.clear": ["Cleared invitation history", ""],
  "audit.clear": ["Cleared activity log", "warn"],
  "machine.enroll": ["Enrolled machine", "good"],
  "machine.rename": ["Renamed machine", ""],
  "machine.labels": ["Changed machine labels", ""],
  "machine.enable": ["Enabled machine", "good"],
  "machine.disable": ["Disabled machine", "warn"],
  "machine.unregister": ["Unregistered machine", "bad"],
  "machine.wake": ["Sent wake packet", ""],
  "machine.startup": ["Requested startup context", ""],
  "machine.secrets.set": ["Set worker secret", ""],
  "machine.secrets.delete": ["Deleted worker secret", ""],
  "account.create": ["Created account", "good"],
  "account.disable": ["Disabled account", "bad"],
  "account.password": ["Set browser password", ""],
  "update.publish": ["Published update", "warn"],
  "update.check": ["Checked for release", ""],
  "gateway.backup": ["Backed up gateway database", "warn"],
  "vault.enable": ["Enabled fleet lock", "good"],
  "vault.lock": ["Locked fleet", "good"],
  "vault.disable": ["Disabled fleet lock", "warn"],
  "vault.unlock": ["Disabled fleet lock", "warn"],
  "vault.pause": ["Paused fleet lock", "warn"],
  "vault.allow": ["Added lock allowance", ""],
  "vault.revoke": ["Revoked lock allowance", ""],
  "vault.profile_label": ["Changed saved client name", ""],
  "vault.gateway": ["Changed operator lock", "warn"],
};
/** @param {number} [before] @returns {`audit?${string}`} */
function auditPath(before = 0) {
  const query = new URLSearchParams({ limit: "100" });
  if (state.auditCategory) query.set("category", state.auditCategory);
  if (before) query.set("before", String(before));
  return `audit?${query}`;
}
let auditGeneration = 0;
// Polling adds newer events above the pages already loaded.
/** @param {AuditPage} data @returns {AuditPage} */
function mergeAudit(data) {
  const current = state.auxiliary?.page === "activity" ? state.auxiliary.data : null;
  if (!current?.events?.length) return data;
  const newest = current.events[0].id;
  // No overlap: keep a continuous page with its own cursor, not a hidden gap.
  if (data.next && data.next > newest) {
    auditGeneration++;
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
  const operator = state.session?.role === "superuser",
    data = state.auxiliary?.page === "activity" ? state.auxiliary.data : null,
    categories = [
      ["", "All activity"],
      ["session", "Sign-ins"],
      ["key", "Keys"],
      ["invitation", "Invitations"],
      ["machine", "Machines"],
      ["account", "Accounts"],
      ["vault", "Access lock"],
      ...(operator ? [["update", "Updates"]] : []),
    ];
  const rows = (data?.events || []).map((e) => {
    const [label, tone] = auditActions[e.action] || [e.action, ""];
    return `<tr><td class="muted" title="${esc(date(e.at))}">${esc(stamp(e.at))}</td><td><span class="badge ${tone}"><span class="status-dot"></span>${esc(label)}</span>${e.detail ? `<small class="muted cell-detail">${esc(e.detail)}</small>` : ""}</td><td${e.targetId ? ` title="${esc(e.targetId)}"` : ""}>${e.target ? `<strong>${esc(e.target)}</strong>` : '<span class="muted">—</span>'}</td><td><span>${esc(e.actor || "Unknown")}</span><small class="muted cell-detail">${esc(e.via)}${e.keyId && e.keyId !== "superuser" ? " · " + esc(e.keyId.slice(0, 12)) : ""}</small></td><td class="mono muted">${esc(e.sourceIp || "—")}</td>${operator ? `<td class="muted">${esc(e.userId === "legacy" ? "Operator" : e.fleet || e.userId)}</td>` : ""}</tr>`;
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
  return `<section class="panel"><div class="table-tools"><select id="audit-category" class="filter" aria-label="Filter activity">${categories.map(([value, text]) => `<option value="${value}" ${value === state.auditCategory ? "selected" : ""}>${text}</option>`).join("")}</select><span class="result-count">${data ? plural(data.events.length, "event") + (data.next ? " loaded" : "") : ""}</span><span class="audit-actions">${data?.events.length ? '<button class="secondary compact" data-action="clear-audit">Clear log</button>' : ""}</span></div>${body}<div class="audit-footer">${data?.next ? '<button class="secondary compact" data-action="audit-more">Load older</button>' : ""}</div></section>`;
}
/** @returns {string} */
function renderAccount() {
  if (!state.session) return "";
  return `<section class="panel content-card"><h2>Browser password</h2><p>Signed in as ${esc(state.session.username)}. Changing your password signs out every browser session for this login. CLI keys stay unchanged.</p><form id="account-form"><label>Current password<input name="currentPassword" type="password" autocomplete="current-password" required maxlength="1024"></label><label>New password<input name="password" type="password" autocomplete="new-password" required minlength="12" maxlength="1024"></label><label>Confirm new password<input name="confirm" type="password" autocomplete="new-password" required minlength="12" maxlength="1024"></label><p class="field-help">Use at least 12 characters. Spaces and password managers are supported.</p><p class="form-error" role="alert"></p><button class="primary" type="submit">Change password</button></form></section>`;
}

/** @returns {void} */
function render() {
  if (!state.session) return;
  // Polling may update the snapshot, but cannot replace a captured drag handle.
  if (machineDrag) return;
  const content = $("#page-content");
  const active = document.activeElement;
  let focusSelector = "";
  /** @type {[number | null, number | null] | undefined} */
  let selection;
  if (active instanceof HTMLElement && content.contains(active)) {
    if (active.id) focusSelector = "#" + CSS.escape(active.id);
    else if (active.dataset.action) {
      focusSelector = `[data-action="${CSS.escape(active.dataset.action)}"]`;
      if (active.dataset.id)
        focusSelector += `[data-id="${CSS.escape(active.dataset.id)}"]`;
      if (active.dataset.orderKey)
        focusSelector += `[data-order-key="${CSS.escape(active.dataset.orderKey)}"]`;
      if (active.dataset.sort)
        focusSelector += `[data-sort="${CSS.escape(active.dataset.sort)}"]`;
      if (active.dataset.filter)
        focusSelector += `[data-filter="${CSS.escape(active.dataset.filter)}"]`;
    } else if (active.getAttribute("href"))
      focusSelector = `a[href="${CSS.escape(active.getAttribute("href") || "")}"]`;
    if (active instanceof HTMLInputElement && active.id === "machine-search")
      selection = [active.selectionStart, active.selectionEnd];
  }
  if (state.page === "overview")
    content.innerHTML = state.snapshot
      ? renderOverview()
      : empty("Loading your fleet", "Waiting for the gateway snapshot.");
  if (state.page === "machines") {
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
  if (state.page === "activity") {
    if (!find("#audit-category", content)) content.innerHTML = renderActivity();
    else {
      // Keep the filter control alive across polling, as on the Machines page.
      const template = document.createElement("template");
      template.innerHTML = renderActivity();
      for (const selector of [
        ".table-wrap, .empty",
        ".result-count",
        ".audit-actions",
        ".audit-footer",
      ]) {
        $(selector, content).replaceWith($(selector, template.content));
      }
    }
  }
  if (state.page === "events") renderEventsPage(content);
  if (state.page === "account") content.innerHTML = renderAccount();
  if (["invitations", "keys", "users", "updates", "lock"].includes(state.page)) {
    const auxiliary = state.auxiliary;
    if (!auxiliary || auxiliary.page !== state.page)
      content.innerHTML = empty("Loading", "Fetching current records from the gateway.");
    else switch (auxiliary.page) {
      case "invitations": content.innerHTML = renderInvitations(auxiliary.data); break;
      case "keys": content.innerHTML = renderKeys(auxiliary.data); break;
      case "users": content.innerHTML = renderUsers(auxiliary.data); break;
      case "updates": content.innerHTML = renderUpdates(auxiliary.data); break;
      case "lock": content.innerHTML = renderLock(auxiliary.data); break;
    }
  }
  enhanceSelects(content);
  content.setAttribute("aria-busy", "false");
  const replacement = focusSelector && find(focusSelector, content);
  if (replacement) {
    replacement.focus({ preventScroll: true });
    if (selection && replacement instanceof HTMLInputElement) replacement.setSelectionRange(...selection);
  }
  syncRowMenu();
}
/** @param {string} value @returns {string} */
function clock(value) {
  return new Date(value).toLocaleTimeString([], {
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}
/** @param {string} message @returns {void} */
function banner(message) {
  state.stale = !!message;
  updateFreshness();
  $("#stale-banner").hidden = !message;
  $("#stale-banner").textContent =
    message && state.updatedAt
      ? message + " Last update " + clock(state.updatedAt) + "."
      : message;
}
/** @returns {void} */
function updateFreshness() {
  const indicator = $("#freshness"),
    time = age(state.updatedAt);
  indicator.hidden = time === "Unknown" || state.page === "account";
  if (indicator.hidden || !state.updatedAt) return;
  const elapsed = Date.now() - Date.parse(state.updatedAt);
  indicator.title = `Updated ${time} ago`;
  indicator.textContent = elapsed < 10000 ? "" : indicator.title;
  indicator.classList.toggle("delayed", elapsed > 30000);
}
setInterval(() => {
  if (state.session && !document.hidden) updateFreshness();
}, 1000);
/** @param {boolean} [manual] @returns {Promise<void>} */
async function refresh(manual = false) {
  // Hidden tabs pause polling unless desktop notifications are on, but the
  // first load after sign-in still runs.
  // A console opened in a background tab would otherwise show an empty fleet
  // until it is first shown.
  if (!state.session || state.busy || (document.hidden && !manual && state.snapshot && !desktopNotices())) return;
  state.busy = true;
  const page = state.page,
    session = state.session,
    generation = auditGeneration,
    button = $("[data-action=refresh]");
  if (manual) button.classList.add("spinning");
  try {
    const snapshot = await api("status");
    if (session !== state.session) return;
    state.snapshot = snapshot;
    syncNotices(manual);
    updateInstallationProxies();
    $("#nav-count").textContent = String(groupedMachines(snapshot.nodes).length);
    $("#gateway-host").textContent = snapshot.gateway?.url || location.host;
    $("#gateway-host").title = $("#gateway-host").textContent;
    /** @type {Auxiliary | null} */
    let auxiliary = null;
    switch (page) {
      case "invitations": auxiliary = {page, data: await api("fleet/installations")}; break;
      case "keys": auxiliary = {page, data: await api("fleet/keys")}; break;
      case "users": auxiliary = {page, data: await api("admin/users")}; break;
      case "updates": auxiliary = {page, data: await api("admin/updates")}; break;
      case "lock": auxiliary = {page, data: await loadLockView(session)}; break;
      case "activity":
        if (generation !== auditGeneration) return;
        auxiliary = {page, data: await api(auditPath())};
        break;
    }
    if (session !== state.session) return;
    if (auxiliary && page === state.page && generation === auditGeneration)
      state.auxiliary = auxiliary.page === "activity"
        ? {page: "activity", data: mergeAudit(auxiliary.data)} : auxiliary;
    if (state.invitation && $("#dialog").open) await updateInvitation();
    if (state.startupChange && $("#dialog").open) {
      const node = snapshot.nodes.find((n) => n.id === state.startupChange?.id);
      $("#startup-progress").textContent =
        node?.online && node.runAs === "system"
          ? node.name + " is online in System context. You can close this dialog."
          : Date.now() - state.startupChange.startedAt > 60000
            ? "System startup was not confirmed. Inspect the machine and startup-change.log before using the local recovery command. No automatic retry was made."
            : "Waiting for the machine to reconnect and report System context…";
    }
    if (session === state.session && state.details) refreshMachineDetails();
    if (session !== state.session || page !== state.page || generation !== auditGeneration) return;
    if (machineDrag) return;
    // Resource refreshes preserve focus. Never replace an in-progress password form.
    if (page !== "account") {
      render();
      state.updatedAt = snapshot.observedAt;
    }
    banner("");
  } catch (error) {
    if (session === state.session && generation === auditGeneration) banner(errorMessage(error));
  } finally {
    state.busy = false;
    // Keep fast manual refreshes visible as one short turn of the icon.
    if (manual) setTimeout(() => button.classList.remove("spinning"), 500);
    if (pendingRefresh) {
      pendingRefresh = false;
      queueMicrotask(() => refresh());
    }
  }
}
/** @returns {void} */
function navigate() {
  if (!state.session) return;
  cancelMachineDrag();
  closeRowMenu();
  let page = location.hash.slice(1) || "overview";
  if (
    !pages[page] ||
    (["users", "updates"].includes(page) && state.session.role !== "superuser")
  )
    page = "overview";
  if (state.page === "events" && page !== "events") leaveEventsPage();
  state.page = page;
  auditGeneration++;
  state.auxiliary = null;
  state.updatedAt = null;
  banner("");
  const title = pages[page];
  $("#page-title").textContent = title;
  // Refresh never re-renders the password form, so it has nothing to update there.
  $("[data-action=refresh]").hidden = page === "account";
  // Invitations carries its own Add machine button in the panel heading.
  $(".heading-actions [data-action=add]").hidden = ![
    "overview",
    "machines",
  ].includes(page);
  document.title = "Control · " + title;
  /** @type {NodeListOf<HTMLElement>} */ (document.querySelectorAll("[data-page]")).forEach((a) => {
    a.classList.toggle("active", a.dataset.page === page);
    if (a.dataset.page === page) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  });
  $(".content-scroll").scrollTop = 0;
  render();
  // A previous page's request cannot prevent the new page fetching its data.
  if (state.busy) pendingRefresh = true;
  else refresh();
}
let pendingRefresh = false;
window.addEventListener("hashchange", navigate);

// Machine and key rows share a popover outside the table so it stays visible
// through table refreshes. For a modal drawer, move it inside the dialog.
/** @type {{id: string, action: string, drawer: boolean} | null} */
let rowMenuTarget = null;
let rowMenuOpenedAt = 0;
/** @returns {HTMLElement | null} */
function rowMenuSource() {
  if (!rowMenuTarget) return null;
  const {action, drawer, id} = rowMenuTarget;
  const scope = action === "key-menu" ? ".keys-table" : drawer ? ".drawer-actions" : ".machine-table";
  return find(`${scope} [data-action="${action}"][data-id="${CSS.escape(id)}"]`);
}
/** @param {boolean} [restoreFocus] @returns {void} */
function closeRowMenu(restoreFocus = false) {
  const menu = $("#machine-menu");
  if (!menu.matches(":popover-open")) return;
  const source = rowMenuSource();
  menu.hidePopover();
  if (restoreFocus) source?.focus({ preventScroll: true });
}
/** @param {Machine} node @param {boolean} drawer @returns {string} */
function machineMenuItems(node, drawer) {
  /** @param {string} action @param {string} label @param {boolean} [danger] @returns {string} */
  const item = (action, label, danger = false) =>
    `<button role="menuitem" tabindex="-1" class="menu-item${danger ? " destructive" : ""}" data-action="${action}" data-id="${esc(node.id)}">${label}</button>`;
  const startup = canChangeStartup(node) ? item("startup", "Startup context") : "",
    secrets = node.online && !node.disabled ? item("worker-secrets", "Secrets") : "",
    proxy = item("worker-proxy", "Gateway proxy"),
    separator = '<div role="separator" class="menu-separator"></div>';
  return drawer
    ? secrets + startup + proxy + separator + item("unregister", "Unregister", true)
    : item("details", "View details") +
      item("rename", "Rename") +
      secrets +
      startup +
      proxy +
      (!node.online && node.wakeVia ? item("wake", "Wake") : "") +
      item("toggle", node.disabled ? "Enable" : "Disable") +
      separator +
      item("unregister", "Unregister", true);
}
/** @param {FleetKey} key @param {FleetKey[]} keys @returns {string} */
function keyMenuItems(key, keys) {
  const target = `data-id="${esc(key.id)}" data-name="${esc(accessKeyName(key))}" data-role="${esc(key.role)}"`;
  /** @param {string} action @param {string} label @param {boolean} [danger] @param {string} [disabledReason] @returns {string} */
  const item = (action, label, danger = false, disabledReason = "") =>
    `<button role="menuitem" tabindex="-1" class="menu-item${danger ? " destructive" : ""}" data-action="${action}" ${target}${disabledReason ? ` disabled title="${esc(disabledReason)}"` : ""}>${label}</button>`;
  const reason = key.role === "user" && keys.some((k) => k.role === "user" && !k.revoked) ? "Revoke the active account key first" : "";
  return item("rename-key", "Rename") + (key.revoked
    ? item("reactivate-key", "Reactivate", false, reason) + '<div role="separator" class="menu-separator"></div>' + item("remove-key", "Remove", true)
    : item("revoke-key", "Revoke", true));
}
/** @returns {void} */
function syncRowMenu() {
  const menu = $("#machine-menu");
  if (!menu.matches(":popover-open")) return;
  const target = rowMenuTarget, source = rowMenuSource();
  if (!target || !source) return closeRowMenu();
  let html, name;
  if (target.action === "key-menu") {
    const keys = state.auxiliary?.page === "keys" ? state.auxiliary.data : [];
    const key = keys.find((k) => k.id === target.id);
    if (!key || key.gatewayConfigured) return closeRowMenu();
    html = keyMenuItems(key, keys);
    name = accessKeyName(key);
  } else {
    const node = state.snapshot?.nodes.find((n) => n.id === target.id);
    if (!node) return closeRowMenu();
    html = machineMenuItems(node, target.drawer);
    name = node.name;
  }
  if (menu.innerHTML !== html) {
    const focused = menu.contains(document.activeElement),
      action = document.activeElement instanceof HTMLElement ? document.activeElement.dataset.action : "";
    menu.innerHTML = html;
    if (focused)
      (
        find(`[data-action="${action}"]:not(:disabled)`, menu) || $("[role=menuitem]", menu)
      ).focus();
  }
  menu.setAttribute("aria-label", "Actions for " + name);
  const trigger = target.action === "details" ? find(".machine-menu-button", source.closest("tr") || source) : source;
  trigger?.setAttribute("aria-expanded", "true");
}
/** @param {HTMLElement} source @param {{x: number, y: number}} [point] @returns {void} */
function openRowMenu(source, point) {
  closeRowMenu();
  document
    .querySelectorAll("[popover]:popover-open")
    .forEach((popover) => { if (popover instanceof HTMLElement) popover.hidePopover(); });
  rowMenuTarget = {
    id: source.dataset.id || "",
    action: source.dataset.action || "",
    drawer: !!source.closest(".drawer-actions"),
  };
  const menu = $("#machine-menu"),
    box = source.getBoundingClientRect();
  (rowMenuTarget.drawer ? $("#dialog") : document.body).append(menu);
  menu.showPopover();
  rowMenuOpenedAt = performance.now();
  syncRowMenu();
  if (!menu.matches(":popover-open")) return;
  menu.style.left =
    Math.max(
      8,
      Math.min(point?.x ?? (source.dataset.action === "key-menu" ? box.right - menu.offsetWidth : box.left), innerWidth - menu.offsetWidth - 8),
    ) + "px";
  menu.style.top =
    Math.max(
      8,
      Math.min(point?.y ?? box.bottom + 4, innerHeight - menu.offsetHeight - 8),
    ) + "px";
  $("[role=menuitem]", menu).focus({ preventScroll: true });
}
$("#machine-menu").addEventListener("beforetoggle", (event) => {
  if (event.newState !== "closed") return;
  document
    .querySelectorAll('[aria-controls="machine-menu"][aria-expanded="true"]')
    .forEach((button) => button.setAttribute("aria-expanded", "false"));
});
// Backdrop events target the dialog itself, as do clicks on its inner padding.
/** @param {MouseEvent} event @returns {boolean} */
function onBackdrop(event) {
  if (event.target !== $("#dialog")) return false;
  const box = $("#dialog").getBoundingClientRect();
  return event.clientX < box.left || event.clientX >= box.right ||
    event.clientY < box.top || event.clientY >= box.bottom;
}
let backdropPress = false;
// Native light-dismiss can close a context menu on its opening right-button
// release. Use a manual popover and dismiss only on a new primary press outside.
document.addEventListener(
  "pointerdown",
  (event) => {
    // The first press outside a nested menu dismisses just that menu.
    backdropPress = event.button === 0 && !event.ctrlKey && onBackdrop(event) &&
      !find("#dialog :popover-open");
    if (
      event.button !== 0 ||
      event.ctrlKey ||
      (event.target instanceof Element && event.target.closest('#machine-menu, [aria-controls="machine-menu"]'))
    )
      return;
    closeRowMenu();
  },
  true,
);
$("#machine-menu").addEventListener("pointermove", () => {
  delete document.documentElement.dataset.keyboard;
});
$("#machine-menu").addEventListener("keydown", (event) => {
  const items = [.../** @type {NodeListOf<HTMLElement>} */ ($("#machine-menu").querySelectorAll("[role=menuitem]:not(:disabled)"))],
    index = document.activeElement instanceof HTMLElement ? items.indexOf(document.activeElement) : -1,
    moves = /** @type {Record<string, number>} */ ({
      ArrowDown: (index + 1) % items.length,
      ArrowUp: (index + items.length - 1) % items.length,
      Home: 0,
      End: items.length - 1,
    });
  if (event.key in moves) {
    event.preventDefault();
    items[moves[event.key]].focus();
  } else if (event.key === "Escape" || event.key === "Tab") {
    if (event.key === "Escape") event.preventDefault();
    closeRowMenu(true);
  }
});
document.addEventListener("contextmenu", (event) => {
  if (!(event.target instanceof Element)) return;
  const row = event.target.closest(".machine-table tbody tr");
  if (!row || event.shiftKey) return;
  event.preventDefault();
  openRowMenu($(".machine-name", row), {
    x: event.clientX,
    y: event.clientY,
  });
});
document.addEventListener("keydown", (event) => {
  if (!(event.target instanceof Element)) return;
  const source = event.target.closest('.machine-name, [aria-controls="machine-menu"]');
  if (!(source instanceof HTMLElement)) return;
  if (
    event.key === "ContextMenu" ||
    (event.shiftKey && event.key === "F10") ||
    (source.getAttribute("aria-haspopup") === "menu" &&
      ["ArrowDown", "ArrowUp"].includes(event.key))
  ) {
    event.preventDefault();
    openRowMenu(source);
    if (event.key === "ArrowUp")
      $("#machine-menu [role=menuitem]:last-child").focus();
  }
});
document.addEventListener(
  "scroll",
  (event) => {
    // Scrolling a drawer action into view can queue a scroll event before its
    // click opens the menu. Only a new scroll should dismiss that menu.
    if (event.timeStamp < rowMenuOpenedAt) return;
    if (!(event.target instanceof Node) || !$("#machine-menu").contains(event.target)) closeRowMenu();
  },
  true,
);
window.addEventListener("resize", () => {
  closeRowMenu();
  if (machineDrag) {
    cancelMachineDrag();
    render();
  }
});
document.addEventListener("input", (event) => {
  if (!(event.target instanceof HTMLInputElement) || event.target.id !== "machine-search") return;
  state.search = event.target.value;
  const start = event.target.selectionStart;
  render();
  $("#machine-search").focus();
  $("#machine-search").setSelectionRange(start, start);
});
document.addEventListener("change", (event) => {
  if (event.target instanceof HTMLSelectElement && event.target.id === "machine-state") {
    state.filter = event.target.value;
    render();
  }
  if (event.target instanceof HTMLSelectElement && event.target.id === "audit-category") {
    state.auditCategory = event.target.value;
    auditGeneration++;
    state.auxiliary = null;
    state.updatedAt = null;
    banner("");
    render();
    if (state.busy) pendingRefresh = true;
    else refresh();
  }
});

// Styled listbox over a hidden native select. The select stays the source of
// truth for form data and filters; the button and popover only present it.
let selectCount = 0;
/** @param {ParentNode} root @returns {void} */
function enhanceSelects(root) {
  /** @type {NodeListOf<EnhancedSelect>} */ (root.querySelectorAll("select")).forEach((select) => {
    // The narrow Machines layout uses the phone's own picker.
    if (select.id === "machine-state") return;
    if (select.syncListbox) {
      select.syncListbox();
      return;
    }
    const id = "listbox-" + ++selectCount,
      options = [...select.options],
      name =
        select.getAttribute("aria-label") ||
        select.closest("label")?.firstChild?.textContent?.trim() ||
        "";
    const trigger = document.createElement("button");
    trigger.type = "button";
    trigger.className =
      "select-trigger" + (select.classList.contains("filter") ? " filter" : "");
    trigger.setAttribute("aria-haspopup", "listbox");
    trigger.setAttribute("aria-expanded", "false");
    trigger.setAttribute("aria-controls", id);
    trigger.innerHTML = `<span class="select-value"></span>${icon("chevron")}`;
    const list = document.createElement("div");
    list.id = id;
    list.className = "select-list";
    list.setAttribute("role", "listbox");
    list.setAttribute("aria-label", name);
    list.tabIndex = -1;
    list.popover = "auto";
    list.innerHTML = options
      .map(
        (option, i) =>
          `<div role="option" id="${id}-${i}" class="select-option" data-value="${esc(option.value)}">${esc(option.textContent)}${icon("check")}</div>`,
      )
      .join("");
    select.classList.add("native-select");
    select.tabIndex = -1;
    select.setAttribute("aria-hidden", "true");
    select.before(trigger);
    select.after(list);
    let active = 0,
      closedAt = 0;
    const items = [...list.children];
    /** @param {number} index @returns {void} */
    const highlight = (index) => {
      active = Math.max(0, Math.min(items.length - 1, index));
      items.forEach((item, i) => item.classList.toggle("active", i === active));
      list.setAttribute("aria-activedescendant", items[active].id);
      items[active].scrollIntoView({ block: "nearest" });
    };
    select.syncListbox = () => {
      const current = select.selectedIndex;
      $(".select-value", trigger).textContent = options[current]?.textContent || "";
      trigger.setAttribute(
        "aria-label",
        name + ": " + (options[current]?.textContent || ""),
      );
      items.forEach((item, i) =>
        item.setAttribute("aria-selected", String(i === current)),
      );
    };
    /** @param {number} index @returns {void} */
    const choose = (index) => {
      list.hidePopover();
      trigger.focus();
      if (select.selectedIndex !== index) {
        select.selectedIndex = index;
        select.dispatchEvent(new Event("change", { bubbles: true }));
      }
      select.syncListbox?.();
    };
    trigger.addEventListener("click", () => {
      // A click on the trigger first light-dismisses an open list; don't reopen it.
      if (performance.now() - closedAt > 250) open();
    });
    trigger.addEventListener("keydown", (event) => {
      if (!["ArrowDown", "ArrowUp"].includes(event.key)) return;
      event.preventDefault();
      open();
    });
    // Measure the shown list before paint. It scrolls only when neither side
    // of the trigger has room, and opens upward when that side has more.
    const open = () => {
      list.showPopover();
      const box = trigger.getBoundingClientRect();
      list.style.maxHeight = "none";
      list.style.minWidth = box.width + "px";
      const natural = list.offsetHeight,
        below = innerHeight - box.bottom - 16,
        above = box.top - 16,
        up = natural > below && above > below,
        height = Math.min(natural, up ? above : below);
      list.style.maxHeight = height + "px";
      list.style.top = (up ? box.top - 4 - height : box.bottom + 4) + "px";
      list.style.left =
        Math.max(12, Math.min(box.left, innerWidth - list.offsetWidth - 12)) +
        "px";
    };
    list.addEventListener("beforetoggle", (event) => {
      trigger.setAttribute("aria-expanded", String(event.newState === "open"));
      if (event.newState === "closed") closedAt = performance.now();
    });
    list.addEventListener("toggle", (event) => {
      if (event.newState !== "open") return;
      highlight(select.selectedIndex);
      list.focus({ preventScroll: true });
    });
    list.addEventListener("click", (event) => {
      if (!(event.target instanceof Element)) return;
      const item = event.target.closest("[role=option]");
      if (item) choose(items.indexOf(item));
    });
    list.addEventListener("pointermove", (event) => {
      if (!(event.target instanceof Element)) return;
      const item = event.target.closest("[role=option]");
      if (item && items.indexOf(item) !== active)
        highlight(items.indexOf(item));
    });
    list.addEventListener("keydown", (event) => {
      const moves = /** @type {Record<string, number>} */ ({
        ArrowDown: active + 1,
        ArrowUp: active - 1,
        Home: 0,
        End: items.length - 1,
      });
      if (event.key in moves) highlight(moves[event.key]);
      else if (event.key === "Enter" || event.key === " ") choose(active);
      else if (event.key === "Tab") list.hidePopover();
      else if (event.key.length === 1) {
        // Type-ahead jumps to the next option starting with the typed letter.
        const letter = event.key.toLowerCase(),
          next = items.findIndex(
            (item, i) =>
              i > active && (item.textContent || "").toLowerCase().startsWith(letter),
          );
        const first = items.findIndex((item) =>
          (item.textContent || "").toLowerCase().startsWith(letter),
        );
        if (next >= 0 || first >= 0) highlight(next >= 0 ? next : first);
      } else return;
      if (event.key !== "Tab") event.preventDefault();
    });
    select.syncListbox();
  });
}

/** @type {ReturnType<typeof setTimeout> | undefined} */
let toastTimer;
/** @param {string} message @param {{label: string, run: () => void}} [action] @returns {void} */
function toast(message, action) {
  clearTimeout(toastTimer);
  $("#toast").textContent = message;
  if (action) {
    const button = document.createElement("button");
    button.textContent = action.label;
    button.addEventListener("click", () => {
      $("#toast").hidden = true;
      action.run();
    });
    $("#toast").append(button);
  }
  $("#toast").hidden = false;
  toastTimer = setTimeout(() => {
    $("#toast").hidden = true;
  }, action ? 8000 : 5000);
}
/** @type {HTMLFormElement | null} */
let pendingIssuance = null;
// Compare to native defaults at dismissal time. Reverting an edit makes the
// form clean again, without keeping a second copy of entered credentials.
/** @returns {boolean} */
function dialogHasEdits() {
  if (find("#label-rows [data-label-change]")) return true;
  for (const field of $("#dialog-body").querySelectorAll("input, textarea, select")) {
    if (field instanceof HTMLSelectElement) {
      const initial = [...field.options].find((option) => option.defaultSelected) || field.options[0];
      if (field.selectedIndex !== (initial?.index ?? -1)) return true;
    } else if (field instanceof HTMLInputElement && ["checkbox", "radio"].includes(field.type)) {
      if (field.checked !== field.defaultChecked) return true;
    } else if (field instanceof HTMLInputElement || field instanceof HTMLTextAreaElement) {
      if (field.validity.badInput || field.value !== field.defaultValue) return true;
    }
  }
  return false;
}
$("#dialog").addEventListener("click", (event) => {
  // A drag that starts in the panel and ends outside must not dismiss it.
  if (!backdropPress || !onBackdrop(event)) return;
  backdropPress = false;
  if (find('#dialog-body :is([aria-busy="true"], [data-save-entry]:disabled, #secret-value)') || dialogHasEdits()) return;
  closeDialog();
});
/** @param {boolean} [force] @returns {void} */
function closeDialog(force = false) {
  if (!force && pendingIssuance?.isConnected) return;
  pendingIssuance = null;
  closeRowMenu();
  state.invitation = null;
  state.startupChange = null;
  state.details = null;
  $("#dialog").close();
  $("#dialog-body").replaceChildren();
}
$("#dialog").addEventListener("cancel", (event) => {
  event.preventDefault();
  closeDialog();
});
/** @param {string} title @param {string} html @param {string} [className] @returns {void} */
function dialog(title, html, className = "") {
  backdropPress = false;
  closeRowMenu();
  // Any other dialog replaces the drawer; machineDetails sets this again.
  state.details = null;
  $("#dialog").className = className;
  $("#dialog-title").textContent = title;
  $("#dialog-body").innerHTML = html;
  enhanceSelects($("#dialog-body"));
  if (!$("#dialog").open) $("#dialog").showModal();
  const first = find(
    "#dialog-body input:not([readonly]):not([disabled]), #dialog-body .select-trigger, #dialog-body textarea:not([readonly]):not([disabled])",
  );
  (first || $("#dialog-title")).focus({ preventScroll: true });
}
/** @param {string} title @param {string} html @param {(fields: Record<string, string>, current: () => boolean) => Promise<boolean | void>} handler @param {string} [label] @param {boolean} [danger] @param {string} [className] @param {boolean} [issuance] @returns {void} */
function formDialog(title, html, handler, label = "Save", danger = false, className = "", issuance = false) {
  dialog(
    title,
    `<form id="modal-form">${html}<p class="form-error" role="alert"></p><div class="form-actions"><button type="button" data-action="close" class="secondary">Cancel</button><button type="submit" class="${danger ? "danger" : "primary"}">${esc(label)}</button></div></form>`,
    className,
  );
  $("#modal-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const form = $("#modal-form"),
      button = $("button[type=submit]", form),
      errorBox = $(".form-error", form);
    const session = state.session,
      current = () => session === state.session && form.isConnected;
    if (button.disabled) return;
    const fields = formFields(form);
    button.disabled = true;
    form.setAttribute("aria-busy", "true");
    if (issuance) {
      pendingIssuance = form;
      $("button[data-action=close]", form).disabled = true;
    }
    errorBox.textContent = "";
    try {
      const keep = await handler(fields, current);
      if (current()) {
        if (pendingIssuance === form) pendingIssuance = null;
        if (keep !== false) closeDialog();
      }
      if (session === state.session) {
        // A poll already in flight may predate this change; read again after it.
        if (state.busy) pendingRefresh = true;
        else refresh();
      }
    } catch (error) {
      if (!current()) return;
      errorBox.textContent = errorMessage(error);
      if (
        error instanceof Error && "status" in error && error.status === 409 &&
        error.message === "name has an existing invitation" &&
        !find("#force-confirm", form)
      ) {
        const confirmation = document.createElement("label");
        confirmation.className = "force-confirm";
        confirmation.innerHTML =
          '<input id="force-confirm" name="force" type="checkbox">Retract the existing pending invitation. Its installation URL will stop working immediately.';
        errorBox.before(confirmation);
      }
    } finally {
      if (pendingIssuance === form) pendingIssuance = null;
      if (issuance) $("button[data-action=close]", form).disabled = false;
      button.disabled = false;
      form.removeAttribute("aria-busy");
    }
  });
}

// Encrypt in the browser. Neither plaintext values nor private keys are sent to
// the gateway, persisted in browser storage, or placed in HTML attributes.
/** @param {Machine} node @param {string} name @param {string} value @param {string} publicKey @returns {Promise<SecretEnvelope>} */
async function encryptWorkerSecret(node, name, value, publicKey) {
  const encode = /** @param {ArrayBuffer | Uint8Array<ArrayBuffer>} bytes */ (bytes) => btoa(String.fromCharCode(...new Uint8Array(bytes))),
    decode = /** @param {string} text */ (text) => Uint8Array.from(atob(text), (c) => c.charCodeAt(0)),
    text = new TextEncoder(),
    plain = text.encode(value);
  if (!plain.length || plain.length > 4096 || value.includes("\0"))
    throw new Error("The value must contain 1 to 4096 UTF-8 bytes without NUL.");
  if (!crypto.subtle)
    throw new Error("Encrypted secret entry requires HTTPS and Web Crypto support.");
  try {
    const pair = await crypto.subtle.generateKey({ name: "ECDH", namedCurve: "P-256" }, false, ["deriveBits"]),
      recipient = await crypto.subtle.importKey("raw", decode(publicKey), { name: "ECDH", namedCurve: "P-256" }, false, []),
      shared = new Uint8Array(await crypto.subtle.deriveBits({ name: "ECDH", public: recipient }, pair.privateKey, 256));
    /** @type {CryptoKey} */
    let material;
    try {
      material = await crypto.subtle.importKey("raw", shared, "HKDF", false, ["deriveKey"]);
    } finally {
      shared.fill(0);
    }
    const key = await crypto.subtle.deriveKey(
        { name: "HKDF", hash: "SHA-256", salt: new Uint8Array(), info: text.encode("control-secrets-v1\0" + node.id) },
        material, { name: "AES-GCM", length: 256 }, false, ["encrypt"],
      ),
      id = [...crypto.getRandomValues(new Uint8Array(16))].map((b) => b.toString(16).padStart(2, "0")).join(""),
      expiresAt = Math.floor(Date.now() / 1000) + 30,
      nonce = crypto.getRandomValues(new Uint8Array(12)),
      additionalData = text.encode(["control-secrets-v1", node.id, name, id, expiresAt].join("\0")),
      ciphertext = await crypto.subtle.encrypt({ name: "AES-GCM", iv: nonce, additionalData }, key, plain);
    return { id, expiresAt, key: encode(await crypto.subtle.exportKey("raw", pair.publicKey)), nonce: encode(nonce), ciphertext: encode(ciphertext) };
  } finally {
    plain.fill(0);
  }
}

/** @param {Machine} node @param {Element} [source] @returns {Promise<void>} */
async function workerSecrets(node, source) {
  const session = state.session;
  const result = await api(`fleet/nodes/${encodeURIComponent(node.id)}/secrets`);
  if (state.session !== session || (source && !source.isConnected)) return;
  dialog(
    "Secrets on " + node.name,
    `<p>Values cannot be viewed. New and replacement values are encrypted to this worker before leaving your browser. Updated records the last local secret change, not application-side rotation.</p><div class="secrets-toolbar"><span class="muted">${result.secrets.length} ${result.secrets.length === 1 ? "secret" : "secrets"}</span><button class="icon-button" data-action="secret-set" data-id="${esc(node.id)}" aria-label="Add secret" title="Add secret">${icon("plus")}</button></div><div class="table-wrap" tabindex="0" role="region" aria-label="Secret metadata"><table class="secret-table"><thead><tr><th scope="col">Name</th><th scope="col">Updated</th><th scope="col">Actions</th></tr></thead><tbody>${result.secrets.map((entry) => `<tr><td class="mono">${esc(entry.name)}</td><td>${esc(date(entry.updatedAt))}</td><td><div class="secret-row-actions"><button class="icon-button" data-action="secret-set" data-id="${esc(node.id)}" data-name="${esc(entry.name)}" aria-label="Replace ${esc(entry.name)}" title="Replace secret">${icon("edit")}</button><button class="icon-button destructive" data-action="secret-delete" data-id="${esc(node.id)}" data-name="${esc(entry.name)}" aria-label="Delete ${esc(entry.name)}" title="Delete secret">${icon("trash")}</button></div></td></tr>`).join("") || '<tr><td colspan="3">No secrets defined.</td></tr>'}</tbody></table></div>`,
    "machine-drawer secrets-drawer",
  );
}

/** @param {Machine} node @param {string} [name] @returns {Promise<void>} */
async function setWorkerSecret(node, name = "") {
  // Check access and fetch the current process's key before asking for a value.
  const session = state.session;
  const result = await api(`fleet/nodes/${encodeURIComponent(node.id)}/secrets`);
  if (state.session !== session) return;
  if (!CSS.supports("-webkit-text-security", "disc"))
    throw new Error("This browser cannot mask secret entry safely. Use control secrets set NAME --node WORKER in your terminal.");
  dialog(
    (name ? "Replace secret on " : "Add secret on ") + node.name,
    `<div id="secret-editor" role="group" aria-label="Worker secret entry" data-1p-ignore data-lpignore="true" data-bwignore><p>The value is write-only and encrypted to this worker. A failed or interrupted request is never retried automatically. Replacing a name takes effect on its next use.</p><label for="entry-reference">Secret name</label><textarea id="entry-reference" data-entry="reference" rows="1" wrap="off" aria-multiline="false" required maxlength="128" autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false" data-1p-ignore data-lpignore="true" data-bwignore${name ? " readonly" : ""}>${esc(name)}</textarea><label for="entry-content">Secret value</label><textarea id="entry-content" data-entry="content" rows="1" wrap="off" aria-multiline="false" class="masked-secret" required maxlength="4096" autocomplete="off" autocapitalize="off" autocorrect="off" spellcheck="false" data-1p-ignore data-lpignore="true" data-bwignore></textarea><p class="form-error" role="alert"></p><div class="form-actions"><button type="button" data-cancel-entry class="secondary">Cancel</button><button type="button" class="primary" data-save-entry>${name ? "Replace secret" : "Save secret"}</button></div></div>`,
    "machine-drawer secrets-drawer",
  );
  // Safari treats CSS-masked HTML inputs, including search inputs, as password
  // fields. These textarea-backed editors remain strictly one line high, without
  // wrapping or resize handles. No login form or name attributes are present.
  const editor = $("#secret-editor"),
    reference = $("#entry-reference", editor),
    content = $("#entry-content", editor),
    save = $("button[data-save-entry]", editor),
    errorBox = $(".form-error", editor);
  $("[data-cancel-entry]", editor).addEventListener("click", async () => {
    reference.value = "";
    content.value = "";
    // Remove entry controls immediately so late encryption/write completions
    // cannot submit or replace the view after cancellation.
    dialog("Secrets on " + node.name, '<p id="secret-list-loading" role="status">Loading secrets…</p>', "machine-drawer secrets-drawer");
    const loading = $("#secret-list-loading");
    try {
      await workerSecrets(node, loading);
    } catch {
      if (!loading.isConnected || state.session !== session) return;
      dialog("Secrets on " + node.name,
        `<p>The secrets list could not be refreshed.</p><div class="form-actions"><button type="button" class="secondary" data-action="worker-secrets" data-id="${esc(node.id)}">Reload secrets</button></div>`,
        "machine-drawer secrets-drawer");
    }
  });
  for (const field of [reference, content]) {
    field.addEventListener("beforeinput", (event) => {
      if (event.inputType === "insertLineBreak" || event.inputType === "insertParagraph") event.preventDefault();
    });
    field.addEventListener("keydown", (event) => {
      if (event.key === "Enter" && !event.isComposing) event.preventDefault();
    });
  }
  reference.addEventListener("input", () => reference.setCustomValidity(""));
  content.addEventListener("input", () => content.setCustomValidity(""));
  save.addEventListener("click", async () => {
    if (save.disabled) return;
    reference.setCustomValidity(/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/.test(reference.value)
      ? "" : "Use 1 to 128 letters, digits, dots, underscores or hyphens, starting with a letter or digit.");
    content.setCustomValidity(/[\r\n]/.test(content.value) ? "Use a single-line value here. For multiline credentials, use the CLI." : "");
    if (!reference.reportValidity() || !content.reportValidity()) return;
    const entryName = reference.value;
    let value = content.value;
    content.value = "";
    save.disabled = true;
    errorBox.textContent = "";
    let saved = false;
    try {
      const envelope = await encryptWorkerSecret(node, entryName, value, result.key);
      value = "";
      if (!editor.isConnected || state.session !== session) return;
      await api(`fleet/nodes/${encodeURIComponent(node.id)}/secrets/${encodeURIComponent(entryName)}`, "PUT", envelope);
      if (!editor.isConnected || state.session !== session) return;
      toast("Secret saved on " + node.name + ". Its value cannot be retrieved.");
      saved = true;
      await workerSecrets(node, editor);
      refresh();
    } catch (error) {
      if (!editor.isConnected || state.session !== session) return;
      if (saved) {
        // The write succeeded. Offer only a read retry, never a second write.
        dialog("Secrets on " + node.name,
          `<p>The secret was saved, but the list could not be refreshed. Reload the list to inspect its metadata.</p><div class="form-actions"><button type="button" class="secondary" data-action="worker-secrets" data-id="${esc(node.id)}">Reload secrets</button></div>`,
          "machine-drawer secrets-drawer");
      } else {
        errorBox.textContent = errorMessage(error);
      }
    } finally {
      value = "";
      save.disabled = false;
    }
  });
}
/** @param {string} title @param {string} value @param {string} description @returns {void} */
function showSecret(title, value, description) {
  dialog(
    title,
    `<p>${esc(description)}</p><pre class="secret-area" id="secret-value"></pre><div class="form-actions"><button data-action="close" class="secondary">Done</button><button data-action="copy" class="primary">Copy</button></div>`,
  );
  $("#secret-value").textContent = value;
}
/** @param {string} title @param {string} message @param {() => Promise<unknown>} handler @param {string} [label] @param {string} [className] @returns {void} */
function confirmAction(title, message, handler, label = "Confirm", className = "") {
  formDialog(
    title,
    `<p>${esc(message)}</p>`,
    async (_fields, current) => {
      await handler();
      if (current()) toast("Action completed");
    },
    label,
    true,
    className,
  );
}
/** @param {Machine} node @returns {boolean} */
function canChangeStartup(node) {
  return (
    (node.runAs === "user" && ["linux", "darwin", "windows"].includes(node.os)) ||
    (node.runAs === "system" && !node.hybridId && !node.disabled && !node.controlPending && ["linux", "darwin"].includes(node.os))
  );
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
/** @returns {void} */
function addMachine() {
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
function updateInstallationProxies() {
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
/** @returns {Machine[]} */
function proxyWorkers() {
  return (state.snapshot?.nodes || []).filter((n) => n.proxyEndpoints?.length);
}
// A managed listener on standby is selectable: the invitation activates it.
/** @param {Machine} n @returns {ProxyEndpointStatus[]} */
function readyEndpoints(n) {
  return n.online && !n.disabled ? (n.proxyEndpoints || []).filter((e) => e.state === "ready" || (e.managed === true && e.state === "standby")) : [];
}
/** @param {ProxyDependents | undefined} d @returns {string} */
function dependentsText(d) {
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
function proxyWorkerName(proxy) {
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
function proxyFields(workers, ready) {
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
function proxySection(n) {
  const endpoints = n.proxyEndpoints || [];
  if (!endpoints.length) return "";
  return `<section class="drawer-section"><h3>Gateway proxy</h3><dl class="metadata">${endpoints.map((e) => `<dt>${esc(e.interface || "Endpoint")}</dt><dd><span class="mono">${esc(e.url)}</span><small class="muted">${e.managed ? "managed · " : ""}${esc(e.state)}${e.checkedAt ? " · checked " + esc(age(e.checkedAt)) + " ago" : ""}${e.error ? " · " + esc(e.error) : ""}${esc(dependentsText(e.dependents))}</small></dd>`).join("")}</dl><button class="secondary" data-action="worker-proxy" data-id="${esc(n.id)}">Proxy settings</button></section>`;
}
/** @returns {Promise<void>} */
async function updateInvitation() {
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
    proxyTags = proxyChips(n);
  return (
    `<div class="drawer-status">${badge(machineState(n))}${detail ? `<span class="muted">${esc(detail)}</span>` : ""}</div>${proxyTags ? `<div class="proxy-tags">${proxyTags}</div>` : ""}<section class="drawer-section"><h3>Resources</h3><dl class="metadata"><dt>CPU utilization</dt><dd>${meter(live.cpuUsagePercent, "CPU utilization")}</dd>${visibleGPUs(sys.gpus).length ? gpuResources(sys.gpus, n.online, true) : ""}<dt>Memory usage</dt><dd>${meter(memory, "Memory utilization")}${sys.memoryTotalBytes ? `<small class="muted">${memory == null ? bytes(sys.memoryTotalBytes) + " total" : bytes(live.memoryUsedBytes) + " of " + bytes(live.memoryTotalBytes)}</small>` : ""}</dd><dt>Disk usage</dt><dd>${
      (live.disks || [])
        .filter((disk) => disk.totalBytes > 0)
        .map(
          (disk, _, disks) => {
            const showPath = disks.length > 1 || disk.path !== "/";
            return `<div class="disk-usage">${meter(percent(disk.usedBytes, disk.totalBytes), "Disk utilization for " + disk.path)}<small class="muted">${bytes(disk.usedBytes)} of ${bytes(disk.totalBytes)}${showPath && disk.path ? ` · ${esc(disk.path)}` : ""}</small></div>`;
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
function machineDetails(id) {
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
function refreshMachineDetails() {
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
document.addEventListener("submit", async (event) => {
  if (!(event.target instanceof HTMLFormElement) || event.target.id !== "account-form") return;
  event.preventDefault();
  const form = event.target,
    fields = formFields(form),
    button = $("button[type=submit]", form),
    errorBox = $(".form-error", form);
  const session = state.session;
  errorBox.textContent = "";
  if (fields.password !== fields.confirm) {
    errorBox.textContent = "Passwords do not match.";
    return;
  }
  button.disabled = true;
  try {
    await api("console/password", "PUT", {
      currentPassword: fields.currentPassword,
      password: fields.password,
    });
    if (session !== state.session || !form.isConnected) return;
    showLogin();
    toast("Password changed. Sign in with your new password.");
  } catch (error) {
    if (session === state.session && form.isConnected) errorBox.textContent = errorMessage(error);
  } finally {
    button.disabled = false;
  }
});
document.addEventListener("click", async (event) => {
  if (!(event.target instanceof Element)) return;
  const target = event.target;
  const button = target.closest("[data-action]");
  if (button && !(button instanceof HTMLElement)) return;
  // The whole row opens details; its name button remains the keyboard target.
  const row = !button && /** @type {HTMLElement | null} */ (target.closest(".machine-table tbody tr"));
  if (row) machineDetails(row.dataset.id);
  const menuLink = target.closest("[popover] a");
  const popover = menuLink?.closest("[popover]");
  if (popover instanceof HTMLElement) popover.hidePopover();
  if (!button) return;
  const action = button.dataset.action,
    id = button.dataset.id || "",
    name = button.dataset.name || "";
  const node = state.snapshot?.nodes.find((n) => n.id === id);
  const session = state.session;
  const generation = auditGeneration;
  try {
    if (action === "machine-menu" || action === "key-menu") {
      if (
        rowMenuTarget?.id === id &&
        $("#machine-menu").matches(":popover-open")
      )
        closeRowMenu(true);
      else openRowMenu(button);
      return;
    }
    if (button.closest("#machine-menu")) closeRowMenu(true);
    if (action === "theme") {
      // The sign-in page has a single toggle instead of the menu's choices.
      themeChoice =
        button.dataset.themeChoice ||
        (document.documentElement.dataset.theme === "light" ? "dark" : "light");
      try {
        if (themeChoice === "system") localStorage.removeItem("control-theme");
        else localStorage.setItem("control-theme", themeChoice);
      } catch {
        /* Optional. */
      }
      applyTheme();
    }
    if (action === "close") closeDialog();
    if (action === "sort") {
      state.descending =
        state.sort === button.dataset.sort
          ? !state.descending
          : !["name", "status"].includes(button.dataset.sort || "");
      state.sort = button.dataset.sort || "name";
      render();
    }
    if (action === "filter-machines") {
      state.search = "";
      state.filter = button.dataset.filter || "all";
    }
    if (action === "filter-state") {
      state.filter = button.dataset.filter || "all";
      render();
    }
    if (action === "clear-filters") {
      state.search = "";
      state.filter = "all";
      $("#machine-search").value = "";
      render();
      $("#machine-search").focus();
    }
    if (action === "refresh") await refresh(true);
    if (action === "audit-more" && button instanceof HTMLButtonElement && state.auxiliary?.page === "activity" && state.auxiliary.data.next) {
      button.disabled = true;
      const before = state.auxiliary.data.next;
      try {
        const older = await api(auditPath(before));
        if (session === state.session && generation === auditGeneration && state.page === "activity" && state.auxiliary?.page === "activity" && state.auxiliary.data.next === before) {
          const events = state.auxiliary.data.events,
            seen = new Set(events.map((e) => e.id));
          state.auxiliary = {
            page: "activity",
            data: {events: [...events, ...older.events.filter((e) => !seen.has(e.id))], next: older.next},
          };
          render();
        }
      } finally {
        button.disabled = false;
      }
    }
    if (action === "logout") {
      $("#account-menu").hidePopover();
      formDialog(
        "Sign out?",
        "<p>You will need your browser password to sign in again. CLI keys and sessions on other browsers are not affected.</p>",
        async (_fields, current) => {
          await api("logout", "POST");
          if (current()) showLogin();
        },
        "Sign out",
      );
    }
    if (action === "add") addMachine();
    if (action === "copy") {
      try {
        await navigator.clipboard.writeText(
          $(button.dataset.copy || "#secret-value").textContent || "",
        );
        if (session !== state.session) return;
        toast("Copied to clipboard");
      } catch {
        if (session === state.session) toast("Clipboard unavailable. Select and copy the displayed value.");
      }
    }
    if (action === "details") machineDetails(id);
    if (action === "context" && node?.hybridId) {
      state.contexts.set(node.hybridId, node.id);
      render();
      find(`.context-choice[data-id="${CSS.escape(node.id)}"]`)?.focus({ preventScroll: true });
    }
    if (action === "startup" && node && canChangeStartup(node))
      changeStartup(node);
    if (action === "worker-secrets" && node) await workerSecrets(node);
    if (action === "worker-proxy" && node) await workerProxy(node);
    if (action === "secret-set" && node) await setWorkerSecret(node, name || "");
    if (action === "secret-delete" && node)
      confirmAction(
        "Delete secret from " + node.name + "?",
        "Delete " + name + ". Future operations using this reference will fail until it is defined again.",
        async () => {
          await api(`fleet/nodes/${encodeURIComponent(node.id)}/secrets/${encodeURIComponent(name)}`, "DELETE");
        },
        "Delete secret",
        "machine-drawer secrets-drawer",
      );
    if (action === "wake" && node && button instanceof HTMLButtonElement) {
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
    }
    if (action === "rename" && node) {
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
    }
    if (action === "labels" && node) editLabels(node);
    if (action === "toggle" && node)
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
    if (action === "unregister" && node) {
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
    }
    if (action === "clear-audit") {
      const operator = state.session?.role === "superuser";
      formDialog(
        "Clear activity log",
        `<p>Remove events from ${operator ? "every fleet" : "this fleet"}. A record of the clearing stays in each fleet it affects.</p><label>Remove<select name="keep"><option value="">All events</option><option value="7">Events older than 7 days</option><option value="30">Events older than 30 days</option></select></label>`,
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
          auditGeneration++;
          state.auxiliary = null;
          toast("Removed " + plural(result.removed, "event"));
        },
        "Clear log",
        true,
      );
    }
    if (action === "clear-invites") {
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
    }
    if (action === "revoke-invite")
      confirmAction(
        "Revoke invitation",
        "This also revokes an already redeemed installation credential and disconnects its gateway session. Existing direct sessions and accepted work may continue.",
        () => api(`fleet/installations/${encodeURIComponent(id)}`, "DELETE"),
        "Revoke invitation",
      );
    if (action === "create-key")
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
    if (action === "rename-key")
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
    if (action === "revoke-key")
      confirmAction(
        "Revoke " + name + "?",
        "New authentication with this key will fail and its gateway sessions will disconnect. Existing direct sessions and accepted work are not cancelled." +
          (button.dataset.role === "user" ? " Your browser login stays active. You can issue a replacement account key here." : ""),
        () => api(`fleet/keys/${encodeURIComponent(id)}`, "DELETE"),
        "Revoke key",
      );
    if (action === "remove-key")
      confirmAction(
        "Remove " + name + "?",
        `Permanently remove revoked key ${id}? It cannot be reactivated after removal. Its audit history will remain.`,
        () => api(`fleet/keys/${encodeURIComponent(id)}/record`, "DELETE"),
        "Remove key",
      );
    if (action === "reactivate-key")
      confirmAction(
        "Reactivate " + name + "?",
        `Every copy of the original secret for key ${id} will work again, with its current permissions and any still-valid allowances. If the secret was compromised, issue a new key instead.`,
        () => api(`fleet/keys/${encodeURIComponent(id)}/reactivate`, "POST"),
        "Reactivate key",
      );
    if (action === "replace-account-key")
      formDialog(
        "Issue fleet account key",
        "<p>This key can administer your fleet. It gets a new ID and does not inherit the revoked key's Access lock allowances.</p>",
        async (_fields, current) => {
          const issued = await api("fleet/account-key", "POST");
          if (current()) showSecret("Save your fleet account key", issued.token, "Update clients that used your old key. This secret is shown only once.");
          return false;
        }, "Issue account key", false, "", true,
      );
    if (action === "create-user")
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
    if (action === "disable-user")
      confirmAction(
        "Disable " + name,
        "Disable this account, invalidate browser access, and disconnect its gateway sessions. Accepted work and established direct sessions may continue.",
        () => api(`admin/users/${encodeURIComponent(id)}`, "DELETE"),
        "Disable account",
      );
    if (action === "reset-password")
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
    if (action === "lock-enable" || action === "lock-pause" || action === "lock-disable")
      changeLock(id === "global" ? "global" : "fleet", action === "lock-enable" ? "enable" : action === "lock-pause" ? "pause" : "disable");
    if (action === "allowance-add") addAllowance();
    if (action === "allowance-revoke") revokeAllowance(id);
    if (action === "check-release")
      confirmAction(
        "Check for a stable release",
        "A newer verified release can start a gateway-wide managed rollout across every fleet. Nodes wait for idle reservations before restarting.",
        () => api("admin/updates/check", "POST"),
        "Check and apply release",
      );
  } catch (error) {
    if (session === state.session && (action !== "audit-more" || generation === auditGeneration)) toast(errorMessage(error));
  }
});
setInterval(() => {
  if (pendingRefresh && !state.busy) {
    pendingRefresh = false;
    refresh();
  } else refresh();
}, 5000);
document.addEventListener("visibilitychange", () => {
  if (!document.hidden) refresh();
});
(async () => {
  try {
    showApp(await api("session"));
  } catch {
    showLogin();
  }
})();
