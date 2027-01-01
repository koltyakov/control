// @ts-check
// p1 uses one digit modulo eight for the style. p2 uses a full byte.
// Keep the order of the styles and colors stable for saved portraits.
const styles = /** @type {const} */ ([
  "high bun", "waves and beard", "bob with bangs", "short curls", "knit hat", "side sweep", "headscarf", "side part and mustache",
  "bald", "bald with beard", "silver sides", "buzz cut", "afro", "twin puffs", "braids", "long waves",
  "locs", "spikes", "mohawk", "high ponytail", "baseball cap", "bucket hat", "bandana", "turban",
  "flat top", "pompadour", "curtain bangs", "long straight hair", "short waves",
]);
/** @typedef {typeof styles[number]} Style */
// These two styles share one grid position, including on shuffle.
const turban = styles.indexOf("turban"), shortWaves = styles.indexOf("short waves");
/** @type {Set<Style>} */
const commonEarringStyles = new Set([
  "high bun", "bob with bangs", "twin puffs", "braids", "long waves", "high ponytail", "long straight hair",
]);
const skinTones = ["#ffceb4", "#ffcf9b", "#f9b37b", "#e49066", "#cb7351", "#b55c40", "#9d503b", "#844232"];
const lighterTones = [0, 1, 2, 3, 4];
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
  return parseInt(seed[3 + index], 16);
}

/** @param {string} seed @returns {boolean} */
export function isPerson(seed) {
  return seed.startsWith("p1:") || seed.startsWith("p2:");
}

/** @param {number[]} pool @param {number} [avoid] @returns {number} */
function draw(pool, avoid) {
  const choices = pool.filter(value => value !== avoid);
  const value = choices[Math.floor(Math.random() * choices.length)];
  pool.splice(pool.indexOf(value), 1);
  return value;
}

// Rotate each column by a nonzero offset, then shuffle within the new rows.
// Every style moves to a different row without needing to retry random grids.
/** @param {string[]} previous @returns {number[][]} */
function styleRows(previous) {
  const pool = styles.map((_, i) => i).filter(i => i !== shortWaves);
  const offsets = Array.from({ length: 7 }, () => 1 + Math.floor(Math.random() * 3));
  return Array.from({ length: 4 }, (_, row) => offsets.map((offset, column) => {
    if (!previous.length) return draw(pool);
    return parseInt(previous[((row + offset) % 4) * 7 + column].slice(3, 5), 16);
  }));
}

/** @param {() => string} randomSeed @param {string[]} [previous] @returns {Map<string, string>} */
export function randomPeople(randomSeed, previous = []) {
  const last = new Map(previous.map(seed => [parseInt(seed.slice(3, 5), 16), seed]));
  /** @type {Map<string, string>} */
  const people = new Map();
  for (const cuts of styleRows(previous)) {
    const darkSlot = Math.floor(Math.random() * cuts.length);
    const palettes = outfits.map((_, i) => i);
    let tones = lighterTones.slice();
    while (cuts.length) {
      const bits = randomSeed();
      let cut = draw(cuts);
      if (cut === turban || cut === shortWaves) cut = parseInt(bits[0], 16) < 4 ? turban : shortWaves;
      const old = last.get(cut);
      // Leave a spare tone so we can always exclude this style's previous one.
      if (tones.length < 2) tones = lighterTones.slice();
      const skin = draw(cuts.length === darkSlot ? [5, 6, 7] : tones, old ? digit(old, 2) : undefined);
      const outfit = draw(palettes, old ? digit(old, 4) : undefined);
      const traits = bits.split("");
      traits[2] = String(skin);
      traits[4] = String(outfit);
      // Set the earring digit only on new suggestions so saved portraits stay
      // unchanged. Seven values of the final byte give a 2.73% chance.
      if (!commonEarringStyles.has(styles[cut])) traits[6] = parseInt(bits.slice(-2), 16) < 7 ? "0" : "f";
      const seed = "p2:" + cut.toString(16).padStart(2, "0") + traits.slice(2).join("");
      people.set(styles[cut], seed);
    }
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

/** @param {Style} style @param {string} hair @param {string} accent @returns {string} */
function behindFace(style, hair, accent) {
  switch (style) {
    case "bald":
    case "bald with beard":
    case "silver sides":
    case "buzz cut":
    case "mohawk":
      return "";
    case "afro":
      return path(hair, "M15 56Q4 55 8 44Q0 38 8 30Q4 19 16 17Q15 7 28 10Q36 0 44 8Q54 2 59 13Q70 11 70 24Q81 30 72 39Q79 49 67 54L44 60Z") +
        line("M14 29q1-6 7-6M25 17q3-4 7-2M53 16q5 0 6 5", 3, "#ffffff44");
    case "twin puffs":
      return oval(hair, 17, 23, 14) + oval(hair, 63, 23, 14) +
        line("M9 23q1-6 7-7M60 16q6-1 9 4", 3, "#ffffff55") +
        oval(hair, 40, 37, 25, 24);
    case "high ponytail":
      return path(hair, "M34 20Q44-2 61 14Q72 21 70 39Q69 51 77 53Q55 63 54 37L41 24Z") +
        oval(accent, 45, 17, 9, 6) + oval(hair, 40, 37, 25, 24);
    case "braids":
      return oval(hair, 40, 37, 26, 24) +
        [15, 65].map(x => oval(hair, x, 53, 7, 8) + oval(hair, x, 62, 6, 7) +
          oval(hair, x, 71, 5, 7) + oval(accent, x, 66, 6, 2.7, 1.8)).join("");
    case "long waves":
      return path(hair, "M8 71Q0 62 12 51Q4 44 12 34Q9 12 33 12Q62 4 67 32Q76 40 68 52Q81 59 71 71L60 77H21Z");
    case "long straight hair":
      return path(hair, "M10 82L13 36C14 3 66 2 67 36L70 82Z") + line("M18 54v18M62 54v18", 3, "#ffffff44");
    case "locs":
      return oval(hair, 40, 33, 26, 22) +
        [ink, hair].map((color, i) => line("M24 25Q9 34 11 54M55 25Q71 32 69 54M21 33L17 62M58 33L63 62", i ? 6 : 10, color)).join("");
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

/** @param {Style} style @param {string} hair @param {string} accent @param {string} shirt @param {string} skin @returns {string} */
function hairline(style, hair, accent, shirt, skin) {
  switch (style) {
    case "bald":
    case "bald with beard":
      return line("M27 26q2-5 8-6", 3.6, "#ffffff70");
    case "silver sides":
      return path("#f8f2e4", "M19 45Q9 44 12 28L16 31L21 23L25 33L19 45ZM61 45Q71 44 68 28L64 31L59 23L55 33L61 45Z") +
        line("M29 27q4-2 9-1M33 31h12", 1.6, "#71252d55");
    case "buzz cut":
      return path(hair, "M17 42C8 1 72 1 63 42L57 32L51 31L47 26H33L29 31L23 32Z") +
        line("M26 23h.1M30 20h.1M35 18h.1M42 20h.1M49 22h.1M54 25h.1", 2.8, "#ffffff55");
    case "afro":
      return path(hair, "M17 43Q10 35 18 22L40 14L62 22Q71 34 63 43L55 32Q49 36 44 30Q38 34 32 30Q29 35 23 32Z");
    case "twin puffs":
    case "braids":
      return path(hair, "M17 43C11 25 23 12 40 15C59 10 70 30 63 43Q43 34 40 23Q32 37 17 43Z") +
        line("M23 30l9-7M48 23l9 7", 3, "#ffffff45");
    case "locs":
      return path(hair, "M15 38Q14 12 40 11Q66 12 65 38Q53 35 40 24Q27 34 15 38Z") +
        [ink, hair].map((c, i) => line("M24 22l-4 12M33 19l-4 12M41 18l-2 10M49 19l1 12M56 22l3 11", i ? 5 : 9, c)).join("");
    case "long waves":
      return path(hair, "M15 42Q5 30 21 19Q33 6 53 16Q69 17 66 41Q53 40 47 25Q40 36 29 32Q25 40 15 42Z") +
        line("M22 28Q29 17 42 19", 3, "#ffffff50");
    case "spikes":
      return path(hair, "M16 42L9 26L18 28L15 14L28 20L32 6L41 17L52 5L54 19L67 15L63 27L71 25L63 42L55 30L48 34L42 28L35 35L26 30Z");
    case "mohawk":
      return path(hair, "M29 24L24 14L33 16L36 3L44 11L54 6L51 17L58 19L46 31L37 33Z") +
        line("M35 18l4 6M47 17l-3 6", 3, "#ffffff55");
    case "high ponytail":
      return path(hair, "M16 42C10 2 69 2 64 42Q47 33 36 24Q29 37 16 42Z") +
        line("M21 32Q25 20 36 17", 3, "#ffffff55");
    case "baseball cap":
      return path(shirt, "M14 32Q15 10 40 9Q65 9 66 33Z") + oval(accent, 40, 10, 4, 2.5) +
        path(accent, "M14 30Q42 22 62 28L73 37Q41 31 14 36Z") + path("#fff7e2", "M40 14l5 5-5 5-5-5Z", 0);
    case "bucket hat":
      return path(accent, "M15 31L21 13Q40 7 59 13L65 31Z") + line("M20 23Q40 20 60 23", 5, shirt) +
        path(accent, "M7 39L15 28Q40 24 65 28L73 39Q40 32 7 39Z");
    case "bandana":
      return path(accent, "M12 36Q11 9 39 10Q66 9 68 36Q40 25 12 36Z") +
        path(accent, "M16 30Q3 31 6 43L13 37L10 50L20 35Z") +
        line("M25 24h.1M34 18h.1M42 24h.1M54 20h.1", 4, "#fff9e9");
    case "turban":
      return path(accent, "M16 42Q5 36 12 21Q14 11 32 10Q42-1 52 11Q69 12 70 31L64 42L40 28Z") +
        line("M13 21Q35 22 63 41M19 15Q46 20 65 36M39 20L56 13M48 24L63 18", 2);
    case "flat top":
      return path(hair, "M16 43L12 17Q11 10 18 10H62Q69 10 68 17L64 43L56 29H24Z") +
        line("M21 17h25M52 17h4", 3, "#ffffff44");
    case "pompadour":
      return path(hair, "M16 44Q9 34 17 23Q12 12 26 10Q31 3 47 9Q69 8 65 23Q70 31 63 42L56 28Q41 37 24 26Z") +
        line("M24 18Q34 25 52 17", 3, "#ffffff55");
    case "curtain bangs":
      return path(hair, "M16 44Q1 29 24 16Q34 10 40 16Q52 8 64 23Q74 35 62 44L58 35Q46 35 40 23Q36 35 22 36Z");
    case "long straight hair":
      return path(hair, "M17 49Q8 16 40 13Q71 14 63 49L55 31L40 23L26 32Z") +
        line("M34 19Q24 22 20 33M46 19Q56 22 60 33", 2.5, "#ffffff44");
    case "high bun":
      return path(hair, "M16 45C7 38 12 25 20 23C23 15 33 12 40 16C54 10 76 26 63 44Q59 43 56 32Q46 34 39 26Q32 35 22 34L18 45Z") +
        line("M25 24q3-4 8-4M44 21q7-2 11 4", 2.5, "#ffffff40");
    case "short waves":
    case "waves and beard": {
      const waves = path(hair, "M16 40L12 26L18 26Q12 14 30 14L31 8Q38 15 48 11Q65 10 63 27Q70 32 63 43L56 29Q40 35 25 29L18 42Z") +
        line("M25 23Q36 25 46 19", 3, "#ffffff50");
      return style === "short waves" ? waves : waves +
        path(hair, "M18 46Q24 57 30 54Q40 50 50 54Q56 57 62 46Q64 67 40 68Q16 67 18 46Z") +
        oval(skin, 40, 56, 8, 4.5, 0);
    }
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
    case "side part and mustache":
      return path(hair, "M17 43Q8 31 21 22Q31 7 61 11L58 17Q72 22 63 43Q58 42 55 29Q45 35 24 32Z") +
        line("M25 25Q37 25 48 19", 3, "#ffffff40");
  }
}

/** @param {string} seed @returns {string} */
export function personImage(seed) {
  const classic = seed.startsWith("p1:");
  const cut = classic ? digit(seed, 0) % 8 : parseInt(seed.slice(3, 5), 16);
  // Preserve the original p2 fallback for bytes outside the picker's range.
  const style = styles[cut] ?? styles[cut % 28];
  // The remaining traits start immediately after the style in both formats.
  /** @param {number} index @returns {number} */
  const trait = index => digit(seed, classic ? index : index + 1);
  const skin = skinTones[trait(1) % skinTones.length];
  const hair = hairColors[trait(2) % hairColors.length];
  const [background, shirt, accent] = outfits[trait(3) % outfits.length];
  const scarf = style === "headscarf";
  const bare = style === "bald" || style === "bald with beard" || style === "silver sides" || style === "mohawk";
  const beard = style === "bald with beard" || style === "turban" && trait(9) < 10;
  const glasses = trait(4) < 6;
  const square = !classic && glasses && trait(4) < 3;
  const earrings = !scarf && trait(5) < 6;
  const rim = trait(6) < 4 ? "#cb244a" : ink;
  const mood = classic ? 0 : trait(10);
  let art = behindFace(style, hair, accent) +
    path(shirt, "M14 86Q16 62 40 62Q64 62 66 86Z") + oval(skin, 40, 63, 8, 7);
  if (scarf) {
    art += path(accent, "M15 45Q7 67 35 76Q56 75 66 57L62 40Z") + line("M21 57Q34 73 54 68", 3, shirt);
  } else {
    if (trait(7) < 6) art += path(shirt, "M38 72Q12 67 21 59Q29 55 40 65Q52 55 60 60Q68 69 41 73Z") + line("M34 74v6m12-6v6");
    else if (!classic && trait(7) < 10) art += path("#fff7e2", "M26 64L40 69L30 76ZM54 64L40 69L50 76Z", 2);
    art += oval(skin, 17, 46, 6.5) + oval(skin, 63, 46, 6.5);
  }
  art += path(skin, bare ? "M17 41C15 5 65 5 63 41L62 48C62 72 18 72 18 48Z" :
    "M18 41Q17 19 40 19Q63 19 62 41L62 48C62 72 18 72 18 48Z") +
    path("#991f351a", "M19 41Q23 63 49 62C37 68 17 61 19 47Z", 0) + hairline(style, hair, accent, shirt, skin);
  if (beard) {
    art += path(hair, "M18 44Q24 55 32 52Q40 49 48 52Q57 55 62 44C64 59 55 72 40 74C24 71 16 58 18 44Z") +
      oval(skin, 40, 56, 8, 4.5, 0) + line("M31 62l4 4M41 64v4M51 61l-4 5", 2, "#ffffff55");
  }
  if (earrings) art += oval("#ffd54d", 15, 53, 3.2) + oval("#ffd54d", 65, 53, 3.2);
  if (style !== "bob with bangs" && style !== "knit hat") art += line("M24 38q4-3 8-1M48 37q4-2 8 1", !classic && trait(11) < 5 ? 4 : 2.3);
  for (const side of [-1, 1]) {
    const x = 40 + side * 11;
    if (!beard && style !== "waves and beard") {
      if (!classic && !glasses && trait(12) < 6) art += line(`M${x - 4} 51h.1m4 2h.1m4-2h.1`, 2.2, "#622736ad");
      else art += oval("#ff645c77", 40 + side * 13, 52, 4.6, 2.4, 0);
    }
    if (mood >= 13 || (mood >= 11 && side === 1)) art += line(`M${x - 4} 46q4-6 8 0`, 3);
    else art += oval(ink, x, 45, 2.65, 3.9, 0) + oval("#fff7e2", x + 0.6, 43.8, 0.85, 0.85, 0);
    if (square) art += path("#ffffff20", `M${x - 9} 39h18v8q0 5-5 5h-8q-5 0-5-5Z`, 2.8, rim);
    else if (glasses) art += oval("#ffffff14", x + side, 45, 9.5, 8.6, 2.8, rim);
  }
  if (glasses) art += line("M37.5 44Q40 42 42.5 44", 2.7, rim);
  art += line("M39 48l-1 2h3", 1.7);
  if (style === "side part and mustache") art += path(ink, "M27 57Q31 49 40 52Q49 49 53 57Q47 60 40 55Q33 60 27 57Z", 0);
  else if (!classic && !beard && style !== "waves and beard" && trait(8) >= 12)
    art += path(ink, "M33 54H47Q46 62 40 62Q34 62 33 54Z", 0) + path("#ff827a", "M36 59q4-3 8 0q-4 4-8 0", 0);
  else if (style !== "waves and beard" && trait(8) < 8) art += path("#fff7e2", "M34 55H46Q40 65 34 55Z", 2);
  else art += line("M36 55Q40 59 44 55", 2.2);
  return `<svg viewBox="0 0 80 80" aria-hidden="true"><rect width="80" height="80" fill="${background}"/><g stroke-linecap="round" stroke-linejoin="round">${art}</g></svg>`;
}
