// @ts-check
// p1 seeds encode the hairstyle, skin, hair color, outfit and accessories in
// separate hex digits. Keep their order stable for existing portraits.
export const personPrefix = "p1:";
const styles = ["high bun", "waves and beard", "bob with bangs", "short curls", "knit hat", "side sweep", "headscarf", "side part and mustache"];
const skinTones = ["#ffceb4", "#ffcf9b", "#f9b37b", "#e49066", "#cb7351", "#b55c40", "#9d503b", "#844232"];
const hairColors = ["#262039", "#32233b", "#532d32", "#733735", "#c64b28", "#d99042", "#f8d687", "#f8f2e4"];
// Background, shirt and accent.
const outfits = [
  ["#bba1ff", "#ffbf2e", "#ff735f"],
  ["#ffcb59", "#13797e", "#fff3d8"],
  ["#65dfc7", "#f74c55", "#ffcb3f"],
  ["#859eff", "#fff3de", "#47b8ca"],
  ["#ff8876", "#3064d9", "#ffcf3a"],
  ["#80d6f4", "#8b52cc", "#de3655"],
  ["#ffbb42", "#63e1c7", "#126069"],
  ["#a2e08b", "#fb6853", "#fff5d9"],
];

/** @param {string} seed @param {number} index @returns {number} */
function digit(seed, index) {
  return parseInt(seed[personPrefix.length + index], 16);
}

/** @param {string} seed @returns {string} */
function personStyle(seed) {
  return styles[digit(seed, 0) % styles.length];
}

// Draw without replacement so each row has seven distinct silhouettes, skin
// tones and backgrounds. The other digits vary independently on every shuffle.
/** @param {() => string} randomSeed @returns {Map<string, string>} */
export function randomPeople(randomSeed) {
  const cuts = Object.keys(styles), tones = Object.keys(skinTones), palettes = Object.keys(outfits);
  /** @param {string[]} pool @returns {string} */
  const draw = (pool) => pool.splice(Math.floor(Math.random() * pool.length), 1)[0];
  /** @type {Map<string, string>} */
  const people = new Map();
  for (let i = 0; i < 7; i++) {
    const bits = randomSeed();
    const seed = personPrefix + draw(cuts) + draw(tones) + bits[2] + draw(palettes) + bits.slice(4);
    people.set(personStyle(seed), seed);
  }
  return people;
}

const ink = "#211d36";
/** @param {string} fill @param {string} d @param {number} [width] @param {string} [stroke] @returns {string} */
const path = (fill, d, width = 2.7, stroke = ink) => `<path d="${d}" fill="${fill}" stroke="${stroke}" stroke-width="${width}"/>`;
/** @param {string} d @param {number} [width] @param {string} [color] @returns {string} */
const line = (d, width = 2.4, color = ink) => path("none", d, width, color);
/** @param {string} fill @param {number} x @param {number} y @param {number} rx @param {number} [ry] @param {number} [width] @param {string} [stroke] @returns {string} */
const oval = (fill, x, y, rx, ry = rx, width = 2.7, stroke = ink) =>
  `<ellipse cx="${x}" cy="${y}" rx="${rx}" ry="${ry}" fill="${fill}" stroke-width="${width}" stroke="${stroke}"/>`;

/** @param {string} style @param {string} hair @param {string} accent @returns {string} */
function behindFace(style, hair, accent) {
  switch (style) {
    case "bob with bangs":
      return path(hair, "M10 64Q15 59 13 38C11 2 67 0 67 37Q65 55 71 63Q62 72 40 70Q18 72 10 64Z");
    case "headscarf":
      return path(accent, "M6 77Q11 65 12 39C14 1 63 -2 68 34Q70 62 76 77Z");
    case "high bun":
      return path(hair, "M26 18Q22 9 30 8Q33 0 41 5Q49 1 52 9Q60 15 53 21L28 25Z") +
        oval(accent, 40, 21, 14, 5) + oval(hair, 40, 38, 26, 23);
    default:
      return (style === "side sweep" ? oval(hair, 60, 29, 13, 14) : "") + oval(hair, 40, 38, 26, 23);
  }
}

/** @param {string} style @param {string} hair @param {string} accent @param {string} shirt @param {string} skin @returns {string} */
function hairline(style, hair, accent, shirt, skin) {
  switch (style) {
    case "high bun":
      return path(hair, "M16 45C7 38 12 25 20 23C23 15 33 12 40 16C54 10 76 26 63 44Q59 43 56 32Q46 34 39 26Q32 35 22 34L18 45Z") +
        line("M25 24q3-4 8-4M44 21q7-2 11 4", 2.5, "#ffffff40");
    case "waves and beard":
      return path(hair, "M16 40L12 26L18 26Q12 14 30 14L31 8Q38 15 48 11Q65 10 63 27Q70 32 63 43L56 29Q40 35 25 29L18 42Z") +
        line("M25 23Q36 25 46 19", 3, "#ffffff50") +
        path(hair, "M18 46Q24 57 30 54Q40 50 50 54Q56 57 62 46Q64 67 40 68Q16 67 18 46Z") +
        oval(skin, 40, 56, 8, 4.5, 0);
    case "bob with bangs":
      return path(hair, "M15 39Q13 12 40 12Q67 12 65 39H51L48 30L46 39H25L23 32L21 39Z") + line("M21 29l7-6", 4, shirt);
    case "short curls":
      return path(hair, "M17 43L14 35Q6 29 14 23Q11 14 22 15Q25 6 34 11Q42 4 48 11Q59 7 61 17Q72 18 67 28Q71 35 62 41L57 30Q49 35 43 30Q34 35 28 30L23 31Z") +
        line("M32 17q4-3 7 0M51 20q5-2 6 3", 3, "#ffffff40");
    case "knit hat":
      return path(hair, "M17 45L14 29L60 23L64 46L55 34L51 38L49 32L32 38L33 33L24 35Z") +
        path(accent, "M14 33Q12 9 40 9Q66 9 66 31Z") + path(accent, "M11 26Q40 20 68 26L68 35Q40 30 11 36Z") +
        line("M25 21l2-6M36 20l1-7M48 20l-1-6", 2, "#63203044") + path("#fff7e2", "M53 27h8v5h-8Z", 0);
    case "side sweep":
      return path(hair, "M17 44C-3 19 37 -1 56 16Q73 26 62 43Q53 38 51 26Q42 37 22 36L18 44Z") +
        line("M21 29q13-1 21-10", 3, "#78628e66");
    case "headscarf":
      return path(accent, "M17 49Q9 12 40 12Q69 10 63 48Q57 29 39 25Q22 30 17 49Z") + line("M19 33Q34 15 49 20", 2.8, shirt);
    default:
      return path(hair, "M17 43Q8 31 21 22Q31 7 61 11L58 17Q72 22 63 43Q58 42 55 29Q45 35 24 32Z") +
        line("M25 25Q37 25 48 19", 3, "#ffffff40");
  }
}

/** @param {string} seed @returns {string} */
export function personImage(seed) {
  const style = personStyle(seed);
  const skin = skinTones[digit(seed, 1) % skinTones.length];
  const hair = hairColors[digit(seed, 2) % hairColors.length];
  const [background, shirt, accent] = outfits[digit(seed, 3) % outfits.length];
  const scarf = style === "headscarf";
  const glasses = digit(seed, 4) < 6;
  const earrings = !scarf && digit(seed, 5) < 6;
  const rim = digit(seed, 6) < 4 ? "#cb244a" : ink;
  let art = behindFace(style, hair, accent) +
    path(shirt, "M14 86Q16 62 40 62Q64 62 66 86Z") + oval(skin, 40, 63, 8, 7);
  if (scarf) {
    art += path(accent, "M15 45Q7 67 35 76Q56 75 66 57L62 40Z") + line("M21 57Q34 73 54 68", 3, shirt);
  } else {
    if (digit(seed, 7) < 6) art += path(shirt, "M38 72Q12 67 21 59Q29 55 40 65Q52 55 60 60Q68 69 41 73Z") + line("M34 74v6m12-6v6");
    art += oval(skin, 17, 46, 6.5) + oval(skin, 63, 46, 6.5);
  }
  art += path(skin, "M18 41Q17 19 40 19Q63 19 62 41L62 48C62 72 18 72 18 48Z") +
    path("#991f351a", "M19 41Q23 63 49 62C37 68 17 61 19 47Z", 0) + hairline(style, hair, accent, shirt, skin);
  if (earrings) art += oval("#ffd54d", 15, 53, 3.2) + oval("#ffd54d", 65, 53, 3.2);
  if (style !== "bob with bangs" && style !== "knit hat") art += line("M24 38q4-3 8-1M48 37q4-2 8 1", 2.3);
  for (const side of [-1, 1]) {
    const x = 40 + side * 11;
    if (style !== "waves and beard") art += oval("#ff645c77", 40 + side * 13, 52, 4.6, 2.4, 0);
    art += oval(ink, x, 45, 2.65, 3.9, 0) + oval("#fff7e2", x + 0.6, 43.8, 0.85, 0.85, 0);
    if (glasses) art += oval("#ffffff14", x + side, 45, 9.5, 8.6, 2.8, rim);
  }
  if (glasses) art += line("M37.5 44Q40 42 42.5 44", 2.7, rim);
  art += line("M39 48l-1 2h3", 1.7);
  if (style === "side part and mustache") art += path(ink, "M27 57Q31 49 40 52Q49 49 53 57Q47 60 40 55Q33 60 27 57Z", 0);
  else if (style !== "waves and beard" && digit(seed, 8) < 8) art += path("#fff7e2", "M34 55H46Q40 65 34 55Z", 2);
  else art += line("M36 55Q40 59 44 55", 2.2);
  return `<svg viewBox="0 0 80 80" aria-hidden="true"><rect width="80" height="80" fill="${background}"/><g stroke-linecap="round" stroke-linejoin="round">${art}</g></svg>`;
}
