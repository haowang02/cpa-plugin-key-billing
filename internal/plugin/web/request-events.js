const REQUEST_EVENT_COLUMN_LAYOUT = "request-event-columns";

const REQUEST_EVENT_FILTERS = {
  model: modelFilter("event-model", "events"),
  credential: credentialFilter("event-credential", "events"),
  failed: {
    id: "event-result",
    label: m("ui.result"),
    icon: "circle-check",
    options: (account) => {
      const counts = pagedList("events", account).data?.status_counts || {};
      return [
        { value: "false", label: m("ui.succeeded"), detail: int(counts.normal) },
        { value: "true", label: m("ui.failed"), detail: int(counts.failed) }
      ];
    }
  }
};

// Time anchors each row, so it cannot be hidden.
const REQUEST_EVENT_COLUMNS = [
  { id: "time", label: m("ui.time"), required: true, cell: ({ entry }) => dateTimeLines(entry.at) },
  { id: "api_key", label: "API Key", admin: true, cell: ({ entry }) => renderAPIKeyIdentity(entry, { stacked: true }) },
  { id: "model", label: m("ui.model"), class: "small", cell: requestEventModel },
  {
    id: "executor_credential",
    label: m("ui.executor_credential"),
    class: "small",
    cell: ({ entry }) => [
      el("div", { class: "request-event-cell-line mono" }, entry.executor_type || m("ui.unknown_executor")),
      el(
        "div",
        { class: "request-event-detail muted", "data-tip": displayLabel(entry.credential) || null, "data-tip-overflow": "" },
        entry.credential ? maskedLabelText(entry.credential) : m("ui.unknown_credential")
      )
    ]
  },
  {
    id: "reasoning_speed",
    label: m("ui.reasoning_speed"),
    class: "small",
    cell: ({ entry }) => [
      el("div", { class: "request-event-cell-line mono" }, entry.reasoning_effort || "—"),
      // An event without an outbound tier shows the one the client asked for.
      el(
        "div",
        { class: "request-event-cell-line muted" },
        [entry.effective_service_tier ?? entry.service_tier, entry.response_service_tier].filter(Boolean).join(DISPLAY_SLASH) || "—"
      )
    ]
  },
  {
    id: "request",
    label: m("ui.request"),
    class: "small",
    cell: ({ entry, account }) => [
      el(
        "div",
        { class: "request-event-cell-line mono" },
        entry.transport === "websocket" ? "WS" : entry.transport === "http" && entry.stream != null ? (entry.stream ? "SSE" : "HTTP") : "—",
        !account && entry.execution?.generate === false && nonGeneratingTag()
      ),
      el("div", { class: "request-event-detail muted mono", text: entry.endpoint || "—" })
    ]
  },
  { id: "result", label: m("ui.result"), cell: ({ entry }) => failureTag(entry) },
  { id: "tps_latency", label: m("ui.tps_latency"), class: "num", cell: requestEventSpeed },
  {
    id: "input",
    label: m("ui.input"),
    class: "num",
    cell: ({ cost, input, tokens }) =>
      tokens(input, [
        ["image", modalityInputTokens(cost.image_input_tokens, cost.image_cache_read_tokens)],
        ["audio", modalityInputTokens(cost.audio_input_tokens, cost.audio_cache_read_tokens)]
      ])
  },
  {
    id: "cache_read",
    label: m("ui.cache_read"),
    class: "num",
    cell: ({ cost, input, measured, tokens }) => [
      el("div", {}, tokens(cost.cache_read_tokens, [["image", cost.image_cache_read_tokens], ["audio", cost.audio_cache_read_tokens]])),
      measured ? el("div", { class: "muted small" }, cacheReadRate(cost.cache_read_tokens, input)) : null
    ]
  },
  {
    id: "cache_write",
    label: m("ui.cache_write"),
    class: "num",
    hasData: (entry) => entry.cost.cache_write_tokens !== 0,
    cell: ({ cost, measured, tokens }) => [el("div", {}, tokens(cost.cache_write_tokens)), measured ? cacheWriteTTL(cost) : null]
  },
  {
    id: "output",
    label: m("ui.output"),
    class: "num",
    cell: ({ entry, cost, measured, tokens }) => [
      el("div", {}, tokens(cost.billed_output_tokens, [["image", cost.image_output_tokens], ["audio", cost.audio_output_tokens]])),
      measured && entry.reasoning_tokens
        ? el("div", { class: "muted small" }, m("ui.reasoning_value", { v0: exactTokens(entry.reasoning_tokens) }))
        : null
    ]
  },
  {
    id: "quota_five_hour",
    label: m("backend.5_hour_limit"),
    class: "num",
    defaultVisible: false,
    hasData: (entry) => entry.quota_five_hour != null,
    cell: ({ entry }) => requestEventQuota(entry.quota_five_hour)
  },
  {
    id: "quota_weekly",
    label: m("backend.weekly_limit"),
    class: "num",
    defaultVisible: false,
    hasData: (entry) => entry.quota_weekly != null,
    cell: ({ entry }) => requestEventQuota(entry.quota_weekly)
  },
  { id: "cost", label: m("ui.cost"), class: "num", cell: requestEventCost },
  {
    id: "upstream_measurements",
    label: m("ui.upstream_measurements"),
    class: "small",
    admin: true,
    defaultVisible: false,
    hasData: (entry) => entry.execution?.measurements?.length > 0,
    cell: requestEventMeasurements
  },
  { id: "session_id", label: m("ui.session_id"), class: "small", cell: requestEventSession },
  {
    id: "selection_id",
    label: m("ui.selection_id"),
    class: "small",
    admin: true,
    defaultVisible: false,
    hasData: (entry) => Boolean(entry.execution?.selection_id),
    cell: requestEventSelection
  },
  {
    id: "user_agent",
    label: "User-Agent",
    class: "small",
    cell: ({ entry }) =>
      entry.user_agent
        ? el(
            "div",
            { class: "request-event-cell-line" },
            el("span", { class: "request-event-detail", "data-tip": entry.user_agent, "data-tip-overflow": "" }, entry.user_agent),
            copyButton(m("ui.copy_user_agent"), () => entry.user_agent)
          )
        : "—"
  },
  {
    id: "x_forwarded_for",
    label: "X-Forwarded-For",
    class: "small",
    cell: ({ entry }) =>
      el(
        "div",
        { class: "request-event-detail mono", "data-tip": entry.x_forwarded_for || null, "data-tip-overflow": "" },
        entry.x_forwarded_for || "—"
      )
  }
];

function requestEventQuery(account) { return { ...apiKeyQuery(account), ...filterQuery(account, REQUEST_EVENT_FILTERS) }; }

function requestEventActions(account) {
  return [
    { label: m("ui.columns"), icon: "columns-3-cog", run: () => openRequestEventColumns(account) },
    eventExportAction("events", account),
    ...(account ? [] : [eventCleanupAction()])
  ];
}

function requestEventColumnLayout(account, preference = viewPreference(account ? "account" : "admin", REQUEST_EVENT_COLUMN_LAYOUT, {})) {
  const { order = [], hidden = [] } = preference;
  const columns = REQUEST_EVENT_COLUMNS.filter((column) => !account || !column.admin);
  const ordered = [...new Set(order)].map((id) => columns.find((column) => column.id === id)).filter(Boolean);
  for (const [index, column] of columns.entries()) {
    if (ordered.includes(column)) continue;
    const next = columns.slice(index + 1).find((candidate) => ordered.includes(candidate));
    ordered.splice(next ? ordered.indexOf(next) : ordered.length, 0, column);
  }
  return ordered.map((column) => ({
    column,
    visible: column.required || (order.includes(column.id) ? !hidden.includes(column.id) : column.defaultVisible !== false)
  }));
}

function renderRequestEvents(account = false) {
  closeHoverTooltip();
  const list = pagedList("events", account);
  if (list.renderEmpty()) return;
  const entries = list.data.entries;
  const layout = requestEventColumnLayout(account).filter(({ column }) => !column.hasData || entries.some(column.hasData));
  const hasCacheWrite = layout.some(({ column }) => column.id === "cache_write");
  const columns = layout.filter(({ visible }) => visible).map(({ column }) => column);
  list.renderItems(entries, {
    render: (entry) => {
      // Missing usage details mean unknown counts, not zero usage.
      const measured = entry.accounting_quality === "complete";
      const row = {
        entry,
        account,
        cost: entry.cost,
        measured,
        hasCacheWrite,
        input: requestInputTokens(entry.cost),
        tokens: (value, modalities) => (measured ? requestEventTokens(value, modalities) : "—")
      };
      return el("tr", {}, columns.map((column) => el("td", { class: column.class || "" }, column.cell(row))));
    },
    headers: columns.map((column) => ({ label: column.label, num: column.class === "num" }))
  });
}

function modalityInputTokens(uncached, cached) {
  if (uncached == null && cached == null) return null;
  return (uncached ?? 0) + (cached ?? 0);
}

function requestEventTokens(total, modalities = []) {
  const reported = modalities.filter(([, count]) => count != null);
  if (!reported.length || total === 0) return exactTokens(total);
  const text = total - reported.reduce((sum, [, count]) => sum + count, 0);
  const parts = [["text", text], ...reported].filter(([, count]) => count > 0).map(([modality, count]) => [modality, exactTokens(count)]);
  return parts.length ? modalityParts(parts) : exactTokens(total);
}

function requestEventModel({ entry }) {
  const billingModel = entry.billing_model || entry.upstream_model || "—";
  const mismatchedModel = entry.response_model && entry.response_model !== entry.upstream_model ? entry.response_model : "";
  const mismatchLabel = m("ui.upstream_served_a_model_other_than_the_one_requested");
  const note = mismatchedModel
    ? el(
        "div",
        { class: "request-event-cell-line muted" },
        actionIcon("corner-down-right"),
        mismatchedModel,
        el(
          "span",
          {
            class: "tag warn icon",
            role: "img",
            "aria-label": mismatchLabel,
            ...hoverTooltipProps(() => [el("div", { class: "hover-tooltip-body", text: mismatchLabel })], true)
          },
          actionIcon("equal-not")
        )
      )
    : entry.upstream_model && entry.upstream_model !== billingModel
      ? el("div", { class: "request-event-cell-line muted" }, actionIcon("move-right"), entry.upstream_model)
      : null;
  return [el("div", { class: "request-event-cell-line mono" }, billingModel), note];
}

function requestEventSession({ entry }) {
  const { session_id: sessionID, parent_session_id: parentSessionID } = entry.execution || {};
  const identity = (value) =>
    el(
      "span",
      { class: "request-event-detail request-event-session-id mono", "data-tip": value || null, "data-tip-overflow": "" },
      value || "—"
    );
  return [
    el("div", { class: "request-event-cell-line" }, identity(sessionID)),
    parentSessionID &&
      el(
        "div",
        { class: "request-event-cell-line muted" },
        el("span", { role: "img", "aria-label": m("ui.parent_session_id") }, actionIcon("corner-left-up", "request-event-parent-icon")),
        identity(parentSessionID)
      )
  ];
}

function nonGeneratingTag() {
  const content = () => [el("div", { class: "hover-tooltip-body", text: m("ui.non_generating_hint") })];
  return el("span", { class: "tag plain", text: m("ui.non_generating"), ...hoverTooltipProps(content) });
}

function requestEventMeasurements({ entry }) {
  const measurements = entry.execution?.measurements || [];
  if (!measurements.length) return "—";
  const quantity = ({ value, unit }) => [String(value), unit].filter(Boolean).join(" ");
  const content = () => [
    el("div", { class: "hover-tooltip-heading", text: m("ui.upstream_measurements_hint") }),
    el("pre", { class: "hover-tooltip-body mono", text: measurements.map((item) => item.name + ": " + quantity(item)).join("\n") })
  ];
  const [first, ...rest] = measurements;
  return el(
    "div",
    hoverTooltipProps(content),
    el("div", { class: "request-event-detail mono", text: quantity(first) }),
    el(
      "div",
      { class: "request-event-cell-line muted" },
      el("span", { class: "request-event-detail", text: first.name }),
      rest.length > 0 && el("span", { text: "+" + rest.length })
    )
  );
}

function requestEventSelection({ entry }) {
  const selectionID = entry.execution?.selection_id;
  if (!selectionID) return "—";
  return el(
    "div",
    { class: "request-event-cell-line" },
    el("span", { class: "request-event-detail mono", "data-tip": selectionID, "data-tip-overflow": "" }, selectionID),
    copyButton(m("ui.copy_selection_id"), () => selectionID)
  );
}

function failureTag(entry) {
  const body = entry.failed ? entry.error_body : "";
  const content = () => [el("pre", { class: "hover-tooltip-body mono", text: body })];
  return el("span", {
    class: "tag " + (entry.failed ? "bad" : "ok"),
    text: entry.failed ? m("ui.failed") : m("ui.succeeded"),
    ...hoverTooltipProps(content, body)
  });
}

function requestEventSpeed({ entry, cost, measured }) {
  const tps = outputTPS(cost, entry.latency_ms, measured);
  const hasTTFT = Number(entry.ttft_ms || 0) > 0;
  return [
    el("div", {}, tps === null ? "—" : tokenRate(tps)),
    el(
      "div",
      {
        class: "muted small",
        "data-tip": hasTTFT ? m("ui.time_to_first_tokenvaluetotal_latency", { v0: DISPLAY_SEPARATOR }) : m("ui.total_latency")
      },
      hasTTFT ? latency(entry.ttft_ms) + DISPLAY_SEPARATOR + latency(entry.latency_ms) : latency(entry.latency_ms)
    )
  ];
}

function requestEventCost({ cost, measured, hasCacheWrite }) {
  const note = [cost.tiered ? (cost.long_context ? m("ui.long_context") : m("ui.standard")) : "", cost.multiplier === 2.5 ? "x2.5" : ""]
    .filter(Boolean)
    .join(DISPLAY_SEPARATOR);
  return [
    el(
      "div",
      {},
      measured
        ? el(
            "span",
            {
              class: "breakdown-value",
              tabindex: "0",
              "aria-label": m("ui.view_cost_breakdown"),
              ...hoverTooltipProps(() => renderCostTooltip(cost, hasCacheWrite))
            },
            costMoney(cost.total, cost.currency)
          )
        : costMoney(cost.total, cost.currency)
    ),
    note ? el("div", { class: "muted small" }, note) : null
  ];
}

function requestEventQuota(quota) {
  if (!quota) return "—";
  const resetAt = Date.parse(quota.reset_at);
  return [
    el("div", {}, quota.remaining_percent.toFixed(0) + "%"),
    el("div", { class: "muted small mono", text: Number.isFinite(resetAt) ? compactResetDate(new Date(resetAt)) : "—" })
  ];
}

function costTierText(cost) {
  const threshold = tokenThreshold(cost.threshold_input_tokens);
  return cost.long_context ? m("ui.long_context_value", { v0: threshold }) : m("ui.standard_context_value", { v0: threshold });
}

function cacheWriteParts(cost) {
  const five = cost.cache_write_5m_tokens ?? 0, hour = cost.cache_write_1h_tokens ?? 0;
  return [
    { ttl: "5m", tokens: five, rate: cost.applied_cache_write_per_1m, amount: (five * cost.applied_cache_write_per_1m) / 1000000 },
    { ttl: "1h", tokens: hour, rate: cost.applied_cache_write_1h_per_1m, amount: cost.cache_write_1h }
  ].filter((part) => part.tokens > 0);
}

function cacheWriteTTL(cost) {
  const parts = cacheWriteParts(cost);
  if (!parts.length) return null;
  const text =
    parts.length === 1 && parts[0].tokens === cost.cache_write_tokens
      ? parts[0].ttl
      : parts.map((part) => part.ttl + " " + exactTokens(part.tokens)).join(DISPLAY_SEPARATOR);
  return el("div", { class: "muted small" }, text);
}

function renderCostTooltip(cost, hasCacheWrite) {
  const rows = [];
  const buckets = [
    {
      name: "uncached_input",
      tokens: "uncached_input_tokens",
      rate: "input",
      modalities: [["image", "image_input"], ["audio", "audio_input"]]
    },
    {
      name: "cache_read",
      tokens: "cache_read_tokens",
      rate: "cache_read",
      modalities: [["image", "image_cache_read"], ["audio", "audio_cache_read"]]
    },
    { name: "cache_write", tokens: "cache_write_tokens", rate: "cache_write" },
    { name: "output", tokens: "billed_output_tokens", rate: "output", modalities: [["image", "image_output"], ["audio", "audio_output"]] }
  ];
  for (const bucket of buckets) {
    const { name, tokens, rate, modalities } = bucket;
    const count = cost[tokens], amount = cost[name], unitPrice = cost["applied_" + rate + "_per_1m"];
    const label = m("ui." + name);
    if (name === "cache_write") {
      if (!hasCacheWrite) continue;
      const parts = cacheWriteParts(cost);
      let remainingTokens = count, remainingAmount = amount;
      for (const part of parts) {
        rows.push([[label, " ", part.ttl], part.tokens, part.rate, part.amount]);
        remainingTokens -= part.tokens;
        remainingAmount -= part.amount;
      }
      if (remainingTokens > 0 || !parts.length) rows.push([label, remainingTokens, unitPrice, remainingAmount]);
      continue;
    }
    const reported = (modalities || []).map(([modality, field]) => ({
      modality,
      tokens: cost[field + "_tokens"],
      rate: cost["applied_" + field + "_per_1m"],
      amount: cost[field] || 0
    }))
      .filter((part) => part.tokens != null);
    if (!reported.length || count === 0) {
      rows.push([label, count, unitPrice, amount]);
      continue;
    }
    const textTokens = count - reported.reduce((sum, part) => sum + part.tokens, 0);
    const textAmount = unitPrice === 0 ? 0 : Math.max(0, amount - reported.reduce((sum, part) => sum + part.amount, 0));
    if (textTokens > 0) rows.push([[modalityIcon("text"), " ", label], textTokens, unitPrice, textAmount]);
    for (const part of reported) {
      if (part.tokens > 0) rows.push([[modalityIcon(part.modality), " ", label], part.tokens, part.rate, part.amount]);
    }
  }
  return [
    el("div", { class: "cost-tooltip-title", text: m("ui.cost_breakdown") }),
    ...(cost.tiered ? [el("div", { class: "cost-tooltip-summary" }, el("span", {}, m("ui.tier")), el("b", {}, costTierText(cost)))] : []),
    ...(cost.multiplier === 2.5
      ? [
          el(
            "div",
            { class: "cost-tooltip-summary" },
            el("span", {}, m("ui.billing_multiplier")),
            el("b", {}, "2.5×" + DISPLAY_SEPARATOR, m("ui.codex_fast_mode"))
          ),
          el("div", { class: "cost-tooltip-summary" }, m("ui.the_prices_and_amounts_below_include_the_multiplier"))
        ]
      : []),
    el(
      "div",
      { class: "cost-tooltip-grid" },
      el("span", { class: "cost-tooltip-head" }, m("ui.item")),
      el("span", { class: "cost-tooltip-head num" }, m("ui.tokens_unit_price")),
      el("span", { class: "cost-tooltip-head num" }, m("ui.amount")),
      rows.flatMap(([name, tokenCount, price, amount]) => [
        el("span", {}, name),
        el("span", { class: "num" }, exactTokens(tokenCount) + " × " + costMoney(price, cost.currency) + DISPLAY_SLASH + "1M"),
        el("span", { class: "num" }, costMoney(amount, cost.currency))
      ])
    ),
    el("div", { class: "cost-tooltip-total" }, el("span", {}, m("ui.total_amount")), el("span", {}, costMoney(cost.total, cost.currency)))
  ];
}

function renderRequestEventColumnSettings(layout) {
  $("request-event-columns-list").replaceChildren(
    ...layout.map(({ column, visible }) =>
      el(
        "div",
        { class: "column-setting", "data-column": column.id },
        el(
          "button",
          {
            class: "inline-icon-button link column-setting-handle",
            type: "button",
            "aria-label": m("ui.move_column_value", { v0: column.label })
          },
          actionIcon("grip-vertical")
        ),
        el(
          "label",
          {},
          el("span", { text: column.label }),
          switchControl({ input: el("input", { type: "checkbox", role: "switch", checked: visible, disabled: column.required }) })
        )
      )
    )
  );
}

function openRequestEventColumns(account) {
  openEditor("request-event-columns-dialog", null, () => {
    renderRequestEventColumnSettings(requestEventColumnLayout(account));
    $("request-event-columns-reset").onclick = () => renderRequestEventColumnSettings(requestEventColumnLayout(account, {}));
    $("request-event-columns-save").onclick = () =>
      submitEditor("request-event-columns-dialog", () => {
        const rows = [...$("request-event-columns-list").children];
        saveViewPreference(account ? "account" : "admin", REQUEST_EVENT_COLUMN_LAYOUT, {
          order: rows.map((row) => row.dataset.column),
          hidden: rows.filter((row) => !row.querySelector("input").checked).map((row) => row.dataset.column)
        });
        renderRequestEvents(account);
      });
  });
}

makeSortable($("request-event-columns-list"), ".column-setting-handle", (row) => {
  const rows = [...row.parentElement.children];
  setText(
    $("request-event-columns-status"),
    m("ui.column_position_value", { v0: row.querySelector("label > span").textContent, v1: rows.indexOf(row) + 1, v2: rows.length })
  );
});
