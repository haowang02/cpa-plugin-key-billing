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
const event = (execution, extra = {}) => ({
  at: "2026-01-02T03:04:05Z", accounting_quality: "complete", latency_ms: 1000, cost: COST,
  transport: "http", stream: false, x_forwarded_for: "203.0.113.24", execution, ...extra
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
  const el = (tag, attrs, ...children) => ({ tag, attrs: attrs || {}, children });
  const modalityIcon = (modality) =>
    el("span", { class: "modality-icon muted", role: "img", "aria-label": "ui." + modality, "data-tip": "ui." + modality }, "[" + modality + "]");
  const modalityParts = (parts) =>
    el(
      "span",
      { class: "modality-pair" },
      parts.filter(([, value]) => value != null).map(([modality, value]) => el("span", { class: "modality-part" }, modalityIcon(modality), value))
    );
  const page = vm.createContext({
    m: (key) => key, locale: () => "en-US", $: () => ({ replaceChildren() {} }), el,
    DISPLAY_SEPARATOR: " · ", DISPLAY_SLASH: " / ",
    currentRole: "admin",
    displaySettings: { admin: { currency: "auto" }, account: { currency: "auto" } },
    resources: { admin: { currency: { value: null } }, account: { currency: { value: null } } },
    modalityIcon, modalityParts,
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

const MIXED_COST = {
  currency: "USD",
  uncached_input_tokens: 100, cache_read_tokens: 40, cache_write_tokens: 0, billed_output_tokens: 200,
  image_input_tokens: 30, image_cache_read_tokens: 10, image_output_tokens: 50,
  audio_input_tokens: 20, audio_cache_read_tokens: 10, audio_output_tokens: 80,
  applied_input_per_1m: 4, applied_cache_read_per_1m: 1, applied_cache_write_per_1m: 5, applied_output_per_1m: 10,
  applied_image_input_per_1m: 8, applied_image_cache_read_per_1m: 2, applied_image_output_per_1m: 30,
  applied_audio_input_per_1m: 40, applied_audio_cache_read_per_1m: 10, applied_audio_output_per_1m: 80,
  image_input: 0.00024, image_cache_read: 0.00002, image_output: 0.0015,
  audio_input: 0.0008, audio_cache_read: 0.0001, audio_output: 0.0064,
  uncached_input: 0.00124, cache_read: 0.00014, cache_write: 0, output: 0.0086, total: 0.00998
};

const LEGACY_COST = {
  currency: "USD",
  uncached_input_tokens: 80, cache_read_tokens: 20, cache_write_tokens: 0, billed_output_tokens: 40,
  applied_input_per_1m: 5, applied_cache_read_per_1m: 1, applied_cache_write_per_1m: 5, applied_output_per_1m: 10,
  uncached_input: 0.0004, cache_read: 0.00002, cache_write: 0, output: 0.0004, total: 0.00082
};

const IMAGE_ONLY_COST = {
  currency: "USD",
  uncached_input_tokens: 80, cache_read_tokens: 40, cache_write_tokens: 0, billed_output_tokens: 50,
  image_input_tokens: 50, image_cache_read_tokens: 30, image_output_tokens: 50,
  applied_input_per_1m: 5, applied_cache_read_per_1m: 1, applied_cache_write_per_1m: 5, applied_output_per_1m: 30,
  applied_image_input_per_1m: 8, applied_image_cache_read_per_1m: 2, applied_image_output_per_1m: 30,
  image_input: 0.0004, image_cache_read: 0.00006, image_output: 0.0015,
  uncached_input: 0.00055, cache_read: 0.00007, cache_write: 0, output: 0.0015, total: 0.00212
};

const FREE_TEXT_ZERO_AUDIO_COST = {
  currency: "USD",
  uncached_input_tokens: 50, cache_read_tokens: 0, cache_write_tokens: 0, billed_output_tokens: 40,
  image_input_tokens: 10, image_cache_read_tokens: 0, image_output_tokens: 0,
  audio_input_tokens: 20, audio_cache_read_tokens: 0, audio_output_tokens: 0,
  applied_input_per_1m: 0, applied_cache_read_per_1m: 0, applied_cache_write_per_1m: 0, applied_output_per_1m: 10,
  applied_image_input_per_1m: 10, applied_image_cache_read_per_1m: 0, applied_image_output_per_1m: 30,
  applied_audio_input_per_1m: 0, applied_audio_cache_read_per_1m: 0, applied_audio_output_per_1m: 80,
  image_input: 0.0001, image_cache_read: 0, image_output: 0,
  audio_input: 0, audio_cache_read: 0, audio_output: 0,
  uncached_input: 0.0001, cache_read: 0, cache_write: 0, output: 0.0004, total: 0.0005
};

function tooltipRows(costCell) {
  const tooltip = find(costCell, (node) => node.attrs.tooltip).attrs.tooltip();
  const grid = find(tooltip, (node) => node.attrs.class === "cost-tooltip-grid");
  const cells = grid.children.flat().slice(3).map(text);
  const rows = [];
  for (let index = 0; index < cells.length; index += 3) rows.push(cells.slice(index, index + 3));
  return rows;
}

function csvFields(line) {
  const fields = [];
  let field = "", quoted = false;
  for (let index = 0; index < line.length; index++) {
    const ch = line[index];
    if (quoted) {
      if (ch === '"' && line[index + 1] === '"') { field += '"'; index++; }
      else if (ch === '"') quoted = false;
      else field += ch;
    } else if (ch === '"') quoted = true;
    else if (ch === ",") { fields.push(field); field = ""; }
    else field += ch;
  }
  fields.push(field);
  return fields;
}

test("token columns and cost tooltip separate mixed text, image, and audio without double subtraction", () => {
  const entries = [
    event({}, { cost: MIXED_COST }),
    event({}, { cost: IMAGE_ONLY_COST }),
    event({}, { cost: FREE_TEXT_ZERO_AUDIO_COST }),
    event({}, { cost: LEGACY_COST })
  ];
  const { rows: [mixedRow, imageRow, zeroAudioRow, legacyRow] } = openPage(
    entries,
    showing("input", "cache_read", "output", "cost")
  ).render(false);

  const cellTexts = (row) => Array.from(row.slice(1), text);
  assert.deepEqual(cellTexts(mixedRow), ["[text]70[image]40[audio]30", "[text]20[image]10[audio]1028.57%", "[text]70[image]50[audio]80", "$0.00998"]);
  assert.deepEqual(tooltipRows(mixedRow[4]), [
    ["[text] ui.uncached_input", "50 × $4 / 1M", "$0.0002"],
    ["[image] ui.uncached_input", "30 × $8 / 1M", "$0.00024"],
    ["[audio] ui.uncached_input", "20 × $40 / 1M", "$0.0008"],
    ["[text] ui.cache_read", "20 × $1 / 1M", "$0.00002"],
    ["[image] ui.cache_read", "10 × $2 / 1M", "$0.00002"],
    ["[audio] ui.cache_read", "10 × $10 / 1M", "$0.0001"],
    ["[text] ui.output", "70 × $10 / 1M", "$0.0007"],
    ["[image] ui.output", "50 × $30 / 1M", "$0.0015"],
    ["[audio] ui.output", "80 × $80 / 1M", "$0.0064"]
  ]);

  assert.deepEqual(cellTexts(imageRow), ["[text]40[image]80", "[text]10[image]3033.33%", "[image]50", "$0.00212"]);
  assert.deepEqual(tooltipRows(imageRow[4]), [
    ["[text] ui.uncached_input", "30 × $5 / 1M", "$0.00015"],
    ["[image] ui.uncached_input", "50 × $8 / 1M", "$0.0004"],
    ["[text] ui.cache_read", "10 × $1 / 1M", "$0.00001"],
    ["[image] ui.cache_read", "30 × $2 / 1M", "$0.00006"],
    ["[image] ui.output", "50 × $30 / 1M", "$0.0015"]
  ]);

  assert.deepEqual(cellTexts(zeroAudioRow), ["[text]20[image]10[audio]20", "00.00%", "[text]40", "$0.0005"]);
  assert.deepEqual(tooltipRows(zeroAudioRow[4]), [
    ["[text] ui.uncached_input", "20 × $0 / 1M", "$0"],
    ["[image] ui.uncached_input", "10 × $10 / 1M", "$0.0001"],
    ["[audio] ui.uncached_input", "20 × $0 / 1M", "$0"],
    ["ui.cache_read", "0 × $0 / 1M", "$0"],
    ["[text] ui.output", "40 × $10 / 1M", "$0.0004"]
  ]);

  assert.deepEqual(cellTexts(legacyRow), ["100", "2020.00%", "40", "$0.00082"]);
  for (const cell of legacyRow.slice(1, 4)) assert.equal(find(cell, (node) => node.attrs.class === "modality-pair"), undefined);
  assert.deepEqual(tooltipRows(legacyRow[4]), [
    ["ui.uncached_input", "80 × $5 / 1M", "$0.0004"],
    ["ui.cache_read", "20 × $1 / 1M", "$0.00002"],
    ["ui.output", "40 × $10 / 1M", "$0.0004"]
  ]);
});

test("priceRateValue formats optional audio and image rates while leaving text-only rows plain", () => {
  const { page } = openPage();
  const plain = { currency: "USD", input_per_1m: 5, output_per_1m: 30 };
  assert.equal(page.priceRateValue(plain, "input_per_1m"), "$5");

  const audioOnly = {
    currency: "USD", input_per_1m: 2.5, cache_read_per_1m: 1.25, output_per_1m: 10,
    audio_input_per_1m: 0, audio_cache_read_per_1m: null, audio_output_per_1m: 80
  };
  assert.equal(text(page.priceRateValue(audioOnly, "input_per_1m")), "[text]$2.5[audio]$0");
  assert.equal(text(page.priceRateValue(audioOnly, "cache_read_per_1m")), "[text]$1.25");
  assert.equal(text(page.priceRateValue(audioOnly, "output_per_1m")), "[text]$10[audio]$80");
  assert.equal(text(page.priceRateValue(audioOnly, "cache_write_per_1m")), "—");
  assert.equal(find(page.priceRateValue(audioOnly, "cache_write_per_1m"), (node) => node.attrs.class === "modality-pair"), undefined);

  const mixed = { currency: "USD", input_per_1m: 5, image_input_per_1m: 8, audio_input_per_1m: 40 };
  assert.equal(text(page.priceRateValue(mixed, "input_per_1m")), "[text]$5[image]$8[audio]$40");
});

test("both administrator and account CSV exports include audio token columns after image token columns", () => {
  const { page } = openPage();
  const entries = [
    event({}, { cost: MIXED_COST }),
    event({}, { cost: { ...LEGACY_COST, audio_input_tokens: 0, audio_cache_read_tokens: 0, audio_output_tokens: 0 } }),
    event({}, { cost: LEGACY_COST }),
    event({}, { accounting_quality: "", cost: MIXED_COST })
  ];
  for (const account of [false, true]) {
    const [headerLine, mixedLine, zeroLine, legacyLine, unmeasuredLine] = page
      .eventCSV(entries, "events", account)
      .replace(/^\ufeff/, "")
      .trimEnd()
      .split("\r\n");
    const headers = csvFields(headerLine);
    const start = headers.indexOf("image_input_tokens");
    assert.ok(start > 0);
    assert.deepEqual(headers.slice(start, start + 7), [
      "image_input_tokens", "image_cache_read_tokens", "image_output_tokens",
      "audio_input_tokens", "audio_cache_read_tokens", "audio_output_tokens",
      "multiplier"
    ]);
    const modalitySlice = (line) => csvFields(line).slice(start, start + 6);
    assert.deepEqual(modalitySlice(mixedLine), ["30", "10", "50", "20", "10", "80"]);
    assert.deepEqual(modalitySlice(zeroLine), ["", "", "", "0", "0", "0"]);
    assert.deepEqual(modalitySlice(legacyLine), ["", "", "", "", "", ""]);
    assert.deepEqual(modalitySlice(unmeasuredLine), ["", "", "", "", "", ""]);
  }
});
