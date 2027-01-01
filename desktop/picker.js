"use strict";
const el = (tag, {dataset, ...props} = {}, ...kids) => {
  const e = Object.assign(document.createElement(tag), props);
  if (dataset) Object.assign(e.dataset, dataset);
  e.append(...kids);
  return e;
};

// Preserve the compact shortcut in config. Expand only leading modifiers,
// leaving the key name (Space, Return, F12, etc.) intact.
function shortcutName(label) {
  const names = {"⌃":"Control", "⌥":"Option", "⇧":"Shift", "⌘":"Command"};
  return label.replace(/^[⌃⌥⇧⌘]+/, mods => [...mods].map(m => names[m]).join(" + ") + " + ");
}

// The native window consumes key presses while this prompt is open. Escape,
// a mouse click, losing focus or the timeout all return an empty response.
async function recordShortcut() {
  const prompt = el("dialog", {className:"shortcut-prompt"},
    el("strong", {id:"shortcut-title", textContent:"Press your new shortcut"}),
    el("p", {textContent:"Hold Control, Option, Shift or Command and press another key."}),
    el("span", {className:"hint", textContent:"Press Escape or click to cancel."}));
  prompt.setAttribute("aria-labelledby", "shortcut-title");
  prompt.oncancel = event => event.preventDefault(); // native Escape ends capture
  document.body.append(prompt);
  prompt.showModal();
  try {
    const r = await fetch("/api/shortcut", {method:"POST"});
    if (!r.ok) throw new Error((await r.text()).trim());
    return r.status === 204 ? null : await r.json();
  } finally {
    prompt.close();
    prompt.remove();
  }
}

const microphoneItems = st => [["", "System default", "Follows the input chosen in System Settings"],
  ...(st.devices || []).map(d => [d, d, st.bluetooth?.includes(d) ? "Bluetooth · lower audio quality" : ""])];

// Settings downloads from the menu and only switches to installed models.
const modelID = (provider, model) => provider + "\u0000" + model;
// Cloud marks identify the service that receives the request, even when
// another company made the model. Local marks identify the publisher.
function modelMark(id) {
  const [provider, model] = id.split("\u0000");
  switch (provider) {
    case "whisper": return "openai";
    case "parakeet": return "nvidia";
    case "tinyasr": return "telegram";
    case "local": return model === "gemma-4-e2b" ? "google" : "";
    case "openai": case "groq": case "deepgram": case "mistral": case "elevenlabs": return provider;
    default: return "";
  }
}
const keyNote = (st, provider, note) => st.keys?.some(k => k.provider === provider && !k.set)
  ? [note, "No API key"].filter(Boolean).join(" · ") : note;
const speechItems = st => st.providers.flatMap(p => p.models.map(m => [
  modelID(p.name, m.id), m.label,
  [keyNote(st, p.name, m.detail), m.size].filter(Boolean).join(" · "),
  p.group, m.size && m.id
]));
const postItems = st => st.post_choices.map(c => [
  modelID(c.Provider, c.Model), c.Label || c.Model, keyNote(st, c.Provider, c.Note),
  c.Group, c.Size && c.Model
]);

// picker fills box with a menu of items [value, name, note, group]: the
// name, then the note in grey on its own line, as a native select cannot
// draw. Every list in the window uses it, so they all look the same. pick
// gets the chosen value. opts.placeholder is the button text when value is
// none of the items. The button shows only the name: the notes help to
// choose, so only the open menu shows them. An item's
// fifth field set to true greys it out so it cannot be picked; a local
// model ID there marks a model that is not on this computer:
// it cannot be picked, and shows a Download button or the download's
// progress. A menu open before a re-render opens again, so a download's
// progress stays in view.
function picker(box, items, value, pick, opts = {}) {
  const old = box.querySelector(".menu"), wasOpen = box.classList.contains("open"), scroll = old?.scrollTop, width = old?.offsetWidth;
  box._close?.();
  const cur = items.find(i => i[0] === value);
  const shown = cur || (opts.placeholder ? null : items[0]);
  const note = t => t ? [el("span", {className: "note", textContent: t})] : [];
  const dot = c => { if (!c) return []; const d = el("span", {className: "dot"}); d.style.setProperty("--c", c); return [d]; };
  // Local speech models have distinct names. Keep cloud providers visible
  // because more than one can offer the same model.
  const label = (item, selected) => {
    const [id, name, , group, , color] = item;
    const local = box.id === "model" && group === "Local";
    const prefix = dot(color);
    if (box.id === "model" || box.id === "post_model") {
      const mark = modelMark(id);
      if (mark) prefix.push(el("img", {src: "/" + mark + ".svg", alt: ""}));
    }
    if (selected && group && !local) {
      prefix.push(el("span", {className: "grp", textContent: group + " · "}));
    }
    return [...prefix, name];
  };
  const btn = el("button", {}, ...(shown ? label(shown, true) : [opts.placeholder]));
  if (box.id) btn.id = box.id + "-button";
  const menu = el("div", {className: "menu"}), rows = [];
  let group, hi = -1;
  for (const it of items) {
    if (it[3] && it[3] !== group) menu.appendChild(el("div", {className: "group", textContent: group = it[3]}));
    const o = el("div", {className: "opt" + (it === shown ? " on" : "")}, el("span", {className: "name"}, ...label(it, false)), ...(it[4] ? [] : note(it[2])));
    o.onclick = () => { close(); if (it !== cur) pick(it[0]); };
    if (it[4] === true) { o.classList.add("off"); o.onclick = null; }
    else if (it[4]) { o.classList.add("dl"); o.append(...opts.dlParts(it[4], it[2])); o.onclick = null; }
    menu.appendChild(o); rows.push(o);
  }
  const outside = e => { if (!box.contains(e.target)) close(); };
  const close = box._close = () => {
    box.classList.remove("open");
    btn.setAttribute("aria-expanded", "false");
    document.removeEventListener("mousedown", outside);
    document.querySelector("main").removeEventListener("scroll", close);
  };
  const mark = i => { rows[hi]?.classList.remove("hi"); hi = (i + rows.length) % rows.length; rows[hi].classList.add("hi"); rows[hi].scrollIntoView({block: "nearest"}); };
  // The menu is placed on the window, not in the page, so a scrolling or
  // clipped parent (the Auto table) never cuts it or grows a scroll bar.
  // Its width is fixed once open, so text that changes in it (a download's
  // numbers) never makes it jump; minW keeps a reopened menu as wide.
  const open = (minW = 0) => {
    box.classList.add("open");
    btn.setAttribute("aria-expanded", "true");
    document.querySelector("main").addEventListener("scroll", close);
    const r = btn.getBoundingClientRect();
    menu.style.width = "";
    menu.style.minWidth = Math.max(r.width, minW) + "px";
    menu.style.maxHeight = "";
    const below = innerHeight - r.bottom - 12, above = r.top - 12;
    const up = menu.offsetHeight > below && above > below;
    menu.style.maxHeight = (up ? above : below) + "px";
    menu.style.top = (up ? r.top - 4 - menu.offsetHeight : r.bottom + 4) + "px";
    menu.style.left = Math.max(8, Math.min(r.left, innerWidth - menu.offsetWidth - 8)) + "px";
    menu.style.width = menu.offsetWidth + "px";
    document.addEventListener("mousedown", outside);
    rows[items.indexOf(shown)]?.scrollIntoView({block: "nearest"});
  };
  btn.setAttribute("aria-expanded", "false");
  btn.onclick = () => box.classList.contains("open") ? close() : open();
  btn.onkeydown = e => {
    const isOpen = box.classList.contains("open");
    if (e.key === "ArrowDown" || e.key === "ArrowUp") { e.preventDefault(); if (!isOpen) open(); mark(hi < 0 ? Math.max(0, items.indexOf(shown)) : hi + (e.key === "ArrowDown" ? 1 : -1)); }
    else if (e.key === "Enter" && isOpen && hi >= 0) { e.preventDefault(); rows[hi].click(); }
    else if (e.key === "Escape") close();
  };
  btn.onblur = () => setTimeout(() => { if (!box.contains(document.activeElement)) close(); }, 150);
  menu.onmousedown = e => e.preventDefault(); // keeps focus on the button, so blur does not close it first
  const focused = box.contains(document.activeElement);
  box.replaceChildren(btn, menu);
  if (focused) btn.focus({preventScroll: true});
  // An associated label alone would hide the current value from VoiceOver.
  const field = btn.labels[0];
  if (field) btn.setAttribute("aria-label", field.textContent + ": " + btn.textContent);
  if (wasOpen) { open(width); menu.scrollTop = scroll; }
  return box;
}
