// @ts-check
// Each style has a fixed composition on a 1200 × 840 canvas.

/** @param {number} n @returns {number} */
const round = (n) => Math.round(n * 10) / 10;

/** @param {string} id @param {string} color @param {number} opacity
 * @param {number} x @param {number} y @param {number} rx @param {number} ry @returns {string} */
function wash(id, color, opacity, x, y, rx, ry) {
  return `<radialGradient id="${id}"><stop stop-color="${color}"/><stop offset="1" stop-color="${color}" stop-opacity="0"/></radialGradient>
    <ellipse cx="${x}" cy="${y}" rx="${rx}" ry="${ry}" fill="url(#${id})" opacity="${opacity}"/>`;
}

/** @param {boolean} light @returns {string} */
function drift(light) {
  const blue = light ? "#487ee6" : "#649bff", teal = light ? "#249894" : "#60d8cd";
  let art = `<linearGradient id="thread">
    <stop stop-color="${teal}" stop-opacity=".82"/><stop offset=".33" stop-color="${blue}" stop-opacity=".59"/>
    <stop offset=".67" stop-color="${light ? "#8276ea" : "#a195ff"}" stop-opacity=".75"/><stop offset="1" stop-color="${blue}" stop-opacity=".9"/>
    </linearGradient>`;
  art += wash("iris", light ? "#9885ef" : "#673dd1", .24, 1065, 679, 780, 415);
  art += wash("ice", teal, .22, 191, 830, 680, 355);
  art += wash("sky", blue, .17, 943, 541, 587, 224);
  art += '<g fill="none" stroke="url(#thread)">';
  for (let i = 0; i < 64; i++) {
    const t = i / 63, bend = Math.sin(Math.PI * t);
    art += `<path opacity="${(.53 - .28 * bend).toFixed(2)}" d="M-30 ${round(621 + 305*t)}
      C${round(224 + 100*t)} ${round(398 + 464*t)} ${round(380 + 48*t)} ${round(948 - 553*t)}
      ${round(673 + 85*t)} ${round(670 + 28*t - 57*bend)}
      S${round(1029 + 14*t)} ${round(360 + 660*t)} 1230 ${round(536 + 102*t)}"/>`;
  }
  for (let i = 0; i < 28; i++) {
    const t = i / 27;
    art += `<path opacity=".26" d="M-40 ${round(790 + 170*t)} C319 ${round(495 + 388*t)} 600 ${round(1073 - 75*t)} 893 ${round(699 - 66*t)} S1174 ${round(592 - 146*t)} 1270 ${round(550 - 116*t)}"/>`;
  }
  return art + "</g>";
}

/** @param {boolean} light @returns {string} */
function keycaps(light) {
  const [edge, top, front, side, text] = light
    ? ["#90abd5", "#e6effe", "#cfdef5", "#bdcfed", "#547abd"]
    : ["#415e89", "#213657", "#172946", "#13233b", "#82a8e3"];
  const ctrl = "M-18-4C-29-10-29 10-18 5M-11-10V2Q-11 7-6 5M-15-5H-6 M1 6V-5M1 0Q3-6 8-5 M15-11V6";
  const tab = "M-12 0H9M2-7L9 0 2 7M13-8V8";
  let art = wash("sky", light ? "#487ee6" : "#649bff", .18, 958, 749, 700, 461);
  art += wash("mint", light ? "#249894" : "#60d8cd", .09, 508, 862, 510, 345);
  art += `<defs>
    <pattern id="pitch" width="168" height="88" patternUnits="userSpaceOnUse">
      <path d="M0 0 168 88M168 0 0 88M80 44h8m-4-4v8" fill="none" stroke="${edge}"/>
    </pattern>
    <linearGradient id="fade" x2="0" y2="1"><stop offset=".29" stop-color="white" stop-opacity="0"/><stop offset="1" stop-color="white"/></linearGradient>
    <mask id="grid"><rect width="1200" height="840" fill="url(#fade)"/></mask>
    <g id="socket" stroke="${edge}" stroke-width="1.25" fill="none">
      <path d="M-70 7 -7-26Q0-30 7-26L70 7Q77 11 70 15L7 48Q0 52-7 48L-70 15Q-77 11-70 7Z M-28 11 0-4 28 11 0 26ZM-8 11H8M0 7V15"/>
      <circle cx="38" cy="12" r="2"/><circle cx="-38" cy="12" r="2"/>
    </g>
    <g id="cap" stroke-width="1.4">
      <path fill="${light ? "#162d61" : "#071122"}" opacity=".18" stroke="none" d="M-78 18L0-23 78 18 0 59Z"/>
      <path d="M-67-21L-73 9Q-74 14-67 18L-9 49Q0 54 9 49L67 18Q74 14 73 9L67-21Z"/>
      <path fill="${side}" d="M0 12V51L67 18Q74 14 73 9L67-21Z"/>
      <path fill="currentColor" d="M-62-27L-9-55Q0-60 9-55L62-27Q74-21 62-14L9 14Q0 19-9 14L-62-14Q-74-21-62-27Z"/>
      <path fill="none" opacity=".6" d="M-59-23L-8-50Q0-54 8-50L59-23"/>
    </g>
  </defs>
  <rect width="1200" height="840" fill="url(#pitch)" opacity=".3" mask="url(#grid)"/>
  <g transform="translate(958 535)">`;
  for (let i = 0; i < 4; i++) {
    art += `<g fill="none" stroke="${text}" opacity=".46" stroke-width="1.5">
      <path d="M-1100 ${84 + i*14}l329 171q13 7 26 0l142 -74q13 -7 26 0l148 77q13 7 26 0l120 -63"/>
      <circle cx="-283" cy="${195 + i*14}" r="3"/>
      <path d="M${-75 + i*26} -42l182 -95q14 -7 28 0l264 138"/>
      <circle cx="${-75 + i*26}" cy="-42" r="3"/>
    </g>`;
  }
  // Draw back to front on the same isometric pitch as the switch plate.
  const rows = [
    [null],
    [null, "M-8 0H8"],
    [tab, "M0 10V-10M-9-1L0-10 9-1", "M-9 0H9M0-9V9"],
    [null, "M10 0H-10M-1-9L-10 0-1 9", "M0-10V10M-9 1L0 10 9 1", "M-10 0H10M1-9L10 0 1 9"],
    [null, ctrl, null, "M-7 10 7-10", null],
    [null, "", null, ""],
    ["", null, "", null, ""],
    [null, "", null, ""],
    ["", null, "", null, ""],
  ];
  rows.forEach((row, r) => row.forEach((mark, i) => {
    const main = mark === ctrl;
    art += `<g transform="translate(${(2*i - row.length + 1)*84} ${r*44})">`;
    if (mark === null) art += '<use href="#socket"/>';
    else {
      art += main
        ? `<use href="#cap" color="${light ? "#a8c8fc" : "#385b9d"}" fill="${light ? "#799fe4" : "#26447e"}" stroke="${light ? "#6489c8" : "#638cd1"}"/>`
        : `<use href="#cap" color="${top}" fill="${front}" stroke="${edge}"/>`;
      if (mark) art += `<path transform="matrix(1.04 .545 -1.04 .545 0 -20)" d="${mark}" fill="none" stroke="${main ? (light ? "#284f9e" : "#bbd5ff") : text}" stroke-linejoin="round" stroke-linecap="round" stroke-width="3.5"/>`;
    }
    art += "</g>";
  }));
  return art + "</g>";
}

/** @param {boolean} light @returns {string} */
function relay(light) {
  // Repeatable skyline detail. Theme changes leave the terrain in place.
  let seed = 93;
  /** @returns {number} */
  const random = () => (seed = seed * 16807 % 2147483647) / 2147483647;
  const colors = light
    ? ["#c2d5f0", "#adc6e6", "#93b5dc", "#789cc8", "#5e84b1"]
    : ["#424567", "#313961", "#222f53", "#172442", "#101c34"];
  const sun = 839, left = 184, right = 1032;
  const signal = light ? "#5480b8" : "#c9e1ff";
  let art = `<linearGradient id="dusk" x2="0" y2="1">
    <stop offset=".35" stop-color="${light ? "#f5f7fb" : "#0d1525"}"/>
    <stop offset=".63" stop-color="${light ? "#deeafb" : "#152948"}"/>
    <stop offset=".86" stop-color="${light ? "#ffedda" : "#554760"}"/>
    <stop offset="1" stop-color="${light ? "#f5dbce" : "#bb7367"}"/>
    </linearGradient><rect width="1200" height="840" fill="url(#dusk)"/>`;
  art += wash("dawn", light ? "#fac49d" : "#f59375", .42, sun, 722, 447, 267);
  art += `<circle cx="${sun}" cy="663" r="54" fill="${light ? "#ffbd8f" : "#ffdfa9"}" opacity=".88"/>
    <path d="M76 544h92M24 550h96M${sun - 153} 650h103m-37 4h133M876 568h66M909 563h50M509 625h75" stroke="white" opacity="${light ? .65 : .19}" stroke-width="1.5"/>`;
  for (let i = 0; i < 93; i++) {
    const x = round(random()*1200), y = round(320 + random()*322);
    if (!light) art += `<circle cx="${x}" cy="${y}" r="${.65 + i%3*.35}" fill="#d1e8ff" opacity="${(.18 + i%6*.1).toFixed(2)}"/>`;
  }
  /** @param {[number, number][]} points @param {number} layer @returns {string} */
  function ridge(points, layer) {
    let d = "M0 850";
    for (let i = 1; i < points.length; i++) {
      const [x, y] = points[i-1], [end, height] = points[i];
      const slope = (height - y) / (end - x);
      for (let px = x; px < end; px += 6) {
        const py = round(y + (px - x)*slope + Math.sin((px - x)/(end - x)*Math.PI) * (8*Math.sin(px/28) + 6*random()));
        d += `L${px} ${py}`;
        if (layer === 4) {
          const h = Math.round(8 + random()*23);
          d += `l3 -${h}l3 ${round(h*.6)}h-1.5L${px + 7} ${py + 3}`;
        }
      }
    }
    return `<path fill="${colors[layer]}" d="${d}L1200 ${points.at(-1)?.[1]}V850Z"/>`;
  }
  art += ridge([[0,650],[117,633],[250,673],[347,631],[441,679],[526,649],[642,707],[715,679],[788,701],[947,618],[1020,654],[1120,600],[1200,629]], 0);
  art += ridge([[0,598],[95,640],[204,663],[308,639],[374,674],[470,715],[597,700],[663,725],[810,752],[1070,652],[1192,680],[1200,685]], 1);
  art += ridge([[0,703],[211,726],[342,675],[482,738],[665,771],[770,738],[844,733],[right-14,625],[right+16,624],[1120,661],[1200,639]], 2);
  art += ridge([[0,702],[100,671],[left-8,643],[left+19,645],[left+86,681],[410,740],[493,783],[592,803],[839,759],[938,715],[1138,684],[1200,652]], 3);
  art += ridge([[0,741],[123,778],[181,768],[364,825],[506,846],[720,860],[849,824],[930,815],[1080,760],[1200,729]], 4);
  art += `<g fill="none" stroke-linecap="round">
    <path d="M${left+21} 561Q577 326 ${right-36} 495" stroke="${signal}" stroke-width="1.25" stroke-dasharray="4 8" opacity=".52"/>
    <defs><g id="tower">
      <path stroke="${colors[4]}" stroke-width="2.4" d="M-11 4L0-98 11 4M0-98V-114M-8-13 6-31-4-47 3-62-2-74M8-13-6-31 4-47-3-62 2-74M-9-72H9M-8-90H8"/>
      <path stroke="${colors[4]}" stroke-width="3.5" d="M-8-95v11M8-95v11M-9-77v11M9-77v11"/>
      <circle cy="-114" r="3.3" fill="${light ? signal : "#ffcf9e"}"/>
      <path stroke="${signal}" stroke-width="1.5" opacity=".7" d="M-8-122q-8 8 0 16M8-122q8 8 0 16M-14-128q-13 14 0 28M14-128q13 14 0 28M-19-133q-18 19 0 38M19-133q18 19 0 38"/>
    </g></defs>
    <use href="#tower" transform="translate(${right} 624)"/>
    <use href="#tower" transform="translate(${left} 644) scale(.61)"/>
  </g>`;
  return art;
}

const artists = { drift, keycaps, relay };
/** @typedef {keyof typeof artists | "plain"} Background */

/** @param {string | null} value @returns {value is Background} */
export function isBackground(value) {
  return value === "plain" || (value !== null && Object.hasOwn(artists, value));
}

/** @param {Background} choice @param {boolean} light @returns {string} */
export function backgroundImage(choice, light) {
  if (choice === "plain") return "none";
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1200 840">
    <rect width="1200" height="840" fill="${light ? "#f5f7fb" : "#0d1525"}"/>
    ${artists[choice](light)}</svg>`;
  return `url("data:image/svg+xml,${encodeURIComponent(svg)}")`;
}
