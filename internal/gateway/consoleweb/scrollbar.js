// @ts-check

/**
 * Keep native scrolling, including keyboard navigation and scroll anchoring.
 * Only the pointer handle is custom. The page frame survives route changes.
 * @param {HTMLElement} scroller
 * @param {HTMLElement} content
 * @returns {void}
 */
export function setupScrollbar(scroller, content) {
  const track = document.createElement("div");
  const thumb = document.createElement("div");
  track.className = "scroll-track";
  track.setAttribute("aria-hidden", "true");
  track.hidden = true;
  thumb.className = "scroll-thumb";
  track.append(thumb);
  scroller.prepend(track);

  let scale = 0;
  /** @returns {void} */
  function position() {
    thumb.style.transform = `translateY(${scroller.scrollTop * scale}px)`;
  }

  const resize = new ResizeObserver(() => {
    const height = scroller.clientHeight;
    const total = scroller.scrollHeight;
    track.hidden = !height || total <= height;
    if (track.hidden) return;
    const minimum = Math.min(height / 2, 36);
    const length = Math.max(minimum, height * height / total);
    scale = (height - length) / (total - height);
    thumb.style.height = `${length}px`;
    position();
  });
  resize.observe(scroller);
  resize.observe(content, { box: "border-box" });
  scroller.addEventListener("scroll", position);

  let grabOffset = 0;
  track.addEventListener("pointerdown", (event) => {
    if (event.pointerType === "touch" || event.button !== 0 || !event.isPrimary) return;
    event.preventDefault();
    const top = thumb.getBoundingClientRect().top;
    if (event.target === thumb) {
      grabOffset = event.clientY - top;
      thumb.setPointerCapture(event.pointerId);
    } else {
      scroller.scrollTop += (event.clientY < top ? -1 : 1) * scroller.clientHeight;
    }
  });
  thumb.addEventListener("pointermove", (event) => {
    // Touch pointers can get implicit capture on a hybrid device.
    if (event.pointerType === "touch" || !thumb.hasPointerCapture(event.pointerId)) return;
    scroller.scrollTop = (event.clientY - track.getBoundingClientRect().top - grabOffset) / scale;
  });
}
