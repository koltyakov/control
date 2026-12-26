// @ts-check
// The seed is the only saved part of a portrait. Adding, removing or reordering
// characters or their colors changes pictures people have already chosen.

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

/** @typedef {[coat: string, shade: string, accent: string, background: string, alternate: string]} Palette */
/** @satisfies {Record<string, Palette>} */
const colors = {
  gold: ["#ffc342", "#dc6727", "#ee4854", "#4696dd", "#10ada8"],
  orange: ["#ff8839", "#bc433c", "#23bdac", "#76dccc", "#8780df"],
  cream: ["#fff3d5", "#de8042", "#167ed1", "#ec6071", "#208c9e"],
  pearl: ["#eff7ff", "#7991bb", "#fb5370", "#5286d8", "#9961ce"],
  silver: ["#a4bdd9", "#536693", "#ff9644", "#f27974", "#6355c9"],
  orchid: ["#c2a4ff", "#7656c9", "#ff7965", "#268ba3", "#ffb839"],
  rose: ["#ff96b8", "#d6416f", "#14b7ac", "#6170dc", "#68dfce"],
  sky: ["#66ceff", "#355fc4", "#ffa624", "#f26163", "#ffcc65"],
  mint: ["#76edc1", "#199b90", "#f34c6e", "#4677d8", "#9957c7"],
  lime: ["#acce43", "#4c903c", "#ff6651", "#3286ba", "#9051bd"],
  aqua: ["#44d2cc", "#17739c", "#ff8456", "#ffbc48", "#5158c9"],
  lemon: ["#ffe453", "#ec8d21", "#4297f7", "#d7577f", "#2589ad"],
};
const ink = "#212039", milk = "#fff9e9", pink = "#ff8e88", yolk = "#ffae29", led = "#80ffe2";

/** @param {string} color @param {string} d @returns {string} */
const shape = (color, d) => `<path fill="${color}" d="${d}"/>`;
/** @param {string} color @param {string} d @returns {string} */
const patch = (color, d) => `<path fill="${color}" stroke="none" d="${d}"/>`;
/** @param {string} d @returns {string} */
const line = (d) => `<path d="${d}"/>`;
/** @param {string} color @param {number} x @param {number} y @param {number} r @returns {string} */
const dot = (color, x, y, r) => `<circle fill="${color}" cx="${x}" cy="${y}" r="${r}"/>`;

const face = "M12 43C12 7 68 7 68 43Q68 65 40 65T12 43Z";
const cheeks = "M24 54C24 46 35 44 40 47C45 44 56 46 56 54C56 66 24 66 24 54";
const bib = "M26 88Q26 61 40 61T54 88";
const brows = "M24 29Q28 21 34 26Q32 31 24 29M56 29Q52 21 46 26Q48 31 56 29";
const blush = "M14 47q4-6 9 0q-5 6-9 0M57 47q4-6 9 0q-5 6-9 0";
const nose = patch(ink, "M35 48C35 45 45 45 45 48Q40 56 35 48") + line("M33 54Q36 58 40 53Q44 58 47 54");

/** @param {number} y @returns {string} */
function sprout(y) {
  return `<g transform="translate(40 ${y})">` +
    shape("#a0df48", "M0 0Q-11 0-12-10Q-3-11 0-4Q2-13 12-12Q12-2 0 0Z") + "</g>";
}

/** @param {string} color @returns {string} */
function beanie(color) {
  return dot(milk, 40, 8, 5) + shape(color, "M21 24C21 6 59 6 59 24Z") +
    shape(color, "M20 21Q40 15 60 21L61 29Q40 24 19 29Z") + patch(milk, "M47 20l6 1v5l-6-1Z");
}

/** @param {string} _accent @param {number} y @returns {string} */
function glasses(_accent, y) {
  return line(`M36 ${y}q4-4 8 0`) +
    `<g fill-opacity=".3" stroke-width="2.5">${dot("white", 27, y, 9)}${dot("white", 53, y, 9)}</g>`;
}

/** @param {string} color @returns {string} */
function scarf(color) {
  return shape(color, "M45 68L50 84L65 78L57 66Z") +
    shape(color, "M19 58Q40 64 61 58Q69 68 60 71Q40 77 20 71Q11 68 19 58Z") +
    patch(milk, "M49 63L53 62L55 71L51 72Z");
}

/**
 * @typedef {{ coats: (keyof typeof colors)[], y: number, x?: number, lit?: boolean,
 *   wear: (color: string, y: number) => string,
 *   draw: (coat: string, shade: string, marked: boolean, dressed: boolean) => string }} Character
 */

// Each head has room for one accessory besides the scarf.
/** @type {Record<string, Character>} */
const cast = {
  cat: {
    coats: ["gold", "orange", "silver", "rose", "mint", "orchid"], y: 40, wear: glasses,
    draw: (c, s, m) =>
      shape(c, "M12 43L15 17Q16 10 22 14L33 21Q40 19 47 21L58 14Q64 10 65 17L68 43Q70 64 40 64T12 43Z") +
      patch("#ed5c6c", "M19 30L20 18L28 24M61 30L60 18L52 24") +
      (m ? patch(s, "M36 22Q40 44 44 22Q40 21 36 22M29 24Q33 37 34 23M46 23Q47 37 51 24") : "") +
      patch(milk, cheeks) + nose +
      line("M19 48L7 46M19 53L9 56M61 48L73 46M61 53L71 56"),
  },
  dog: {
    coats: ["gold", "lemon", "silver", "sky", "orange", "orchid"], y: 39, x: 29, wear: beanie,
    draw: (c, s, m) =>
      shape(c, face) + (m ? patch(milk, "M36 18Q37 40 27 49L40 55L53 49Q43 40 44 18Z") : "") +
      shape(s, "M25 22C17 13 4 30 6 46Q7 56 16 48Q21 42 25 22ZM55 22C63 13 76 30 74 46Q73 56 64 48Q59 42 55 22Z") +
      patch(milk, cheeks) + shape(pink, "M35 54V56A5 5 0 0 0 45 56V54") +
      patch(ink, "M34 46C34 42 46 42 46 46Q40 55 34 46") + line("M31 52Q40 56 49 52"),
  },
  rabbit: {
    coats: ["cream", "pearl", "rose", "orchid", "mint", "sky"], y: 42, wear: glasses,
    draw: (c, s, m) =>
      shape(c, "M18 34C8 6 28-2 34 26Q40 25 46 26C52-2 72 6 62 34C75 53 61 66 40 66S5 53 18 34Z") +
      patch("#ed5c6c", "M22 30C15 8 26 8 29 27M58 30C65 8 54 8 51 27") +
      (m ? patch(s, "M31 30Q40 39 49 30Q40 27 31 30") : "") +
      patch(milk, cheeks) + nose,
  },
  bear: {
    coats: ["gold", "cream", "silver", "orchid", "aqua", "rose"], y: 39, wear: glasses,
    draw: (c, s, m) =>
      dot(c, 21, 23, 11) + dot(c, 59, 23, 11) + `<g stroke="none">${dot(s, 21, 23, 6)}${dot(s, 59, 23, 6)}</g>` +
      shape(c, face) + (m ? patch(s, brows) : "") +
      patch(milk, "M26 52a14 11 0 1 0 28 0a14 11 0 1 0-28 0") +
      patch(ink, "M33 47C33 42 47 42 47 47Q40 58 33 47") +
      line("M40 50V55M35 54Q40 59 45 54"),
  },
  fox: {
    coats: ["orange", "gold", "orchid", "silver", "rose", "aqua"], y: 40, wear: glasses,
    draw: (c, s, m) =>
      shape(c, "M15 37Q11 28 16 14Q17 10 21 12L35 22H45L59 12Q63 10 64 14Q69 28 65 37L73 45Q71 52 63 55L66 58L40 66L14 58L17 55Q9 52 7 45Z") +
      patch(ink, "M18 30L19 17L29 24M62 30L61 17L51 24") +
      (m ? patch(s, "M34 24Q40 26 46 24L40 38Z") : "") +
      patch(milk, "M9 45Q25 41 40 56Q55 41 71 45Q69 51 60 54L63 57L40 64L17 57L20 54Q11 51 9 45") +
      patch(ink, "M33 53C33 49 47 49 47 53Q40 64 33 53"),
  },
  frog: {
    coats: ["mint", "lime", "aqua", "lemon", "sky", "orchid"], y: 32, x: 25, wear: () => sprout(22),
    draw: (c, s, m) =>
      shape(c, "M10 39C1 16 27 8 36 24H44C53 8 79 16 70 39C80 55 62 65 40 65S0 55 10 39Z") +
      dot(milk, 25, 32, 10) + dot(milk, 55, 32, 10) +
      patch(milk, "M11 51Q40 45 69 51C64 68 16 68 11 51") +
      (m ? patch(s, blush) : "") +
      line("M24 49Q40 62 56 49M37 42v1M43 42v1"),
  },
  owl: {
    coats: ["orange", "orchid", "mint", "gold", "sky", "silver"], y: 37, wear: () => sprout(20),
    draw: (c, s, m) =>
      shape(s, "M14 33Q10 25 14 15L31 21Q40 18 49 21L66 15Q70 25 66 33C78 77 2 77 14 33Z") +
      patch(c, "M16 20Q40 34 64 20L62 45Q40 80 18 45Z") +
      dot(milk, 27, 37, 12) + dot(milk, 53, 37, 12) +
      (m ? patch(s, "M25 50l5 2 3-1-2 6ZM55 50l-5 2-3-1 2 6Z") : "") +
      shape(yolk, "M34 45L40 41L46 45L40 54Z"),
  },
  penguin: {
    coats: ["sky", "aqua", "orchid", "silver", "mint", "rose"], y: 38, wear: glasses,
    draw: (c, s, m) =>
      shape(s, "M11 45Q15 15 37 15L33 10Q44 8 47 16Q65 20 69 45C73 73 7 73 11 45Z") +
      patch(milk, "M40 36C15 3 3 63 40 63S65 3 40 36") +
      (m ? patch(c, "M20 51q4-5 9 0q-5 5-9 0M51 51q4-5 9 0q-5 5-9 0") : "") +
      shape(yolk, "M32 51Q40 45 48 51Q45 55 40 58Q35 55 32 51Z"),
  },
  cow: {
    coats: ["pearl", "cream", "orchid", "rose", "mint", "silver"], y: 37, wear: () => sprout(18),
    draw: (c, s, m) =>
      shape(milk, "M18 26Q18 16 24 10Q25 21 34 23L23 32ZM62 26Q62 16 56 10Q55 21 46 23L57 32Z") +
      shape(s, "M25 29Q17 22 5 29Q8 43 22 39M55 29Q63 22 75 29Q72 43 58 39") +
      shape(c, "M16 47Q19 17 40 17T64 47Q66 64 40 64T16 47Z") +
      patch(s, m ? "M21 31Q27 16 44 19Q44 28 33 28Z" : "M59 31Q53 16 36 19Q36 28 47 28Z") +
      shape(pink, "M21 55C21 40 59 40 59 55S21 70 21 55Z") + line("M32 53v2M48 53v2M36 59q4 3 8 0"),
  },
  lion: {
    coats: ["gold", "orange", "lemon", "rose", "sky", "orchid"], y: 37, wear: glasses,
    draw: (c, s, m) =>
      shape(s, "M30 11Q40 0 50 11Q67 7 68 24Q81 33 71 44Q76 59 60 59Q53 72 40 64Q27 72 20 59Q4 59 9 44Q-1 33 12 24Q13 7 30 11Z") +
      dot(c, 21, 24, 7) + dot(c, 59, 24, 7) +
      shape(c, "M15 39C15 12 65 12 65 39C65 68 15 68 15 39Z") +
      (m ? patch(s, "M35 21Q40 38 45 21Q40 20 35 21") : "") +
      `<g transform="translate(0 -3)">${patch(milk, cheeks)}${nose}</g>`,
  },
  koala: {
    coats: ["silver", "pearl", "sky", "orchid", "mint", "rose"], y: 40, wear: () => sprout(19),
    draw: (c, s, m) =>
      dot(c, 19, 29, 15) + dot(c, 61, 29, 15) + dot(milk, 19, 29, 9) + dot(milk, 61, 29, 9) +
      shape(c, "M15 46Q16 19 40 19T65 46C68 71 12 71 15 46Z") +
      (m ? patch(s, brows) : "") + patch(milk, cheeks) +
      shape(ink, "M34 47Q35 37 40 37T46 47C47 53 33 53 34 47Z") + line("M36 56Q40 60 44 56"),
  },
  pig: {
    coats: ["rose", "orchid", "pearl", "sky", "cream", "mint"], y: 36, wear: beanie,
    draw: (c, s, m) =>
      shape(c, face) +
      shape(pink, "M26 21Q14 10 8 29Q10 33 16 35ZM54 21Q66 10 72 29Q70 33 64 35Z") +
      (m ? patch(s, blush) : "") +
      shape(pink, "M26 49C26 38 54 38 54 49S26 60 26 49Z") +
      line("M35 48v2M45 48v2"),
  },
  elephant: {
    coats: ["silver", "sky", "orchid", "mint", "rose", "aqua"], y: 37, wear: () => sprout(17),
    draw: (c, s, m) =>
      shape(c, "M29 26C-8-12 0 82 26 53H54C80 82 88-12 51 26Z") +
      patch(s, "M24 32C2 2 5 72 24 48M56 32C78 2 75 72 56 48") +
      shape(c, "M40 63Q18 63 18 39Q18 17 40 17T62 39Q62 63 40 63Z") +
      (m ? patch(s, "M31 26Q40 18 49 26Q40 24 31 26M34 31Q40 24 46 31Z") : "") +
      shape(c, "M33 42V50C33 73 62 73 64 55C65 48 55 47 53 53C51 59 47 56 47 50V42") +
      `<path stroke="${s}" d="M38 47q2-1 4 0M39 53q2-1 4-1"/>`,
  },
  robot: {
    coats: ["lemon", "pearl", "rose", "mint", "sky", "orange"], y: 39, x: 29, wear: () => sprout(19),
    draw: (c, s, m, dressed) =>
      (dressed ? "" : line("M40 19V11") + dot(yolk, 40, 10, 5)) +
      shape(s, "M20 33H6V50H20ZM60 33H74V50H60Z") +
      shape(c, "M13 33Q13 19 27 19H53Q67 19 67 33V51Q67 63 55 63H25Q13 63 13 51Z") +
      shape(milk, "M19 39Q19 29 29 29H51Q61 29 61 39T51 49H29Q19 49 19 39Z") +
      (m ? line("M34 24h.1M40 24h.1M46 24h.1") : "") + line("M34 54Q40 60 46 54"),
  },
  server: {
    coats: ["mint", "orange", "rose", "gold", "pearl", "orchid"], y: 43, x: 29, lit: true,
    wear: (color) =>
      `<path stroke-width="6" d="M70 49Q70 55 54 55"/><path stroke="${color}" stroke-width="2.5" d="M70 49Q70 55 54 55"/>` +
      shape(color, "M5 41Q5 37 9 37H14V52H9Q5 52 5 48ZM75 41Q75 37 71 37H66V52H71Q75 52 75 48Z") +
      dot(color, 54, 55, 4),
    draw: (c, s, m) =>
      shape(s, "M12 22L23 10Q25 8 29 8H51Q55 8 57 10L68 22V42H12Z") +
      (m ? line("M31 13H49") : "") +
      shape(c, "M11 22Q11 18 15 18H65Q69 18 69 22V26Q69 30 65 30H15Q11 30 11 26Z") +
      shape(ink, "M19 22H32V26H19Z") + `<path stroke="${led}" d="M22 24h.1M29 24h.1"/>` +
      line("M45 23v2M51 23v2M57 23v2") +
      shape(c, "M11 35Q11 30 16 30H64Q69 30 69 35V58Q69 63 64 63H16Q11 63 11 58Z") +
      shape(ink, "M18 40Q18 36 22 36H58Q62 36 62 40V53Q62 57 58 57H22Q18 57 18 53Z") +
      `<path stroke="${led}" d="M34 51q6 6 12 0"/>`,
  },
};
const characters = Object.keys(cast);

/** The character's name, such as "fox". @param {string} seed @returns {string} */
export function avatarCharacter(seed) {
  return characters[hash(seed + ":species") % characters.length];
}

/** @param {number} x @param {number} y @param {number} mood @returns {string} */
function eyes(x, y, mood) {
  const arc = `M${x - 4} ${y + 1}q4-8 8 0`;
  if (mood === 2) return line(arc + `M${76 - x} ${y + 1}q4-8 8 0`);
  return (mood === 1 ? line(arc) : "") +
    `<path stroke-width="8" d="${mood === 1 ? "" : `M${x} ${y - 1}v2`}M${80 - x} ${y - 1}v2"/>` +
    `<path stroke="white" d="${mood === 1 ? "" : `M${x - 1} ${y - 2}h.1`}M${79 - x} ${y - 2}h.1"/>`;
}

/** @param {string} seed @returns {string} */
export function avatarImage(seed) {
  const { coats, y, x = 27, draw, wear, lit } = cast[avatarCharacter(seed)];
  const palette = colors[coats[hash(seed + ":coat") % coats.length]];
  const [coat, shade, accent] = palette, background = palette[3 + hash(seed + ":background") % 2];
  // Half wear an accessory. Open eyes are twice as common as winks and smiles combined.
  const turn = [-9, 0, 9][hash(seed + ":tilt") % 3], extra = hash(seed + ":accessory") % 4;
  const mood = [0, 0, 0, 0, 1, 2][hash(seed + ":eyes") % 6];
  const gaze = eyes(x, y, mood);
  return `<svg viewBox="0 0 80 80" aria-hidden="true">` + shape(background, "M0 0H80V80H0Z") +
    `<g fill="none" stroke="${ink}" stroke-width="3" stroke-linejoin="round" stroke-linecap="round" transform="rotate(${turn} 40 42)">` +
    shape(coat, "M14 88Q15 55 40 55T66 88") + patch(milk, bib) +
    (extra === 1 ? scarf(accent) : "") +
    draw(coat, shade, !!(hash(seed + ":mark") % 2), extra === 2) +
    (extra === 2 ? wear(accent, y) : "") +
    (lit ? `<g stroke="${led}">${gaze}</g>` : gaze) + "</g></svg>";
}
