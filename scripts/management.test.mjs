import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const ORIGIN = "https://cpa.example.invalid";
const PLUGIN = "/v0/management/plugins/cpa-key-billing";
const PROVIDERS = "/v8/management/config/api-keys";
const CLIENT_KEYS = "/v8/management/config/access/api-keys";
const CREDENTIALS = "/v8/management/credentials";
const PROBE = CREDENTIALS + "?page=1&page_size=1";
const NOT_SET = { status: 404, body: { error: "not_found" } };
const root = new URL("../internal/plugin/web/", import.meta.url);
// Template order, as the browser receives the files in one strict script.
const script = '"use strict";\n' + [
  "core", "format", "data", "credentials", "table-selection", "auth-files", "ai-provider-config", "ai-balances", "ai-providers"
].map((name) => fs.readFileSync(new URL(name + ".js", root), "utf8")).join("\n");

const plain = (value) => JSON.parse(JSON.stringify(value));
const sha256 = (text) => createHash("sha256").update(text).digest("hex");
const configRef = (kind, parts) =>
  "sha256:" + sha256("cpa-key-billing:credential:v1\0" + kind + ":" + sha256(kind + parts.map((part) => "\0" + part).join("")).slice(0, 12));

function pluginResponse({ method, path }, files) {
  if (!path.startsWith(PLUGIN)) return null;
  if (method === "GET" && path.startsWith(PLUGIN + "/ai-providers?")) return { body: { providers: [] } };
  if (method === "GET" && path.startsWith(PLUGIN + "/auth-files?")) return typeof files === "function" ? files(path) : { body: { files } };
  if (path === PLUGIN + "/models") return { body: { models: ["b", "a", "a"] } };
  return { body: {} };
}

function openPage(respond, { role = "admin", files = [], panel } = {}) {
  const requests = [];
  const element = { addEventListener() {}, replaceChildren() {}, classList: { toggle() {} } };
  const noop = () => {};
  const window = {
    crypto,
    billingI18n: {
      message: (key) => key, UIError: class extends Error {}, serverMessage: (_, fallback) => fallback, locale: () => "en-US",
      initialize: noop, setText: noop, setAttribute: noop
    }
  };
  window.parent = panel ? { __CPAMP_PLUGIN_HOST__: panel } : window;
  const page = vm.createContext({
    window, crypto, TextEncoder, TextDecoder, URL, URLSearchParams, AbortController, setTimeout, clearTimeout,
    document: { body: element, getElementById: () => element },
    location: { origin: ORIGIN, hash: "" },
    sessionStorage: { getItem: () => null },
    sharedTimeRanges: { admin: {}, account: {} },
    selectedRange: () => ({ from: "a", to: "b" }),
    el: () => element, renderDataPending: () => true,
    statusFilter: noop, searchFilter: noop, notify: noop, renderPage: noop, updateRefreshControls: noop,
    requestEventQuery: noop, renderRequestEvents: noop, errorEventQuery: noop, renderErrors: noop, pluginLogQuery: noop, renderPluginLogs: noop,
    fetch: async (url, init) => {
      const request = { method: init.method, path: url.slice(ORIGIN.length), headers: init.headers, body: init.body && JSON.parse(init.body) };
      requests.push(request);
      const { status = 200, body, etag } = pluginResponse(request, files) || respond(request) || { status: 404, body: "404 page not found" };
      return new Response(typeof body === "string" ? body : JSON.stringify(body), { status, headers: etag ? { ETag: etag } : {} });
    }
  });
  const evaluate = (source) => vm.runInContext(source, page);
  evaluate(script);
  evaluate(`currentRole = "${role}"; authKey = "dummy-login-key";`);
  const sent = (method, prefix = "/") => requests.filter((request) => request.method === method && request.path.startsWith(prefix));
  return {
    page, requests, evaluate, sent,
    legacy: () => requests.filter(({ path }) => path.startsWith("/v0/management/") && !path.startsWith(PLUGIN)),
    async sync() {
      await page.syncConfiguredProviders();
      return sent("POST", PLUGIN + "/credentials/sync").at(-1).body.credentials;
    }
  };
}

// The runtime identity follows the key and its effective pool, never its position.
function runtimeIndex(type, group, key = {}) {
  const pool = { ...group["connection-pool"], ...key["connection-pool"] };
  return [type, key["api-key"] || group.name, ...(Object.keys(pool).length ? [JSON.stringify(pool)] : [])].join(":");
}

// Stores raw groups and injects auth_index on reads, as CPA does.
function v8Host(groups) {
  const host = { groups, revision: 1, etag: () => `"${host.revision}"`, writeStatus: 0 };
  host.respond = ({ method, path, headers, body }) => {
    if (method === "GET" && path === PROVIDERS) {
      const inject = (type, group) => group.keys.length
        ? { ...group, keys: group.keys.map((key) => ({ ...key, auth_index: runtimeIndex(type, group, key) })) }
        : { ...group, auth_index: runtimeIndex(type, group) };
      const body = Object.entries(host.groups).map(([type, list]) => [type, list.map((group) => inject(type, group))]);
      return { body: Object.fromEntries(body), etag: host.etag() };
    }
    if (method === "PUT" && path.startsWith(PROVIDERS + "/")) {
      if (host.writeStatus) return { status: host.writeStatus, body: { error: "rejected" } };
      if (headers["If-Match"] !== host.etag()) return { status: 412, body: { error: "revision mismatch" } };
      host.groups = { ...host.groups, [path.slice(PROVIDERS.length + 1)]: body };
      host.revision++;
      return { body: { status: "ok" } };
    }
    return null;
  };
  return host;
}

function v0Host(lists, { notFound, patchStatus = 200 } = {}) {
  return ({ method, path, body }) => {
    if (!path.startsWith("/v0/management/")) return notFound;
    const field = path.slice("/v0/management/".length);
    if (method === "PATCH") return { status: patchStatus, body: { status: "ok" } };
    if (field === "auth-files") return { body: { files: [] } };
    if (field === "api-call") return { body: { status_code: 200, body: JSON.stringify({ url: body.url }) } };
    return { body: { [field]: lists[field] ?? null } };
  };
}

const sharedGroup = () => ({
  name: "Shared", priority: 2, prefix: "team", headers: { B: "2", A: "1" }, "base-url": "https://one.example.invalid",
  "proxy-url": "http://proxy.example.invalid", "excluded-models": ["old-model", "*"], "x-group": { keep: true },
  keys: [
    { "api-key": "dummy-claude-0001", weight: 4, "x-key": "keep" },
    {
      "api-key": "dummy-claude-0002", priority: 0, prefix: null, headers: {}, "excluded-models": [], weight: 0
    }
  ]
});
const otherGroup = () => ({ name: "Other", keys: [{ "api-key": "dummy-claude-0003" }] });
const relayGroup = () => ({
  name: "Relay", priority: 3, "base-url": "https://relay.example.invalid", "x-group": 1,
  keys: [{ "api-key": "dummy-relay-0001", "proxy-url": "http://proxy.example.invalid" }, { "api-key": "dummy-relay-0002", weight: 2 }]
});
const localGroup = () => ({ name: "Local", "base-url": "http://127.0.0.1:1", keys: [] });
const provider = ({ config_ref, auth_index, type, key_preview }) =>
  ({ config_ref, auth_index, type, key_preview, ref: "ref-" + key_preview, name: "", base_url: "" });

test("v8 groups flatten with key overrides and keep the v0 fingerprints", async () => {
  const { sync } = openPage(v8Host({
    claude: [sharedGroup()], "openai-compatibility": [relayGroup(), localGroup()]
  }).respond);
  const credentials = await sync();
  const proxy = "http://proxy.example.invalid";
  assert.deepEqual(credentials.slice(0, 2), [
    {
      config_ref: configRef("claude:apikey", ["dummy-claude-0001", "https://one.example.invalid", proxy, "team", "A\0" + "1\0B\0" + "2\0"]),
      type: "claude", name: "Shared", provider: "claude", auth_index: "claude:dummy-claude-0001", base_url: "https://one.example.invalid",
      priority: 2, key_preview: "dummy-…0001", weight: 4, disabled: true
    },
    {
      config_ref: configRef("claude:apikey", ["dummy-claude-0002", "https://one.example.invalid", proxy, "team", ""]),
      type: "claude", name: "Shared", provider: "claude", auth_index: "claude:dummy-claude-0002", base_url: "https://one.example.invalid",
      priority: 0, key_preview: "dummy-…0002", weight: 0, disabled: false
    }
  ]);
  assert.deepEqual(credentials[4], {
    config_ref: configRef("selection:openai-compatibility:local", ["http://127.0.0.1:1"]),
    type: "openai-compatibility", name: "Local", provider: "openai-compatible-local", auth_index: "openai-compatibility:Local",
    base_url: "http://127.0.0.1:1", priority: 0, key_preview: "", weight: 1, disabled: false
  });

  const { name: _, keys: [first, second], ...shared } = sharedGroup();
  const { keys: relayKeys, ...relay } = relayGroup();
  const legacy = openPage(v0Host({
    "claude-api-key": [
      { ...shared, ...first, "auth-index": "claude:dummy-claude-0001" },
      { ...shared, ...second, prefix: "team", "auth-index": "claude:dummy-claude-0002" }
    ],
    "openai-compatibility": [
      { ...relay, "api-key-entries": relayKeys.map((key) => ({ ...key, "auth-index": "openai-compatibility:" + key["api-key"] })) },
      { name: "Local", "base-url": "http://127.0.0.1:1", "auth-index": "openai-compatibility:Local" }
    ]
  }));
  const unnamed = credentials.map((item) => (item.type === "claude" ? { ...item, name: "" } : item));
  assert.deepEqual(await legacy.sync(), unnamed);
});

test("fingerprints use the applied prefix and headers and the compatible key's own proxy", async () => {
  const { sync } = openPage(v8Host({
    codex: [{
      name: "Codex", prefix: " /team/ ", headers: { " B ": " 2 ", A: "1", C: " ", " ": "dropped" },
      keys: [{ "api-key": "dummy-codex-0001" }, { "api-key": "dummy-codex-0002", prefix: "team/a" }]
    }],
    interactions: [{ name: "Interactions", keys: [{ "api-key": "dummy-interactions-0001" }] }],
    vertex: [{ name: "Vertex", prefix: "ignored", keys: [{ "api-key": "dummy-vertex-0001" }] }],
    "openai-compatibility": [{ name: "Relay", "proxy-url": "http://group.example.invalid", keys: [{ "api-key": "dummy-relay-0001" }] }]
  }).respond);
  const credentials = await sync();
  const headers = ["A", "1", "B", "2", ""].join("\0");
  assert.deepEqual(credentials.map((item) => [item.provider, item.config_ref]), [
    ["codex", configRef("codex:apikey", ["dummy-codex-0001", "", "", "team", headers])],
    ["codex", configRef("codex:apikey", ["dummy-codex-0002", "", "", "", headers])],
    ["gemini-interactions", configRef("gemini-interactions:apikey", ["dummy-interactions-0001", "", "", "", ""])],
    ["vertex", configRef("vertex:apikey", ["dummy-vertex-0001", "", ""])],
    ["openai-compatible-relay", configRef("selection:openai-compatibility:relay", ["dummy-relay-0001", "", ""])]
  ]);
});

const pooled = (group) => {
  const keys = group.keys.map((key, index) => (index ? key : { ...key, "connection-pool": { enabled: false, "max-idle-conns-per-host": 0 } }));
  return { ...group, "connection-pool": { enabled: true, "idle-conn-timeout": " 90s " }, keys };
};

test("connection pools leave fingerprints alone and survive writes untouched", async () => {
  const refs = async (groups) => (await openPage(v8Host(groups).respond).sync()).map((item) => item.config_ref);
  const groups = { claude: [pooled(sharedGroup())], "openai-compatibility": [pooled(relayGroup())] };
  assert.deepEqual(await refs(groups), await refs({ claude: [sharedGroup()], "openai-compatibility": [relayGroup()] }));

  const host = v8Host(groups);
  const { page, sync } = openPage(host.respond);
  const [claude, , relay] = (await sync()).map(provider);
  await page.writeConfiguredProvider(claude, { priority: 8 });
  await page.writeConfiguredProvider(relay, { weight: 6 });
  const [shared, compatible] = [pooled(sharedGroup()), pooled(relayGroup())];
  shared.keys[0].priority = 8;
  compatible.keys[0].weight = 6;
  assert.deepEqual(host.groups, { claude: [shared], "openai-compatibility": [compatible] });
});

test("a write is refused once its fingerprint belongs to another runtime credential", async () => {
  const keys = [{ "api-key": "dummy-claude-0001", "connection-pool": { enabled: true } }, { "api-key": "dummy-claude-0001" }];
  const host = v8Host({ claude: [{ name: "Twins", keys }] });
  const { page, sync, sent } = openPage(host.respond);
  const [first, second] = (await sync()).map(provider);
  assert.notEqual(first.config_ref, second.config_ref);
  host.groups = { claude: [{ name: "Twins", keys: keys.toReversed() }] };
  host.revision++;
  const changed = { message: "ui.provider_config_changed" };
  await assert.rejects(page.writeConfiguredProvider(first, { priority: 1 }), changed);
  await assert.rejects(page.setAIProvidersEnabled([second], false), changed);
  assert.deepEqual(sent("PUT"), []);
  // An entry the page showed as unloaded has no runtime identity to compare.
  await page.writeConfiguredProvider({ ...first, auth_index: "" }, { priority: 1 });
  assert.equal(sent("PUT").length, 1);
});

test("a v8 save finds the entry by fingerprint and preserves the rest of the type", async () => {
  const host = v8Host({ claude: [sharedGroup()], codex: [otherGroup()] });
  const { page, sync, sent, legacy } = openPage(host.respond);
  const [, second] = await sync();
  host.groups.claude.unshift(otherGroup());
  host.revision++;
  await page.writeConfiguredProvider(provider(second), { priority: 7, weight: 5, note: "note" });

  const [put, ...more] = sent("PUT");
  assert.equal(more.length, 0);
  assert.equal(put.path, PROVIDERS + "/claude");
  assert.equal(put.headers["If-Match"], '"2"');
  const expected = sharedGroup();
  Object.assign(expected.keys[1], { priority: 7, weight: 5 });
  assert.deepEqual(put.body, [otherGroup(), expected]);
  assert.deepEqual(sent("POST", PLUGIN + "/ai-providers/note")[0].body, { ref: "ref-dummy-…0002", note: "note" });
  assert.deepEqual(legacy(), []);
});

test("compatible groups share priority and status while each key keeps its weight", async () => {
  const host = v8Host({ "openai-compatibility": [relayGroup()] });
  const { page, sync } = openPage(host.respond);
  const [first] = await sync();
  await page.writeConfiguredProvider(provider(first), { priority: 0, weight: 0 });
  await page.setConfiguredProviderEnabled(provider(first), false);
  const expected = { ...relayGroup(), priority: 0, disabled: true };
  expected.keys[0].weight = 0;
  assert.deepEqual(host.groups["openai-compatibility"], [expected]);
});

test("queued saves build on each other and on the current exclusions", async () => {
  const host = v8Host({ claude: [sharedGroup()] });
  const { page, sync } = openPage(host.respond);
  const [first, second] = (await sync()).map(provider);
  host.groups.claude[0].keys[1]["excluded-models"] = ["new-model"];
  host.revision++;
  await Promise.all([
    page.setConfiguredProviderEnabled(first, true),
    page.setConfiguredProviderEnabled(second, false),
    page.writeConfiguredProvider(first, { priority: 9 })
  ]);
  const [group] = host.groups.claude;
  assert.deepEqual(group["excluded-models"], ["old-model", "*"]);
  assert.deepEqual([group.keys[0]["excluded-models"], group.keys[0].priority], [["old-model"], 9]);
  assert.deepEqual(group.keys[1]["excluded-models"], ["new-model", "*"]);
});

test("a batch writes each key once but a compatible group only once", async () => {
  const host = v8Host({ claude: [sharedGroup()], "openai-compatibility": [relayGroup()] });
  const { page, sync, sent, evaluate } = openPage(host.respond);
  const providers = (await sync()).map(provider);
  const selection = evaluate("activeTableSelection = aiSelection");
  for (const item of providers) selection.selected.add(item.config_ref);
  await page.setAIProvidersEnabled(providers, false, selection);
  assert.deepEqual(sent("PUT").map(({ path }) => path.slice(PROVIDERS.length + 1)), ["claude", "claude", "openai-compatibility"]);
  assert.ok(host.groups.claude[0].keys.every((key) => key["excluded-models"].includes("*")));
  assert.equal(host.groups["openai-compatibility"][0].disabled, true);
  assert.equal(selection.selected.size, 0);
});

test("v8 writes need a strong ETag and are never replayed", async () => {
  for (const [status, message] of [[409, "ui.provider_config_changed"], [412, "ui.provider_config_changed"], [500, "rejected"], [404, "rejected"]]) {
    const host = v8Host({ claude: [sharedGroup()] });
    const { page, sync, sent, legacy } = openPage(host.respond);
    const [first] = await sync();
    host.writeStatus = status;
    await assert.rejects(page.writeConfiguredProvider(provider(first), { priority: 1, note: "note" }), { message });
    assert.equal(sent("PUT").length, 1);
    assert.deepEqual([legacy(), sent("POST", PLUGIN + "/ai-providers/note")], [[], []]);
  }
  const host = v8Host({ claude: [sharedGroup()] });
  const { page, sync, sent } = openPage(host.respond);
  const [first] = await sync();
  await assert.rejects(page.writeConfiguredProvider({ config_ref: "sha256:gone" }, { priority: 1 }), { message: "ui.provider_config_changed" });
  for (const etag of ["", "*", "1", '""', 'W/"1"', '"1", "2"']) {
    host.etag = () => etag;
    await assert.rejects(page.writeConfiguredProvider(provider(first), { priority: 1 }), { message: "ui.invalid_server_response" });
  }
  assert.deepEqual(sent("PUT"), []);
});

test("v0-only panels keep the original reads and indexed patches", async () => {
  const lists = {
    "api-keys": ["dummy-client-key"],
    "claude-api-key": [{ "api-key": "dummy-claude-0001" }, { "api-key": "dummy-claude-0002", "excluded-models": ["old-model"], "auth-index": "b" }],
    "openai-compatibility": [{
      name: "Relay", "base-url": "https://relay.example.invalid", "auth-index": "group",
      "api-key-entries": [{ "api-key": "dummy-relay-0001", "auth-index": "c" }, { "api-key": "dummy-relay-0002", "auth-index": "d" }]
    }]
  };
  const structured = { status: 404, body: { error: { code: "not_found" } } };
  // A panel may word its 404 like an unset v8 node; only then does one small probe decide.
  for (const [notFound, reads] of [[undefined, [CLIENT_KEYS]], [structured, [CLIENT_KEYS]], [NOT_SET, [CLIENT_KEYS, PROBE]]]) {
    const { page, sync, sent } = openPage(v0Host(lists, { notFound }));
    assert.deepEqual(plain(await page.fetchConfiguredAPIKeys()), ["dummy-client-key"]);
    const [, claude, , relay] = (await sync()).map(provider);
    await page.setConfiguredProviderEnabled(claude, false);
    await page.writeConfiguredProvider(claude, { priority: 1, weight: 0 });
    await page.writeConfiguredProvider(relay, { priority: 2, weight: 3 });
    assert.deepEqual(sent("PATCH").map(({ path, body }) => [path, body]), [
      ["/v0/management/claude-api-key", { index: 1, value: { "excluded-models": ["old-model", "*"] } }],
      ["/v0/management/claude-api-key", { index: 1, value: { priority: 1, weight: 0 } }],
      ["/v0/management/openai-compatibility", {
        index: 0, value: { priority: 2, "api-key-entries": [{ "api-key": "dummy-relay-0001" }, { "api-key": "dummy-relay-0002", weight: 3 }] }
      }]
    ]);
    assert.deepEqual(sent("PUT"), []);
    assert.deepEqual(sent("GET", "/v8/").map(({ path }) => path), reads);
  }

  const { page, sync, sent } = openPage(v0Host(lists, { patchStatus: 500 }));
  const [claude] = await sync();
  await assert.rejects(page.setConfiguredProviderEnabled(provider(claude), false));
  assert.deepEqual([sent("PATCH").length, sent("PUT").length], [1, 0]);
});

test("authentication and server failures never fall back to v0", async () => {
  for (const status of [401, 403, 500]) {
    let failing = true;
    const { page, legacy } = openPage(({ path }) => {
      if (failing) return { status, body: { error: "denied" } };
      return path === CLIENT_KEYS ? { body: ["dummy-client-key"] } : null;
    });
    await assert.rejects(page.fetchConfiguredAPIKeys(), { message: "denied" });
    await assert.rejects(page.syncConfiguredProviders(), { message: "denied" });
    failing = false;
    assert.deepEqual(plain(await page.fetchConfiguredAPIKeys()), ["dummy-client-key"]);
    assert.deepEqual(legacy(), []);
  }
});

test("configuration reads do not depend on access to the credential list", async () => {
  const respondWith = (config) => ({ path }) => (path.startsWith(CREDENTIALS) ? { status: 403, body: { error: "denied" } } : config(path));
  const configured = openPage(respondWith((path) => ({ body: path === CLIENT_KEYS ? ["dummy-client-key"] : { claude: [otherGroup()] } })));
  assert.deepEqual(plain(await configured.page.fetchConfiguredAPIKeys()), ["dummy-client-key"]);
  assert.equal((await configured.sync()).length, 1);
  assert.deepEqual(configured.sent("GET", CREDENTIALS), []);

  const undecided = openPage(respondWith(() => NOT_SET));
  await assert.rejects(undecided.page.fetchConfiguredAPIKeys(), { message: "denied" });
  await assert.rejects(undecided.page.syncConfiguredProviders(), { message: "denied" });
  assert.deepEqual([undecided.sent("POST"), undecided.legacy()], [[], []]);
});

test("only unset nodes read as empty; unexpected responses leave synced data alone", async () => {
  const respondWith = (response) => ({ path }) => (path === PROBE ? { body: { files: [] } } : response);
  const unset = openPage(respondWith(NOT_SET));
  assert.deepEqual(plain(await unset.page.fetchConfiguredAPIKeys()), []);
  assert.deepEqual(await unset.sync(), []);
  assert.deepEqual(unset.legacy(), []);
  assert.deepEqual(unset.sent("GET", CREDENTIALS).map(({ path }) => path), [PROBE]);

  // readAdminConfiguration runs both syncs and reports each failure.
  const assertNothingSynced = async ({ page, sent }) => {
    assert.equal((await page.readAdminConfiguration(async () => {})).length, 2);
    assert.deepEqual(sent("POST"), []);
  };
  const unexpected = [
    "", "null", { status: "ok" }, { unknown: [] }, { claude: {} }, { claude: ["dummy"] }, { claude: [{ name: "No keys" }] },
    { claude: [{ keys: {} }] }, { claude: [{ keys: ["dummy"] }] }, { "openai-compatibility": [{ name: "Relay", keys: "dummy" }] },
    [null], ["dummy", 1], [{ "api-key": "dummy" }]
  ];
  for (const body of unexpected) {
    const opened = openPage(respondWith({ body }));
    await assertNothingSynced(opened);
    assert.deepEqual(opened.legacy(), []);
  }

  await assertNothingSynced(openPage(() => null));
  await assertNothingSynced(openPage(({ path }) => (path.startsWith("/v0/") ? { body: {} } : null)));
  await assertNothingSynced(openPage(v0Host({ "api-keys": [1], "claude-api-key": ["dummy"] })));
  await assertNothingSynced(openPage(v0Host({ "api-keys": {}, "openai-compatibility": [{ name: "Relay", "api-key-entries": ["dummy"] }] })));
});

test("credential and proxied-call routes follow the detected version", async () => {
  const exercise = async (respond) => {
    const opened = openPage(respond);
    const { page } = opened;
    page.openCredentialEditor = (title, file, save) => { opened.save = save; };
    const file = { name: "dummy.json", auth_index: "dummy", disabled: false };
    await page.readCPACredentials();
    await page.patchAuthFileStatus(file, false);
    page.editAuthFile(file);
    await opened.save({ priority: 1 });
    const balance = await page.upstreamBalanceJSON(file, "https://api.example.invalid/balance");
    assert.deepEqual(plain(balance), { url: "https://api.example.invalid/balance" });
    return [...opened.sent("PATCH"), ...opened.sent("POST")].map(({ path, body }) => [path, body]);
  };
  const status = { name: "dummy.json", auth_index: "dummy", disabled: true };
  const fields = { name: "dummy.json", priority: 1 };
  const call = {
    auth_index: "dummy", method: "GET", url: "https://api.example.invalid/balance",
    header: { Authorization: "Bearer $TOKEN$", Accept: "application/json" }
  };
  const v8 = ({ path, body }) =>
    path.endsWith("/api-call") ? { body: { status_code: 200, body: JSON.stringify({ url: body.url }) } } : { body: { files: [] } };
  assert.deepEqual(await exercise(v8), [
    ["/v8/management/credentials/status", status], ["/v8/management/credentials/fields", fields], ["/v8/management/requests/api-call", call]
  ]);
  assert.deepEqual(await exercise(v0Host({})), [
    ["/v0/management/auth-files/status", status], ["/v0/management/auth-files/fields", fields], ["/v0/management/api-call", call]
  ]);
});

test("failed credential writes and proxied calls are sent once", async () => {
  const file = { name: "dummy.json", auth_index: "dummy", disabled: false };
  for (const status of [0, 401, 403, 404, 500]) {
    const { page, sent, legacy } = openPage(({ method }) => {
      if (method === "GET") return { body: { files: [] } };
      if (!status) throw new Error("connection lost");
      return { status, body: { error: "rejected" } };
    });
    let save;
    page.openCredentialEditor = (title, item, submit) => { save = submit; };
    page.editAuthFile(file);
    await assert.rejects(page.patchAuthFileStatus(file, false));
    await assert.rejects(save({ priority: 1 }));
    await assert.rejects(page.upstreamBalanceJSON(file, "https://api.example.invalid/balance"));
    assert.deepEqual([...sent("PATCH"), ...sent("POST")].map(({ path }) => path), [
      CREDENTIALS + "/status", CREDENTIALS + "/fields", "/v8/management/requests/api-call"
    ]);
    assert.deepEqual(legacy(), []);
  }

  // Without a settled version a write asks first, and a refused probe stops it.
  for (const status of [401, 403, 500]) {
    const { page, requests } = openPage(() => ({ status, body: { error: "denied" } }));
    await assert.rejects(page.upstreamBalanceJSON(file, "https://api.example.invalid/balance"), { message: "denied" });
    assert.deepEqual(requests.map(({ path }) => path), [PROBE]);
  }
});

test("exact Claude organization types stand in for a missing plan on the administrator's page", async () => {
  const until = "2030-01-02T03:04:05Z";
  const cases = [
    ["claude", "claude_pro", null, "Pro"], ["claude", "claude_max", {}, "Max"], ["claude", "claude_team", null, "Team"],
    ["claude", "claude_enterprise", null, "Enterprise"], ["claude", "claude_max", { plan: "Pro" }, "Pro"],
    ["claude", "claude_max_20x", null, null], ["claude", "Claude_Pro", null, null], ["claude", undefined, null, null],
    ["codex", "claude_pro", null, null]
  ];
  const files = cases.map(([category, , quota], index) => ({ auth_index: "file-" + index, category, quota }));
  const credentials = cases.map(([, organization_type], index) => ({
    auth_index: "file-" + index, organization_type, rate_limit_tier: "default_claude_max_20x",
    id_token: { chatgpt_subscription_active_until: until }
  }));
  const admin = openPage(({ path }) => (path === CREDENTIALS ? { body: { files: credentials } } : null), { files });
  const shown = await admin.page.readAuthFiles(false);
  assert.deepEqual(plain(shown.map((file) => admin.page.authFilePlan(file))), cases.map(([, , , plan]) => plan));
  assert.deepEqual(plain(shown.map((file) => file.quota)), files.map((file) => file.quota));
  assert.ok(shown.every((file) => file.subscription_until === Date.parse(until)));
  assert.ok(admin.requests.every(({ method }) => method === "GET"));

  const account = openPage(() => ({ body: { files } }), { role: "account" });
  const visible = await account.page.readAuthFiles(true);
  assert.ok(plain(visible).every((file) => !("organization_type" in file) && !("subscription_until" in file)));
  assert.deepEqual(plain(visible.map((file) => account.page.authFilePlan(file))), cases.map(([, , quota]) => quota?.plan ?? null));
});

const AUTH_FILES = PLUGIN + "/auth-files?from=a&to=b";
const LEGACY_CREDENTIALS = "/v0/management/auth-files";
const weightsOf = (files) => plain(files.map((file) => file.weight ?? null));

// Answers the credential list on v8, or only on v0 as an older panel does.
const credentialHost = (v8, response) => ({ path }) => (path === (v8 ? CREDENTIALS : LEGACY_CREDENTIALS) ? response : null);

test("administrators take weights from CPA's credential list in one read", async () => {
  const cases = [
    ["zero", { weight: 0 }, 0], ["set", { weight: 5 }, 5], ["default", {}, 1], ["negative", { weight: -2 }, null],
    ["text", { weight: "5" }, null], ["fraction", { weight: 1.5 }, null], ["unsafe", { weight: 2 ** 53 }, null],
    ["null", { weight: null }, null], ["runtime", { weight: 5, runtime_only: true }, null],
    ["readonly", { weight: 5 }, null, false], ["missing", null, null], ["repeated", { weight: 5 }, null]
  ];
  const files = cases.map(([index, , , editable = true]) => ({ auth_index: index, name: index + ".json", ...(editable && { weight_editable: true }) }));
  const secret = { access_token: "dummy-secret", path: "/dummy-secret", status_message: "dummy-secret", name: "dummy-secret", extra: "dummy-secret" };
  const credentials = cases.flatMap(([auth_index, fields]) => (fields ? [{ ...secret, auth_index, ...fields }] : []));
  credentials.push({ ...secret, auth_index: "repeated", weight: 6 }, { ...secret, auth_index: "" }, { ...secret, weight: 7 }, null);
  for (const v8 of [true, false]) {
    const { page, requests } = openPage(credentialHost(v8, { body: { files: credentials } }), { files });
    const shown = await page.readAuthFiles(false);
    assert.deepEqual(weightsOf(shown), cases.map(([, , weight]) => weight));
    assert.deepEqual(plain(shown.map((file) => file.name)), files.map((file) => file.name));
    assert.ok(!JSON.stringify(shown).includes("dummy-secret"));
    assert.deepEqual(requests.map(({ path }) => path), [
      AUTH_FILES + "&include_weight=false", CREDENTIALS, ...(v8 ? [] : [LEGACY_CREDENTIALS])
    ]);
    const editable = [];
    page.openCredentialEditor = (title, file, save, options) => { editable.push(options.weightEditable); };
    for (const file of shown) page.editAuthFile(file);
    assert.deepEqual(editable, cases.map(([, , weight]) => weight !== null));
  }
});

test("only an auth_index unique on both sides takes CPA's fields", async () => {
  const until = "2030-01-02T03:04:05Z";
  const credential = (auth_index, fields) => ({
    auth_index, weight: 5, organization_type: "claude_max", requires_sign_in: true, quota_blocked: true,
    id_token: { chatgpt_subscription_active_until: until }, ...fields
  });
  const indexes = ["one", "twice", "twice", "repeated", "", undefined];
  const files = indexes.map((auth_index, index) => ({ auth_index, name: "file-" + index, category: "claude", weight_editable: true }));
  const credentials = ["one", "twice", "repeated", "repeated", "repeated", "", undefined].map((index) => credential(index));
  const { page } = openPage(credentialHost(true, { body: { files: credentials } }), { files });
  const shown = await page.readAuthFiles(false);
  assert.deepEqual(plain(shown.map((file) => [
    file.name, file.weight ?? null, page.authFilePlan(file), file.subscription_until ?? null, page.authFileStates(file).length
  ])), files.map(({ name }, index) => (index ? [name, null, null, null, 0] : [name, 5, "Max", Date.parse(until), 2])));

  const nested = { secret: "dummy-secret" };
  const invalid = [
    { organization_type: nested, id_token: { chatgpt_subscription_active_until: nested }, requires_sign_in: nested, quota_blocked: "true" },
    { organization_type: " ", id_token: { chatgpt_subscription_active_until: 1893553445000 }, requires_sign_in: 1, quota_blocked: null },
    { organization_type: ["claude_max"], id_token: { chatgpt_subscription_active_until: [until] }, requires_sign_in: "true", quota_blocked: 1 }
  ];
  const malformed = openPage(credentialHost(true, { body: { files: invalid.map((fields, index) => credential("file-" + index, fields)) } }), {
    files: invalid.map((_, index) => ({ auth_index: "file-" + index, category: "claude", weight_editable: true }))
  });
  for (const file of await malformed.page.readAuthFiles(false)) {
    assert.deepEqual([file.organization_type, file.subscription_until, file.requires_sign_in, file.quota_blocked], [undefined, NaN, false, false]);
    assert.equal(file.weight, 5);
  }
});

test("weights from a plugin without the editable marker win over CPA's", async () => {
  const cases = [["zero", 0, 0], ["set", 4, 4], ["unread", undefined, null], ["negative", -1, null], ["text", "4", null]];
  const files = cases.map(([auth_index, weight]) => ({ auth_index, name: auth_index, weight }));
  const credentials = cases.map(([auth_index]) => ({ auth_index, weight: 9, requires_sign_in: true }));
  const { page, sent } = openPage(credentialHost(true, { body: { files: credentials } }), { files });
  const shown = await page.readAuthFiles(false);
  assert.deepEqual(weightsOf(shown), cases.map(([, , weight]) => weight));
  assert.ok(shown.every((file) => file.requires_sign_in));

  const alone = openPage(credentialHost(true, { status: 500, body: { error: "denied" } }), { files: files.slice(0, 3) });
  assert.deepEqual(weightsOf(await alone.page.readAuthFiles(false)), [0, 4, null]);
  for (const opened of [sent, alone.sent])
    assert.deepEqual(opened("GET", PLUGIN).map(({ path }) => path), [AUTH_FILES + "&include_weight=false"]);
});

test("without CPA's credential list the plugin reads the weights once", async () => {
  const light = [{ auth_index: "one", name: "one.json", weight_editable: true }, { auth_index: "two", name: "two.json" }];
  const full = [{ auth_index: "one", name: "one.json", weight: 4 }, { auth_index: "two", name: "two.json" }];
  const open = (credentials, { listed = light, fallback = { body: { files: full } }, v8 = true } = {}) =>
    openPage(credentialHost(v8, credentials), {
      files: (path) => (path.includes("include_weight=false") ? { body: { files: listed } } : fallback)
    });
  const denied = { body: { error: "denied" } };
  const reads = ({ sent }) => sent("GET", PLUGIN).map(({ path }) => path);
  const both = [AUTH_FILES + "&include_weight=false", AUTH_FILES];

  for (const v8 of [true, false]) {
    for (const credentials of [{ ...denied, status: 500 }, { ...denied, status: 403 }, { body: {} }, { body: { files: null } }]) {
      const opened = open(credentials, { v8 });
      assert.deepEqual(weightsOf(await opened.page.readAuthFiles(false)), [4, null]);
      assert.deepEqual(reads(opened), both);
    }
  }

  const unread = open({ ...denied, status: 500 }, { fallback: { ...denied, status: 502 } });
  const shown = await unread.page.readAuthFiles(false);
  assert.deepEqual([plain(shown.map((file) => file.name)), weightsOf(shown)], [["one.json", "two.json"], [null, null]]);
  assert.equal(unread.evaluate("authFilesQueries.admin.error"), "");
  assert.deepEqual(reads(unread), both);

  const fixed = open({ ...denied, status: 500 }, { listed: [light[1]] });
  assert.deepEqual(weightsOf(await fixed.page.readAuthFiles(false)), [null]);
  assert.deepEqual(reads(fixed), both.slice(0, 1));

  const expired = open({ ...denied, status: 401 });
  await assert.rejects(expired.page.readAuthFiles(false), { message: "denied" });
  assert.deepEqual(reads(expired), both.slice(0, 1));
});

test("a session change during the credential list starts no further read", async () => {
  const opened = openPage(({ path }) => {
    if (path === CREDENTIALS) opened.evaluate("sessionGeneration++");
    return { status: 500, body: { error: "denied" } };
  }, { files: [{ auth_index: "one", name: "one.json", weight_editable: true }] });
  await assert.rejects(opened.page.readAuthFiles(false));
  assert.deepEqual(opened.requests.map(({ path }) => path), [AUTH_FILES + "&include_weight=false", CREDENTIALS]);
});

test("sign-in and quota states replace the generic unavailable tag and are searchable", async () => {
  const signIn = ["tag bad", "ui.auth_requires_sign_in"], blocked = ["tag warn", "ui.auth_quota_blocked"], unavailable = ["tag bad", "ui.unavailable"];
  const cases = [
    ["sign-in", true, { requires_sign_in: true, quota_blocked: false }, [signIn]], ["blocked", true, { quota_blocked: true }, [blocked]],
    ["both", false, { requires_sign_in: true, quota_blocked: true }, [signIn, blocked]], ["generic", true, {}, [unavailable]],
    ["ready", false, {}, []], ["loose", true, { requires_sign_in: "true", quota_blocked: 1 }, [unavailable]]
  ];
  const files = cases.map(([auth_index, unavailable]) => ({ auth_index, name: auth_index, category: "codex", unavailable, weight_editable: true }));
  const credentials = cases.map(([auth_index, , flags]) => ({ auth_index, status_message: "dummy host error", ...flags }));
  const { page, requests } = openPage(credentialHost(true, { body: { files: credentials } }), { files });
  page.el = (tag, props, ...children) => ({ ...props, children });
  page.metricTag = () => null;
  const shown = await page.readAuthFiles(false);
  const tags = shown.map((file) => page.authFileMeta(file).children.flat().filter(Boolean).map((tag) => [tag.class, tag.text]));
  assert.deepEqual(plain(tags), cases.map(([, , , expected]) => expected));
  assert.ok(!JSON.stringify(shown).includes("dummy host error"));

  page.matchesStatus = () => true;
  const search = (term) => {
    page.filterValue = (_, filter) => (filter?.id === "auth-category" ? "" : term);
    return plain(page.filteredAuthFiles(false).map((file) => file.name));
  };
  assert.deepEqual(search("AUTH_requires_sign_in"), ["sign-in", "both"]);
  assert.deepEqual(search("auth_quota_blocked"), ["blocked", "both"]);
  assert.deepEqual(search("ui.unavailable"), ["generic", "loose"]);
  assert.ok(requests.every(({ method }) => method === "GET"));
});

test("the account view never reads management routes", async () => {
  const files = [{ auth_index: "one", name: "one.json", weight: 0 }, { auth_index: "two", name: "two.json" }];
  const respond = ({ path }) => ({ body: path.includes("/auth-files") ? { files } : { providers: [] } });
  const { page, requests } = openPage(respond, { role: "account" });
  await page.readAIProviders(true);
  assert.deepEqual(weightsOf(await page.readAuthFiles(true)), [0, null]);
  assert.ok(requests.length === 2 && requests.every(({ path }) => path.startsWith("/v0/resource/plugins/cpa-key-billing/")));
  assert.equal(requests[1].path, "/v0/resource/plugins/cpa-key-billing/auth-files?from=a&to=b");
});

// CPAMP v2 forwards management calls only under its own base and lists no client API keys.
function cpampPanel(mode, base, pendingReads = 0) {
  return { getBridgeContext: () => pendingReads-- > 0 ? null : { version: 1, mode, managementBase: base + "/v8/management" } };
}

async function readConfiguration(page) {
  page.evaluate("globalThis.loaded = []");
  const errors = await page.evaluate("readAdminConfiguration(async (name, read) => { loaded.push([name, await read()]); })");
  return { errors: plain(errors), loaded: Object.fromEntries(plain(page.evaluate("loaded"))) };
}

test("CPAMP v2 reads configuration under its own base and never syncs the hidden API keys", async () => {
  const base = "/panel/api/v2/cpamp";
  const host = v8Host({ claude: [otherGroup()] });
  const page = openPage((request) => {
    if (!request.path.startsWith(base)) return null;
    const path = request.path.slice(base.length);
    return path === CLIENT_KEYS ? { body: [] } : host.respond({ ...request, path });
  }, { panel: cpampPanel("full-web", base, 2) });

  const { errors, loaded } = await readConfiguration(page);
  assert.deepEqual(errors, []);
  assert.deepEqual(loaded.models, ["a", "b"]);
  assert.equal(page.sent("POST", PLUGIN + "/keys/sync").length, 0);
  assert.equal(page.sent("POST", PLUGIN + "/credentials/sync").at(-1).body.credentials.length, 1);
  assert.deepEqual(page.requests.filter(({ path }) => !path.startsWith(PLUGIN) && !path.startsWith(base)), []);
  await assert.rejects(page.evaluate("fetchConfiguredAPIKeys()"), /ui.this_panel_does_not_share_api_keys/);
});

test("a panel connected to CPA under a path prefix still syncs API keys", async () => {
  const page = openPage(({ method, path }) => {
    if (path === "/v1/models") return { body: { data: [{ id: "a" }] } };
    if (method !== "GET" || !path.startsWith("/api/")) return null;
    return { body: path === "/api" + CLIENT_KEYS ? ["dummy-client-key"] : {} };
  }, { panel: cpampPanel("panel-lite", "/api") });
  const { errors, loaded } = await readConfiguration(page);
  assert.deepEqual(errors, []);
  assert.deepEqual(loaded.models, ["a"]);
  assert.deepEqual(page.sent("POST", PLUGIN + "/keys/sync")[0].body, { keys: ["dummy-client-key"], allow_empty: true });
});
