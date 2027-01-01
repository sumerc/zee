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
      contains(item) { return this === item || this.children.some(c => c.contains?.(item)); },
      replaceChildren(...items) {
        if (this.contains(document.activeElement)) document.activeElement = null;
        this.children = items;
      },
      focus() { document.activeElement = this; },
      querySelector(selector) {
        return this.children.find(c => c.classList?.contains(selector.slice(1)));
      },
      setAttribute() {}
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
