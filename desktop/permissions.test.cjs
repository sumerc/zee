const assert = require("node:assert/strict");
const {test} = require("node:test");
const vm = require("node:vm");
const fs = require("node:fs");
const source = fs.readFileSync(__dirname + "/permissions.js", "utf8");

function open() {
  const session = {active:true, Mic:"denied", Accessibility:false};
  const st = {app_bundle:true, auto_paste:true, accessibility_pane:"Device Control and Data Access"};
  const controls = {}, calls = [], timers = new Set();
  const get = id => controls[id] ??= {classList:{contains:() => session.active}};
  const context = vm.createContext({
    document:{querySelector:get}, window:{addEventListener(name, fn) { session[name] = fn; }},
    $:get, st, report:assert.fail,
    clearTimeout:fn => timers.delete(fn), setTimeout(fn) { timers.add(fn); return fn; },
    async fetch(path, options) {
      calls.push([path, options?.method || "GET"]);
      const {Mic, Accessibility, wait} = session;
      if (wait) { session.wait = null; await wait; }
      return {ok:true, json:() => ({Mic, Accessibility})};
    }
  });
  const ui = vm.runInContext(source + "\nsettingsPermissions(() => st, report)", context);
  return {ui, get, session, st, calls, timers};
}

test("permissions reflect grants and revocations, even after Settings reopens", async () => {
  const {ui, get, session, st, calls, timers} = open();
  await ui.refresh();
  assert.equal(get("mic").textContent, "Open Settings…");
  assert.equal(get("permissionWarning").hidden, false);
  assert.equal(get("axTitle").textContent, st.accessibility_pane);
  await get("mic").onclick();
  assert.deepEqual(calls[1], ["/api/permissions/microphone","POST"]);
  session.Mic = "granted";
  await get("ax").onclick();
  assert.deepEqual(calls.at(-2), ["/api/permissions/accessibility","POST"]);
  assert.match(get("guide").textContent, /Drag the icon/);
  session.Accessibility = true;
  await [...timers][0]();
  assert.deepEqual(calls.at(-1), ["/api/permissions/dismiss","POST"]);
  assert.equal(get("permissionWarning").hidden, true);
  assert.equal(get("ax").textContent, "✓ Allowed");
  ui.suspend();
  session.Accessibility = false;
  const before = calls.length;
  await session.focus();
  assert.equal(calls.length, before);
  assert.equal(timers.size, 0);
  ui.resume();
  await ui.refresh();
  assert.equal(get("permissionWarning").hidden, false);
  st.auto_paste = false;
  await ui.refresh();
  assert.equal(get("axRow").hidden, true);
  assert.equal(get("permissionWarning").hidden, true);
  session.Mic = "not determined";
  await session.focus();
  assert.equal(get("mic").textContent, "Allow");
  assert.equal(get("permissionWarning").hidden, false);
});

test("a slow status reply cannot undo a grant or restart a hidden timer", async () => {
  const {ui, get, session, timers} = open();
  let release;
  session.wait = new Promise(resolve => { release = resolve; });
  const stale = ui.refresh();
  session.Mic = "granted";
  session.Accessibility = true;
  await ui.refresh();
  ui.suspend();
  release();
  await stale;
  assert.equal(get("permissionWarning").hidden, true);
  assert.equal(timers.size, 0);
});

test("leaving during Accessibility repair dismisses the floating icon", async () => {
  const {ui, get, session, calls, timers} = open();
  await ui.refresh();
  let release;
  session.wait = new Promise(resolve => { release = resolve; });
  const pending = get("ax").onclick();
  await get("ax").onclick();
  session.active = false;
  ui.leave();
  release();
  await pending;
  assert.deepEqual(calls.map(c => c[0].split("/").pop()), ["permissions","accessibility","dismiss","permissions"]);
  assert.equal(timers.size, 0);
});

test("terminal launches name the permission owner and never suggest dragging Zee", async () => {
  const {ui, st, get} = open();
  st.app_bundle = false;
  await ui.refresh();
  assert.match(get("guide").textContent, /terminal app/);
  await get("ax").onclick();
  assert.match(get("guide").textContent, /terminal app.*Device Control/);
  assert.doesNotMatch(get("guide").textContent, /Drag/);
});

test("permission hints respect a locked Auto-paste switch", async () => {
  const {ui, st, get, session} = open();
  session.Mic = "granted";
  st.pinned = {auto_paste:"-autopaste"};
  for (const enabled of [false,true]) {
    st.auto_paste = enabled;
    await ui.refresh();
    assert.match(get("guide").textContent, /-autopaste/);
    assert.doesNotMatch(get("guide").textContent, /General/);
    assert.equal(get("permissionWarning").hidden, !enabled);
  }
});
