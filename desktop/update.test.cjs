const assert = require("node:assert/strict");
const {test} = require("node:test");
const vm = require("node:vm");
const fs = require("node:fs");
const source = fs.readFileSync(__dirname + "/update.html", "utf8").match(/<script>([\s\S]+?)<\/script>/)[1];

async function open(Phase, extra = {}) {
  const controls = {}, calls = [], window = {};
  const get = id => controls[id] ??= {style:{}, classList:{toggle(){}}, setAttribute(){}, removeAttribute(){}};
  const state = {Phase, Version:"v0.6.1", Current:"0.6.0", ...extra};
  let release;
  vm.runInNewContext(source, {
    window, document:{getElementById:get}, setTimeout(){}, clearTimeout(){},
    async fetch(path) {
      const op = path.split("/").at(-1);
      calls.push(op);
      if (op === "status" && calls.length > 1) await new Promise(resolve => { release = resolve; });
      if (op === "check-newer") state.Newer = "v0.6.2";
      if (op === "keep") state.Newer = "";
      if (op === "discard-replacement") state.Replacement = "";
      return {ok:true,json:async () => state};
    }
  });
  await new Promise(setImmediate);
  return {get,calls,window,release:() => release()};
}

test("a click during a poll wins over another refresh and is sent once", async () => {
  for (const [phase,button,op] of [["downloading","later","cancel"],["downloading","action","hide"],["checking","action","hide"]]) {
    const {get,calls,window,release} = await open(phase);
    const pending = window.refreshUpdate();
    window.refreshUpdate();
    get(button).onclick();
    get(button).onclick();
    window.refreshUpdate();
    release();
    await pending;
    assert.deepEqual(calls,["status","status",op]);
  }
});

test("checking for newer asks before replacing a saved download", async () => {
  const {get,calls} = await open("ready");
  assert.equal(get("newer").hidden,false);
  await get("newer").onclick();
  assert.equal(get("later").textContent,"Keep 0.6.1");
  assert.match(get("body").textContent,/0\.6\.2/);
  await get("later").onclick();
  assert.equal(get("action").textContent,"Install and Restart");
  await get("newer").onclick();
  await get("action").onclick();
  assert.deepEqual(calls,["status","check-newer","keep","check-newer","replace"]);
});

test("a complete replacement can be retried offline without installing it", async () => {
  const {get,calls} = await open("ready", {Replacement:"v0.6.2", CanRetry:true});
  assert.equal(get("restage").hidden,false);
  assert.equal(get("restage").textContent,"Retry 0.6.2");
  assert.equal(get("action").textContent,"Install and Restart");
  await get("restage").onclick();
  assert.deepEqual(calls,["status","retry-staging"]);
});

test("discard confirms the newer version and never installs or removes the saved one", async () => {
  for (const CanRetry of [false,true]) {
    const {get,calls,release} = await open("ready", {Replacement:"v0.6.2", CanRetry, Note:"Not enough disk space."});
    assert.match(get("body").textContent,/disk space/);
    assert.equal(get("restage").hidden,!CanRetry);
    assert.equal(get("discard").hidden,false);
    get("discard").onclick();
    assert.match(get("title").textContent,/Discard Zee 0\.6\.2/);
    assert.match(get("body").textContent,/0\.6\.1 stays available offline/);
    assert.equal(get("later").textContent,"Cancel");
    const cancel = get("later").onclick({detail:1});
    release();
    await cancel;
    await get("later").onclick({detail:2});
    assert.deepEqual(calls,["status","status"]);
    assert.equal(get("action").textContent,"Install and Restart");
    get("discard").onclick();
    await get("action").onclick({detail:1});
    assert.equal(get("discard").hidden,true);
    assert.equal(get("action").textContent,"Install and Restart");
    await get("action").onclick({detail:2});
    assert.deepEqual(calls,["status","status","discard-replacement"]);
    await get("action").onclick({detail:1});
    assert.equal(calls.at(-1),"install");
  }
});
