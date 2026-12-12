// @ts-check
import { state, requestRender } from "./state.js";
import { $, find, errorMessage, toast } from "./ui.js";
import { sortedMachines, customSortedMachines, machineOrderKey, machineOrderStorageKey, groupedMachines } from "./machines.js";
import { closeRowMenu } from "./dialogs.js";

/**
 * @typedef {{element: HTMLElement, key: string, top: number, height: number}} MachineDragRow
 * @typedef {object} MachineDrag
 * @property {number} pointerId
 * @property {HTMLButtonElement} handle
 * @property {string} key
 * @property {number} startX
 * @property {number} startY
 * @property {number} x
 * @property {number} y
 * @property {boolean} active
 * @property {HTMLElement | null} target
 * @property {boolean} after
 * @property {HTMLElement | null} preview
 * @property {HTMLElement | null} placeholder
 * @property {MachineDragRow[]} rows
 * @property {number} index
 * @property {number} frame
 * @property {string[]} visible
 * @property {string[]} order
 */

/** @type {MachineDrag | null} */
export let machineDrag = null;
let suppressMachineClick = false;

/** @param {string[]} order @returns {void} */
function saveMachineOrder(order) {
  if (!state.session) return;
  try {
    if (order.length) localStorage.setItem(machineOrderStorageKey(), JSON.stringify(order));
    else localStorage.removeItem(machineOrderStorageKey());
  } catch {
    throw new Error("Browser storage is unavailable. The machine order was not saved.");
  }
  state.machineOrder = order;
  state.sort = order.length ? "custom" : "name";
  state.descending = false;
  requestRender();
}
/** @returns {string[]} */
function visibleMachineKeys() {
  return [.../** @type {NodeListOf<HTMLElement>} */ (document.querySelectorAll(".machine-table tbody tr"))]
    .map((row) => row.dataset.orderKey || "");
}
/**
 * Reorder only the visible slots, retaining hidden hosts in their positions.
 * Reconcile the frozen display with the newest snapshot before saving.
 * @param {string} key @param {string} target @param {boolean} after
 * @param {string[]} visible @param {string[]} order @returns {void}
 */
function moveMachine(key, target, after, visible, order) {
  const current = customSortedMachines(groupedMachines(state.snapshot?.nodes || [])).map(machineOrderKey),
    present = new Set(current);
  if (key === target || !present.has(key) || !present.has(target)) return;
  const slots = visible.filter((entry) => present.has(entry)),
    moved = slots.filter((entry) => entry !== key),
    index = moved.indexOf(target);
  if (!slots.includes(key) || index < 0) return;
  moved.splice(index + Number(after), 0, key);
  if (moved.every((entry, i) => entry === slots[i])) return;
  const visibleSet = new Set(slots),
    original = new Set(order),
    full = [...order.filter((entry) => present.has(entry)), ...current.filter((entry) => !original.has(entry))];
  let next = 0;
  try {
    saveMachineOrder(full.map((entry) => visibleSet.has(entry) ? moved[next++] : entry));
    toast("Machine order saved");
  } catch (error) {
    toast(errorMessage(error));
    requestRender();
  }
}
/** @returns {void} */
export function cancelMachineDrag() {
  const drag = machineDrag;
  if (!drag) return;
  machineDrag = null;
  cancelAnimationFrame(drag.frame);
  drag.preview?.remove();
  drag.placeholder?.remove();
  for (const row of drag.rows) row.element.style.removeProperty("transform");
  drag.handle.closest("tr")?.classList.remove("machine-dragging");
  document.body.classList.remove("reordering-machines");
  if (drag.handle.hasPointerCapture(drag.pointerId))
    drag.handle.releasePointerCapture(drag.pointerId);
}
/** @returns {void} */
function positionMachineDrag() {
  const drag = machineDrag;
  if (!drag?.active) return;
  const scroller = $(".content-scroll"),
    viewport = scroller.getBoundingClientRect(),
    table = $(".machine-table").getBoundingClientRect(),
    visibleTop = Math.max(viewport.top, $(".machine-table thead").getBoundingClientRect().bottom),
    source = drag.rows.find((row) => row.key === drag.key),
    first = drag.rows[0],
    last = drag.rows[drag.rows.length - 1];
  if (!source || !first || !last) return;
  const valid = drag.x >= Math.max(table.left, viewport.left) &&
    drag.x <= Math.min(table.right, viewport.right) &&
    drag.y >= Math.max(first.top - scroller.scrollTop, visibleTop) &&
    drag.y <= Math.min(last.top + last.height - scroller.scrollTop, viewport.bottom),
    remaining = drag.rows.filter((row) => row !== source);
  // Use the original row midpoints, not the shifted rows under the pointer.
  // Otherwise opening the gap can change its own target on the next frame.
  let index = valid ? remaining.findIndex((row) =>
    drag.y < row.top + row.height / 2 - scroller.scrollTop,
  ) : -1;
  if (valid && index < 0) index = remaining.length;
  drag.target = valid ? (remaining[index] || remaining[remaining.length - 1])?.element || null : null;
  drag.after = index === remaining.length;
  let top = first.top;
  for (let i = 0; i < index; i++) top += remaining[i].height;
  if (index !== drag.index) {
    if (valid) {
      const arranged = [...remaining];
      arranged.splice(index, 0, source);
      let nextTop = first.top;
      for (const row of arranged) {
        row.element.style.transform = `translateY(${nextTop - row.top}px)`;
        nextTop += row.height;
      }
    } else {
      for (const row of drag.rows) row.element.style.removeProperty("transform");
    }
    drag.index = index;
  }
  if (drag.placeholder) {
    drag.placeholder.hidden = !valid;
    drag.placeholder.style.left = Math.max(table.left, viewport.left) + "px";
    drag.placeholder.style.width = Math.min(table.right, viewport.right) - Math.max(table.left, viewport.left) + "px";
    drag.placeholder.style.top = top - scroller.scrollTop + "px";
    drag.placeholder.style.height = source.height + "px";
    // Keep the slot inside the scroll viewport, including during auto-scroll.
    drag.placeholder.style.clipPath = `inset(${Math.max(0, visibleTop - top + scroller.scrollTop)}px 0 ${Math.max(0, top - scroller.scrollTop + source.height - viewport.bottom)}px 0)`;
    drag.placeholder.dataset.position = String(index + 1);
    $("small", drag.placeholder).textContent = `Position ${index + 1} of ${drag.rows.length}`;
  }
  if (drag.preview) {
    drag.preview.style.left = Math.max(8, Math.min(drag.x + 16, innerWidth - drag.preview.offsetWidth - 8)) + "px";
    drag.preview.style.top = Math.max(8, Math.min(drag.y + 12, innerHeight - drag.preview.offsetHeight - 8)) + "px";
  }
}
/** @returns {void} */
function scrollMachineDrag() {
  const drag = machineDrag;
  if (!drag?.active) return;
  const scroller = $(".content-scroll"),
    box = scroller.getBoundingClientRect();
  if (drag.x >= box.left && drag.x <= box.right && drag.y >= box.top && drag.y <= box.bottom) {
    const distance = drag.y < box.top + 48 ? drag.y - box.top - 48 :
      drag.y > box.bottom - 48 ? drag.y - box.bottom + 48 : 0;
    scroller.scrollTop += Math.max(-16, Math.min(16, distance / 3));
  }
  positionMachineDrag();
  drag.frame = requestAnimationFrame(scrollMachineDrag);
}
document.addEventListener("pointerdown", (event) => {
  suppressMachineClick = false;
  if (!(event.target instanceof Element) || !event.isPrimary || event.button !== 0 || machineDrag) return;
  const handle = event.target.closest(".machine-drag-handle");
  if (!(handle instanceof HTMLButtonElement)) return;
  event.preventDefault();
  closeRowMenu();
  handle.focus({ preventScroll: true });
  handle.setPointerCapture(event.pointerId);
  const scrollTop = $(".content-scroll").scrollTop,
    rows = [.../** @type {NodeListOf<HTMLElement>} */ (document.querySelectorAll(".machine-table tbody tr"))]
      .map((element) => {
        const box = element.getBoundingClientRect();
        return { element, key: element.dataset.orderKey || "", top: box.top + scrollTop, height: box.height };
      });
  machineDrag = {
    pointerId: event.pointerId, handle, key: handle.dataset.orderKey || "",
    startX: event.clientX, startY: event.clientY, x: event.clientX, y: event.clientY,
    active: false, target: null, after: false, preview: null, placeholder: null, rows, index: -1, frame: 0,
    visible: visibleMachineKeys(),
    order: sortedMachines(groupedMachines(state.snapshot?.nodes || [])).map(machineOrderKey),
  };
});
document.addEventListener("pointermove", (event) => {
  const drag = machineDrag;
  if (!drag || drag.pointerId !== event.pointerId) return;
  drag.x = event.clientX;
  drag.y = event.clientY;
  if (!drag.active && Math.hypot(drag.x - drag.startX, drag.y - drag.startY) >= 5) {
    drag.active = true;
    drag.handle.closest("tr")?.classList.add("machine-dragging");
    document.body.classList.add("reordering-machines");
    const preview = document.createElement("div");
    preview.className = "machine-drag-preview";
    preview.setAttribute("aria-hidden", "true");
    preview.textContent = drag.handle.closest("tr")?.querySelector(".machine-name")?.textContent || "";
    document.body.append(preview);
    drag.preview = preview;
    const placeholder = document.createElement("div"),
      label = document.createElement("strong"),
      position = document.createElement("small");
    placeholder.className = "machine-drop-placeholder";
    placeholder.setAttribute("aria-hidden", "true");
    label.textContent = "Drop " + preview.textContent + " here";
    placeholder.append(label, position);
    document.body.append(placeholder);
    drag.placeholder = placeholder;
    drag.frame = requestAnimationFrame(scrollMachineDrag);
  }
  positionMachineDrag();
});
document.addEventListener("pointerup", (event) => {
  const drag = machineDrag;
  if (!drag || drag.pointerId !== event.pointerId) return;
  drag.x = event.clientX;
  drag.y = event.clientY;
  positionMachineDrag();
  const target = drag.target?.dataset.orderKey;
  suppressMachineClick = true;
  cancelMachineDrag();
  if (drag.active && target) moveMachine(drag.key, target, drag.after, drag.visible, drag.order);
  requestRender();
  find(`.machine-drag-handle[data-order-key="${CSS.escape(drag.key)}"]`)?.focus({ preventScroll: true });
});
document.addEventListener("click", (event) => {
  if (!suppressMachineClick || event.detail === 0) return;
  suppressMachineClick = false;
  event.preventDefault();
  event.stopImmediatePropagation();
}, true);
document.addEventListener("pointercancel", (event) => {
  if (machineDrag?.pointerId !== event.pointerId) return;
  cancelMachineDrag();
  requestRender();
});
document.addEventListener("lostpointercapture", (event) => {
  if (machineDrag?.pointerId !== event.pointerId) return;
  cancelMachineDrag();
  requestRender();
});
document.addEventListener("keydown", (event) => {
  if (event.key === "Escape" && machineDrag) {
    event.preventDefault();
    suppressMachineClick = true;
    cancelMachineDrag();
    requestRender();
    return;
  }
  if (!(event.target instanceof HTMLButtonElement) ||
      !event.target.matches(".machine-drag-handle") || !event.altKey ||
      !["ArrowUp", "ArrowDown"].includes(event.key)) return;
  event.preventDefault();
  const key = event.target.dataset.orderKey || "",
    visible = visibleMachineKeys(),
    index = visible.indexOf(key),
    after = event.key === "ArrowDown",
    target = visible[index + (after ? 1 : -1)];
  if (target) moveMachine(key, target, after, visible,
    sortedMachines(groupedMachines(state.snapshot?.nodes || [])).map(machineOrderKey));
  find(`.machine-drag-handle[data-order-key="${CSS.escape(key)}"]`)?.focus({ preventScroll: true });
});

window.addEventListener("resize", () => {
  if (machineDrag) {
    cancelMachineDrag();
    requestRender();
  }
});
