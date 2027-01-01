const PLUGIN_BASE = "/v0/management/plugins/cpa-key-billing";
const ACCOUNT_BASE = "/v0/resource/plugins/cpa-key-billing";
const PRODUCT_NAME = "CPA Key Billing";
const DISPLAY_SEPARATOR = "\u2009·\u2009";
const DISPLAY_SLASH = "\u2009/\u2009";
const $ = (id) => document.getElementById(id);
const { message: m, setText, setAttribute: setTextAttribute, UIError } = window.billingI18n;
const locale = () => window.billingI18n.locale();
window.billingI18n.initialize();

const CREDENTIAL_DB = "cpa-key-billing-credentials";
const CREDENTIAL_STORE = "vault";
const CREDENTIAL_KEY = "wrapping-key";
const SESSION_CREDENTIAL_PREFIX = "cpa-key-billing.session.v1.";
const VIEW_PREFERENCE_PREFIX = "cpa-key-billing.view.v1.";

const embedded = window.parent !== window;
document.body.classList.toggle("embedded", embedded);
// The first view of each role is its default.
const ROLE_TABS = {
  admin: ["keys", "analysis", "request-events", "errors", "auth-files", "ai-providers", "settings"],
  account: ["subscription", "analysis", "request-events", "errors", "auth-files", "ai-providers"]
};
const PAGE_ROUTE_KEY = "cpa-key-billing.route.v1." + (embedded ? "embedded" : "standalone");

function roleTab(role, tab) { return ROLE_TABS[role].includes(tab) ? tab : ROLE_TABS[role][0]; }

function parsePageRoute(value) {
  const [role, tab] = value.split("/");
  return Object.hasOwn(ROLE_TABS, role) ? { role, tab: roleTab(role, tab) } : null;
}

function pageRoute() {
  const direct = parsePageRoute(location.hash.slice(1));
  if (direct) return direct;
  try {
    const stored = parsePageRoute(sessionStorage.getItem(PAGE_ROUTE_KEY) || "");
    if (stored) return stored;
  } catch (_) {}
  return { role: "admin", tab: "keys" };
}

function writePageRoute(role, tab) {
  try { sessionStorage.setItem(PAGE_ROUTE_KEY, role + "/" + tab); } catch (_) {}
  const hash = "#" + role + "/" + tab;
  if (location.hash !== hash) history.replaceState(null, "", hash);
}

const initialRoute = pageRoute();

let authKey = "";
let currentRole = "";
let sessionGeneration = 0;
const activeRequests = new Set();
let loginMode = initialRoute.role;
let loginModeRequest = 0;
function emptyAuthQuotaState() { return { authQuotaLoading: new Set(), authQuotaErrors: new Map(), authQuotaBatch: null }; }
function emptyAdminUIState() {
  return {
    ...emptyAuthQuotaState(),
    keySubmissions: new Set(),
    authStatusSubmissions: new Map(),
    aiBalanceLoading: new Set(),
    aiBalanceErrors: new Map(),
    aiBalanceBatch: null
  };
}
let adminUIState = emptyAdminUIState();
let accountUIState = emptyAuthQuotaState();
const authQuotaGeneration = { admin: 0, account: 0 };
const credentialScope = { admin: "", account: "" };
let currentTab = "";

function openCredentialDB() {
  return new Promise((resolve, reject) => {
    if (!window.indexedDB || !window.crypto?.subtle) {
      reject(new UIError(m("ui.secure_key_storage_is_not_supported_in_this_environment")));
      return;
    }
    const request = indexedDB.open(CREDENTIAL_DB, 1);
    request.onupgradeneeded = () => request.result.createObjectStore(CREDENTIAL_STORE);
    request.onsuccess = () => resolve(request.result);
    request.onerror = () => reject(request.error || new UIError(m("ui.browser_credential_storage_failed")));
  });
}

async function credentialTransaction(mode, operation) {
  const db = await openCredentialDB();
  try {
    return await new Promise((resolve, reject) => {
      const transaction = db.transaction(CREDENTIAL_STORE, mode);
      const request = operation(transaction.objectStore(CREDENTIAL_STORE));
      transaction.oncomplete = () => resolve(request?.result);
      transaction.onerror = transaction.onabort = () => reject(transaction.error || new UIError(m("ui.browser_credential_storage_failed")));
    });
  } finally { db.close(); }
}

async function deleteCredential(role) { try { await credentialTransaction("readwrite", (store) => store.delete(role)); } catch (_) {} }

async function wrappingKey() {
  const key = await credentialTransaction("readonly", (store) => store.get(CREDENTIAL_KEY));
  if (key) return key;
  const created = await crypto.subtle.generateKey({ name: "AES-GCM", length: 256 }, false, ["encrypt", "decrypt"]);
  const existing = await credentialTransaction("readwrite", (store) => {
    // Another tab may have created the shared key while generation was pending.
    const request = store.get(CREDENTIAL_KEY);
    request.onsuccess = () => { if (!request.result) store.put(created, CREDENTIAL_KEY); };
    return request;
  });
  return existing || created;
}

async function saveCredential(role, credential, remember) {
  const generation = sessionGeneration;
  const key = await wrappingKey();
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const data = await crypto.subtle.encrypt({ name: "AES-GCM", iv }, key, new TextEncoder().encode(credential));
  const saved = { iv: Array.from(iv), data: Array.from(new Uint8Array(data)) };
  await credentialTransaction("readwrite", (store) => {
    if (generation !== sessionGeneration) return;
    return remember ? store.put(saved, role) : store.delete(role);
  });
  if (generation !== sessionGeneration) return;
  sessionStorage.setItem(SESSION_CREDENTIAL_PREFIX + role, JSON.stringify(saved));
}

async function recalledCredential(role, includeSession = false) {
  try {
    const session = includeSession ? sessionStorage.getItem(SESSION_CREDENTIAL_PREFIX + role) : null;
    const saved = session !== null ? JSON.parse(session) : await credentialTransaction("readonly", (store) => store.get(role));
    if (!saved?.iv || !saved?.data) return "";
    const key = await credentialTransaction("readonly", (store) => store.get(CREDENTIAL_KEY));
    const data = await crypto.subtle.decrypt({ name: "AES-GCM", iv: new Uint8Array(saved.iv) }, key, new Uint8Array(saved.data));
    return new TextDecoder().decode(data).trim();
  } catch (_) { return ""; }
}

// CPAMP v2 keeps CPA's management routes under its own base and publishes that base through Plugin Host Bridge v1.
async function hostBridge() {
  for (let attempt = 0; embedded; attempt++) {
    let host, bridge;
    try {
      host = window.parent.__CPAMP_PLUGIN_HOST__;
      bridge = host?.getBridgeContext(window);
    } catch (_) {}
    // The panel may register this page a moment after it starts running.
    if (bridge || !host || attempt >= 20) return bridge || null;
    await new Promise((resolve) => setTimeout(resolve, 15));
  }
  return null;
}

// The bridge forwards the plugin's own routes by their original path.
async function hostPath(path) {
  if (!/^\/v[08]\/management\//.test(path) || path.startsWith(PLUGIN_BASE + "/")) return path;
  const base = (await hostBridge())?.managementBase;
  return typeof base === "string" && base.endsWith("/v8/management") ? base.slice(0, -"/v8/management".length) + path : path;
}

// CPAMP v2 answers the client API key list with an empty array instead of the keys.
async function hostHidesAPIKeys() { return (await hostBridge())?.mode === "full-web"; }

class AuthError extends UIError {}
class StaleRequestError extends Error {}

async function api(method, path, body, opts) {
  const generation = sessionGeneration;
  const init = { method, cache: "no-store", headers: { ...opts?.headers, Authorization: "Bearer " + (opts?.key ?? authKey) } };
  const timeoutMS = Number(opts?.timeoutMS ?? 30000);
  const controller = new AbortController();
  if (!opts?.command) activeRequests.add(controller);
  const timeout = setTimeout(() => controller.abort(), timeoutMS);
  init.signal = controller.signal;
  if (body !== undefined && body !== null) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(body);
  }
  let resp, text;
  try {
    resp = await fetch(location.origin + (await hostPath(path)), init);
    text = await resp.text();
    if (generation !== sessionGeneration) throw new StaleRequestError();
  } catch (error) {
    if (generation !== sessionGeneration) throw new StaleRequestError();
    if (controller.signal.aborted) throw new UIError(m("ui.request_timed_out"));
    if (error instanceof TypeError) throw new UIError(m("ui.unable_to_connect_to_the_server"));
    throw error;
  } finally {
    clearTimeout(timeout);
    activeRequests.delete(controller);
  }
  let payload = null;
  if (text) { try { payload = JSON.parse(text); } catch (_) { if (resp.ok) throw new UIError(m("ui.invalid_server_response")); } }
  if (!resp.ok) {
    const detail = payload?.error?.message ?? payload?.error;
    const messageText = typeof detail === "string" ? detail.replace(/\s+/g, " ").trim() : "";
    // Proxy error pages and response dumps are not user-facing messages.
    const fallback = messageText && !/<[^>]+>/.test(messageText) ? messageText.slice(0, 200) + (messageText.length > 200 ? "…" : "") : "";
    const message = window.billingI18n.serverMessage(payload?.error, fallback);
    if ((resp.status === 401 || (resp.status === 403 && !opts?.keepSessionOnForbidden)) && !opts?.auxiliaryCredential) {
      throw new AuthError(
        message || (currentRole === "account" ? m("ui.invalid_api_key_or_access_denied") : m("ui.invalid_management_key_or_access_denied"))
      );
    }
    const error = new UIError(
      message ||
        (resp.status >= 500
          ? m("ui.service_unavailable_http_value", { v0: resp.status })
          : m("ui.server_error_http_value", { v0: resp.status }))
    );
    error.status = resp.status;
    error.code = typeof payload?.error === "string" ? payload.error : "";
    throw error;
  }
  return opts?.withETag ? { payload, etag: resp.headers.get("ETag") } : payload;
}

const plugin = (method, path, body, opts) => api(method, PLUGIN_BASE + path, body, opts);
const accountAPI = (path, opts) => api("GET", ACCOUNT_BASE + path, null, opts);

let managementSession = null;

// v8 stays undefined until a read settles it. Hosts always serve v0, so one missing v8 route keeps the session on v0.
function currentManagementSession() {
  if (managementSession?.generation !== sessionGeneration)
    managementSession = { generation: sessionGeneration, v8: undefined, probe: null };
  return managementSession;
}

async function probeManagementV8(session) {
  try {
    const result = await api("GET", "/v8/management/credentials?page=1&page_size=1", null, { keepSessionOnForbidden: true });
    requireArray(result?.files, m("ui.auth_files"));
    session.v8 ??= true;
  } catch (error) {
    if (error.status !== 404) throw error;
    session.v8 = false;
  } finally { session.probe = null; }
  return session.v8;
}

async function managementV8() {
  const session = currentManagementSession();
  return session.v8 ?? (session.probe ??= probeManagementV8(session));
}

// Writes follow the version the reads settled on and are never retried on the other one.
async function managementPath(path, legacyPath) {
  return (await managementV8()) ? "/v8/management/" + path : "/v0/management/" + legacyPath;
}

// Only a missing v8 route falls back to v0. A config node passes the value that stands for "not set".
async function readManagement(path, readLegacy, { unset, ...opts } = {}) {
  const session = currentManagementSession();
  if (session.v8 !== false) {
    try {
      const result = await api("GET", "/v8/management/" + path, null, { ...opts, withETag: true });
      session.v8 ??= true;
      return { v8: true, ...result };
    } catch (error) {
      if (error.status !== 404) throw error;
      // CPA answers not_found for an unset node, but a v0-only panel may word its 404 the same way.
      if (unset !== undefined && error.code === "not_found" && (await managementV8())) return { v8: true, payload: unset, etag: null };
      session.v8 = false;
    }
  }
  return { v8: false, payload: await readLegacy(), etag: null };
}

// v0 reports an empty list as null, while a missing field is an unexpected response.
async function readLegacyList(field) {
  const result = await api("GET", "/v0/management/" + field, null);
  return result?.[field] === null ? [] : requireArray(result?.[field], field);
}

async function settleLoads(tasks) {
  const results = await Promise.allSettled(tasks);
  const failures = results.filter((result) => result.status === "rejected").map((result) => result.reason);
  // Wait for every read; authentication errors win over other failures and cancellation.
  const failure =
    failures.find((error) => error instanceof AuthError) || failures.find((error) => !(error instanceof StaleRequestError)) || failures[0];
  if (failure) throw failure;
}
