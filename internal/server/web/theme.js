"use strict";

// The colours chosen in this browser: "light", "dark", or "auto" for those of
// the device. The page loads this script before anything is drawn, so that it
// never appears in the other colours first.
let theme = "auto";
try { theme = localStorage.getItem("oasa-theme"); } catch { /* storage unavailable */ }

function setTheme(value) {
  theme = ["light", "dark"].includes(value) ? value : "auto";
  document.documentElement.dataset.theme = theme;
}
setTheme(theme);
