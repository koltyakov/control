// @ts-check
/** @import { ConsoleSession } from "./api.js" */
/** @import { Background } from "./background-art.js" */
import { backgroundImage, isBackground } from "./background-art.js";
import { state } from "./state.js";
import { $ } from "./ui.js";

/** @type {Background} */
let selected = "plain";

/** @param {ConsoleSession} session @param {"appearance" | "background"} setting @returns {string} */
function storageKey(session, setting) {
  return `control-${setting}:${session.role}:${session.userId}`;
}

/** @param {ConsoleSession | null} session @returns {void} */
export function loadAppearance(session) {
  selected = "plain";
  const root = document.documentElement;
  delete root.dataset.appearance;
  if (!session) return;
  root.dataset.appearance = "simple";
  try {
    if (localStorage.getItem(storageKey(session, "appearance")) === "prism") root.dataset.appearance = "prism";
    const stored = localStorage.getItem(storageKey(session, "background"));
    if (isBackground(stored)) selected = stored;
  } catch {
    /* Browser storage is optional. */
  }
  applyBackground();
}

/** @param {"appearance" | "background"} setting @param {string} id @returns {void} */
export function chooseAppearance(setting, id) {
  if (!state.session) return;
  if (setting === "appearance") {
    if (id !== "simple" && id !== "prism") return;
    document.documentElement.dataset.appearance = id;
  } else {
    if (!isBackground(id)) return;
    selected = id;
  }
  try {
    const key = storageKey(state.session, setting);
    if (id === "plain" || id === "simple") localStorage.removeItem(key);
    else localStorage.setItem(key, id);
  } catch {
    /* Keep the choice for this session. */
  }
  applyBackground();
}

/** @returns {string} */
export function appearanceChoices() {
  return `<div class="menu-theme">
    <span>Theme</span>
    <div class="segmented appearance-choices" role="group" aria-label="Theme">
      <button type="button" data-action="appearance" data-id="simple">Simple</button>
      <button type="button" data-action="appearance" data-id="prism">Prism</button>
    </div>
  </div>`;
}

/** @returns {string} */
export function backgroundChoices() {
  return `<div class="background-choices" role="group" aria-label="Background">${["Plain", "Drift", "Keycaps", "Relay"].map(
    (label) => `<button type="button" data-action="background" data-id="${label.toLowerCase()}"><span aria-hidden="true"></span><span>${label}</span></button>`,
  ).join("")}</div>`;
}

// The picker and the page use the same SVG for each style and color scheme.
/** @type {Map<string, string>} */
const images = new Map();

/** @param {Background} choice @returns {string} */
function imageFor(choice) {
  const light = document.documentElement.dataset.theme === "light";
  const key = `${choice}:${light}`;
  const cached = images.get(key);
  if (cached) return cached;
  const image = backgroundImage(choice, light);
  images.set(key, image);
  return image;
}

// Update both pickers in place to preserve focus and unfinished form input.
/** @returns {void} */
export function updateAppearanceChoices() {
  const appearance = document.documentElement.dataset.appearance;
  for (const button of document.querySelectorAll("button[data-action=appearance]")) {
    button.setAttribute("aria-pressed", String(button.getAttribute("data-id") === appearance));
  }
  for (const button of document.querySelectorAll("button[data-action=background]")) {
    const id = button.getAttribute("data-id");
    if (!isBackground(id)) continue;
    button.setAttribute("aria-pressed", String(selected === id));
    if (button.closest("#account-menu:not(:popover-open)")) continue;
    if (id === "plain") {
      $("span:last-child", button).textContent = appearance === "prism" ? "Default" : "Plain";
    } else {
      $("span", button).style.backgroundImage = imageFor(id);
    }
  }
}

/** @returns {void} */
export function applyBackground() {
  if (!state.session) return;
  $(".content-scroll").style.backgroundImage = imageFor(selected);
  updateAppearanceChoices();
}

$("#menu-appearance").innerHTML = appearanceChoices();
$("#menu-background").innerHTML = backgroundChoices();
$("#account-menu").addEventListener("toggle", () => {
  if ($("#account-menu").matches(":popover-open")) updateAppearanceChoices();
});
