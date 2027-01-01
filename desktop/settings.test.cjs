const assert = require("node:assert/strict");
const {test} = require("node:test");
const vm = require("node:vm");
const fs = require("node:fs");

const read = name => fs.readFileSync(__dirname + "/" + name, "utf8");
const script = read("index.html").split("<script>")[1].split("</script>")[0];

// Run the Settings handlers with a small DOM. Keep the initial state request
// pending so each test can supply just the data its controls use.
function open() {
  const controls = {}, changes = [];
  function element() {
    const classes = new Set();
    return {
      children: [], labels: [], dataset: {}, style: {setProperty() {}},
      classList: {add: c => classes.add(c), remove: c => classes.delete(c), contains: c => classes.has(c)},
      append(...items) { this.children.push(...items); },
      appendChild(item) { this.append(item); return item; },
      contains(item) { return this === item || this.children.some(c => c.contains?.(item)); },
      replaceChildren(...items) {
        if (this.contains(document.activeElement)) document.activeElement = null;
        this.children = items;
      },
      focus() { document.activeElement = this; },
      querySelector(selector) {
        return this.children.find(c => c.classList?.contains(selector.slice(1)));
      },
      setAttribute() {}, removeEventListener() {}
    };
  }
  const get = id => controls[id] ??= element();
  const document = {getElementById: get, createElement: element, querySelectorAll: () => [],
    querySelector: get, removeEventListener() {}, activeElement: null};
  const ctx = vm.createContext({
    document, navigator: {platform: "Mac"}, window: {}, settingsPermissions: () => ({resume() {}}),
    setTimeout() {}, clearTimeout() {},
    fetch(path, options) {
      if (path === "/api/change") changes.push(JSON.parse(options.body));
      return new Promise(() => {});
    }
  });
  const run = js => vm.runInContext(js, ctx);
  run(read("picker.js") + "\n" + script);
  return {run, get, document, changes};
}

test("both model menus and their buttons show the provider, regardless of model name", () => {
  const {run, get} = open();
  const {picker, modelID, speechItems, postItems} = run("({picker, modelID, speechItems, postItems})");
  for (const [id, provider, model, group, mark] of [
    ["model", "whisper", "whisper", "Local", "openai"],
    ["model", "parakeet", "110m", "Local", "nvidia"],
    ["model", "tinyasr", "tinyasr", "Local", "telegram"],
    ["model", "groq", "whisper-large-v3-turbo", "Groq", "groq"],
    ["model", "openai", "gpt-4o-transcribe", "OpenAI", "openai"],
    ["model", "deepgram", "nova-3", "Deepgram", "deepgram"],
    ["model", "elevenlabs", "scribe_v2", "ElevenLabs", "elevenlabs"],
    ["model", "mistral", "voxtral", "Mistral", "mistral"],
    ["post_model", "local", "gemma-4-e2b", "Local", "google"],
    ["post_model", "groq", "openai/gpt-oss-120b", "Groq", "groq"],
    ["post_model", "openai", "gpt-6-luna", "OpenAI", "openai"],
    ["post_model", "command", "openai", "Command", null],
  ]) {
    const box = get(id);
    box.id = id;
    const items = id === "model"
      ? speechItems({providers:[{name:provider, group, models:[{id:model, label:model}]}]})
      : postItems({post_choices:[{Provider:provider, Model:model, Group:group}]});
    picker(box, items, modelID(provider, model), () => {});
    const [button, menu] = box.children;
    assert.equal(menu.children[0].textContent, group);
    for (const label of [button, menu.children.at(-1).children[0]]) {
      const icon = label.children.find(c => c.src);
      assert.equal(icon?.src, mark ? "/" + mark + ".svg" : undefined);
      if (mark) assert.equal(icon.alt, "");
      const prefix = label === button && !(id === "model" && group === "Local") ? group + " · " : "";
      assert.equal(label.children.map(c => typeof c === "string" ? c : c.textContent).join(""), prefix + model);
    }
  }
});

test("delete confirmation survives a refresh but never follows another profile", () => {
  const {run, get, changes, document} = open();
  run('st = {profiles: [{name:"A"}, {name:"B"}], colors:["blue"]}; sel = "A"; renderList(); renderDetail()');
  const del = get("p_del");
  del.onclick();
  run("renderList(); renderDetail()");
  assert(del.classList.contains("armed"));
  const second = get("plist").children[1];
  second.focus();
  second.onclick();
  assert.equal(document.activeElement, second);
  assert(!del.classList.contains("armed"));
  del.onclick();
  assert.deepEqual(changes, []);
  del.onclick();
  assert.deepEqual(changes, [{delete: "B"}]);
});

test("a refreshed picker retains focus without stealing it from another control", () => {
  const {run, get, document} = open();
  const draw = id => run(`picker($("${id}"), [["en","English"]], "en", () => {})`);
  draw("language");
  const old = get("language").children[0];
  old.focus();
  draw("device");
  assert.equal(document.activeElement, old);
  draw("language");
  assert.notEqual(get("language").children[0], old);
  assert.equal(document.activeElement, get("language").children[0]);
});

test("changing the post-processing profile keeps its picker focused", () => {
  const {run, get, document} = open();
  run('st = {post_active:"A", profiles:[{name:"A"}, {name:"B", description:"Second"}], colors:["blue"]}; renderMode()');
  assert.equal(get("profile_row").hidden, false);
  get("profile_choice").children[0].focus();
  run('st.post_active = "B"; renderMode()');
  assert.equal(get("profile_description").textContent, "Second");
  assert.equal(document.activeElement, get("profile_choice").children[0]);
  run('st.post_active = ""; renderMode()');
  assert.equal(get("profile_row").hidden, true);
  run('st.post_active = "auto"; renderMode()');
  assert.equal(get("profile_row").hidden, true);
});
