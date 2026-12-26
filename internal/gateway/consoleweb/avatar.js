// @ts-check
/** @import { FleetUser } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { api } from "./api.js";
import { state } from "./state.js";
import { $, find, esc, icon } from "./ui.js";

// Generated profile pictures. An account stores only a short random seed, and
// every browser draws the same picture from its hash. Reordering or changing
// these tables therefore changes the pictures people already chose.

// Background, then the two shape colors. Every background stands out from the
// dark sidebar and from the white phone header.
/** @type {[string, string, string][]} */
const palettes = [
  ["#3b6cf0", "#c4d8ff", "#ffb65c"],
  ["#0f9b78", "#bdf3da", "#ffd873"],
  ["#e4572e", "#ffdcbd", "#7d2a55"],
  ["#7352dc", "#dccfff", "#ff9ec4"],
  ["#f2b632", "#8a3f12", "#fff3cc"],
  ["#0d8ea5", "#bdeff6", "#ff9273"],
  ["#cc3d6e", "#ffd0df", "#ffbd52"],
  ["#658532", "#e0efb6", "#ffcf5c"],
  ["#f4dfc3", "#d9623b", "#2c5a6e"],
  ["#c9dcff", "#3158c9", "#f0784e"],
  ["#c6ecd9", "#12785a", "#f2a03d"],
  ["#f8cfdc", "#b0325f", "#4f50bd"],
];
// Each shape fills one 40-unit tile. Curves and triangles only: turned bars
// could form a loaded symbol by chance.
const shapes = [
  "M0 0H40A40 40 0 0 1 0 40Z",
  "M0 0H40A20 20 0 0 1 0 0Z",
  "M0 0H40L0 40Z",
  "M20 5A15 15 0 0 1 20 35A15 15 0 0 1 20 5Z",
  "M0 0H20A20 20 0 0 1 40 20V40H20A20 20 0 0 1 0 20Z",
  "M0 0H40A40 40 0 0 1 0 40V22A22 22 0 0 0 22 0Z",
];

/**
 * FNV-1a with a final mix, so similar inputs differ in every bit.
 * @param {string} text
 * @returns {number}
 */
function hash(text) {
  let value = 0x811c9dc5;
  for (let i = 0; i < text.length; i++) value = Math.imul(value ^ text.charCodeAt(i), 0x01000193);
  value = Math.imul(value ^ (value >>> 16), 0x85ebca6b);
  value = Math.imul(value ^ (value >>> 13), 0xc2b2ae35);
  return (value ^ (value >>> 16)) >>> 0;
}

/** @returns {string} */
function randomSeed() {
  return [...crypto.getRandomValues(new Uint8Array(8))].map((byte) => byte.toString(16).padStart(2, "0")).join("");
}

// The seed only selects table entries and never becomes markup.
/** @param {string} seed @returns {string} */
export function avatarImage(seed) {
  const [background, ...colors] = palettes[hash(seed + ":palette") % palettes.length],
    lead = hash(seed + ":lead") % 2;
  const tiles = [0, 1, 2, 3].map((tile) => {
    const value = hash(seed + ":" + tile),
      color = colors[(tile + (tile >> 1) + lead) % 2],
      turn = ((value >>> 8) % 4) * 90;
    return `<path fill="${color}" transform="translate(${(tile % 2) * 40} ${(tile >> 1) * 40}) rotate(${turn} 20 20)" d="${shapes[value % shapes.length]}"/>`;
  });
  return `<svg viewBox="0 0 80 80" aria-hidden="true"><path fill="${background}" d="M0 0H80V80H0Z"/>${tiles.join("")}</svg>`;
}

// An account without a picture shows the first letter of its name.
/** @param {string} name @param {string | undefined} seed @returns {string} */
function picture(name, seed) {
  return seed ? avatarImage(seed) : `<span>${esc(name.replace("@", "").slice(0, 1).toUpperCase())}</span>`;
}

/** @param {string | undefined} seed @returns {string} */
function ownPicture(seed) {
  return picture(state.session?.username || "", seed);
}

// Decorative, because the account's name is always beside it.
/** @param {FleetUser} account @returns {string} */
export function accountAvatar(account) {
  return `<span class="avatar" aria-hidden="true">${picture(account.name, account.avatar)}</span>`;
}

/** @returns {void} */
export function showAvatar() {
  const seed = state.session?.avatar || "";
  $("#avatar").innerHTML = ownPicture(seed);
  // The Account page also holds a password form, so it is updated in place.
  const settings = find("#avatar-settings");
  if (!settings) return;
  $(".avatar-current", settings).innerHTML = ownPicture(seed);
  for (const button of settings.querySelectorAll("[data-action=use-avatar]"))
    button.setAttribute("aria-pressed", String(button.getAttribute("data-id") === seed));
}

/** @returns {string} */
function renderChoices() {
  const seeds = ["", ...Array.from({ length: 7 }, randomSeed)];
  return seeds
    .map((seed, i) => `<button type="button" class="avatar" data-action="use-avatar" data-id="${seed}" aria-label="${seed ? "Picture " + i : "Initial"}" aria-pressed="${seed === (state.session?.avatar || "")}">${ownPicture(seed)}</button>`)
    .join("");
}

/** @returns {string} */
export function renderAvatarSettings() {
  return `<section id="avatar-settings" class="panel content-card"><h2>Profile picture</h2><p>Choose a generated picture or keep your initial. It appears in every browser where you sign in.</p><div class="avatar-picker"><span class="avatar avatar-current" aria-hidden="true">${ownPicture(state.session?.avatar)}</span><div class="avatar-choices" role="group" aria-label="Pictures">${renderChoices()}</div></div><button type="button" class="secondary" data-action="shuffle-avatars">${icon("refresh")}Shuffle</button></section>`;
}

let saving = false;
/** @satisfies {ConsoleActions} */
export const avatarActions = {
  "shuffle-avatars"() {
    $("#avatar-settings .avatar-choices").innerHTML = renderChoices();
  },
  async "use-avatar"({ id, session }) {
    // One save at a time, so the last reply is also the last picture stored.
    if (saving || !session) return;
    saving = true;
    try {
      await api("session/avatar", "PUT", { avatar: id });
      session.avatar = id;
      if (session === state.session) showAvatar();
    } finally {
      saving = false;
    }
  },
};
