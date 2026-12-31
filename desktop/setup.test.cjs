// Run with node --test desktop/setup.test.cjs. Exercise the actual
// setup handlers against a fake permission, input and recording service.
const assert = require("node:assert/strict");
const {test} = require("node:test");
const vm = require("node:vm");
const fs = require("node:fs");
const source = ["permissions.js","setup.js"].map(f => fs.readFileSync(__dirname + "/" + f, "utf8")).join("\n");

async function open({draft, granted = true, devices = ["USB"], search = ""} = {}) {
  const controls = {}, calls = [];
  const element = () => ({
    style:{}, firstChild:{}, classList:{toggle(){}}, setAttribute(){}, removeAttribute(){},
    appendChild:e => e, replaceChildren(){}
  });
  const get = id => controls[id] ??= element();
  const settings = {hotkeys:[], hotkey:{label:"⌥Space"}, device:"USB", devices, auto_paste:true};
  const session = {result:{}, granted, ax:true};
  const context = vm.createContext({
    location:{search}, window:{addEventListener(){}}, setTimeout(){}, setInterval(){}, clearTimeout(){},
    document:{getElementById:get, querySelector:get, createElement:element,
      querySelectorAll:q => Array.from({length:q === "section" ? 4 : 3}, element)},
    shortcutName:s => s, el:element, microphoneItems:s => [["","Default"], ...s.devices.map(d => [d,d])],
    picker(box, items, value, pick) { box.items = items; box.pick = pick; },
    recordShortcut:async () => session.shortcut,
    async fetch(path, options) {
      if (path === "/api/state") return {ok:true, json:() => structuredClone(settings)};
      const a = JSON.parse(options.body);
      calls.push(a);
      if (a.Op === "shortcut" && a.Hotkey.label === "taken") return {ok:false,text:() => "Shortcut unavailable"};
      if (a.Op === "check" || a.Op === "finish") {
        if (session.revoke === a.Op) session.ax = false;
        if (!session.granted || (a.AutoPaste && !session.ax)) return {ok:false,text:() => "Permission lost"};
        if (session.taken) return {ok:false,text:() => "Unavailable"};
        if (a.Op === "finish" && session.saveError) return {ok:false,text:() => "Disk full"};
      }
      if (a.Op === "arm") session.result = {Phase:"ready"};
      if (a.Op === "cancel") session.result = {};
      return {ok:true, json:() => ({
        Mic:session.granted ? "granted" : "denied", Accessibility:session.ax,
        Draft:a.Op === "load" ? draft : null, ...session.result
      })};
    }
  });
  const run = s => vm.runInContext(s, context);
  await run(source);
  await new Promise(setImmediate);
  return {run, get, calls, settings, session, next:() => get("next").onclick()};
}

test("resume checks permissions before arming, with no automatic recording", async () => {
  const draft = {Op:"arm", Hotkey:{label:"⌃Q"}, Device:"USB", AutoPaste:false};
  for (const granted of [false,true]) {
    const {run, calls, get} = await open({draft,granted,search:"?repair"});
    assert.equal(run("page"),granted ? 2 : 0);
    assert.equal(get("paste").checked,false);
    assert.equal(calls.some(c => c.Op === "record"), false);
    assert.equal(calls.some(c => c.Op === "arm"), granted);
    if (granted) assert.equal(calls.find(c => c.Op === "arm").Hotkey.label,"⌃Q");
  }
});

test("rejected shortcut keeps the previous test and its real settings", async () => {
  const {run, calls, get, next, session} = await open();
  await next();
  assert.equal(run("page"),1);
  session.shortcut = {label:"⌃Q"};
  await get("capture").onclick();
  await next();
  assert.equal(run("page"),2);
  assert(get("next").hidden);
  session.result = {Error:"Too short"};
  await run("refresh()");
  assert.equal(get("message").textContent,"Too short");
  session.result = {Phase:"recording"};
  await run("refresh()");
  assert.equal(get("message").textContent,"");
  session.result = {Text:"Hello", Verified:true};
  await run("refresh()");
  await get("back").onclick();
  session.shortcut = {label:"taken"};
  await get("capture").onclick();
  assert.match(get("message").textContent,/unavailable/);
  await next();
  assert.equal(get("heard").textContent,"Hello");
  assert.equal(calls.filter(c => c.Op === "arm").length,2);
  await get("confirm").onclick();
  assert.equal(run("page"),3);
  await next();
  assert.equal(calls.at(-1).Op,"finish");
  assert.equal(calls.at(-1).Hotkey.label,"⌃Q");
  assert.equal(calls.at(-1).Device,"USB");
});

test("plugging in a mic refreshes the picker, losing the tested mic requires a retest", async () => {
  const {run, get, next, session, settings} = await open();
  await next();
  settings.devices.push("AirPods");
  await run("checkDevices()");
  assert.equal(get("device").items.at(-1)[0],"AirPods");
  await next();
  session.result = {Text:"Hello", Verified:true};
  await run("refresh()");
  settings.devices = ["AirPods"];
  await run("checkDevices()");
  assert.equal(run("page"),1);
  assert.match(get("message").textContent,/USB disconnected/);
  assert(get("next").disabled);
  await get("device").pick("");
  await next();
  assert.equal(run("progress.Phase"),"ready");
  assert(get("confirm").disabled);
});

test("only a disposable preview can skip the test", async () => {
  for (const search of ["", "?repair", "?test"]) {
    const {run, next, calls} = await open({search});
    await next(); await next(); await next();
    assert.equal(run("page"), search === "?test" ? 3 : 2);
    if (search === "?test") {
      await next();
      assert.equal(calls.at(-1).Op,"dismiss");
    }
    assert.equal(calls.some(c => c.Op === "finish"),false);
  }
});

test("a disconnected draft mic survives Permissions until replaced", async () => {
  for (const reconnect of [true,false]) {
    const draft = {Op:"draft", Device:"AirPods", AutoPaste:true};
    const {run, calls, settings, get, next} = await open({draft,search:"?repair"});
    get("paste").checked = false;
    await get("paste").onchange();
    assert.equal(calls.at(-1).Device,"AirPods");
    if (reconnect) settings.devices.push("AirPods");
    await next();
    assert.equal(run("page"),1);
    assert.equal(run("selection.device"),"AirPods");
    if (!reconnect) {
      assert(get("next").disabled);
      assert.match(get("message").textContent,/AirPods disconnected/);
      await get("device").pick("");
    }
    await next();
    assert.equal(calls.at(-1).Device,reconnect ? "AirPods" : "");
    assert.equal(calls.at(-1).KeepDevice,false);
  }
});

async function confirmed(options) {
  const app = await open(options);
  await app.next(); await app.next();
  app.session.result = {Text:"Hello", Verified:true};
  await app.run("refresh()");
  await app.get("confirm").onclick();
  assert.equal(app.run("page"),3);
  return app;
}

test("a returning saved mic invalidates a fallback test before Done", async () => {
  const {run, get, settings, calls, next} = await confirmed({search:"?repair", devices:[]});
  assert.equal(calls.at(-1).Device,"");
  assert.equal(calls.at(-1).KeepDevice,true);
  settings.devices.push("USB");
  await next();
  assert.equal(run("page"),1);
  assert.equal(run("selection.device"),"USB");
  assert.match(get("message").textContent,/USB reconnected/);
  assert(!calls.some(a => a.Op === "finish"));
  await get("device").pick("");
  await next();
  assert.equal(calls.at(-1).Op,"arm");
  assert.equal(calls.at(-1).KeepDevice,false);
});

test("lost permissions return to Permissions even during confirmation or Done", async () => {
  for (const op of ["check","finish","mic"]) {
    const {run, get, session, next} = await open();
    await next(); await next();
    session.result = {Text:"Hello", Verified:true};
    await run("refresh()");
    session.revoke = op;
    await get("confirm").onclick();
    if (op === "mic") session.granted = false;
    if (op !== "check") await next();
    assert.equal(run("page"),0);
    assert(get("next").disabled);
    assert.match(get("message").textContent,/Permission/);
  }
});

test("Done retries a write error and routes a conflicting shortcut to the picker", async () => {
  const {session, next, run, get} = await confirmed();
  session.saveError = true;
  await next();
  assert.equal(run("page"),3);
  assert.match(get("message").textContent,/Disk full/);
  session.taken = true;
  await next();
  assert.equal(run("page"),1);
});

test("permission recovery cannot reuse a transcript from a disconnected microphone", async () => {
  const {run, calls, get, next, session, settings} = await open({search:"?repair"});
  await next(); await next();
  session.result = {Text:"Old USB test", Verified:true};
  await run("refresh()");
  settings.devices = [];
  session.ax = false;
  await get("confirm").onclick();
  assert.equal(run("page"),0);
  session.ax = true;
  await run("refresh()");
  await next(); await next();
  assert.equal(run("page"),2);
  assert.equal(calls.filter(a => a.Op === "arm").length,2);
  assert.equal(run("progress.Phase"),"ready");
  assert.notEqual(get("heard").textContent,"Old USB test");
});

test("repair resumes the tested fallback only while the saved mic is absent", async () => {
  const draft = {Op:"arm", Device:"", KeepDevice:true, AutoPaste:true};
  for (const devices of [[], ["USB"]]) {
    const {run, get} = await open({draft,devices,search:"?repair"});
    assert.equal(run("page"), devices.length ? 1 : 2);
    assert.equal(run("selection.device"),devices[0] || "");
    if (devices.length) assert.match(get("message").textContent,/USB reconnected/);
  }
});
