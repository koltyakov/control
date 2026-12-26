// @ts-check
/** @import { Machine, FleetKey, LockCredential } from "./api.js" */
import { state, requestRefresh } from "./state.js";
import { $, find, errorMessage, formFields, esc, enhanceSelects, toast } from "./ui.js";

/** @param {LockCredential} key @returns {string} */
export function accessKeyName(key) {
  return key.role === "user" && key.name === "account" ? "Fleet account key" : key.name;
}

/** @param {Machine} node @returns {boolean} */
export function canChangeStartup(node) {
  return (
    (node.runAs === "user" && ["linux", "darwin", "windows"].includes(node.os)) ||
    (node.runAs === "system" && !node.hybridId && !node.disabled && !node.controlPending && ["linux", "darwin"].includes(node.os))
  );
}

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
export function closeRowMenu(restoreFocus = false) {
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
  // Actions apply to one context of a Hybrid machine, so the menu names it.
  const target = node.hybridId
    ? `<div role="none" class="menu-target"><strong>${esc(node.name)}</strong>${node.hybridRole === "system" ? "System" : "User"} context</div>` : "";
  return target + (drawer
    ? secrets + startup + proxy + separator + item("unregister", "Unregister", true)
    : item("details", "View details") +
      item("rename", "Rename") +
      secrets +
      startup +
      proxy +
      (!node.online && node.wakeVia ? item("wake", "Wake") : "") +
      item("toggle", node.disabled ? "Enable" : "Disable") +
      separator +
      item("unregister", "Unregister", true));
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
export function syncRowMenu() {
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

window.addEventListener("resize", () => closeRowMenu());

/** @param {HTMLElement} button @returns {void} */
export function toggleRowMenu(button) {
  if (rowMenuTarget?.id === button.dataset.id && $("#machine-menu").matches(":popover-open"))
    closeRowMenu(true);
  else openRowMenu(button);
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
export function closeDialog(force = false) {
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
export function dialog(title, html, className = "") {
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
export function formDialog(title, html, handler, label = "Save", danger = false, className = "", issuance = false) {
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
        requestRefresh();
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

/** @param {string} title @param {string} value @param {string} description @returns {void} */
export function showSecret(title, value, description) {
  dialog(
    title,
    `<p>${esc(description)}</p><pre class="secret-area" id="secret-value"></pre><div class="form-actions"><button data-action="close" class="secondary">Done</button><button data-action="copy" class="primary">Copy</button></div>`,
  );
  $("#secret-value").textContent = value;
}
/** @param {string} title @param {string} message @param {() => Promise<unknown>} handler @param {string} [label] @param {string} [className] @returns {void} */
export function confirmAction(title, message, handler, label = "Confirm", className = "") {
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
