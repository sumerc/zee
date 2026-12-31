"use strict";

// Both pages use the same controls. Only Setup has a draft and a Continue button.
document.querySelector(".permissionRows").innerHTML = `
    <div class="row">
      <svg viewBox="0 0 24 24"><rect x="9" y="3" width="6" height="11" rx="3"/><path d="M5 11a7 7 0 0 0 14 0M12 18v3M9 21h6"/></svg>
      <div class="label">Microphone<span class="hint">Record your voice when you start dictating.</span></div>
      <button class="btn primary" id="mic" disabled>Allow</button>
    </div>
    <div class="row" id="axRow">
      <svg viewBox="0 0 24 24"><circle cx="12" cy="4" r="2"/><path d="M4 8l8 2 8-2M12 10v4m-5 7 5-7 5 7"/></svg>
      <div class="label"><span id="axTitle">Accessibility</span><span class="hint">Paste transcripts into other apps.</span></div>
      <button class="btn primary" id="ax" disabled>Allow</button>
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
        : !st.auto_paste ? "Auto-paste is off. You can turn it on in General."
        : !access.Accessibility ? "Allow access to paste automatically, or turn off Auto-paste in General." : "";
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
