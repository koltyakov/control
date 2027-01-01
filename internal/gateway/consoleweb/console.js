// @ts-check
/** @import { ConsoleSession, FleetKey, FleetLock } from "./api.js" */
/** @import { ConsoleActions, Auxiliary } from "./state.js" */
import { api } from "./api.js";
import { state, administers, changes } from "./state.js";
import { $, find, errorMessage, formFields, age, empty, clock, enhanceSelects, toast, clearToast } from "./ui.js";
import { drawMesh, revealPassword } from "./login.js";
import { tableActions, loadMachineOrder, groupedMachines, renderOverview, renderMachinesPage, layoutMachineTable } from "./machines.js";
import { machineDrag, cancelMachineDrag } from "./machine-drag.js";
import { closeDialog, formDialog, closeRowMenu, syncRowMenu, toggleRowMenu } from "./dialogs.js";
import { lockActionsByName, loadLockView, renderLock } from "./access-lock.js";
import { activityActions, auditPath, mergeAudit, activityPageActions, renderActivityPage } from "./activity.js";
import { avatarActions, showAvatar } from "./avatar.js";
import { applyBackground, chooseAppearance, loadAppearance, updateAppearanceChoices } from "./appearance.js";
import { accountActions, keyPageActions, renderAccount, renderKeys, renderUpdates, renderUsers, updatePageActions, userPageActions } from "./accounts.js";
import { machineActions, refreshMachineDetails, machineDetails } from "./machine-details.js";
import { secretActions } from "./secrets.js";
import { proxyActions } from "./proxy.js";
import { invitationActions, updateInvitation, updateInstallationProxies, invitationPageActions, renderInvitations } from "./invitations.js";
import { desktopNotices, leaveEventsPage, noticePageActions, renderEventsPage, resetNotices, startNotices, syncNotices } from "./events.js";
import { setupScrollbar } from "./scrollbar.js";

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
  applyBackground();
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
  $(mobile ? "#account-button" : "#page-actions").before(
    $("[data-action=refresh]"), $("#bell"),
  );
  if (mobile) $(".page-name").append($("#freshness"));
  else $(".heading-actions").prepend($("#freshness"));
}
layoutNavigation();
setupScrollbar($(".content-scroll"), $("#content"));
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

/** @returns {void} */
export function showLogin() {
  cancelMachineDrag();
  state.generation++;
  clearToast();
  closeRowMenu();
  state.session = null;
  loadAppearance(null);
  state.snapshot = null;
  $("#nav-update-alert").hidden = true;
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
  loadAppearance(session);
  state.machineOrder = loadMachineOrder();
  state.sort = state.machineOrder.length ? "custom" : "name";
  state.descending = false;
  $("#login").hidden = true;
  $("#app").hidden = false;
  $("#profile-name").textContent = session.username;
  $("#menu-name").textContent = session.username;
  $("#menu-role").textContent =
    session.role === "superuser" ? "Gateway admin" : administers(session) ? "Administrator" : "Fleet owner";
  $("#profile-role").textContent = $("#menu-role").textContent;
  $("#gateway-host").textContent = location.host;
  showAvatar();
  $("#operator-nav").hidden = !administers(session);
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

// Actions for a whole page sit in its heading, next to Refresh.
/** @returns {string} */
function pageActions() {
  const auxiliary = state.auxiliary;
  if (state.page === "events") return noticePageActions();
  if (!auxiliary || auxiliary.page !== state.page) return "";
  switch (auxiliary.page) {
    case "invitations": return invitationPageActions(auxiliary.data);
    case "keys": return keyPageActions(auxiliary.data);
    case "users": return userPageActions();
    case "updates": return updatePageActions();
    case "activity": return activityPageActions(auxiliary.data);
    default: return "";
  }
}
let shownPageActions = "";
/** @returns {void} */
function renderPageActions() {
  const next = pageActions();
  // Unchanged buttons keep keyboard focus through polling.
  if (next === shownPageActions) return;
  shownPageActions = next;
  const slot = $("#page-actions"),
    active = document.activeElement,
    action = active instanceof HTMLElement && slot.contains(active) ? active.dataset.action : "";
  slot.innerHTML = next;
  if (action) (find(`[data-action="${CSS.escape(action)}"]`, slot) || $("#content")).focus({ preventScroll: true });
}

/** @returns {void} */
export function render() {
  if (!state.session) return;
  refreshMachineDetails();
  // Polling may update the snapshot, but cannot replace a captured drag handle.
  if (machineDrag) return;
  const content = $("#page-content");
  const machineScrollLeft = find(".machine-table", content)?.scrollLeft || 0;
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
    // The same machine can appear in more than one of these.
    const region = ["machine-table", "update-alert", "updates-table"].find((name) => active.closest("." + name));
    if (region && focusSelector && !active.id) focusSelector = `.${region} ${focusSelector}`;
    if (active instanceof HTMLInputElement && active.id === "machine-search")
      selection = [active.selectionStart, active.selectionEnd];
  }
  const disclosed = [...content.querySelectorAll("details[open][id]")].map((details) => details.id);
  if (state.page === "overview")
    content.innerHTML = state.snapshot
      ? renderOverview()
      : empty("Loading your fleet", "Waiting for the gateway snapshot.");
  if (state.page === "machines") renderMachinesPage(content);
  if (state.page === "activity") renderActivityPage(content);
  if (state.page === "events") renderEventsPage(content);
  if (state.page === "account") {
    content.innerHTML = renderAccount();
    updateAppearanceChoices();
  }
  if (["invitations", "keys", "users", "updates", "lock"].includes(state.page)) {
    const auxiliary = state.auxiliary;
    if (!auxiliary || auxiliary.page !== state.page)
      content.innerHTML = empty("Loading", "Fetching current records from the gateway.");
    else switch (auxiliary.page) {
      case "invitations": content.innerHTML = renderInvitations(auxiliary.data); break;
      case "keys": content.innerHTML = renderKeys(auxiliary.data, auxiliary.lock); break;
      case "users": content.innerHTML = renderUsers(auxiliary.data); break;
      case "updates": content.innerHTML = renderUpdates(auxiliary.data); break;
      case "lock": content.innerHTML = renderLock(auxiliary.data); break;
    }
  }
  renderPageActions();
  for (const id of disclosed) find("#" + CSS.escape(id), content)?.setAttribute("open", "");
  enhanceSelects(content);
  content.setAttribute("aria-busy", "false");
  if (state.page === "overview" || state.page === "machines")
    layoutMachineTable(machineScrollLeft);
  const replacement = focusSelector && find(focusSelector, content);
  if (replacement) {
    replacement.focus({ preventScroll: true });
    if (selection && replacement instanceof HTMLInputElement) replacement.setSelectionRange(...selection);
  }
  syncRowMenu();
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
    elapsed = state.updatedAt ? Date.now() - Date.parse(state.updatedAt) : 0;
  indicator.hidden = !state.updatedAt || !Number.isFinite(elapsed) || state.page === "account";
  if (indicator.hidden) return;
  indicator.textContent = `Updated ${age(state.updatedAt)} ago`;
  indicator.classList.toggle("delayed", elapsed > 30000);
}
setInterval(() => {
  if (state.session && !document.hidden) updateFreshness();
}, 1000);
// The lock only adds a hint to each key, so the page works without it.
/** @returns {Promise<{data: FleetKey[], lock: FleetLock | null}>} */
async function loadKeys() {
  const [data, lock] = await Promise.all([api("fleet/keys"), api("fleet/vault").catch(() => null)]);
  return { data, lock };
}
/** @param {boolean} [manual] @returns {Promise<void>} */
export async function refresh(manual = false) {
  // Hidden tabs pause polling unless desktop notifications are on, but the
  // first load after sign-in still runs.
  // A console opened in a background tab would otherwise show an empty fleet
  // until it is first shown.
  if (!state.session || state.busy || (document.hidden && !manual && state.snapshot && !desktopNotices())) return;
  state.busy = true;
  const page = state.page,
    session = state.session,
    generation = state.generation,
    button = $("[data-action=refresh]");
  if (manual) button.classList.add("spinning");
  try {
    const snapshot = await api("status");
    if (session !== state.session) return;
    state.snapshot = snapshot;
    syncNotices(manual);
    updateInstallationProxies();
    $("#nav-count").textContent = String(groupedMachines(snapshot.nodes).length);
    $("#nav-update-alert").hidden = !administers(session) || !snapshot.gateway?.updateAttention;
    $("#gateway-host").textContent = snapshot.gateway?.url || location.host;
    $("#gateway-host").title = $("#gateway-host").textContent;
    /** @type {Auxiliary | null} */
    let auxiliary = null;
    switch (page) {
      case "invitations": auxiliary = {page, data: await api("fleet/installations")}; break;
      case "keys": auxiliary = {page, ...(await loadKeys())}; break;
      case "users": auxiliary = {page, data: await api("admin/users")}; break;
      case "updates": auxiliary = {page, data: await api("admin/updates")}; break;
      case "lock": auxiliary = {page, data: await loadLockView(session)}; break;
      case "activity":
        if (generation !== state.generation) return;
        auxiliary = {page, data: await api(auditPath())};
        break;
    }
    if (session !== state.session) return;
    if (auxiliary && page === state.page && generation === state.generation)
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
    if (session !== state.session || page !== state.page || generation !== state.generation) return;
    if (machineDrag) return;
    // Resource refreshes preserve focus. Never replace an in-progress password form.
    if (page !== "account") {
      render();
      state.updatedAt = snapshot.observedAt;
    }
    banner("");
  } catch (error) {
    if (session === state.session && generation === state.generation) banner(errorMessage(error));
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
    (["users", "updates"].includes(page) && !administers(state.session))
  )
    page = "overview";
  if (state.page === "events" && page !== "events") leaveEventsPage();
  state.page = page;
  state.generation++;
  state.auxiliary = null;
  state.updatedAt = null;
  banner("");
  const title = pages[page];
  $("#page-title").textContent = title;
  $("#page-scope").textContent = page === "activity" && administers(state.session) ? "All fleets" : "";
  $("#page-scope").hidden = !$("#page-scope").textContent;
  // Refresh never re-renders the password form, so it has nothing to update there.
  $("[data-action=refresh]").hidden = page === "account";
  $(".heading-actions [data-action=add]").hidden = ![
    "overview",
    "machines",
    "invitations",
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

document.addEventListener("change", (event) => {
  if (event.target instanceof HTMLSelectElement && event.target.id === "audit-category") {
    state.auditCategory = event.target.value;
    state.generation++;
    state.auxiliary = null;
    state.updatedAt = null;
    banner("");
    render();
    if (state.busy) pendingRefresh = true;
    else refresh();
  }
});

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

/** @type {ConsoleActions} */
const actions = {
  ...tableActions,
  ...machineActions,
  ...secretActions,
  ...proxyActions,
  ...invitationActions,
  ...activityActions,
  ...accountActions,
  ...avatarActions,
  ...lockActionsByName,

  appearance({ id }) {
    chooseAppearance("appearance", id);
  },
  background({ id }) {
    chooseAppearance("background", id);
  },
  theme({ button }) {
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
  },
  close() {
    closeDialog();
  },
  refresh() {
    return refresh(true);
  },
  logout() {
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
  },
  async copy({ button, session }) {
    try {
      await navigator.clipboard.writeText(
        $(button.dataset.copy || "#secret-value").textContent || "",
      );
      if (session !== state.session) return;
      toast("Copied to clipboard");
    } catch {
      if (session === state.session) toast("Clipboard unavailable. Select and copy the displayed value.");
    }
  },
};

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
  const generation = state.generation;
  try {
    if (action === "machine-menu" || action === "key-menu") {
      toggleRowMenu(button);
      return;
    }
    if (button.closest("#machine-menu")) closeRowMenu(true);
    if (action && Object.hasOwn(actions, action))
      await actions[action]({ button, id, name, node, session });
  } catch (error) {
    if (session === state.session && (action !== "audit-more" || generation === state.generation)) toast(errorMessage(error));
  }
});

changes.addEventListener("unauthorized", showLogin);
changes.addEventListener("render", render);
changes.addEventListener("refresh", () => {
  if (state.busy) pendingRefresh = true;
  else refresh();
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
