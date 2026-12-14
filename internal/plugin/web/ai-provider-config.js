// type names the v8 config node, list the v0 endpoint, and provider the identity CPA gives its credentials.
const AI_PROVIDER_TYPES = [
  { type: "claude", provider: "claude", list: "claude-api-key", brand: "claude" },
  { type: "codex", provider: "codex", list: "codex-api-key", brand: "codex" },
  { type: "gemini", provider: "gemini", list: "gemini-api-key", brand: "gemini" },
  { type: "interactions", provider: "gemini-interactions", list: "interactions-api-key", brand: "gemini" },
  { type: "vertex", provider: "vertex", list: "vertex-api-key", brand: "vertex" },
  { type: "xai", provider: "xai", list: "xai-api-key", brand: "xai" },
  { type: "meta", provider: "meta", list: "meta-api-key", brand: "meta" },
  { type: "openai-compatibility", list: "openai-compatibility", brand: "openai" }
];

// v8 returns headers and prefixes as written, while v0 returns them the way CPA applies them.
function sortedConfiguredHeaders(headers) {
  const applied = new Map(
    Object.entries(headers || {}).map(([name, value]) => [name.trim(), String(value ?? "").trim()]).filter(([name, value]) => name && value)
  );
  return [...applied.keys()].sort().map((name) => name + "\0" + applied.get(name) + "\0").join("");
}

function appliedPrefix(prefix) {
  const trimmed = String(prefix ?? "").trim().replace(/^\/+|\/+$/g, "");
  return trimmed.includes("/") ? "" : trimmed;
}

// Hashing the distinguishing fields, unlike the host's runtime credential, survives disabling the entry.
async function configuredEntryRef(kind, parts, counters) {
  const digest = await sha256Hex(kind + parts.map((part) => "\0" + String(part || "").trim()).join(""));
  const base = kind + ":" + digest.slice(0, 12);
  const collision = counters.get(base) || 0;
  counters.set(base, collision + 1);
  const id = collision ? base + "-" + collision : base;
  return "sha256:" + (await sha256Hex("cpa-key-billing:credential:v1\0" + id));
}

function compatibleProviderIdentity(name) {
  const id = name.toLowerCase() || "openai-compatibility";
  return {
    kind: "selection:openai-compatibility:" + id,
    provider: id === "openai-compatibility" || id.startsWith("openai-compatible-") ? id : "openai-compatible-" + id
  };
}

function withoutAuthIndex({ auth_index: _, ...item }) { return item; }

// A flat v0 entry becomes a group of one key, so its group index is still its list index.
function legacyProviderGroup(type, entry) {
  const label = m("ui.ai_providers");
  const normalize = (item) => {
    const { "auth-index": auth_index, ...fields } = requireObject(item, label);
    return { ...fields, auth_index };
  };
  if (type !== "openai-compatibility") return { keys: [normalize(entry)] };
  const { "api-key-entries": keys, ...group } = normalize(entry);
  return { ...group, keys: requireArray(keys ?? [], label).map(normalize) };
}

async function readLegacyProviderGroups() {
  const lists = await Promise.all(AI_PROVIDER_TYPES.map(({ list }) => readLegacyList(list)));
  return Object.fromEntries(
    AI_PROVIDER_TYPES.map(({ type }, index) => [type, lists[index].map((entry) => legacyProviderGroup(type, entry))])
  );
}

// The groups hold plaintext keys: callers keep them only for the duration of one read or write.
async function readProviderGroups() {
  const { v8, payload: groups, etag } = await readManagement("config/api-keys", readLegacyProviderGroups, { unset: {} });
  const label = m("ui.ai_providers");
  const known = AI_PROVIDER_TYPES.filter(({ type }) => Object.hasOwn(requireObject(groups, label), type));
  // An unrelated object must not read as an empty configuration.
  if (!known.length && Object.keys(groups).length) throw new UIError(m("ui.invalid_response_for_value", { v0: label }));
  for (const { type } of known) {
    for (const group of requireArray(groups[type] ?? [], label)) {
      const { keys } = requireObject(group, label);
      for (const key of requireArray(type === "openai-compatibility" ? (keys ?? []) : keys, label)) requireObject(key, label);
    }
  }
  return { v8, groups, etag };
}

async function readProviderConfiguration() {
  const configuration = await readProviderGroups();
  return { ...configuration, ...(await parseConfiguredProviders(configuration.groups)) };
}

async function syncConfiguredProviders() {
  const { credentials, targets } = await readProviderConfiguration();
  await plugin("POST", "/credentials/sync", { credentials }, { command: true });
  return targets;
}

async function parseConfiguredProviders(groups) {
  const generation = sessionGeneration;
  const counters = new Map();
  const credentials = [];
  const targets = new Map();

  for (const { type, list, provider } of AI_PROVIDER_TYPES) {
    const compatible = type === "openai-compatibility";
    for (const [index, group] of (groups[type] || []).entries()) {
      const name = String(group.name ?? "").trim();
      const identity = compatible ? compatibleProviderIdentity(name) : { kind: provider + ":apikey", provider };
      const keys = group.keys || [];
      // A compatible provider without keys is itself the credential.
      for (const [keyIndex, key] of compatible && !keys.length ? [[null, group]] : keys.entries()) {
        const entry = { ...group, ...Object.fromEntries(Object.entries(key).filter(([, value]) => value != null)) };
        const apiKey = String(entry["api-key"] ?? "").trim();
        const baseURL = String(entry["base-url"] ?? "").trim();
        if (!compatible && !apiKey && !baseURL) continue;
        const parts = keyIndex === null ? [baseURL] : [apiKey, baseURL, (compatible ? key : entry)["proxy-url"]];
        if (!compatible && type !== "vertex") parts.push(appliedPrefix(entry.prefix), sortedConfiguredHeaders(entry.headers));
        const ref = await configuredEntryRef(identity.kind, parts, counters);
        credentials.push({
          config_ref: ref,
          type,
          name,
          provider: identity.provider,
          auth_index: key.auth_index || "",
          base_url: baseURL,
          priority: (compatible ? group : entry).priority ?? 0,
          key_preview: previewCredential(apiKey),
          weight: Math.max(0, entry.weight ?? 1),
          disabled: compatible ? group.disabled === true : (entry["excluded-models"] || []).some((model) => model.trim() === "*")
        });
        targets.set(ref, {
          type,
          list,
          index,
          keyIndex,
          authIndex: key.auth_index || "",
          group: [type, index, ...(compatible ? [] : [keyIndex])].join(":"),
          editor: { weightEditable: keyIndex !== null, sharedPriority: compatible && keys.length > 1 }
        });
      }
    }
  }

  if (generation !== sessionGeneration) throw new StaleRequestError();
  return { credentials, targets };
}

// Entries that differ only in their connection pool are numbered by position, so reordering can swap their refs.
function configuredProviderTarget(provider, targets) {
  const target = targets.get(provider.config_ref);
  if (!target || (provider.auth_index && provider.auth_index !== target.authIndex)) throw new UIError(m("ui.provider_config_changed"));
  return target;
}

async function readConfiguredProviderTargets(providers) {
  const { targets } = await readProviderConfiguration();
  for (const provider of providers) configuredProviderTarget(provider, targets);
  return targets;
}

async function putProviderGroups(type, groups, etag) {
  // If-Match compares strongly: a wildcard, weak tag or list would not protect the write.
  if (!/^"[^"]+"$/.test(etag ?? "")) throw new UIError(m("ui.invalid_server_response"));
  const body = groups.map((group) => ({ ...withoutAuthIndex(group), ...(group.keys ? { keys: group.keys.map(withoutAuthIndex) } : {}) }));
  try { await api("PUT", "/v8/management/config/api-keys/" + type, body, { headers: { "If-Match": etag } }); } catch (error) {
    if (error.status === 409 || error.status === 412) throw new UIError(m("ui.provider_config_changed"));
    throw error;
  }
}

// Each write starts from a fresh read, so queued changes to one provider type build on each other.
async function updateConfiguredProvider(provider, { priority, weight, enabled }) {
  const { v8, groups, etag, targets } = await readProviderConfiguration();
  const { type, list, index, keyIndex } = configuredProviderTarget(provider, targets);
  const compatible = type === "openai-compatibility";
  const group = groups[type][index];
  const key = group.keys?.[keyIndex];
  const fields = {};
  if (priority !== undefined) fields.priority = priority;
  if (weight !== undefined) {
    if (compatible) fields.keys = group.keys.map((item) => (item === key ? { ...item, weight } : item)); else fields.weight = weight;
  }
  if (enabled !== undefined) {
    if (compatible) fields.disabled = !enabled;
    else {
      const models = (key["excluded-models"] ?? group["excluded-models"] ?? []).filter((model) => model.trim() !== "*");
      fields["excluded-models"] = enabled ? models : [...models, "*"];
    }
  }
  if (!Object.keys(fields).length) return;
  if (v8) {
    Object.assign(compatible ? group : key, fields);
    await putProviderGroups(type, groups[type], etag);
    return;
  }
  const { keys, ...value } = fields;
  if (keys) value["api-key-entries"] = keys.map(withoutAuthIndex);
  await api("PATCH", "/v0/management/" + list, { index, value });
}

function writeConfiguredProvider(provider, { note, ...changes }) {
  return queueAdminData("configuration", async () => {
    await updateConfiguredProvider(provider, changes);
    if (note !== undefined) await plugin("POST", "/ai-providers/note", { ref: provider.ref, note }, { command: true });
  });
}

function setConfiguredProviderEnabled(provider, enabled) {
  return queueAdminData("configuration", () => updateConfiguredProvider(provider, { enabled }));
}
