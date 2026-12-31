// @ts-check
/** @import { FleetUser } from "./api.js" */
/** @import { ConsoleActions } from "./state.js" */
import { api } from "./api.js";
import { avatarCharacter, avatarImage } from "./avatar-art.js";
import { personImage, personPrefix, randomPeople } from "./avatar-people.js";
import { state } from "./state.js";
import { $, find, esc, icon } from "./ui.js";

/** @returns {string} */
function randomSeed() {
  return [...crypto.getRandomValues(new Uint8Array(8))].map((byte) => byte.toString(16).padStart(2, "0")).join("");
}

// Seven different characters. Plain random picks would usually repeat one.
/** @returns {Map<string, string>} Seeds by character name. */
function randomAnimals() {
  /** @type {Map<string, string>} */
  const cast = new Map();
  while (cast.size < 7) {
    const seed = randomSeed();
    cast.set(avatarCharacter(seed), seed);
  }
  return cast;
}

// An account without a picture shows the first letter of its name.
/** @param {string} name @param {string | undefined} seed @returns {string} */
function picture(name, seed) {
  if (seed?.startsWith(personPrefix)) return personImage(seed);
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

/** @param {string} group @returns {string} */
function renderChoices(group) {
  const cast = group === "people" ? randomPeople(randomSeed) : randomAnimals();
  return [["initial", ""], ...cast]
    .map(([name, seed]) => `<button type="button" class="avatar" data-action="use-avatar" data-id="${seed}" aria-label="${name[0].toUpperCase() + name.slice(1)}" aria-pressed="${seed === (state.session?.avatar || "")}">${ownPicture(seed)}</button>`)
    .join("");
}

/** @returns {string} */
export function renderAvatarSettings() {
  return `<section id="avatar-settings" class="panel content-card">
    <h2>Profile picture</h2>
    <p>Your picture appears in every browser where you sign in.</p>
    <div class="avatar-controls">
      <div class="segmented" role="group" aria-label="Picture type">
        <button type="button" data-action="avatar-group" data-id="people" aria-pressed="true">People</button>
        <button type="button" data-action="avatar-group" data-id="animals" aria-pressed="false">Animals</button>
      </div>
      <button type="button" class="secondary" data-action="shuffle-avatars">${icon("refresh")}Shuffle</button>
    </div>
    <div class="avatar-picker">
      <span class="avatar avatar-current" aria-hidden="true">${ownPicture(state.session?.avatar)}</span>
      <div class="avatar-choices" data-group="people" role="group" aria-label="People">${renderChoices("people")}</div>
      <div class="avatar-choices" data-group="animals" role="group" aria-label="Animals" hidden></div>
    </div>
  </section>`;
}

let saving = false;
/** @satisfies {ConsoleActions} */
export const avatarActions = {
  "avatar-group"({ button, id }) {
    if (button.getAttribute("aria-pressed") === "true") return;
    for (const option of document.querySelectorAll("[data-action=avatar-group]"))
      option.setAttribute("aria-pressed", String(option === button));
    // Keep both rows until Shuffle so browsing never loses a suggestion.
    for (const row of document.querySelectorAll("#avatar-settings .avatar-choices")) {
      row.toggleAttribute("hidden", row.getAttribute("data-group") !== id);
      if (!row.hasAttribute("hidden") && !row.childElementCount) row.innerHTML = renderChoices(id);
    }
  },
  "shuffle-avatars"() {
    const row = $("#avatar-settings .avatar-choices:not([hidden])");
    row.innerHTML = renderChoices(row.dataset.group || "people");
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
