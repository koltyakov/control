// @ts-check


/**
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
export function $(selector, root = document) {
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
export function find(selector, root = document) {
  return /** @type {SelectedElement<S> | null} */ (root.querySelector(selector));
}
/** @param {unknown} error @returns {string} */
export function errorMessage(error) {
  return error instanceof Error ? error.message : "Unexpected console error.";
}
/** @param {HTMLFormElement} form @returns {Record<string, string>} */
export function formFields(form) {
  /** @type {Record<string, string>} */
  const fields = {};
  for (const [name, value] of new FormData(form)) {
    if (typeof value !== "string") throw new Error("File fields are not supported.");
    fields[name] = value;
  }
  return fields;
}
/** @param {unknown} value @returns {string} */
export const esc = (value) =>
  String(value ?? "").replace(
    /[&<>"']/g,
    (c) =>
      (/** @type {Record<string, string>} */ ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }))[
        c
      ],
  );

// Static paths only. Fleet-provided values never select SVG markup.
/** @type {Record<string, string>} */
export const icons = {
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
  // Solid platform marks. Tux is cut out with the color of the tile behind it.
  mac:
    '<path fill="currentColor" stroke="none" d="M12 6c-.2-2.8 2-5 4.8-5-.1 2.7-2.2 5-4.8 5Zm8.4 2.4c-3.4 2.1-3.4 7 .6 8.6-1.2 3-3 6-5.1 6-1.4 0-2.2-1-3.9-1-1.6 0-2.6 1-3.9 1C5.7 23 2 17.4 2 12.6 2 8.7 4.5 6 7.8 6c1.6 0 3 1.1 4.1 1.1 1 0 2.7-1.2 4.6-1.2 1.6 0 3 .8 3.9 2.5Z"/>',
  windows:
    '<path fill="currentColor" stroke="none" d="M2 2h9.3v9.3H2zm10.7 0H22v9.3h-9.3zM2 12.7h9.3V22H2zm10.7 0H22V22h-9.3z"/>',
  linux:
    '<path fill="currentColor" stroke="none" fill-rule="evenodd" d="M12 1c-4 0-5 3.4-5 6.7 0 2.3-4.5 6.2-3.8 10l3 2.2c3.8 2.6 7.8 2.6 11.6 0l3-2.2C21.5 14 17 10 17 7.7 17 4.4 16 1 12 1Zm0 9c3.6-2 7.4 10 0 10S8.4 8 12 10ZM11.6 6.8a1.3 1.9 0 1 0-2.6 0 1.3 1.9 0 1 0 2.6 0Zm3.4 0a1.3 1.9 0 1 0-2.6 0 1.3 1.9 0 1 0 2.6 0Z"/><path fill="var(--mark-background)" stroke-width="1.2" d="m9 9 3-1.4L15 9l-3 1.8ZM2 20l1-3 2.8-.6L9 21l-1 1.4-6-1ZM22 20l-1-3-2.8-.6L15 21l1 1.4 6-1Z"/><path d="M10.6 6.6v.3m2.8-.3v.3"/>',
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
  shield:
    '<path d="M12 2 21 5.5V11C21 16.5 17 20 12 22 7 20 3 16.5 3 11V5.5Z"/><path fill="currentColor" stroke="none" d="M12 2V22C7 20 3 16.5 3 11V5.5Z"/>',
  user: '<circle cx="12" cy="8" r="4"/><path d="M4 21v-1a6 6 0 0 1 6-6h4a6 6 0 0 1 6 6v1"/>',
  minus: '<path d="M5 12h14"/>',
  clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
  arrow: '<path d="M4 12h16m-6-6 6 6-6 6"/>',
  next: '<path d="m9 6 6 6-6 6"/>',
  copy: '<rect x="9" y="9" width="12" height="12" rx="2"/><path d="M5 15H4a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1h10a1 1 0 0 1 1 1v1"/>',
  more: '<circle cx="5" cy="12" r="1"/><circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/>',
  search: '<circle cx="10" cy="10" r="6"/><path d="m15 15 6 6"/>',
  chevron: '<path d="m7 10 5 5 5-5"/>',
  check: '<path d="m5 12 5 5 9-10"/>',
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
export function icon(name) {
  return `<svg class="icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${icons[name || "machine"] || icons.machine}</svg>`;
}
/** @type {NodeListOf<HTMLElement>} */ (document.querySelectorAll("[data-icon]")).forEach((element) => {
  element.innerHTML = icon(element.dataset.icon);
});

/** @param {unknown} value @returns {string} */
export function bytes(value) {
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
export function capacity(used, total) {
  if (used == null || !total) return "Unknown";
  const [value, unit] = bytes(used).split(" ");
  const limit = bytes(total);
  return `${limit.endsWith(" " + unit) ? value : bytes(used)} / ${limit}`;
}
/** @param {number | null | undefined} used @param {number | null | undefined} total @returns {number | null} */
export function percent(used, total) {
  return used != null && total != null && total > 0 ? Math.min(100, Math.max(0, (used / total) * 100)) : null;
}
/** @param {string | null | undefined} value @returns {string} */
export function age(value) {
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
export function date(value) {
  return !value || String(value).startsWith("0001")
    ? "Unknown"
    : new Date(value).toLocaleString();
}
/** @param {string} value @returns {string} */
function shortDate(value) {
  return new Date(value).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}
// How long ago or how soon, then the time itself. The title has the full date.
/** @param {string | null | undefined} value @param {string} [relative] @returns {string} */
export function when(value, relative) {
  if (!known(value)) return "Unknown";
  // Whole minutes, so an unchanged page is not redrawn on every refresh.
  const elapsed = age(value);
  return `<span class="when" title="${esc(date(value))}">${esc(relative || (elapsed.endsWith("s") ? "Just now" : elapsed + " ago"))}<small class="muted">${esc(shortDate(value))}</small></span>`;
}
/** @param {string} value @returns {string} Empty once the time has passed. */
export function timeLeft(value) {
  const seconds = (Date.parse(value) - Date.now()) / 1000;
  if (!Number.isFinite(seconds) || seconds <= 0) return "";
  if (seconds < 60) return "in under a minute";
  if (seconds < 3600) return "in " + Math.floor(seconds / 60) + "m";
  if (seconds < 86400) return "in " + Math.floor(seconds / 3600) + "h " + Math.floor((seconds % 3600) / 60) + "m";
  return "in " + Math.floor(seconds / 86400) + "d " + Math.floor((seconds % 86400) / 3600) + "h";
}
/** @param {string | undefined} os @returns {string} */
export function osName(os) {
  return (
    (/** @type {Record<string, string>} */ ({ darwin: "macOS", windows: "Windows", linux: "Linux" }))[os || ""] ||
    os ||
    "Unknown OS"
  );
}

/** @param {string | null | undefined} value @returns {value is string} */
export function known(value) {
  return !!value && !String(value).startsWith("0001");
}

/** @param {string} value @returns {string} */
export function clock(value) {
  return new Date(value).toLocaleTimeString([], {
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}

/** @param {number} count @param {string} noun @returns {string} */
export function plural(count, noun) {
  return count + " " + noun + (count === 1 ? "" : "s");
}
// Blue is normal work, amber asks for a look and red is a failure. Each state
// also has its own shape, so color is never the only difference.
/** @type {Record<string, [string, string?]>} */
const badgeStyles = {
  Busy: ["work", "activity"],
  Idle: ["idle"],
  Reserved: ["held", "lock"],
  Updating: ["held", "refresh"],
  Pending: ["held", "clock"],
  Enabling: ["wait", "clock"],
  Disabling: ["wait", "clock"],
  Offline: ["away"],
  Disabled: ["muted", "minus"],
  Revoked: ["muted", "minus"],
  Expired: ["muted", "minus"],
  Failed: ["bad", "warning"],
};
/** @param {string} label @returns {string} */
export function badge(label) {
  const [tone, iconName] = badgeStyles[label] || [""];
  return toneBadge(label, tone, iconName);
}
/** @param {string} label @param {string} [tone] @param {string} [iconName] @returns {string} */
export function toneBadge(label, tone = "", iconName = "") {
  return `<span class="badge ${esc(tone)}">${iconName ? icon(iconName) : '<span class="status-dot"></span>'}${esc(label)}</span>`;
}
// Only a disk can run out for good, so only its meter warns.
/** @param {number | null | undefined} value @param {string} label @param {boolean} [limited] @param {string} [displayValue] @returns {string} */
export function meter(value, label, limited = false, displayValue) {
  if (value == null || !Number.isFinite(value))
    return '<span class="unknown">—<span class="sr-only">Unknown</span></span>';
  const warning = limited && value >= 85,
    tone = warning ? (value >= 95 ? " full" : " warning") : "",
    description = warning ? `${label}, low disk space` : label;
  return `<div class="resource${tone}"><meter min="0" max="100"${limited ? ' low="85" high="95" optimum="0"' : ""} value="${Math.min(100, Math.max(0, value))}" aria-label="${esc(description)}"></meter><span>${warning ? icon("warning") : ""}${esc(displayValue ?? Math.round(value) + "%")}</span></div>`;
}
/** @param {string} title @param {string} description @param {string} [action] @returns {string} */
export function empty(title, description, action = "") {
  return `<div class="empty"><strong>${esc(title)}</strong><p>${esc(description)}</p>${action}</div>`;
}
/** @param {string} title @param {string} body @param {string} [side] @returns {string} */
export function panel(title, body, side = "") {
  return `<section class="panel"><div class="panel-heading"><h2>${title}</h2>${side}</div>${body}</section>`;
}
/** @param {string[]} headers @param {string[]} rows @param {string} [className] @returns {string} */
export function table(headers, rows, className = "") {
  return `<div class="table-wrap" role="region" aria-label="Records" tabindex="0"><table class="${esc(className)}"><thead><tr>${headers
    .map((h) => `<th scope="col">${esc(h)}</th>`)
    .join("")}</tr></thead><tbody>${rows.join("")}</tbody></table></div>`;
}

// Styled listbox over a hidden native select. The select stays the source of
// truth for form data and filters; the button and popover only present it.
let selectCount = 0;
/** @param {ParentNode} root @returns {void} */
export function enhanceSelects(root) {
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
export function toast(message, action) {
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

/**
 * Clear the old session's message and any action attached to it.
 * @returns {void}
 */
export function clearToast() {
  clearTimeout(toastTimer);
  $("#toast").hidden = true;
  $("#toast").textContent = "";
}
