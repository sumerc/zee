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
const ACCESS = 0, INPUT = 1, TEST = 2, DONE = 3;
let previewOnly = false, deviceChanged = false, passed;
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
// Rebuild only changed controls so an open picker survives polling.
function setupPicker(id, items, value) {
  selection[id] = value;
  picker($(id), items, value, next => {
    if (busy || page !== INPUT) return;
    if (id === "shortcut") changeShortcut(() => combos[next]);
    else return run(async () => {
      await action("select", {...choices(), Device:next, KeepDevice:false});
      deviceChanged = true;
      missingDevice = false;
      setupPicker(id, items, next);
      passed = null;
    });
  }, {placeholder:"Choose a microphone"});
}
const combo = () => combos[selection.shortcut];
function choices() {
  return {Device:selection.device, KeepDevice:repair && !deviceChanged,
    Hotkey:combo(), AutoPaste:$("paste").checked};
}

function permissions() {
  const mic = progress.Mic === "granted", ax = progress.Accessibility;
  $("mic").textContent = mic ? "✓ Allowed" : progress.Mic === "denied" ? "Open Settings…" : "Allow";
  $("mic").disabled = busy && !mic;
  $("mic").title = mic ? "Open Microphone in System Settings" : "";
  $("mic").className = mic ? "btn good" : "btn primary";
  $("paste").disabled = busy;
  $("axRow").hidden = !$("paste").checked;
  $("ax").textContent = ax ? "✓ Allowed" : "Allow";
  $("ax").className = ax ? "btn good" : "btn primary";
  $("ax").disabled = busy && !ax;
  const pane = state.accessibility_pane;
  $("axTitle").textContent = pane;
  $("ax").title = "Open System Settings → Privacy & Security → " + pane;
  const needAX = $("paste").checked && !ax;
  $("guide").textContent = showGuide && needAX
    ? `If ${appName} is already listed in ${pane} but access still fails, select it and click −. Drag the icon back in or use + to add it from Applications, then enable it.`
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

function inputs() {
  $("device-button").disabled = $("shortcut-button").disabled = $("capture").disabled = busy;
  return !missingDevice;
}

function practice() {
  const phase = progress.Phase, label = shortcutName(combo().label);
  const recording = phase === "recording", result = !!progress.Text;
  const active = activeTest();
  $("testInput").textContent = (selection.device || "System default") + " · " + label;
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
  $("confirm").disabled = busy || !progress.Verified;
  return test && !active && !result;
}

function complete() {
  $("finalShortcut").textContent = shortcutName(combo().label);
  return true;
}

function render() {
  if (!state) return;
  const ready = [permissions, inputs, practice, complete][page]() || (test && page === ACCESS);
  $("back").hidden = !page;
  $("back").disabled = busy || activeTest();
  crumbs.forEach((button, i) => {
    button.disabled = $("back").disabled || i === page || i > furthest || (i > page && !ready);
  });
  $("next").hidden = page === TEST && (!test || !!progress.Text);
  $("next").disabled = busy || !ready;
  $("next").textContent = page === DONE ? "Done" : "Continue";
}
function go(index) {
  page = index;
  furthest = Math.max(furthest, page);
  steps.forEach((step,i) => {
    step.classList.toggle("on", i === page);
  });
  crumbs.forEach((button,i) => {
    button.className = i === page ? "on" : i < page ? "done" : "";
    if (i === page) button.setAttribute("aria-current", "step");
    else button.removeAttribute("aria-current");
    button.firstChild.textContent = i < page ? "✓" : i+1;
  });
  document.querySelector("main").scrollTop = 0;
}
function setCombo(c) {
  if (!combos.some(h => h.label === c.label)) combos.push(c);
  setupPicker("shortcut", combos.map((h,i) => [i, shortcutName(h.label)]),
    combos.findIndex(h => h.label === c.label));
}
let deviceList, missingDevice = false;
function refreshDevices() {
  const items = microphoneItems(state);
  const key = JSON.stringify(items);
  if (key === deviceList) return;
  deviceList = key;
  const previous = selection.device;
  const keep = repair && !deviceChanged;
  const preferred = (keep ? state.device : previous) || "";
  const unavailable = !items.some(item => item[0] === preferred);
  // Only a previously saved preference may fall back automatically.
  // Keep an explicit draft choice until the user replaces it.
  const wasMissing = missingDevice;
  missingDevice = unavailable && !keep;
  setupPicker("device", items, keep && unavailable ? "" : preferred);
  if (missingDevice || (previous && previous !== selection.device)) return previous;
  if (wasMissing || (previous === "" && selection.device)) return selection.device;
}

async function retest(device) {
  passed = null;
  progress = await action("cancel");
  go(INPUT);
  message(device === selection.device && !missingDevice
    ? device + " reconnected. Check the microphone and test again."
    : device + " disconnected. Choose another microphone or test with System default.");
}

async function validate(op) {
  try { await action(op, choices()); }
  catch (err) {
    progress = await action("status");
    if (!permissions()) go(ACCESS);
    else if (op === "check") go(INPUT);
    else {
      // A failed settings write is retryable on Done. A shortcut that
      // became unavailable needs the picker instead.
      try { await action("check", choices()); }
      catch { go(INPUT); }
    }
    throw err;
  }
}

$("mic").onclick = () => run(async () => { progress = await action("microphone"); });
$("ax").onclick = () => run(async () => { showGuide = true; progress = await action("accessibility"); });
$("paste").onchange = () => run(async () => {
  passed = null;
  if (!$("paste").checked && showGuide) {
    showGuide = false;
    progress = await action("cancel");
  }
  await action("draft", choices());
});
async function prepareTest() {
  passed = null;
  if (needsMic()) return;
  try { progress = await action("arm", choices()); }
  catch (err) {
    if (!test) { go(INPUT); throw err; }
    message(err.message);
  }
}
function perform(op) {
  return run(async () => {
    if (op === "arm") return prepareTest();
    if (op === "record") passed = null;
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
$("confirm").onclick = () => navigate(DONE);
$("retry").onclick = () => perform("arm");
$("capture").onclick = () => changeShortcut(recordShortcut);
const changeShortcut = read => run(async () => {
  const next = await read();
  if (!next) return;
  await action("shortcut", {...choices(), Hotkey:next});
  if (next.label !== combo().label) passed = null;
  setCombo(next);
});
$("cancel").onclick = () => perform("cancel");

function navigate(target) {
  return run(async () => {
    if (page === TEST && progress.Verified) passed = progress;
    if (target === DONE && page !== TEST) target = TEST;
    progress = await action("cancel");
    if (target !== ACCESS) {
      state = await request("state");
      const allowed = permissions();
      if (!test && !allowed) target = ACCESS;
      // If permissions take priority, defer the device transition too.
      // The next Continue must still notice it and invalidate the old test.
      if (target !== ACCESS) {
        const changed = refreshDevices() || (missingDevice && selection.device);
        if (changed) return retest(changed);
      }
      if (target === DONE) {
        previewOnly = test && (!allowed || !passed);
        if (!previewOnly) {
          if (!passed) target = TEST;
          else await validate("check");
        }
      }
    }
    if (target === ACCESS) await action("draft", choices());
    if (target === INPUT) {
      go(INPUT);
      await action("select", choices());
    } else if (target === TEST) {
      if (passed) progress = {...passed, Mic:progress.Mic, Accessibility:progress.Accessibility};
      else await prepareTest();
    }
    go(target);
  });
}
crumbs.forEach((button, i) => { button.onclick = () => navigate(i); });
$("back").onclick = () => navigate(page-1);
$("next").onclick = () => page === DONE
  ? run(async () => {
      if (previewOnly) return action("dismiss");
      state = await request("state");
      const lost = refreshDevices();
      if (lost) return retest(lost);
      await validate("finish");
    })
  : navigate(page+1);

// Only one read at a time. A user action supersedes an in-flight status read.
let refreshTimer, refreshing = false;
let checkingDevices = false;
async function checkDevices() {
  if (checkingDevices || busy || page === ACCESS || activeTest()) return;
  checkingDevices = true;
  const before = revision;
  try {
    const latest = await request("state");
    if (revision !== before || activeTest()) return;
    state = latest;
    const lost = refreshDevices();
    if (lost) await run(() => retest(lost));
  } catch (err) { if (revision === before) message(err.message); }
  finally { checkingDevices = false; }
}
setInterval(checkDevices, 2500);
window.addEventListener("focus", () => {
  if (state) { refresh(); checkDevices(); }
});
async function refresh() {
  if (refreshing) return;
  clearTimeout(refreshTimer);
  refreshing = true;
  const before = revision;
  try {
    if (busy || page === DONE || (page === TEST && !progress.Phase && !needsMic())) return;
    const result = await action("status");
    if (revision !== before) return;
    progress = result;
    if (result.Error) message(result.Error);
    else if (activeTest() || result.Verified) message();
    if (page === TEST && !result.Phase && !result.Text && !needsMic()) {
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
  progress = await action("load");
  const draft = progress.Draft;
  state = initial;
  $("paste").checked = draft?.AutoPaste ?? state.auto_paste;
  if (repair) {
    document.querySelector(".hero h1").textContent = "Welcome back to Zee";
    document.querySelector(".hero p").textContent = "We found your saved settings. Check permissions, then test dictation.";
  }
  combos = state.hotkeys;
  setCombo(draft?.Hotkey ?? state.hotkey);
  deviceChanged = !!draft && !draft.KeepDevice;
  selection.device = draft?.Device ?? state.device ?? "";
  if (draft && draft.Op !== "draft" && permissions()) {
    go(INPUT);
    const lost = refreshDevices();
    if (lost) await run(() => retest(lost));
    else if (draft.Op === "arm") await navigate(TEST);
  }
  render();
  refresh();
}
init().catch(err => message(err.message));
