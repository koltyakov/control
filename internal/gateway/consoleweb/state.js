// @ts-check
/** @import { ConsoleSession, Machine, FleetSnapshot, Invitation, InstallationLink, FleetKey, FleetUser, AuditPage, UpdateResult, FleetLock, LockView } from "./api.js" */

/**
 * @typedef {{page: 'invitations', data: Invitation[]} | {page: 'keys', data: FleetKey[], lock: FleetLock | null} | {page: 'users', data: FleetUser[]} | {page: 'updates', data: UpdateResult} | {page: 'activity', data: AuditPage} | {page: 'lock', data: LockView}} Auxiliary
 * @typedef {object} ConsoleState
 * @property {ConsoleSession | null} session
 * @property {FleetSnapshot | null} snapshot
 * @property {string} page
 * @property {number} generation Invalidates pending page and audit reads.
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
 */

/**
 * @typedef {{button: HTMLElement, id: string, name: string, node?: Machine, session: ConsoleSession | null}} ConsoleAction
 * @typedef {Record<string, (event: ConsoleAction) => void | Promise<void>>} ConsoleActions
 */

/** @type {ConsoleState} */
export const state = {
  session: null,
  snapshot: null,
  page: "overview",
  generation: 0,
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

// Features request a redraw or a fresh snapshot without importing the page router.
export const changes = new EventTarget();

/** @returns {void} */
export function requestRender() {
  changes.dispatchEvent(new Event("render"));
}

/** @returns {void} */
export function requestRefresh() {
  changes.dispatchEvent(new Event("refresh"));
}

// Gateway administration belongs to the operator login and to accounts that
// were made administrators. The gateway checks every request itself.
/** @param {ConsoleSession | null} session @returns {boolean} */
export function administers(session) {
  return session?.role === "superuser" || !!session?.admin;
}
