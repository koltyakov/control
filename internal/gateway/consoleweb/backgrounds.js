// @ts-check
/** @import { ConsoleSession } from "./api.js" */
/** @import { Background } from "./background-art.js" */
import { backgroundImage, isBackground } from "./background-art.js";
import { state } from "./state.js";
import { $ } from "./ui.js";

/** @type {Background} */
let selected = "plain";

/** @param {ConsoleSession} session @returns {string} */
function storageKey(session) {
  return `control-background:${session.role}:${session.userId}`;
}

/** @param {ConsoleSession} session @returns {void} */
export function loadBackground(session) {
  selected = "plain";
  try {
    const stored = localStorage.getItem(storageKey(session));
    if (isBackground(stored)) selected = stored;
  } catch {
    /* Browser storage is optional. */
  }
}

/** @param {string} id @returns {void} */
export function chooseBackground(id) {
  if (!state.session || !isBackground(id)) return;
  selected = id;
  try {
    const key = storageKey(state.session);
    if (id === "plain") localStorage.removeItem(key);
    else localStorage.setItem(key, id);
  } catch {
    /* Keep the choice for this session. */
  }
  applyBackground();
}

// Update both pickers in place to preserve focus and unfinished form input.
/** @returns {string} */
export function backgroundChoices() {
  return `<div class="background-choices" role="group" aria-label="Background">${["Plain", "Drift", "Keycaps", "Relay"].map(
    (label) => `<button type="button" data-action="background" data-id="${label.toLowerCase()}"><span aria-hidden="true"></span>${label}</button>`,
  ).join("")}</div>`;
}

/** @type {Map<Background, string>} */
const previews = new Map();
let previewTheme = "";

/** @returns {void} */
function updateChoices() {
  const theme = document.documentElement.dataset.theme || "dark";
  if (theme !== previewTheme) {
    previews.clear();
    previewTheme = theme;
  }
  for (const button of document.querySelectorAll("button[data-action=background]")) {
    const id = button.getAttribute("data-id");
    if (!isBackground(id)) continue;
    button.setAttribute("aria-pressed", String(selected === id));
    if (button.closest("#account-menu:not(:popover-open)")) continue;
    if (!previews.has(id)) previews.set(id, backgroundImage(id, "users", theme === "light"));
    $("span", button).style.backgroundImage = previews.get(id) || "none";
  }
}

/** @returns {void} */
export function applyBackground() {
  if (!state.session) return;
  const light = document.documentElement.dataset.theme === "light";
  $(".content-scroll").style.backgroundImage = backgroundImage(selected, state.page, light);
  updateChoices();
}

$("#menu-background").innerHTML = backgroundChoices();
$("#account-menu").addEventListener("toggle", () => {
  if ($("#account-menu").matches(":popover-open")) updateChoices();
});
