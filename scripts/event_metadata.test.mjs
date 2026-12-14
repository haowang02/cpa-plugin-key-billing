import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const root = new URL("../internal/plugin/web/", import.meta.url);
const script = '"use strict";\n' + ["format", "request-events", "events"]
  .map((name) => fs.readFileSync(new URL(name + ".js", root), "utf8")).join("\n");

const SELECTION_ID = "00000000-0000-4000-8000-000000000001";
const ADMIN_COLUMNS = ["upstream_measurements", "selection_id"];
const MEASUREMENTS = [
  { name: "demo:credits", value: 0.25, unit: "credits" }, { name: "demo:seconds", value: 0, unit: "s" },
  { name: "demo:<b>demo</b>", value: -1.5, unit: "credits" }
];
const COST = { uncached_input_tokens: 1, cache_read_tokens: 0, cache_write_tokens: 0, billed_output_tokens: 1, total: 0 };
const event = (execution) => ({
  at: "2026-01-02T03:04:05Z", accounting_quality: "complete", latency_ms: 1000, cost: COST,
  transport: "http", stream: false, x_forwarded_for: "203.0.113.24", execution
});
const current = event({ generate: false, selection_id: SELECTION_ID, measurements: MEASUREMENTS });
const legacy = event({ session_id: "demo-session" });

const text = (node) => {
  if (Array.isArray(node)) return node.map(text).join("");
  if (!node || typeof node !== "object") return node || "";
  return (node.attrs.text ?? "") + text(node.children);
};
const find = (node, match) =>
  Array.isArray(node) ? node.map((child) => find(child, match)).find(Boolean)
    : !node || typeof node !== "object" ? undefined : match(node) ? node : find(node.children, match);

function openPage(entries = [], preference = {}) {
  let table = null;
  const list = {
    data: { entries }, renderEmpty: () => false,
    renderItems: (items, { render, headers }) => {
      table = { headers: headers.map(({ label }) => label), rows: items.map((item) => render(item).children[0]) };
    }
  };
  const page = vm.createContext({
    m: (key) => key, locale: () => "en-US", $: () => ({ replaceChildren() {} }),
    el: (tag, attrs, ...children) => ({ tag, attrs: attrs || {}, children }),
    hoverTooltipProps: (tooltip) => ({ tooltip }), copyButton: (label, read) => ({ tag: "button", attrs: { label, read }, children: [] }),
    eventKeysQuery: {}, makeSortable() {}, closeHoverTooltip() {},
    keyDirectory: { resolve: (entry) => entry }, pagedList: () => list, viewPreference: () => preference
  });
  vm.runInContext(script, page);
  return { page, render: (account) => { page.renderRequestEvents(account); return table; } };
}

// Shows the named columns beside the time, which cannot be hidden.
function showing(...ids) {
  const order = Array.from(openPage().page.requestEventColumnLayout(false, {}), ({ column }) => column.id);
  return { order, hidden: order.filter((id) => !ids.includes(id)) };
}

test("the metering columns are optional for administrators and absent for accounts", () => {
  const { page } = openPage();
  const layout = (account, preference) =>
    Object.fromEntries(Array.from(page.requestEventColumnLayout(account, preference), ({ column, visible }) => [column.id, visible]));
  const { order } = showing();
  for (const preference of [{}, { order: order.filter((id) => !ADMIN_COLUMNS.includes(id)), hidden: [] }])
    for (const id of ADMIN_COLUMNS) assert.equal(layout(false, preference)[id], false);
  for (const id of ADMIN_COLUMNS) {
    assert.equal(layout(false, showing(id))[id], true);
    assert.ok(!(id in layout(true, showing(id))));
  }
});

test("cells show reported quantities and leave missing values blank", () => {
  const { headers, rows: [shown, blank] } = openPage([current, legacy], showing(...ADMIN_COLUMNS)).render(false);
  assert.deepEqual([...headers], ["ui.time", "ui.upstream_measurements", "ui.selection_id"]);
  assert.equal(text(shown[1]), "0.25 creditsdemo:credits+2");
  const { tooltip } = find(shown[1], (node) => node.attrs.tooltip).attrs;
  const [heading, body] = tooltip();
  assert.deepEqual([heading.attrs.class, text(heading)], ["hover-tooltip-heading", "ui.upstream_measurements_hint"]);
  assert.equal(text(body), "demo:credits: 0.25 credits\ndemo:seconds: 0 s\ndemo:<b>demo</b>: -1.5 credits");
  assert.equal(text(shown[2]), SELECTION_ID);
  assert.equal(find(shown[2], (node) => node.tag === "button").attrs.read(), SELECTION_ID);
  assert.deepEqual([text(blank[1]), text(blank[2])], ["—", "—"]);

  assert.deepEqual([...openPage([legacy], showing(...ADMIN_COLUMNS)).render(false).headers], ["ui.time"]);
});

test("only administrators see the mark on a known non-generating request", () => {
  const entries = [current, legacy, event({ generate: true }), event(undefined)];
  const requests = (account) => openPage(entries, showing("request")).render(account).rows.map((row) => text(row[1]));
  assert.deepEqual([...requests(false)], ["HTTPui.non_generating—", "HTTP—", "HTTP—", "HTTP—"]);
  assert.deepEqual([...requests(true)], ["HTTP—", "HTTP—", "HTTP—", "HTTP—"]);
});

test("the administrator CSV appends the metering fields and the account CSV omits them", () => {
  const { page } = openPage();
  const lines = (account, entries) => page.eventCSV(entries, "events", account).trimEnd().split("\r\n");
  const [header, shown, ...blank] = lines(false, [current, legacy, event({ measurements: [] })]);
  assert.ok(header.endsWith('"user_agent","x_forwarded_for","generate","selection_id","measurements"'));
  const json = JSON.stringify(MEASUREMENTS).replaceAll('"', '""');
  assert.ok(shown.endsWith(`"203.0.113.24","false","${SELECTION_ID}","${json}"`));
  for (const line of blank) assert.ok(line.endsWith('"203.0.113.24",,,'));

  const unserializable = { toJSON() { throw new Error("account exports must not serialize measurements"); } };
  const mixed = event({ generate: false, selection_id: SELECTION_ID, measurements: [unserializable] });
  const [accountHeader, ...accountRows] = lines(true, [mixed, legacy]);
  assert.ok(accountHeader.endsWith('"user_agent","x_forwarded_for"'));
  for (const line of accountRows) assert.ok(line.endsWith('"203.0.113.24"'));
});
