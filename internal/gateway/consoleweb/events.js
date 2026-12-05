// @ts-check
"use strict";
/**
 * Notifications: events that machines share with the console.
 *
 * The gateway only says where each machine's shared events stand. This file
 * reads them from the machines, decrypts them here and keeps them in memory.
 * Browser storage holds positions and settings, and no event content.
 *
 * It loads before console.js, so nothing at its top level may use that file.
 *
 * @typedef {{epoch: string, seq?: number}} EventPosition
 * @typedef {{key: string, nonce: string, ciphertext: string}} SealedEvents
 * @typedef {object} ConsoleEvent
 * @property {number} seq
 * @property {string} id
 * @property {string} type
 * @property {string} time
 * @property {string} origin "api" or "monitor:ID", set by the machine.
 * @property {Record<string, unknown>} [data] Written by whoever recorded the event. Untrusted.
 * @typedef {{events: ConsoleEvent[], epoch: string, head: number, base: number, older?: string, now: string}} EventPage
 * @typedef {object} NoticeSource One machine's loaded events, newest first.
 * @property {string} epoch
 * @property {ConsoleEvent[]} events
 * @property {string} older Position to continue before, or empty.
 * @property {number} head
 * @property {number} base The machine no longer holds events up to here.
 * @property {number} offset Milliseconds from the machine's clock to this one.
 * @property {string} checked The reported position this was last read at.
 * @property {boolean} read Whether a read has succeeded.
 * @property {boolean} dropped Events after the read position may be gone.
 * @property {boolean} busy
 * @property {number} absent Consecutive snapshots of a connected machine without a share.
 * @property {string} error
 * @property {number} delay Milliseconds until the next try after a failure.
 * @property {number} retryAt
 * @typedef {{epoch: string, seq: number, at: number}} ReadMarker Everything up to seq is read; at is when that was noted.
 * @typedef {{since: number, nodes: Record<string, ReadMarker>}} ReadState since is when this browser last was up to date with every machine.
 * @typedef {{epoch: string, seq: number, also: number[]}} ClearedEvents Everything up to seq is cleared, and single later events.
 * @typedef {{epoch: string, seq: number}} AlertedPosition Alerts up to seq were shown by some tab.
 * @typedef {'error' | 'warning' | 'info'} NoticeLevel
 * @typedef {object} Notice An event prepared for display.
 * @property {string} key
 * @property {string} node
 * @property {string} epoch
 * @property {string} machine
 * @property {boolean} online
 * @property {number} at When it happened, by this browser's clock.
 * @property {number} order Like at, but never later than a newer event of the same machine.
 * @property {boolean} unread
 * @property {NoticeLevel} level
 * @property {string} title
 * @property {string} message
 * @property {ConsoleEvent} event
 */

const eventPageLimit = 50,
  eventReadLimit = 4,
  eventBellRows = 5,
  eventKeepLimit = 500,
  eventFactLimit = 8,
  eventRetryMin = 5000,
  eventRetryMax = 300000,
  readStateInterval = 60000,
  // An event can be reported a little after it happened.
  readStateMargin = 30000;

/** @type {Map<string, NoticeSource>} */
const noticeSources = new Map();
/** @type {Set<string>} */
const noticeQueue = new Set();
/** @type {Set<string>} */
const openNotices = new Set();
/** @type {Set<string>} */
const jsonNotices = new Set();
/** @type {Set<string>} */
const pendingAlerts = new Set();
/** @type {ReadState} */
let readState = { since: 0, nodes: {} };
/** @type {Record<string, ClearedEvents>} */
let clearedEvents = {};
// Days that read notifications stay listed.
const retentionChoices = [1, 7, 30, 90],
  retentionDefault = 30;
let retentionDays = retentionDefault;
let noticeReads = 0,
  noticesStarted = 0,
  loadingOlder = false,
  keepBellUnread = false,
  scrollToNotice = "";
/** @type {ReturnType<typeof setTimeout> | undefined} */
let alertTimer;
/** @type {Set<Notification>} */
const desktopShown = new Set();
let desktopOn = false,
  desktopAsking = false;
/** @type {(() => void) | null} */
let releaseFocus = null;
const noticeFilter = { level: "", node: "", type: "" };

// Text of an event never becomes markup, and cannot hide or reorder itself.
/** @param {unknown} value @param {number} limit @returns {string} */
function noticeText(value, limit) {
  if (typeof value !== "string") return "";
  const text = value.slice(0, limit * 4).replace(/\s+/gu, " ").replace(/[\p{Cc}\p{Cf}\p{Co}\p{Cn}\p{Cs}]/gu, "").trim(),
    characters = [...text];
  return characters.length > limit ? characters.slice(0, limit - 1).join("").trimEnd() + "…" : text;
}
// Invisible characters can only occur inside JSON strings, where their escaped
// form means the same.
/** @param {unknown} data @returns {string} */
function noticeJSON(data) {
  return JSON.stringify(data, null, 2).replace(/[\p{Cf}\p{Co}\p{Cn}\p{Cs}\p{Zl}\p{Zp}\u007f-\u009f]/gu, (text) =>
    Array.from({ length: text.length }, (_, i) => "\\u" + text.charCodeAt(i).toString(16).padStart(4, "0")).join(""));
}

/** @returns {string} */
function readStateKey() {
  return "control-event-read:" + sessionScope();
}
/** @returns {ReadState} */
function loadReadState() {
  /** @type {ReadState} */
  const result = { since: 0, nodes: {} };
  try {
    const stored = /** @type {unknown} */ (JSON.parse(localStorage.getItem(readStateKey()) || "null"));
    if (!stored || typeof stored !== "object") return result;
    if ("since" in stored && typeof stored.since === "number" && Number.isFinite(stored.since)) result.since = stored.since;
    if ("nodes" in stored && stored.nodes && typeof stored.nodes === "object")
      for (const [id, marker] of Object.entries(/** @type {Record<string, unknown>} */ (stored.nodes))) {
        if (/^[a-f0-9]{64}$/.test(id) && marker && typeof marker === "object" &&
            "epoch" in marker && typeof marker.epoch === "string" &&
            "seq" in marker && typeof marker.seq === "number" && Number.isSafeInteger(marker.seq) &&
            "at" in marker && typeof marker.at === "number" && Number.isFinite(marker.at))
          result.nodes[id] = { epoch: marker.epoch, seq: marker.seq, at: marker.at };
      }
  } catch {
    /* Missing, invalid, or unavailable storage starts over. */
  }
  return result;
}
// Another tab may have read further meanwhile, so markers only move forward.
/** @param {Record<string, ReadMarker | null>} changes Null forgets a machine. @returns {void} */
function saveReadState(changes) {
  const stored = loadReadState(),
    nodes = { ...stored.nodes, ...readState.nodes },
    known = new Set(state.snapshot?.nodes.map((n) => n.id));
  for (const [id, marker] of Object.entries(stored.nodes)) {
    const own = readState.nodes[id];
    if (own && (own.epoch === marker.epoch ? marker.seq > own.seq : marker.at > own.at)) nodes[id] = marker;
  }
  for (const [id, marker] of Object.entries(changes))
    if (!marker) delete nodes[id];
    else if (nodes[id]?.epoch !== marker.epoch || marker.seq >= nodes[id].seq) nodes[id] = marker;
  for (const id of Object.keys(nodes)) if (known.size && !known.has(id)) delete nodes[id];
  readState = { since: Math.max(stored.since, readState.since), nodes };
  try {
    localStorage.setItem(readStateKey(), JSON.stringify(readState));
  } catch {
    /* Without storage, read positions last as long as this page. */
  }
}
window.addEventListener("storage", (event) => {
  if (state.session && event.key === desktopKey()) {
    desktopOn = event.newValue === "on";
    syncDesktopSwitch();
  }
  if (state.session && (event.key === clearedKey() || event.key === retentionKey())) {
    clearedEvents = loadCleared() || {};
    retentionDays = loadRetention();
    updateNotices();
  }
  if (!state.session || event.key !== readStateKey() || !event.newValue) return;
  readState = loadReadState();
  updateNotices();
});

/** @returns {void} */
function startNotices() {
  resetNotices();
  noticesStarted = Date.now();
  readState = loadReadState();
  if (!readState.since) {
    // History from before this browser's first visit is not news.
    readState.since = noticesStarted;
    saveReadState({});
  }
  desktopOn = loadDesktopChoice();
  clearedEvents = loadCleared() || {};
  retentionDays = loadRetention();
  syncFocusLock();
  updateBell();
}
/** @returns {void} */
function resetNotices() {
  clearTimeout(alertTimer);
  noticeSources.clear();
  noticeQueue.clear();
  openNotices.clear();
  jsonNotices.clear();
  pendingAlerts.clear();
  readState = { since: 0, nodes: {} };
  clearedEvents = {};
  retentionDays = retentionDefault;
  Object.assign(noticeFilter, { level: "", node: "", type: "" });
  scrollToNotice = "";
  const menu = document.getElementById("bell-menu");
  if (menu?.matches(":popover-open")) {
    keepBellUnread = true;
    menu.hidePopover();
  }
  $("#bell-list").replaceChildren();
  desktopOn = false;
  closeDesktopAlerts();
  syncFocusLock();
  updateBell();
}

/** @param {Machine} node @returns {boolean} */
function sharesNotices(node) {
  return node.online && !node.disabled && !node.controlPending && !!node.consoleEvents;
}
/** @param {EventPosition | undefined} position @returns {string} */
function positionKey(position) {
  return position ? position.epoch + ":" + (position.seq || 0) : "";
}
// Called with each snapshot. It reads only where something changed, and never
// holds up the snapshot itself.
/** @param {boolean} manual @returns {void} */
function syncNotices(manual) {
  const nodes = state.snapshot?.nodes || [],
    known = new Set(nodes.map((n) => n.id)),
    now = Date.now();
  for (const id of noticeSources.keys()) if (!known.has(id)) noticeSources.delete(id);
  for (const node of nodes) {
    let source = noticeSources.get(node.id);
    if (!sharesNotices(node)) {
      // A connected machine without a share withdrew it. A machine that just
      // reconnected reports its share a moment later.
      if (source && node.online && !node.disabled && !node.controlPending && ++source.absent > 2) {
        noticeSources.delete(node.id);
        saveReadState({ [node.id]: null });
      }
      continue;
    }
    if (!source) {
      source = { epoch: "", events: [], older: "", head: 0, base: 0, offset: 0, checked: "", read: false, dropped: false, busy: false, absent: 0, error: "", delay: 0, retryAt: 0 };
      noticeSources.set(node.id, source);
    }
    source.absent = 0;
    if (!node.consoleEvents?.seq && !source.events.length) {
      // Nothing to read, as long as nothing was loaded that may have changed.
      source.checked = positionKey(node.consoleEvents);
      source.read = true;
      source.error = "";
      continue;
    }
    if (manual || (source.checked !== positionKey(node.consoleEvents) && now >= source.retryAt)) noticeQueue.add(node.id);
  }
  // Once everything shared is read, a machine that shares events later brings
  // history from before now, which is not news.
  if (now - readState.since > readStateInterval + readStateMargin && !document.hidden &&
      nodes.every((n) => !sharesNotices(n) || noticeSources.get(n.id)?.checked === positionKey(n.consoleEvents))) {
    readState.since = now - readStateMargin;
    saveReadState({});
  }
  pumpNotices();
  updateBell();
}
/** @returns {void} */
function pumpNotices() {
  for (const id of noticeQueue) {
    if (noticeReads >= eventReadLimit) return;
    const source = noticeSources.get(id);
    if (source?.busy) continue;
    noticeQueue.delete(id);
    if (source) void readNewest(id, source);
  }
}
/** @param {string} id @param {NoticeSource} source @returns {Promise<void>} */
async function readNewest(id, source) {
  const session = state.session,
    node = state.snapshot?.nodes.find((n) => n.id === id),
    position = positionKey(node?.consoleEvents);
  source.busy = true;
  noticeReads++;
  try {
    const page = await readEventPage(id, "");
    if (session !== state.session || noticeSources.get(id) !== source) return;
    mergeNewest(id, source, page);
    Object.assign(source, { checked: position, read: true, error: "", delay: 0, retryAt: 0 });
  } catch (error) {
    if (session !== state.session || noticeSources.get(id) !== source) return;
    source.error = errorMessage(error);
    source.delay = Math.min(eventRetryMax, Math.max(eventRetryMin, source.delay * 2));
    source.retryAt = Date.now() + source.delay;
  } finally {
    source.busy = false;
    noticeReads--;
    if (session === state.session) {
      updateNotices();
      pumpNotices();
      scheduleAlerts();
    }
  }
}

// The worker seals each page to a key that exists for one request only.
/** @param {string} node @param {string} before @returns {Promise<EventPage>} */
async function readEventPage(node, before) {
  if (!crypto.subtle) throw new Error("Reading events requires HTTPS and Web Crypto support.");
  const decode = /** @param {string} text */ (text) => Uint8Array.from(atob(text), (c) => c.charCodeAt(0)),
    text = new TextEncoder(),
    protocol = "control-console-events-v1",
    pair = await crypto.subtle.generateKey({ name: "ECDH", namedCurve: "P-256" }, false, ["deriveBits"]),
    id = [...crypto.getRandomValues(new Uint8Array(16))].map((b) => b.toString(16).padStart(2, "0")).join(""),
    key = btoa(String.fromCharCode(...new Uint8Array(await crypto.subtle.exportKey("raw", pair.publicKey))))
      .replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, ""),
    query = new URLSearchParams({ id, key, limit: String(eventPageLimit) });
  if (before) query.set("before", before);
  const sealed = await api(`fleet/nodes/${encodeURIComponent(node)}/events?${query}`);
  /** @type {unknown} */
  let page;
  try {
    const worker = await crypto.subtle.importKey("raw", decode(sealed.key), { name: "ECDH", namedCurve: "P-256" }, false, []),
      shared = await crypto.subtle.deriveBits({ name: "ECDH", public: worker }, pair.privateKey, 256),
      material = await crypto.subtle.importKey("raw", shared, "HKDF", false, ["deriveKey"]),
      cipher = await crypto.subtle.deriveKey(
        { name: "HKDF", hash: "SHA-256", salt: new Uint8Array(), info: text.encode(protocol + "\0" + node) },
        material, { name: "AES-GCM", length: 256 }, false, ["decrypt"],
      ),
      additionalData = text.encode([protocol, node, id, before, eventPageLimit].join("\0")),
      plain = await crypto.subtle.decrypt({ name: "AES-GCM", iv: decode(sealed.nonce), additionalData }, cipher, decode(sealed.ciphertext));
    page = JSON.parse(new TextDecoder().decode(plain));
  } catch {
    throw new Error("The machine's answer could not be decrypted.");
  }
  if (!validEventPage(page)) throw new Error("The machine sent an invalid page of events.");
  return page;
}
// A machine decides what it sends. Everything used below is checked once here.
/** @param {unknown} value @returns {value is EventPage} */
function validEventPage(value) {
  if (!value || typeof value !== "object") return false;
  const page = /** @type {Record<string, unknown>} */ (value),
    count = /** @param {unknown} n */ (n) => typeof n === "number" && Number.isSafeInteger(n) && n >= 0;
  if (!Array.isArray(page.events) || page.events.length > eventPageLimit || typeof page.epoch !== "string" || !page.epoch || !count(page.head) || !count(page.base) ||
      (page.older !== undefined && typeof page.older !== "string") || typeof page.now !== "string" || !Number.isFinite(Date.parse(page.now)))
    return false;
  let previous = Number(page.head) + 1;
  return page.events.every(/** @param {unknown} item */ (item) => {
    if (!item || typeof item !== "object") return false;
    const e = /** @type {Record<string, unknown>} */ (item);
    if (!count(e.seq) || Number(e.seq) < 1 || Number(e.seq) >= previous || typeof e.id !== "string" || typeof e.type !== "string" || typeof e.origin !== "string" ||
        typeof e.time !== "string" || !Number.isFinite(Date.parse(e.time)) || (e.data !== undefined && (!e.data || typeof e.data !== "object" || Array.isArray(e.data))))
      return false;
    previous = Number(e.seq);
    return true;
  });
}

/** @param {string} id @param {NoticeSource} source @param {EventPage} page @returns {void} */
function mergeNewest(id, source, page) {
  const marker = readState.nodes[id],
    same = source.read && source.epoch === page.epoch && page.head >= source.head,
    head = source.head,
    oldest = page.events.at(-1)?.seq || 0,
    // Without overlap there may be a gap. Then only the new page is continuous.
    overlaps = same && !!page.older && source.events.some((e) => e.seq >= oldest);
  source.offset = Date.now() - Date.parse(page.now);
  if (overlaps) source.events = [...page.events, ...source.events.filter((e) => e.seq < oldest)];
  else {
    source.events = page.events;
    source.older = page.older || "";
  }
  if (source.events.length > eventKeepLimit) {
    source.events.length = eventKeepLimit;
    source.older = page.epoch + ":" + source.events[eventKeepLimit - 1].seq;
  }
  const usable = marker?.epoch === page.epoch && marker.seq <= page.head;
  if (marker && (!usable || (!source.read && marker.seq < page.base))) source.dropped = true;
  source.epoch = page.epoch;
  source.head = page.head;
  source.base = page.base;
  if (!usable) {
    // A new or replaced log. Its sequence numbers say nothing yet, so the time
    // of the last look decides, by the age the machine's own clock gives.
    const last = marker?.at || readState.since,
      unread = source.events.filter((e) => occurredAt(source, e) > last).at(-1);
    saveReadState({ [id]: { epoch: page.epoch, seq: unread ? unread.seq - 1 : page.head, at: Date.now() } });
  }
  for (const e of page.events) {
    const fresh = same ? e.seq > head : source.read || occurredAt(source, e) > noticesStarted;
    if (fresh && noticeLevel(e) !== "info") pendingAlerts.add(noticeKey(id, source, e));
  }
  // With nothing unread, the whole log up to here is read.
  if (!source.dropped && readState.nodes[id].seq < page.head && !source.events.some((e) => isUnread(id, source, e)))
    saveReadState({ [id]: { epoch: page.epoch, seq: page.head, at: Date.now() } });
}
/** @param {string} id @param {NoticeSource} source @param {ConsoleEvent} e @returns {string} */
function noticeKey(id, source, e) {
  return id + ":" + source.epoch + ":" + e.seq;
}
/** @param {NoticeSource} source @param {ConsoleEvent} e @returns {number} */
function occurredAt(source, e) {
  return Math.min(Date.now(), Date.parse(e.time) + source.offset);
}
/** @param {string} id @param {NoticeSource} source @param {ConsoleEvent} e @returns {boolean} */
function afterReadMarker(id, source, e) {
  const marker = readState.nodes[id];
  return marker?.epoch === source.epoch && e.seq > marker.seq;
}
/** @param {string} id @param {NoticeSource} source @param {ConsoleEvent} e @returns {boolean} */
function isUnread(id, source, e) {
  return afterReadMarker(id, source, e) && !isCleared(id, source, e);
}
/** @param {string} id @param {NoticeSource} source @param {ConsoleEvent} e @returns {boolean} */
function isCleared(id, source, e) {
  const cleared = clearedEvents[id];
  return cleared?.epoch === source.epoch && (e.seq <= cleared.seq || cleared.also.includes(e.seq));
}
// Read notifications leave the list when they are old enough.
/** @param {string} id @param {NoticeSource} source @param {ConsoleEvent} e @returns {boolean} */
function isExpired(id, source, e) {
  return !afterReadMarker(id, source, e) && occurredAt(source, e) < Date.now() - retentionDays * 86400000;
}
// Whether older pages can hold anything that would be listed.
/** @param {string} id @param {NoticeSource} source @returns {boolean} */
function hasOlder(id, source) {
  const last = source.events.at(-1),
    cleared = clearedEvents[id];
  return !!source.older && !!last && !isExpired(id, source, last) && !(cleared?.epoch === source.epoch && last.seq <= cleared.seq + 1);
}

// What was cleared, and for how long read notifications stay, are choices of
// this browser. The machines keep their events, which others may still read.
/** @returns {string} */
function clearedKey() {
  return "control-event-cleared:" + sessionScope();
}
/** @returns {string} */
function retentionKey() {
  return "control-event-retention:" + sessionScope();
}
/** @returns {number} */
function loadRetention() {
  try {
    const days = Number(localStorage.getItem(retentionKey()));
    return retentionChoices.includes(days) ? days : retentionDefault;
  } catch {
    return retentionDefault;
  }
}
/** @param {number} days @returns {void} */
function saveRetention(days) {
  retentionDays = retentionChoices.includes(days) ? days : retentionDefault;
  try {
    localStorage.setItem(retentionKey(), String(retentionDays));
  } catch {
    /* Without storage, the choice lasts as long as this page. */
  }
  updateNotices();
}
/** @returns {Record<string, ClearedEvents> | null} Null without usable storage. */
function loadCleared() {
  /** @type {Record<string, ClearedEvents>} */
  const result = {};
  try {
    const stored = /** @type {unknown} */ (JSON.parse(localStorage.getItem(clearedKey()) || "{}"));
    if (stored && typeof stored === "object")
      for (const [id, item] of Object.entries(/** @type {Record<string, unknown>} */ (stored)))
        if (item && typeof item === "object" && "epoch" in item && typeof item.epoch === "string" && "seq" in item && typeof item.seq === "number" &&
            "also" in item && Array.isArray(item.also) && item.also.every(Number.isSafeInteger))
          result[id] = { epoch: item.epoch, seq: item.seq, also: item.also };
    return result;
  } catch {
    return null;
  }
}
/** @param {(cleared: Record<string, ClearedEvents>) => void} change @returns {void} */
function changeCleared(change) {
  const next = loadCleared() || structuredClone(clearedEvents),
    known = new Set(state.snapshot?.nodes.map((n) => n.id));
  change(next);
  for (const [id, item] of Object.entries(next)) {
    const source = noticeSources.get(id);
    if (!known.has(id)) delete next[id];
    // Single events are listed only while the machine still holds them.
    else if (source?.epoch === item.epoch) item.also = item.also.filter((seq) => seq > item.seq && seq > source.base);
  }
  clearedEvents = next;
  try {
    localStorage.setItem(clearedKey(), JSON.stringify(next));
  } catch {
    /* Without storage, this lasts as long as this page. */
  }
  updateNotices();
}
/** @param {Notice[] | null} list Null clears everything read so far. @returns {void} */
function clearNotices(list) {
  const before = loadCleared() || structuredClone(clearedEvents),
    ids = list ? [...new Set(list.map((n) => n.node))] : [...noticeSources.keys()].filter((id) => noticeSources.get(id)?.epoch);
  if (!ids.length) return;
  changeCleared((cleared) => {
    for (const id of ids) {
      const source = noticeSources.get(id);
      if (!source) continue;
      if (!list) {
        cleared[id] = { epoch: source.epoch, seq: source.head, also: [] };
        source.dropped = false;
        continue;
      }
      if (cleared[id]?.epoch !== source.epoch) cleared[id] = { epoch: source.epoch, seq: 0, also: [] };
      cleared[id].also = [...new Set([...cleared[id].also, ...list.filter((n) => n.node === id && n.epoch === source.epoch).map((n) => n.event.seq)])];
    }
  });
  const session = state.session;
  toast(list ? plural(list.length, "notification") + " cleared" : "Notifications cleared", {
    label: "Undo",
    run: () => {
      if (session !== state.session) return;
      changeCleared((cleared) => {
        for (const id of ids)
          if (before[id]) cleared[id] = before[id];
          else delete cleared[id];
      });
    },
  });
}

/** @param {ConsoleEvent} e @returns {boolean} */
function isStateChange(e) {
  return e.origin.startsWith("monitor:") && typeof e.data?.from === "string" && typeof e.data.to === "string";
}
/** @param {ConsoleEvent} e @returns {NoticeLevel} */
function noticeLevel(e) {
  const level = e.data?.level;
  if (level === "error" || level === "warning" || level === "info") return level;
  return isStateChange(e) && e.data?.to === "fail" ? "warning" : "info";
}
// All loaded notices, newest first. Older pages load per machine, so a notice
// is listed only once every machine that has more was read back to its time.
/** @returns {Notice[]} */
function notices() {
  /** @type {Notice[]} */
  const list = [];
  let complete = -Infinity;
  for (const [id, source] of noticeSources) {
    const node = state.snapshot?.nodes.find((n) => n.id === id);
    if (!node) continue;
    let order = Infinity;
    for (const e of source.events) {
      const at = occurredAt(source, e);
      order = Math.min(order, at);
      if (isCleared(id, source, e) || isExpired(id, source, e)) continue;
      list.push({
        key: noticeKey(id, source, e), node: id, epoch: source.epoch, machine: node.name, online: node.online, at, order,
        unread: isUnread(id, source, e), level: noticeLevel(e),
        title: noticeText(e.data?.title, 120) || noticeText(e.type, 96),
        message: noticeText(e.data?.message, 500) || (isStateChange(e) ? noticeText(e.data?.from, 128) + " → " + noticeText(e.data?.to, 128) : ""),
        event: e,
      });
    }
    if (hasOlder(id, source) && sharesNotices(node)) complete = Math.max(complete, order);
  }
  return list
    .filter((n) => n.order >= complete)
    .sort((a, b) => b.order - a.order || a.machine.localeCompare(b.machine) || b.event.seq - a.event.seq);
}
/** @returns {{count: number, more: boolean}} */
function unreadNotices() {
  let count = 0,
    more = false;
  for (const [id, source] of noticeSources) {
    count += source.events.filter((e) => isUnread(id, source, e)).length;
    const last = source.events.at(-1);
    more ||= hasOlder(id, source) && !!last && afterReadMarker(id, source, last);
  }
  return { count, more };
}

// A read position covers everything before it. So a machine's notices become
// read only when each of its unread ones was shown, unless the reader says so.
/** @param {Set<string> | null} shown Null marks everything. @returns {void} */
function markNoticesRead(shown) {
  /** @type {Record<string, ReadMarker>} */
  const changes = {};
  for (const [id, source] of noticeSources) {
    const unread = source.events.filter((e) => isUnread(id, source, e)),
      last = source.events.at(-1);
    if (!source.read || !source.epoch || (!unread.length && !source.dropped)) continue;
    if (shown && (unread.some((e) => !shown.has(noticeKey(id, source, e))) || (hasOlder(id, source) && last && afterReadMarker(id, source, last)))) continue;
    source.dropped = false;
    changes[id] = { epoch: source.epoch, seq: source.head, at: Date.now() };
  }
  if (Object.keys(changes).length) saveReadState(changes);
  updateNotices();
}

// Machines read together share one alert. Browsers delay the timers of hidden
// tabs, up to a minute, so there the last read shows it without one.
/** @returns {void} */
function scheduleAlerts() {
  if (!pendingAlerts.size) return;
  clearTimeout(alertTimer);
  if (!document.hidden) alertTimer = setTimeout(showAlerts, 600);
  else if (!noticeReads && !noticeQueue.size) showAlerts();
}
/** @returns {boolean} */
function lookingAtConsole() {
  return !document.hidden && document.hasFocus();
}
/** @param {Notice[]} list @returns {string} */
function alertMachines(list) {
  const machines = [...new Set(list.map((n) => n.machine))].sort((a, b) => a.localeCompare(b));
  return machines.length > 2 ? machines.length + " machines" : machines.join(" and ");
}
/** @returns {void} */
function showAlerts() {
  const list = notices().filter((n) => pendingAlerts.has(n.key) && n.unread);
  if (list.length && !lookingAtConsole() && desktopNotices()) {
    pendingAlerts.clear();
    void showDesktopAlert(list);
    return;
  }
  if (!list.length || state.page === "events" || $("#bell-menu").matches(":popover-open")) {
    pendingAlerts.clear();
    if (list.length) void claimAlerts(list);
    return;
  }
  // Never replace the result of something the person just did.
  if (!$("#toast").hidden) {
    alertTimer = setTimeout(showAlerts, 1000);
    return;
  }
  pendingAlerts.clear();
  void claimAlerts(list);
  toast(
    list.length === 1
      ? list[0].title + " on " + list[0].machine
      : list.length + " new alerts from " + alertMachines(list),
    { label: "View", run: () => openNotice("") },
  );
}

// Desktop notifications, for alerts that arrive while nobody looks at the
// console. They are a choice of this browser and need its permission.
/** @returns {string} */
function sessionScope() {
  return state.session?.role + ":" + state.session?.userId;
}
/** @returns {string} */
function desktopKey() {
  return "control-event-desktop:" + sessionScope();
}
/** @returns {boolean} */
function loadDesktopChoice() {
  try {
    return localStorage.getItem(desktopKey()) === "on";
  } catch {
    return false;
  }
}
/** @param {boolean} on @returns {void} */
function saveDesktopChoice(on) {
  desktopOn = on;
  try {
    if (on) localStorage.setItem(desktopKey(), "on");
    else localStorage.removeItem(desktopKey());
  } catch {
    /* Without storage, the choice lasts as long as this page. */
  }
}
/** @returns {boolean} */
function desktopNotices() {
  return !!state.session && desktopOn && "Notification" in window && Notification.permission === "granted";
}
/** @returns {void} */
function syncDesktopSwitch() {
  const available = "Notification" in window && isSecureContext,
    blocked = available && Notification.permission === "denied",
    control = $("#desktop-notices-switch");
  $("#desktop-notices").hidden = !available;
  if (!(control instanceof HTMLInputElement)) return;
  control.checked = desktopAsking || desktopNotices();
  control.disabled = desktopAsking || blocked;
  $("#desktop-notices-hint").textContent = blocked
    ? "Blocked for this site in the browser's settings."
    : "New errors and warnings while the console is in the background.";
}
// Browsers ask for permission only in response to a click like this one.
/** @param {boolean} on @returns {Promise<void>} */
async function chooseDesktop(on) {
  const session = state.session;
  let granted = false;
  if (on) {
    desktopAsking = true;
    syncDesktopSwitch();
    try {
      granted = (await Notification.requestPermission()) === "granted";
    } catch {
      /* Treated like a refusal. */
    } finally {
      desktopAsking = false;
    }
  }
  if (session === state.session) saveDesktopChoice(granted);
  syncDesktopSwitch();
}

// The console tab that has the focus holds this lock, so that others can leave
// an alert to it.
/** @returns {string} */
function focusLockName() {
  return "control-console-focus:" + sessionScope();
}
/** @returns {void} */
function syncFocusLock() {
  if (!state.session || !lookingAtConsole()) {
    releaseFocus?.();
    releaseFocus = null;
    return;
  }
  if (releaseFocus || !navigator.locks) return;
  /** @type {Promise<void>} */
  const held = new Promise((resolve) => {
    releaseFocus = resolve;
  });
  navigator.locks.request(focusLockName(), { mode: "shared" }, () => held).catch(() => {});
}
// Every tab reads events for itself. The first to claim an alert shows it.
/** @param {Notice[]} list @returns {Promise<Notice[]>} The alerts that no tab has shown. */
async function claimAlerts(list) {
  const key = "control-event-alerted:" + sessionScope(),
    known = new Set(state.snapshot?.nodes.map((n) => n.id)),
    claim = () => {
      /** @type {Record<string, AlertedPosition>} */
      const shown = {};
      try {
        const stored = /** @type {unknown} */ (JSON.parse(localStorage.getItem(key) || "{}"));
        if (stored && typeof stored === "object")
          for (const [id, position] of Object.entries(/** @type {Record<string, unknown>} */ (stored)))
            if (known.has(id) && position && typeof position === "object" && "epoch" in position && typeof position.epoch === "string" &&
                "seq" in position && typeof position.seq === "number")
              shown[id] = { epoch: position.epoch, seq: position.seq };
      } catch {
        /* Missing, invalid, or unavailable storage claims nothing. */
      }
      const fresh = list.filter((n) => {
        const position = shown[n.node];
        return position?.epoch !== n.epoch || n.event.seq > position.seq;
      });
      for (const n of fresh)
        if (shown[n.node]?.epoch !== n.epoch || n.event.seq > shown[n.node].seq) shown[n.node] = { epoch: n.epoch, seq: n.event.seq };
      try {
        localStorage.setItem(key, JSON.stringify(shown));
      } catch {
        /* Two tabs may then both show an alert. */
      }
      return fresh;
    };
  return navigator.locks ? navigator.locks.request(key, claim) : claim();
}
/** @param {Notice[]} list @returns {Promise<void>} */
async function showDesktopAlert(list) {
  const session = state.session,
    fresh = await claimAlerts(list),
    focused = navigator.locks ? (await navigator.locks.query()).held?.some((lock) => lock.name === focusLockName()) : false;
  if (session !== state.session || !fresh.length) return;
  if (lookingAtConsole()) {
    // Back here in the meantime. The page itself shows it.
    for (const n of list) pendingAlerts.add(n.key);
    scheduleAlerts();
    return;
  }
  if (focused) return;
  const only = fresh.length === 1 ? fresh[0] : null;
  /** @type {Notification} */
  let alert;
  try {
    // The system may keep this text and show it on a locked screen. Messages
    // and data stay in the console.
    alert = new Notification(only ? only.title : fresh.length + " new alerts", {
      body: alertMachines(fresh), tag: fresh[0].key, icon: "/console/static/apple-touch-icon.png",
    });
  } catch {
    // Some mobile browsers have the interface but not the constructor.
    saveDesktopChoice(false);
    syncDesktopSwitch();
    toast("This browser cannot show desktop notifications.");
    return;
  }
  desktopShown.add(alert);
  alert.addEventListener("close", () => desktopShown.delete(alert));
  alert.addEventListener("click", () => {
    window.focus();
    alert.close();
    if (session === state.session) openNotice(only?.key || "");
  });
}
/** @returns {void} */
function closeDesktopAlerts() {
  for (const alert of desktopShown) alert.close();
  desktopShown.clear();
}
// Leads to the Events page, with one notice open if there is a key.
/** @param {string} key @returns {void} */
function openNotice(key) {
  if (key) {
    openNotices.add(key);
    scrollToNotice = key;
    Object.assign(noticeFilter, { level: "", node: "", type: "" });
  }
  if (state.page === "events") render();
  else location.hash = "#events";
}

/** @param {Notice} n @returns {string} */
function noticeIcon(n) {
  return `<span class="notice-icon ${n.level}" title="${n.level}">${icon(n.level)}<span class="sr-only">${n.level}</span></span>`;
}
/** @param {Notice} n @returns {string} */
function noticeAge(n) {
  return age(new Date(n.at).toISOString()).split(" ")[0] + " ago";
}
/** @returns {void} */
function updateNotices() {
  updateBell();
  if (state.page === "events") render();
}
/** @returns {void} */
function updateBell() {
  const { count, more } = unreadNotices(),
    badge = $("#bell-count"),
    label = count > 99 ? "99+" : count + (more ? "+" : "");
  badge.hidden = !count;
  badge.textContent = label;
  $("#bell").setAttribute("aria-label", count ? `Notifications, ${label} unread` : "Notifications");
  $("#bell-menu [data-action=events-read]").hidden = !count;
  $("#bell-menu [data-action=notices-clear]").hidden = !notices().length;
  if ($("#bell-menu").matches(":popover-open")) fillBell();
}
/** @returns {void} */
function fillBell() {
  syncDesktopSwitch();
  const list = $("#bell-list"),
    active = document.activeElement,
    focused = active instanceof HTMLElement && list.contains(active) ? active.dataset.notice : "";
  // Two lines a row: title and age, then machine and message.
  list.innerHTML = notices().slice(0, eventBellRows).map((n) =>
    `<li><a href="#events" class="bell-notice${n.unread ? " unread" : ""}" data-notice="${esc(n.key)}">${noticeIcon(n)}<span class="notice-title">${esc(n.title)}</span><small class="bell-age" title="${esc(date(new Date(n.at).toISOString()))}">${esc(noticeAge(n))}</small>${n.unread ? '<span class="unread-dot"><span class="sr-only">Unread</span></span>' : ""}<span class="bell-detail"><span class="bell-machine">${esc(n.machine)}</span>${n.message ? `<span class="notice-message">${esc(n.message)}</span>` : ""}</span></a></li>`,
  ).join("") || `<li class="bell-empty">No notifications</li>`;
  if (focused) find(`[data-notice="${CSS.escape(focused)}"]`, list)?.focus({ preventScroll: true });
}

/** @param {Notice} n @returns {string} */
function noticeDetail(n) {
  const data = n.event.data || {},
    showJSON = jsonNotices.has(n.key),
    simple = /** @param {unknown} value */ (value) => ["string", "number", "boolean"].includes(typeof value),
    /** @type {[string, string][]} */
    facts = [["Recorded", date(new Date(n.at).toISOString())]];
  let hidden = 0;
  if (isStateChange(n.event)) {
    facts.push(["Monitor", noticeText(data.monitor, 64) || noticeText(n.event.origin.slice(8), 64)]);
    const since = typeof data.since === "string" ? Date.parse(data.since) : NaN,
      lasted = Date.parse(n.event.time) - since;
    if (lasted >= 0) facts.push([`Was ${noticeText(data.from, 24)} for`, age(new Date(Date.now() - lasted).toISOString())]);
    if (typeof data.detail === "number") facts.push(["Status code", String(data.detail)]);
  } else {
    const fields = Object.entries(data).filter(([name]) => !["title", "message", "level"].includes(name)),
      shown = fields.filter(([name, value]) => simple(value) && noticeText(name, 40)).slice(0, eventFactLimit);
    hidden = fields.length - shown.length;
    facts.push(...shown.map(([name, value]) => /** @type {[string, string]} */ ([noticeText(name, 40), noticeText(String(value), 160) || "—"])));
  }
  facts.push(["Event ID", noticeText(n.event.id, 64)]);
  const actions = n.event.data
    ? `<div class="notice-actions"><button class="secondary compact" data-action="event-json" data-id="${esc(n.key)}" aria-expanded="${showJSON}">${icon("code")}${showJSON ? "Hide JSON" : "Show JSON"}</button><button class="icon-button" data-action="event-copy" data-id="${esc(n.key)}" aria-label="Copy JSON" title="Copy JSON">${icon("copy")}</button></div>`
    : "";
  return `<div class="notice-detail"><dl class="notice-facts">${facts.map(([name, value], i) => `<div><dt>${esc(name)}</dt><dd${i === facts.length - 1 ? ' class="mono"' : ""}>${esc(value)}</dd></div>`).join("")}${hidden && !showJSON ? `<div class="muted">${plural(hidden, "more field")} in JSON</div>` : ""}</dl>${actions}${showJSON ? `<pre>${esc(noticeJSON(data))}</pre>` : ""}</div>`;
}
/** @param {string[]} names @returns {string} */
function machineList(names) {
  return names.slice(0, 3).map((name) => `<strong>${esc(name)}</strong>`).join(", ") + (names.length > 3 ? ` and ${names.length - 3} more` : "");
}
/** @returns {string} */
function noticeRemarks() {
  const nodes = state.snapshot?.nodes || [],
    offline = nodes.filter((n) => !n.online && (noticeSources.has(n.id) || readState.nodes[n.id])).map((n) => n.name),
    failed = nodes.filter((n) => sharesNotices(n) && noticeSources.get(n.id)?.error),
    dropped = nodes.filter((n) => noticeSources.get(n.id)?.dropped).map((n) => n.name),
    /** @type {string[]} */
    remarks = [];
  if (offline.length) remarks.push(`${machineList(offline)} ${offline.length === 1 ? "is" : "are"} offline. Anything newer recorded there appears after it reconnects.`);
  if (failed.length) remarks.push(`Could not read ${machineList(failed.map((n) => n.name))}: ${esc(noticeText(noticeSources.get(failed[0].id)?.error, 200))}`);
  if (dropped.length) remarks.push(`Some older notifications from ${machineList(dropped)} may be missing because its event log no longer holds them.`);
  return remarks.map((text) => `<p class="notice-remark">${icon("info")}<span>${text}</span></p>`).join("");
}
/** @param {Notice} n @returns {boolean} */
function matchesNoticeFilter(n) {
  return (!noticeFilter.level || n.level === noticeFilter.level) && (!noticeFilter.node || n.node === noticeFilter.node) && (!noticeFilter.type || n.event.type === noticeFilter.type);
}
/** @returns {string} */
function emptyNotices() {
  const nodes = state.snapshot?.nodes || [],
    sharing = nodes.filter(sharesNotices);
  if (!state.snapshot || sharing.some((n) => !noticeSources.get(n.id)?.read && !noticeSources.get(n.id)?.error))
    return empty("Loading notifications", "Reading shared events from your machines.");
  if ([...noticeSources.values()].some((source) => source.events.length))
    return empty("All clear", "New notifications appear here as they arrive.");
  const target = esc((sharing[0] || nodes.find((n) => n.online))?.name || "MACHINE"),
    emit = `<small>${sharing.length ? "Record a test event" : "2. Record a test event"}</small><pre>control event emit notice.test '{"title":"Hello"}' --node ${target}</pre>`;
  return sharing.length
    ? empty("No notifications yet", "Events that your machines share with the console appear here.", `<div class="notice-setup">${emit}</div>`)
    : empty("No notifications yet", "Choose which events a machine shows here.", `<div class="notice-setup"><small>1. Share event types with the console</small><pre>control event share ${target} '{"id":"console","types":["notice.*"],"console":true}'</pre>${emit}</div>`);
}
/** @returns {string} */
function renderNotices() {
  const all = notices(),
    list = all.filter(matchesNoticeFilter),
    { count, more } = unreadNotices(),
    readable = new Set((state.snapshot?.nodes || []).filter(sharesNotices).map((n) => n.id)),
    older = [...noticeSources].some(([id, source]) => readable.has(id) && hasOlder(id, source)),
    filtered = !!(noticeFilter.level || noticeFilter.node || noticeFilter.type),
    option = /** @param {string} value @param {string} label @param {string} current */ (value, label, current) =>
      `<option value="${esc(value)}"${value === current ? " selected" : ""}>${esc(label)}</option>`,
    machines = new Map(all.map((n) => [n.node, n.machine])),
    types = [...new Set([...all.map((n) => n.event.type), ...(noticeFilter.type ? [noticeFilter.type] : [])])].sort(),
    level = /** @param {string} value @param {string} label */ (value, label) =>
      `<button data-action="events-level" data-filter="${value}" aria-pressed="${value === noticeFilter.level}">${label} <span>${all.filter((n) => !value || n.level === value).length}</span></button>`;
  if (noticeFilter.node && !machines.has(noticeFilter.node))
    machines.set(noticeFilter.node, state.snapshot?.nodes.find((n) => n.id === noticeFilter.node)?.name || "Removed machine");
  const rows = list.map((n) => {
    const open = openNotices.has(n.key);
    return `<li class="notice-item${n.unread ? " unread" : ""}${open ? " open" : ""}" data-notice="${esc(n.key)}"><button class="notice-row" data-action="event-toggle" data-id="${esc(n.key)}" aria-expanded="${open}">${noticeIcon(n)}<span class="notice-text"><span class="notice-title">${esc(n.title)}</span>${n.message ? `<span class="notice-message">${esc(n.message)}</span>` : ""}</span><span class="notice-machine">${esc(n.machine)}${n.online ? "" : "<small>Offline</small>"}</span><span class="notice-type mono">${esc(noticeText(n.event.type, 96))}</span><span class="notice-time" title="${esc(date(new Date(n.at).toISOString()))}">${esc(noticeAge(n))}</span><span class="${n.unread ? "unread-dot" : ""}">${n.unread ? '<span class="sr-only">Unread</span>' : ""}</span><span class="notice-chevron">${icon("chevron")}</span></button><button class="icon-button notice-clear" data-action="notice-clear" data-id="${esc(n.key)}" aria-label="Clear ${esc(n.title)}" title="Clear">${icon("close")}</button>${open ? noticeDetail(n) : ""}</li>`;
  }).join("");
  const body = rows
    ? `<ul class="notice-list">${rows}</ul>`
    : all.length
      ? empty("No matching notifications", older ? "Change the filters, or load older notifications." : "Change the filters.", '<button class="secondary" data-action="events-unfilter">Clear filters</button>')
      : emptyNotices();
  return `<section class="panel notices"><div class="panel-heading"><h2>Notifications</h2><div class="notice-read">${count || [...noticeSources.values()].some((source) => source.dropped) ? '<button class="secondary compact" data-action="events-read">Mark all read</button>' : ""}${list.length ? `<button class="secondary compact" data-action="notices-clear">${filtered ? "Clear shown" : "Clear all"}</button>` : ""}</div></div><div class="table-tools notice-tools"${all.length || filtered ? "" : " hidden"}><div class="state-filter" role="group" aria-label="Filter by level">${level("", "All")}${level("error", "Errors")}${level("warning", "Warnings")}${level("info", "Info")}</div><select id="events-machine" class="filter" aria-label="Filter by machine">${option("", "All machines", noticeFilter.node)}${[...machines].sort((a, b) => a[1].localeCompare(b[1])).map(([id, name]) => option(id, name, noticeFilter.node)).join("")}</select><select id="events-type" class="filter" aria-label="Filter by type">${option("", "All types", noticeFilter.type)}${types.map((type) => option(type, type, noticeFilter.type)).join("")}</select><span class="result-count">${all.length} loaded${count ? ` · ${count > 99 ? "99+" : count + (more ? "+" : "")} unread` : ""}</span></div><div class="notice-remarks">${noticeRemarks()}</div><div class="notice-body">${body}</div><div class="audit-footer">${older ? `<button class="secondary compact" data-action="events-older"${loadingOlder ? " disabled" : ""}>Load older</button>` : ""}</div><div class="notice-settings"${readable.size || noticeSources.size ? "" : " hidden"}><span id="events-retention-label">Remove read notifications after</span><select id="events-retention" class="filter" aria-label="Remove read notifications after">${retentionChoices.map((days) => option(String(days), plural(days, "day"), String(retentionDays))).join("")}</select></div></section>`;
}
// Polling keeps the filters alive, as on Activity. They are rebuilt only for
// new choices, and not while one of them is open.
/** @param {HTMLElement} content @returns {void} */
function renderEventsPage(content) {
  const template = document.createElement("template");
  template.innerHTML = renderNotices();
  const choices = /** @param {ParentNode} root */ (root) =>
      [...root.querySelectorAll(".notice-tools option")].map((o) => (o instanceof HTMLOptionElement ? o.value + "\0" + o.textContent : "")).join("\0\0"),
    current = find(".notices", content),
    opened = !!content.querySelector(".select-list:popover-open");
  if (!current || (!opened && choices(content) !== choices(template.content))) content.replaceChildren(template.content);
  else {
    $(".notice-tools", content).hidden = $(".notice-tools", template.content).hidden;
    if (!opened) {
      /** @type {HTMLSelectElement} */ ($("#events-machine", content)).value = noticeFilter.node;
      /** @type {HTMLSelectElement} */ ($("#events-type", content)).value = noticeFilter.type;
      /** @type {HTMLSelectElement} */ ($("#events-retention", content)).value = String(retentionDays);
    }
    $(".notice-settings", content).hidden = $(".notice-settings", template.content).hidden;
    for (const selector of [".notice-read", ".state-filter", ".result-count", ".notice-remarks", ".notice-body", ".audit-footer"])
      $(selector, content).replaceWith($(selector, template.content));
  }
  if (!scrollToNotice) return;
  const row = find(`.notice-item[data-notice="${CSS.escape(scrollToNotice)}"]`, content);
  scrollToNotice = "";
  // After the page itself is laid out, and after render restores focus.
  if (row)
    queueMicrotask(() => {
      row.scrollIntoView({ block: "nearest" });
      $(".notice-row", row).focus({ preventScroll: true });
    });
}
// Leaving the page is what makes the notices on it read.
/** @returns {void} */
function leaveEventsPage() {
  /** @type {NodeListOf<HTMLElement>} */
  const rows = document.querySelectorAll(".notice-item[data-notice]");
  markNoticesRead(new Set([...rows].map((row) => row.dataset.notice || "")));
}

// Loads pages from the machines that were read back least far, until enough
// more notices can be listed.
/** @returns {Promise<void>} */
async function loadOlderNotices() {
  if (loadingOlder) return;
  const session = state.session,
    visible = () => notices().filter(matchesNoticeFilter).length,
    target = visible() + eventPageLimit;
  loadingOlder = true;
  render();
  try {
    for (let i = 0; i < 8 && visible() < target; i++) {
      const next = (state.snapshot?.nodes || [])
        .filter(sharesNotices)
        .flatMap((n) => {
          const source = noticeSources.get(n.id);
          return source && hasOlder(n.id, source) ? [{ id: n.id, source, at: Math.min(...source.events.map((e) => occurredAt(source, e))) }] : [];
        })
        .sort((a, b) => b.at - a.at)[0];
      if (!next) break;
      const { id, source } = next,
        before = source.older,
        page = await readEventPage(id, before);
      if (session !== state.session) return;
      if (noticeSources.get(id) !== source || source.older !== before) continue;
      if (page.epoch !== source.epoch) {
        mergeNewest(id, source, page); // The log was replaced, and this is its newest page.
        continue;
      }
      const last = source.events.at(-1)?.seq || Infinity;
      source.events = [...source.events, ...page.events.filter((e) => e.seq < last)];
      source.older = page.older || "";
    }
  } catch (error) {
    if (session === state.session) toast(errorMessage(error));
  } finally {
    loadingOlder = false;
    if (session === state.session) {
      updateNotices();
      scheduleAlerts();
    }
  }
}

/** @param {Set<string>} set @param {string} key @returns {void} */
function toggleNotice(set, key) {
  if (!set.delete(key)) set.add(key);
  render();
}
document.addEventListener("click", async (event) => {
  if (!(event.target instanceof Element)) return;
  const link = event.target.closest("#bell-menu a");
  if (link instanceof HTMLElement) {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    // The page that opens shows these notices as unread. Leaving it reads them.
    keepBellUnread = true;
    event.preventDefault();
    $("#bell-menu").hidePopover();
    openNotice(link.dataset.notice || "");
    return;
  }
  const button = event.target.closest("[data-action]");
  if (!(button instanceof HTMLElement)) return;
  const id = button.dataset.id || "";
  switch (button.dataset.action) {
    case "events-read": markNoticesRead(null); break;
    case "events-level": noticeFilter.level = button.dataset.filter || ""; render(); break;
    case "notices-clear": {
      const inBell = !!button.closest("#bell-menu"),
        filtered = !inBell && (noticeFilter.level || noticeFilter.node || noticeFilter.type);
      clearNotices(filtered ? notices().filter(matchesNoticeFilter) : null);
      break;
    }
    case "notice-clear": {
      // Keep the keyboard where the next notification moves to.
      const list = notices().filter(matchesNoticeFilter),
        index = list.findIndex((n) => n.key === id),
        next = list[index + 1] || list[index - 1];
      if (index < 0) break;
      clearNotices([list[index]]);
      (next && find(`.notice-clear[data-id="${CSS.escape(next.key)}"]`) || $("#content")).focus({ preventScroll: true });
      break;
    }
    case "events-unfilter": Object.assign(noticeFilter, { level: "", node: "", type: "" }); render(); break;
    case "events-older": await loadOlderNotices(); break;
    case "event-toggle": toggleNotice(openNotices, id); break;
    case "event-json": toggleNotice(jsonNotices, id); break;
    case "event-copy": {
      const notice = notices().find((n) => n.key === id);
      try {
        await navigator.clipboard.writeText(noticeJSON(notice?.event.data || {}));
        toast("Copied to clipboard");
      } catch {
        toast("Clipboard unavailable. Show the JSON and copy it.");
      }
    }
  }
});
document.addEventListener("change", (event) => {
  if (!(event.target instanceof HTMLSelectElement)) return;
  if (event.target.id === "events-machine") noticeFilter.node = event.target.value;
  else if (event.target.id === "events-type") noticeFilter.type = event.target.value;
  else if (event.target.id === "events-retention") {
    saveRetention(Number(event.target.value));
    return;
  }
  else return;
  render();
});
document.getElementById("desktop-notices-switch")?.addEventListener("change", (event) => {
  if (event.target instanceof HTMLInputElement) void chooseDesktop(event.target.checked);
});
for (const type of ["focus", "blur"])
  window.addEventListener(type, () => {
    syncFocusLock();
    if (lookingAtConsole()) closeDesktopAlerts();
  });
document.addEventListener("visibilitychange", syncFocusLock);
document.getElementById("bell-menu")?.addEventListener("beforetoggle", (event) => {
  if (event.newState !== "open") return;
  fillBell();
  const box = $("#bell").getBoundingClientRect(),
    width = document.documentElement.clientWidth;
  $("#bell-menu").style.top = box.bottom + 8 + "px";
  $("#bell-menu").style.right = (width < 500 ? 12 : width - box.right) + "px";
});
document.getElementById("bell-menu")?.addEventListener("toggle", (event) => {
  $("#bell").setAttribute("aria-expanded", String(event.newState === "open"));
  if (event.newState === "open") return;
  /** @type {NodeListOf<HTMLElement>} */
  const rows = document.querySelectorAll("#bell-list [data-notice]"),
    shown = new Set([...rows].map((row) => row.dataset.notice || ""));
  if (!keepBellUnread) markNoticesRead(shown);
  keepBellUnread = false;
});
