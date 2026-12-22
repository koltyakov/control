// @ts-check
// Sets the color theme before the first paint. index.html loads this as a
// classic blocking script, because console.js is a deferred module and Safari
// paints the default dark palette before it runs. The console's content
// security policy does not allow inline scripts. console.js handles changes.
{
  /** @type {string | null} */
  let theme = null;
  try {
    theme = localStorage.getItem("control-theme");
  } catch {
    /* Storage is optional. */
  }
  theme ||= matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
  document.documentElement.dataset.theme = theme;
  // The browser paints its own canvas until the stylesheets have loaded.
  document.querySelector("meta[name=color-scheme]")?.setAttribute("content", theme);
}
