"use strict";
const $ = id => document.getElementById(id);
const repair = location.search === "?repair";
const test = location.search === "?test";
const steps = [...document.querySelectorAll("section")];
const crumbs = [...document.querySelectorAll("header button")];
const bars = Array.from({length: 37}, () => $("bars").appendChild(document.createElement("i")));
const levels = bars.map(() => 0);
const appName = test ? "Zee Setup Test" : "Zee";
$("trial").hidden = !test;

let state, page = 0, furthest = 0, progress = {}, busy = false, revision = 0, showGuide = false;
let previewOnly = false;
const selection = {};
let combos = [];

async function request(path, data) {
  const r = await fetch("/api/" + path, data ? {method:"POST", body:JSON.stringify(data)} : {});
  if (!r.ok) throw new Error(await r.text());
  return r.json();
}
function action(Op, extra = {}) {
  return request("setup", {Op, ...extra});
}
function message(text = "") { $("message").textContent = text; }
async function run(fn) {
  if (busy) return;
  busy = true;
  revision++;
  message();
  render();
  try { await fn(); }
  catch (err) { message(err.message); }
  finally { busy = false; render(); }
}
// Setup keeps the choices in memory until Done. Use Settings' picker,
// rebuilding only the changed control so an open menu survives polling.
function setupPicker(id, items, value) {
  if (!items.length) return;
  selection[id] = items.some(i => i[0] === value) ? value : items[0][0];
  picker($(id), items, selection[id], next => {
    setupPicker(id, items, next);
    message();
    if (page === 1) perform("arm");
    render();
    $(id + "-button").focus();
  });
}
const combo = () => combos[selection.shortcut];
function choices() {
  return {Device:selection.device,
    Hotkey:combo(), AutoPaste:$("paste").checked};
}

function permissions() {
  const mic = progress.Mic === "granted", ax = progress.Accessibility;
  $("mic").textContent = mic ? "✓ Allowed" : progress.Mic === "denied" ? "Open Settings…" : "Allow";
  $("mic").disabled = busy && !mic;
  $("mic").title = mic ? "Open Microphone in System Settings" : "";
  $("mic").className = mic ? "btn good" : "btn primary";
  $("paste").disabled = busy;
  if (repair && !mic) $("mic").closest(".row").hidden = false;
  if (repair && !ax && state.auto_paste) $("autoPaste").hidden = false;
  $("axRow").hidden = !$("paste").checked || (repair && ax && $("autoPaste").hidden);
  $("ax").textContent = ax ? "✓ Allowed" : "Allow";
  $("ax").className = ax ? "btn good" : "btn primary";
  $("ax").disabled = busy && !ax;
  const pane = state.accessibility_pane;
  $("axTitle").textContent = pane;
  $("ax").title = "Open System Settings → Privacy & Security → " + pane;
  const needAX = $("paste").checked && !ax;
  $("guide").textContent = showGuide && needAX
    ? repair
      ? `Enable ${appName} in ${pane}. If it’s already on, remove it with − and add it again from Applications.`
      : `In ${pane}, enable ${appName}. If it’s missing, click + and select it in Applications, or drag the floating icon.`
    : progress.Mic === "denied"
    ? "Enable " + appName + " in System Settings → Privacy & Security → Microphone."
    : needAX ? "Allow access to paste automatically, or turn off Auto-paste to continue."
    : "You can change these choices later in Settings.";
  if (test && (!mic || needAX) && !showGuide && progress.Mic !== "denied") {
    $("guide").textContent = "You can skip permissions in this test. Recording still needs microphone access.";
  }
  return mic && !needAX;
}

const activeTest = () => !!progress.Phase && progress.Phase !== "ready";
const canStop = () => progress.Phase === "starting" || progress.Phase === "recording";
const needsMic = () => progress.Mic !== "granted";

function practice() {
  const phase = progress.Phase, label = shortcutName(combo().label);
  const recording = phase === "recording", result = !!progress.Text;
  const active = activeTest(), locked = busy || active;
  $("device-button").disabled = $("shortcut-button").disabled = locked;
  $("capture").disabled = locked;
  $("record").hidden = result || (active && !canStop());
  $("record").disabled = $("confirm").disabled = $("retry").disabled = $("cancel").disabled = busy;
  const button = canStop() ? "Stop and transcribe" : "Start test";
  if ($("record").textContent !== button) $("record").textContent = button;
  $("record").classList.toggle("stop", canStop());
  $("cancel").hidden = !canStop();
  $("confirm").hidden = $("retry").hidden = !result || active;
  const prompts = {
    ready: ["Hold " + label + " and speak", "Release to transcribe. You can also tap once to start and again to stop."],
    starting: ["Starting the microphone…", "Wait for the input meter."],
    recording: ["Listening…", progress.ShortcutTested ? "Release the keys or tap the shortcut again to stop." : "Speak a sentence, then click Stop and transcribe."],
    stopping: ["Stopping…", ""],
    transcribing: ["Transcribing with Whisper…", "The first test can take a little longer."]
  };
  const [title, hint] = prompts[phase] || (result
    ? [progress.Text, "Is this what you said?"]
    : ["Say anything you like", "Click Start test when you’re ready."]);
  $("bars").hidden = result;
  $("resultLabel").hidden = !result;
  $("resultLabel").textContent = "Zee heard" + (progress.Detected ? " · " + progress.Detected : "");
  $("checks").hidden = !result;
  if (result) {
    const passed = ["Microphone", "Transcription"];
    if (progress.ShortcutTested) passed.unshift("Shortcut");
    if ($("paste").checked && progress.Accessibility && progress.Verified) passed.push("Auto-paste");
    $("checks").replaceChildren(...passed.map(name => el("span", {textContent:"✓ " + name})));
  }
  if ($("heard").textContent !== title) $("heard").textContent = title;
  $("prompt").textContent = hint;
  levels.shift();
  levels.push(recording ? progress.Level : 0);
  bars.forEach((bar,i) => {
    const level = recording ? levels[i] : [0,.15,.35,.2,.6,.35,.9,.4,.15][i%9] * Math.sin(Math.PI*i/bars.length);
    bar.style.height = 4 + 31 * level + "px";
    bar.style.opacity = recording ? 1 : .25 + level;
  });
  return !active && !result;
}

function complete() {
  $("finalShortcut").textContent = shortcutName(combo().label);
  return true;
}

function render() {
  if (!state) return;
  const ready = [permissions, practice, complete][page]() || (test && page === 0);
  $("back").hidden = !page;
  $("back").disabled = busy || activeTest();
  crumbs.forEach((button, i) => {
    button.disabled = $("back").disabled || i === page || i > furthest || (i > page && !ready);
  });
  $("next").hidden = page === 1 && !!progress.Text;
  $("next").disabled = busy || !ready;
  $("next").textContent = repair ? "Start Zee" : page === 2 ? "Done" : "Continue";
}
function go(index) {
  page = index;
  furthest = Math.max(furthest, page);
  steps.forEach((step,i) => {
    step.classList.toggle("on", i === page);
    crumbs[i].className = i === page ? "on" : i < page ? "done" : "";
    if (i === page) crumbs[i].setAttribute("aria-current", "step");
    else crumbs[i].removeAttribute("aria-current");
    crumbs[i].firstChild.textContent = i < page ? "✓" : i+1;
  });
  document.querySelector("main").scrollTop = 0;
}
function setCombo(c) {
  if (!combos.some(h => h.label === c.label)) combos.push(c);
  setupPicker("shortcut", combos.map((h,i) => [i, shortcutName(h.label)]),
    combos.findIndex(h => h.label === c.label));
}
function refreshDevices() {
  setupPicker("device", microphoneItems(state), selection.device ?? state.device);
}

$("mic").onclick = () => run(async () => { progress = await action("microphone"); });
$("ax").onclick = () => run(async () => { showGuide = true; progress = await action("accessibility"); });
$("paste").onchange = () => {
  if (!$("paste").checked && showGuide) {
    showGuide = false;
    return run(async () => { progress = await action("cancel"); });
  }
  render();
};
async function prepareTest() {
  progress = {...progress, Phase:"", Text:""};
  if (needsMic()) return;
  progress = await action("arm", choices());
}
function perform(op) {
  return run(async () => {
    if (op === "arm") return prepareTest();
    progress = await action(op, choices());
    if (progress.Error) message(progress.Error);
    if (op === "cancel" && !progress.Phase) await prepareTest();
  });
}
$("record").onclick = () => {
  if (canStop()) return perform("stop");
  if (needsMic()) return navigate(0);
  return perform("record");
};
$("confirm").onclick = () => navigate(2);
$("retry").onclick = () => perform("arm");
$("capture").onclick = () => run(async () => {
  const previous = combo();
  const result = progress.Text ? progress : null;
  // Release the registered shortcut so the window can receive it too.
  if (!result) progress = await action("cancel");
  try {
    const next = await recordShortcut();
    if (!next && result) return;
    if (next) setCombo(next);
    await prepareTest();
  } catch (err) {
    setCombo(previous);
    if (result) progress = result;
    else await prepareTest();
    throw err;
  }
});
$("cancel").onclick = () => perform("cancel");
function navigate(target) {
  return run(async () => {
    progress = await action("cancel");
    if (target > 0) {
      state = await request("state");
      refreshDevices();
      const allowed = permissions();
      if (!test && !allowed) target = 0;
      previewOnly = test && !allowed;
      if (target === 2 && !previewOnly) await action("check", choices());
    }
    go(target);
    if (page === 1) await prepareTest();
  });
}
crumbs.forEach((button, i) => { button.onclick = () => navigate(i); });
$("back").onclick = () => navigate(page-1);
$("next").onclick = () => repair ? run(() => action("repair", {AutoPaste:$("paste").checked})) : page === 2
  ? run(() => previewOnly ? action("dismiss") : action("finish", choices()))
  : navigate(page+1);

// Only one read at a time. A user action supersedes an in-flight status read.
let refreshTimer, refreshing = false;
window.addEventListener("focus", () => {
  if (state && (page === 0 || (page === 1 && needsMic()))) refresh();
});
async function refresh() {
  if (refreshing) return;
  clearTimeout(refreshTimer);
  refreshing = true;
  const before = revision;
  try {
    if (busy || page === 2 || (page === 1 && !progress.Phase && !needsMic())) return;
    const result = await action("status");
    if (revision !== before) return;
    progress = result;
    if (result.Error) message(result.Error);
    if (page === 1 && !result.Phase && !result.Text && !needsMic()) {
      const error = result.Error;
      await run(prepareTest);
      if (error) message(error);
    }
    render();
  } catch (err) { message(err.message); }
  finally {
    refreshing = false;
    refreshTimer = setTimeout(refresh, progress.Phase ? 95 : 650);
  }
}

async function init() {
  const initial = await request("state");
  progress = await action("status");
  state = initial;
  $("paste").checked = state.auto_paste;
  if (repair) {
    document.querySelector("header").hidden = true;
    document.querySelector(".hero h1").textContent = "Restore access";
    document.querySelector(".hero p").textContent = "Allow access to keep dictating with your saved settings.";
    $("mic").closest(".row").hidden = progress.Mic === "granted";
    if (!state.auto_paste || progress.Accessibility) $("autoPaste").hidden = true;
    render();
    refresh();
    return;
  }
  combos = state.hotkeys;
  setCombo(state.hotkey);
  refreshDevices();
  render();
  refresh();
}
init().catch(err => message(err.message));
