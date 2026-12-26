// @ts-check
/** @import { SealedEvents, EventPosition } from "./events.js" */
import { state, changes } from "./state.js";

// All shipped JavaScript is checked by tests/console/tsconfig.json.
/**
 * API projections follow internal/model, internal/gateway and internal/update.
 * Optional readings stay unknown rather than becoming zero in the UI.
 * @typedef {{username: string, role: string, admin?: boolean, userId: string, avatar?: string, csrf: string}} ConsoleSession The avatar is a picture seed, empty for the initial.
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
 * @typedef {{observedAt: string, nodes: Machine[], gateway?: {url: string, startedAt: string, software: Software, system?: SystemInfo, updateAttention?: boolean}}} FleetSnapshot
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
 * @typedef {{id: string, name: string, createdAt: string, disabled?: boolean, admin?: boolean, avatar?: string}} FleetUser
 * @typedef {{id: number, at: string, userId: string, fleet?: string, actor: string, via: string, keyId?: string, action: string, target?: string, targetId?: string, detail?: string, sourceIp?: string}} AuditEvent
 * @typedef {{events: AuditEvent[], next?: number}} AuditPage
 * @typedef {{state?: string, software?: Software, paused?: boolean, error?: string}} UpdateStatus
 * @typedef {{deploymentId: string, offlineSince: string, previous: Software, target: Software}} UpdateRecovery
 * @typedef {{id: string, manifest: {version: string}, phase: string, source: string, updatedAt: string, error?: string, gatewayState?: string, deferred?: string[], inFlight?: string[], recoveryPending?: Record<string, UpdateRecovery>}} Deployment
 * @typedef {object} UpdateResult
 * @property {Deployment | null} deployment
 * @property {{state: string, relayCarriers?: number, activeRequests?: number}} [gatewayUpdate]
 * @property {Record<string, UpdateStatus>} nodes
 * @property {Record<string, string>} [nodeNames]
 * @property {Record<string, string>} [nodeProgress]
 * @property {Record<string, "open" | "paused" | "unknown">} [nodeAdmission]
 * @property {string} [publicationBlocker]
 * @property {Record<string, string>} [offlineCommitDeadlines]
 * @property {{at: string, error: string} | null} [releaseFailure]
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
 * @typedef {{'console/password': {username?: string, currentPassword?: string, password: string}, 'session/avatar': {avatar: string}, 'fleet/vault': LockRequest, 'admin/vault': LockRequest} & Record<`fleet/nodes/${string}/secrets/${string}`, SecretEnvelope> & Record<`fleet/nodes/${string}/proxy`, ProxySetupRequest>} PutBody
 * @typedef {Record<`fleet/nodes/${string}/proxy`, ProxySetup>} PutAPI
 * @typedef {{set?: Record<string, string>, remove?: string[], reset?: string[]}} LabelPatch
 * @typedef {Record<`fleet/nodes/${string}`, {name?: string, force?: boolean, disabled?: boolean, labels?: LabelPatch}> & Record<`fleet/keys/${string}`, {name: string}> & Record<`admin/users/${string}`, {admin: boolean}>} PatchBody
 * @typedef {{session: ConsoleSession, status: FleetSnapshot, 'fleet/installations': Invitation[], 'fleet/keys': FleetKey[], 'admin/users': FleetUser[], 'admin/updates': UpdateResult, 'fleet/vault': FleetLock, 'admin/vault': GlobalLock} & Record<`audit?${string}`, AuditPage> & Record<`fleet/nodes/${string}/secrets`, SecretList> & Record<`fleet/nodes/${string}/proxy`, ProxySetup> & Record<`fleet/nodes/${string}/events?${string}`, SealedEvents>} GetAPI
 * @typedef {{login: ConsoleSession, logout: null, 'fleet/installations': InstallationLink, 'fleet/keys/issue': IssuedKey, 'fleet/account-key': IssuedKey, 'admin/users': IssuedKey, 'admin/updates/check': unknown, 'fleet/vault/allowances': unknown} & Record<`fleet/nodes/${string}/startup`, StartupResult> & Record<`fleet/nodes/${string}/wake`, {source: string}> & Record<`fleet/keys/${string}/reactivate`, null>} PostAPI
 * @typedef {{'fleet/installations': ClearResult} & Record<`audit${string}`, ClearResult> & Record<`fleet/nodes/${string}` | `fleet/keys/${string}` | `fleet/installations/${string}` | `admin/users/${string}`, unknown>} DeleteAPI
 * @typedef {Record<`fleet/vault/allowances/${string}`, {revision: number}>} DeleteBody
 */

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
export async function api(path, method = "GET", body) {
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
      changes.dispatchEvent(new Event("unauthorized"));
    const error = /** @type {Error & {status?: number}} */ (new Error(message || "Request failed."));
    error.status = response.status;
    throw error;
  }
  if (response.status === 204) return null;
  return /** @type {Promise<unknown>} */ (response.json());
}
