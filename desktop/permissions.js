"use strict";

// Both pages use the same controls. Only Setup has a draft and a Continue button.
document.querySelector(".permissionRows").innerHTML = `
    <div class="card grant">
      <div class="label" id="micTitle">Microphone</div>
      <span class="hint">Record your voice while you dictate.</span>
      <button class="btn primary" id="mic" aria-labelledby="micTitle mic" disabled>Allow</button>
    </div>
    <div class="card grant" id="axRow">
      <div class="label" id="axTitle">Accessibility</div>
      <span class="hint">Let Zee paste text into other apps.</span>
      <button class="btn primary" id="ax" aria-labelledby="axTitle ax" disabled>Allow</button>
    </div>
    <div class="card row">
      <div class="label">Auto-paste<span class="hint">Paste the transcript into the active app.</span></div>
      <label class="switch"><input type="checkbox" id="paste" aria-label="Auto-paste" checked disabled><span></span></label>
    </div>`;

function renderPermissions(progress, pane, paste, busy, showGuide, appName, fallback) {
  const mic = progress.Mic === "granted", ax = progress.Accessibility;
  $("mic").textContent = mic ? "✓ Allowed" : progress.Mic === "denied" ? "Open Settings…" : "Allow";
  $("mic").disabled = busy;
  $("mic").title = mic ? "Open Microphone in System Settings" : "";
  $("mic").className = mic ? "btn good" : "btn primary";
  $("axRow").hidden = !paste;
  $("ax").textContent = ax ? "✓ Allowed" : "Allow";
  $("ax").className = ax ? "btn good" : "btn primary";
  $("ax").disabled = busy;
  $("axTitle").textContent = pane;
  $("ax").title = "Open System Settings → Privacy & Security → " + pane;
  const needAX = paste && !ax;
  $("guide").textContent = showGuide && needAX
    ? !appName ? `Enable your terminal app in System Settings → Privacy & Security → ${pane}.`
      : `If ${appName} is already listed in ${pane} but access still fails, select it and click −. Drag the icon back in or use + to add it from Applications, then enable it.`
    : progress.Mic === "denied"
    ? "Enable " + (appName || "your terminal app") + " in System Settings → Privacy & Security → Microphone."
    : fallback;
  return mic && !needAX;
}

// Settings stays alive when closed. Only watch while this tab is open.
// A focus change also refreshes the badge without rebuilding any editors.
function settingsPermissions(getState, report) {
  let timer, hidden = false, busy = false, guide = false, revision = 0;
  const active = () => !hidden && $("permissions").classList.contains("on");
  async function post(op) {
    const r = await fetch("/api/permissions/" + op, {method:"POST"});
    if (!r.ok) throw new Error("Could not open permission settings.");
  }
  function dismiss() {
    if (guide) post("dismiss").catch(err => report(err.message));
    guide = false;
  }
  async function refresh() {
    const st = getState();
    if (!st || hidden || busy) return;
    clearTimeout(timer);
    const current = ++revision;
    try {
      const r = await fetch("/api/permissions");
      if (!r.ok) throw new Error("Could not check permissions.");
      const access = await r.json();
      if (current !== revision) return;
      if (access.Accessibility || !st.auto_paste) dismiss();
      const hint = st.pinned?.auto_paste ? "Auto-paste is set by -autopaste for this run."
        : !st.auto_paste ? "Auto-paste is off. Copy the last transcript from the menu bar."
        : !access.Accessibility ? "Allow access to paste automatically, or turn off Auto-paste." : "";
      $("permissionWarning").hidden = renderPermissions(access, st.accessibility_pane,
        st.auto_paste, false, guide, st.app_bundle ? "Zee" : "", hint);
    } catch (err) {
      if (current === revision) $("guide").textContent = err.message;
    } finally {
      if (current === revision && active()) timer = setTimeout(refresh, 1000);
    }
  }
  async function manage(op) {
    if (busy || !active()) return;
    busy = true;
    revision++;
    clearTimeout(timer);
    $("mic").disabled = $("ax").disabled = true;
    try {
      await post(op);
      guide = op === "accessibility";
      if (!active()) dismiss();
    } catch (err) { report(err.message); }
    finally {
      busy = false;
      $("mic").disabled = $("ax").disabled = false;
      await refresh();
    }
  }
  $("mic").onclick = () => manage("microphone");
  $("ax").onclick = () => manage("accessibility");
  window.addEventListener("focus", refresh);
  return {
    refresh,
    leave() { clearTimeout(timer); dismiss(); },
    suspend() { hidden = true; revision++; clearTimeout(timer); guide = false; },
    resume() { hidden = false; }
  };
}
