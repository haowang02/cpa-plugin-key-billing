package plugin

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"cpa-key-billing/internal/billing"
)

func (a *App) handleUsage(raw []byte) ([]byte, error) {
	var record UsageRecord
	if errUnmarshal := json.Unmarshal(raw, &record); errUnmarshal != nil {
		return nil, fmt.Errorf("Parse usage record: %w", errUnmarshal)
	}
	if !a.store.Enabled() {
		return OKEnvelope(struct{}{})
	}
	scope := billing.CallerScope(record.APIKey)
	at := a.store.Now()
	event := billing.UsageEvent{
		RequestOrigin:        a.findRequestOrigin(record.TraceID, scope),
		Execution:            record.executionMetadata(),
		Stream:               record.Stream,
		Scope:                scope,
		KeyPreview:           billing.PreviewKey(record.APIKey),
		AuthIndex:            record.AuthIndex,
		Provider:             record.Provider,
		ExecutorType:         record.ExecutorType,
		AuthType:             record.AuthType,
		Quota:                usageQuotaReport(record, at),
		Account:              a.usageAccount(record),
		ReasoningEffort:      record.ReasoningEffort,
		ServiceTier:          record.ServiceTier,
		EffectiveServiceTier: record.EffectiveServiceTier,
		ResponseServiceTier:  record.ResponseServiceTier,
		UpstreamModel:        record.Model,
		ResponseModel:        record.ResponseModel,
		RouteModel:           record.Alias,
		RequestedAt:          record.RequestedAt,
		Latency:              record.Latency,
		TTFT:                 record.TTFT,
		Breakdown:            usageBreakdown(record),
		At:                   at,
	}
	var errRecord error
	if record.Failed {
		errRecord = a.store.RecordUsageError(event, usageFailureDetails(record.Failure))
	} else {
		errRecord = a.store.RecordUsage(event)
	}
	if errRecord != nil {
		return nil, fmt.Errorf("Record usage: %w", errRecord)
	}
	return OKEnvelope(struct{}{})
}

type tokenSemantics uint8

const (
	tokenSemanticsUnknown tokenSemantics = iota
	tokenSemanticsSubset
	tokenSemanticsIndependent
	tokenSemanticsSeparateReasoning
	tokenSemanticsCopilot
)

func usageHasTokens(detail UsageDetail) bool {
	return detail.InputTokens != 0 ||
		detail.OutputTokens != 0 ||
		detail.ReasoningTokens != 0 ||
		detail.CachedTokens != 0 ||
		detail.CacheReadTokens != 0 ||
		detail.CacheCreationTokens != 0 ||
		detail.TotalTokens != 0
}

// A zero detail means no reported usage, not a measured zero. Unknown executors carry no semantics, but their
// usage is classified when every semantics the counts allow yields the same breakdown.
func usageBreakdown(record UsageRecord) billing.TokenBreakdown {
	detail := record.Detail
	if !usageHasTokens(detail) {
		return billing.TokenBreakdown{}
	}
	var breakdown billing.TokenBreakdown
	if semantics := usageSemantics(record.Provider, record.ExecutorType); semantics != tokenSemanticsUnknown {
		breakdown = semanticBreakdown(detail, semantics)
	} else {
		breakdown = unknownUsageBreakdown(detail)
	}
	if breakdown.Quality == billing.TokenAccountingComplete {
		breakdown.Detail = detail.tokenDetails(breakdown)
	}
	return breakdown
}

func (d UsageDetail) tokenDetails(b billing.TokenBreakdown) billing.TokenDetail {
	var detail billing.TokenDetail
	if sumWithin(b.Input.CacheWriteTokens, optionalInt64(d.CacheCreation5mTokens), optionalInt64(d.CacheCreation1hTokens)) {
		detail.CacheWrite5mTokens, detail.CacheWrite1hTokens = d.CacheCreation5mTokens, d.CacheCreation1hTokens
	}

	audioInput, okAudioInput := parseOptionalInt64(d.AudioInputTokens)
	cachedAudio, okCachedAudio := parseOptionalInt64(d.CachedAudioTokens)
	if !okAudioInput || !okCachedAudio {
		audioInput, cachedAudio = nil, nil
	}
	audioOutput, _ := parseOptionalInt64(d.AudioOutputTokens)

	// Validate explicit total+cache pairs first; only a verified modality participates in inferring the other.
	imgUncached, imgCached := validatedModalityInput(d.ImageInputTokens, d.CachedImageTokens, b)
	audUncached, audCached := validatedModalityInput(audioInput, cachedAudio, b)
	if d.ImageInputTokens != nil && d.CachedImageTokens == nil &&
		otherCachesCoverAll(b.Input.CacheReadTokens, d.CachedTextTokens, audCached) {
		imgUncached, imgCached = validatedModalityInput(d.ImageInputTokens, new(int64), b)
	}
	invalidImageCache := d.CachedImageTokens != nil && imgCached == nil
	if audioInput != nil && cachedAudio == nil && !invalidImageCache &&
		otherCachesCoverAll(b.Input.CacheReadTokens, d.CachedTextTokens, imgCached) {
		audUncached, audCached = validatedModalityInput(audioInput, new(int64), b)
	}
	if audUncached != nil {
		textCached := max(optionalInt64(d.CachedTextTokens), 0)
		uncachedOK := sumWithin(b.Input.UncachedTokens, optionalInt64(imgUncached), *audUncached)
		cachedOK := sumWithin(b.Input.CacheReadTokens, optionalInt64(imgCached), *audCached, textCached)
		if !uncachedOK || !cachedOK {
			imgUncached, imgCached = nil, nil
			audUncached, audCached = nil, nil
		}
	}
	detail.ImageInputTokens, detail.ImageCacheReadTokens = imgUncached, imgCached
	detail.AudioInputTokens, detail.AudioCacheReadTokens = audUncached, audCached

	imgOut := modalityOutputTokens(d.ImageOutputTokens, b.Output.NonReasoningTokens)
	audOut := modalityOutputTokens(audioOutput, b.Output.NonReasoningTokens)
	if imgOut != nil && audOut != nil && !sumWithin(b.Output.NonReasoningTokens, *imgOut, *audOut) {
		imgOut, audOut = nil, nil
	}
	detail.ImageOutputTokens, detail.AudioOutputTokens = imgOut, audOut
	return detail
}

func optionalInt64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func sumWithin(limit int64, values ...int64) bool {
	total, ok := checkedTokenSum(values...)
	return ok && total <= limit
}

func parseOptionalInt64(raw json.RawMessage) (*int64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, true
	}
	var value int64
	if json.Unmarshal(raw, &value) != nil {
		return nil, false
	}
	return &value, true
}

func validatedModalityInput(total, cached *int64, b billing.TokenBreakdown) (uncached, cacheRead *int64) {
	if total == nil || cached == nil || *cached < 0 || *cached > *total ||
		*cached > b.Input.CacheReadTokens || *total-*cached > b.Input.UncachedTokens {
		return nil, nil
	}
	u, c := *total-*cached, *cached
	return &u, &c
}

func otherCachesCoverAll(cacheRead int64, textCached, otherModalityCached *int64) bool {
	if cacheRead == 0 {
		return true
	}
	sum, ok := checkedTokenSum(optionalInt64(textCached), optionalInt64(otherModalityCached))
	return ok && sum == cacheRead
}

func modalityOutputTokens(output *int64, limit int64) *int64 {
	if output == nil || *output < 0 || *output > limit {
		return nil
	}
	v := *output
	return &v
}

func unknownUsageBreakdown(detail UsageDetail) billing.TokenBreakdown {
	var agreed *billing.TokenBreakdown
	for _, semantics := range []tokenSemantics{tokenSemanticsSubset, tokenSemanticsIndependent, tokenSemanticsSeparateReasoning} {
		breakdown := semanticBreakdown(detail, semantics)
		if breakdown.Quality == billing.TokenAccountingInconsistent {
			continue
		}
		if agreed != nil && *agreed != breakdown {
			return unclassifiedUsage(detail)
		}
		agreed = &breakdown
	}
	if agreed == nil || agreed.Quality != billing.TokenAccountingComplete {
		return unclassifiedUsage(detail)
	}
	return *agreed
}

func semanticBreakdown(detail UsageDetail, semantics tokenSemantics) billing.TokenBreakdown {
	input := detail.InputTokens
	output := detail.OutputTokens
	reasoning := detail.ReasoningTokens
	cacheRead := detail.CacheReadTokens
	cacheWrite := detail.CacheCreationTokens
	total := detail.TotalTokens
	if total > 0 && input == 0 && output == 0 && reasoning == 0 && cacheRead == 0 && cacheWrite == 0 &&
		detail.CachedTokens == 0 && semantics == tokenSemanticsSubset {
		return unclassifiedBreakdown(total)
	}
	if total == 0 && input == 0 && output == 0 {
		lowerBound, okLowerBound := unclassifiedLowerBound(input, output, reasoning, cacheRead, cacheWrite, detail.CachedTokens)
		if !okLowerBound {
			return inconsistentBreakdown(total, 0)
		}
		if lowerBound > 0 && (semantics == tokenSemanticsSubset ||
			(semantics == tokenSemanticsSeparateReasoning && (cacheRead > 0 || cacheWrite > 0 || detail.CachedTokens > 0))) {
			return unclassifiedBreakdown(lowerBound)
		}
	}
	switch semantics {
	case tokenSemanticsIndependent:
		return providerIndependentBreakdown(input, cacheRead, cacheWrite, output, reasoning, total)
	case tokenSemanticsSeparateReasoning:
		return separateReasoningBreakdown(input, cacheRead, cacheWrite, output, reasoning, total)
	case tokenSemanticsCopilot:
		return copilotBreakdown(detail)
	}
	// Host breakdowns leave the raw child buckets of an absent parent unclassified; without presence bits, a
	// non-zero child of a zero parent is the equivalent signal.
	if input == 0 {
		cacheRead = 0
		cacheWrite = 0
	}
	if output == 0 {
		reasoning = 0
	}
	return subsetBreakdown(input, cacheRead, cacheWrite, output, reasoning, total)
}

// Copilot reports either OpenAI usage, whose input includes the cache, or Claude usage, whose input excludes it.
// Output includes reasoning in both, and the counts must rule one of them out unless they agree.
func copilotBreakdown(detail UsageDetail) billing.TokenBreakdown {
	input, output, reasoning := detail.InputTokens, detail.OutputTokens, detail.ReasoningTokens
	cacheRead, cacheWrite, total := detail.CacheReadTokens, detail.CacheCreationTokens, detail.TotalTokens
	cache, okCache := checkedTokenSum(cacheRead, cacheWrite)
	// Without a total, a cache beside a zero input may be a fully cached Claude prompt or a missing OpenAI input.
	// Aggregate cache exceeding the read/write breakdown leaves cached pricing unresolved.
	if !okCache || input < 0 || output < 0 || reasoning < 0 || detail.CachedTokens < 0 || total < 0 ||
		reasoning > output || detail.CachedTokens > cache || input == 0 && total == 0 && cache > 0 {
		return unclassifiedUsage(detail)
	}
	subset := subsetBreakdown(input, cacheRead, cacheWrite, output, reasoning, total)
	independent := independentBreakdown(input, cacheRead, cacheWrite, output-reasoning, reasoning, total)
	subsetComplete := subset.Quality == billing.TokenAccountingComplete
	independentComplete := independent.Quality == billing.TokenAccountingComplete
	switch {
	case subsetComplete && (!independentComplete || subset == independent):
		return subset
	case independentComplete && !subsetComplete:
		return independent
	}
	return unclassifiedUsage(detail)
}

// Keeps the reported total, or the sum of the known parts when none was reported.
func unclassifiedUsage(detail UsageDetail) billing.TokenBreakdown {
	lowerBound, okLowerBound := unclassifiedLowerBound(detail.InputTokens, detail.OutputTokens, detail.ReasoningTokens,
		detail.CacheReadTokens, detail.CacheCreationTokens, detail.CachedTokens)
	if !okLowerBound {
		return inconsistentBreakdown(detail.TotalTokens, 0)
	}
	total := detail.TotalTokens
	if total == 0 {
		total = lowerBound
	}
	return unclassifiedBreakdown(total)
}

// Native executors can publish a canonical breakdown that the RPC contract
// flattens. Match their known parser semantics before the host's legacy
// provider classifier.
func usageSemantics(provider, executorType string) tokenSemantics {
	normalizedProvider := strings.ToLower(strings.TrimSpace(provider))
	normalizedExecutor := strings.ToLower(strings.TrimSpace(executorType))
	if _, plugin := pluginExecutor(executorType); plugin {
		// A plugin's name says nothing about its token protocol.
		normalizedExecutor = ""
	}
	value := strings.TrimSpace(normalizedProvider + " " + normalizedExecutor)
	if value == "" || value == "unknown" || value == "unknown unknown" {
		return tokenSemanticsUnknown
	}
	if normalizedExecutor == "openaicompatexecutor" || normalizedProvider == "openai-compatibility" ||
		strings.HasPrefix(normalizedProvider, "openai-compatible-") {
		return tokenSemanticsSubset
	}
	switch normalizedExecutor {
	case "metaexecutor": // ParseCodexUsage: reasoning and cache are subsets.
		return tokenSemanticsSubset
	case "devinexecutor", "googleultraexecutor": // ParseInteractionsUsage: reasoning is separate.
		return tokenSemanticsSeparateReasoning
	case "copilotexecutor":
		return tokenSemanticsCopilot
	}
	if strings.TrimSpace(executorType) == "" {
		switch normalizedProvider {
		case "google-ultra":
			return tokenSemanticsSeparateReasoning
		case "copilot":
			return tokenSemanticsCopilot
		}
	}
	if strings.Contains(value, "claude") || strings.Contains(value, "anthropic") {
		return tokenSemanticsIndependent
	}
	for _, marker := range []string{"gemini", "aistudio", "antigravity", "vertex", "interaction"} {
		if strings.Contains(value, marker) {
			return tokenSemanticsSeparateReasoning
		}
	}
	for _, marker := range []string{"openai", "codex", "xai", "grok", "kimi", "qwen", "deepseek", "openrouter"} {
		if strings.Contains(value, marker) {
			return tokenSemanticsSubset
		}
	}
	return tokenSemanticsUnknown
}

func subsetBreakdown(input, cacheRead, cacheWrite, output, reasoning, total int64) billing.TokenBreakdown {
	expected, okExpected := checkedTokenSum(input, output)
	cache, okCache := checkedTokenSum(cacheRead, cacheWrite)
	if !okExpected || !okCache || cache > input || reasoning < 0 || reasoning > output {
		return inconsistentBreakdown(total, expected)
	}
	if total < 0 || total > 0 && total < expected {
		return inconsistentBreakdown(total, expected)
	}
	breakdown := completeBreakdown(input-cache, cacheRead, cacheWrite, output-reasoning, reasoning, expected)
	if total > expected {
		if input > 0 && output > 0 {
			return inconsistentBreakdown(total, expected)
		}
		breakdown.Quality = billing.TokenAccountingUnclassified
		breakdown.TotalTokens = total
		breakdown.UnclassifiedTokens = total - expected
	}
	return breakdown
}

func providerIndependentBreakdown(input, cacheRead, cacheWrite, output, reasoning, total int64) billing.TokenBreakdown {
	inputTotal, okInput := checkedTokenSum(input, cacheRead, cacheWrite)
	separateTotal, okSeparate := checkedTokenSum(inputTotal, output, reasoning)
	if !okInput || !okSeparate {
		return inconsistentBreakdown(total, 0)
	}
	if total == separateTotal {
		return independentBreakdown(input, cacheRead, cacheWrite, output, reasoning, total)
	}
	if reasoning < 0 || reasoning > output {
		return inconsistentBreakdown(total, 0)
	}
	return independentBreakdown(input, cacheRead, cacheWrite, output-reasoning, reasoning, total)
}

func independentBreakdown(input, cacheRead, cacheWrite, output, reasoning, total int64) billing.TokenBreakdown {
	inputTotal, okInput := checkedTokenSum(input, cacheRead, cacheWrite)
	outputTotal, okOutput := checkedTokenSum(output, reasoning)
	expected, okExpected := checkedTokenSum(inputTotal, outputTotal)
	if !okInput || !okOutput || !okExpected {
		return inconsistentBreakdown(total, expected)
	}
	resolved, okTotal := resolveTotal(total, expected)
	if !okTotal {
		return inconsistentBreakdown(total, expected)
	}
	return completeBreakdown(input, cacheRead, cacheWrite, output, reasoning, resolved)
}

func separateReasoningBreakdown(input, cacheRead, cacheWrite, output, reasoning, total int64) billing.TokenBreakdown {
	cache, okCache := checkedTokenSum(cacheRead, cacheWrite)
	if input < 0 || !okCache || cache > input {
		return inconsistentBreakdown(total, 0)
	}
	outputTotal, okOutput := checkedTokenSum(output, reasoning)
	expected, okExpected := checkedTokenSum(input, outputTotal)
	if !okOutput || !okExpected {
		return inconsistentBreakdown(total, expected)
	}
	resolved, okTotal := resolveTotal(total, expected)
	if !okTotal {
		return inconsistentBreakdown(total, expected)
	}
	return completeBreakdown(input-cache, cacheRead, cacheWrite, output, reasoning, resolved)
}

func completeBreakdown(input, cacheRead, cacheWrite, output, reasoning, total int64) billing.TokenBreakdown {
	return billing.TokenBreakdown{
		Quality:     billing.TokenAccountingComplete,
		TotalTokens: total,
		Input: billing.TokenInputBreakdown{
			TotalTokens:      input + cacheRead + cacheWrite,
			UncachedTokens:   input,
			CacheReadTokens:  cacheRead,
			CacheWriteTokens: cacheWrite,
		},
		Output: billing.TokenOutputBreakdown{
			TotalTokens:        output + reasoning,
			NonReasoningTokens: output,
			ReasoningTokens:    reasoning,
		},
	}
}

func unclassifiedBreakdown(total int64) billing.TokenBreakdown {
	if total < 0 {
		return inconsistentBreakdown(total, 0)
	}
	if total == 0 {
		return billing.TokenBreakdown{Quality: billing.TokenAccountingComplete}
	}
	return billing.TokenBreakdown{
		Quality:            billing.TokenAccountingUnclassified,
		TotalTokens:        total,
		UnclassifiedTokens: total,
	}
}

func inconsistentBreakdown(total, computedTotal int64) billing.TokenBreakdown {
	if total <= 0 {
		total = computedTotal
	}
	if total < 0 {
		total = 0
	}
	return billing.TokenBreakdown{
		Quality:            billing.TokenAccountingInconsistent,
		TotalTokens:        total,
		UnclassifiedTokens: total,
	}
}

func resolveTotal(total, expected int64) (int64, bool) {
	if total < 0 || expected < 0 {
		return 0, false
	}
	if total == 0 {
		return expected, true
	}
	return total, total == expected
}

func checkedTokenSum(values ...int64) (int64, bool) {
	var total int64
	for _, value := range values {
		if value < 0 || total > math.MaxInt64-value {
			return 0, false
		}
		total += value
	}
	return total, true
}

func unclassifiedLowerBound(input, output, reasoning, cacheRead, cacheWrite, cached int64) (int64, bool) {
	cache, okCache := checkedTokenSum(cacheRead, cacheWrite)
	if !okCache || input < 0 || output < 0 || reasoning < 0 || cached < 0 {
		return 0, false
	}
	if cache > input {
		input = cache
	}
	if cached > input {
		input = cached
	}
	if reasoning > output {
		output = reasoning
	}
	return checkedTokenSum(input, output)
}

func (record UsageRecord) executionMetadata() billing.ExecutionMetadata {
	metadata := billing.ExecutionMetadata{
		RequestID: strings.TrimSpace(record.RequestID), TraceID: strings.TrimSpace(record.TraceID),
		SessionID: strings.TrimSpace(record.SessionID), ParentSessionID: strings.TrimSpace(record.ParentSessionID),
		AccessProvider: strings.TrimSpace(record.AccessProvider), IsNativeKey: &record.IsNativeKey,
		Generate: record.generate(), SelectionID: record.selectionID(), Measurements: record.measurements(),
	}
	if id := strings.TrimSpace(record.AuthID); id != "" {
		metadata.CredentialRef = billing.CredentialFingerprint(id)
	}
	// An upstream URL may hold credentials anywhere; keep only its origin.
	if parsed, err := url.Parse(strings.TrimSpace(record.BaseURL)); err == nil &&
		(parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
		metadata.BaseURL = parsed.Scheme + "://" + parsed.Host
	}
	return metadata
}

func (record UsageRecord) generate() *bool {
	switch string(record.Generate) {
	case "true", "false":
		generate := string(record.Generate) == "true"
		return &generate
	}
	return nil
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

func (record UsageRecord) selectionID() string {
	if len(record.SelectionID) == 0 {
		return ""
	}
	var id string
	if json.Unmarshal(record.SelectionID, &id) != nil || !uuidPattern.MatchString(id) ||
		newSecretFilter(record.APIKey, record.secretSource()).contains(id) {
		return ""
	}
	return id
}

const (
	maxMeasurements          = 32
	maxMeasurementNamePart   = 128
	maxMeasurementUnitLength = 64
)

// A repeated name keeps its last valid measurement.
func (record UsageRecord) measurements() []billing.UsageMeasurement {
	switch string(record.Detail.Measurements) {
	case "", "null", "[]":
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(record.Detail.Measurements, &items) != nil {
		return nil
	}
	secrets := newSecretFilter(record.APIKey, record.secretSource())
	var measurements []billing.UsageMeasurement
	for _, raw := range items {
		var item struct {
			Name  string   `json:"name"`
			Value *float64 `json:"value"`
			Unit  string   `json:"unit"`
		}
		if json.Unmarshal(raw, &item) != nil || item.Value == nil || !validMeasurementName(item.Name) ||
			len(item.Unit) > maxMeasurementUnitLength || strings.ContainsFunc(item.Unit, unicode.IsControl) ||
			secrets.exposedBy(item.Name) || secrets.exposedBy(item.Unit) {
			continue
		}
		measurement := billing.UsageMeasurement{Name: item.Name, Value: *item.Value, Unit: item.Unit}
		index := slices.IndexFunc(measurements, func(known billing.UsageMeasurement) bool { return known.Name == item.Name })
		if index >= 0 {
			measurements[index] = measurement
		} else if len(measurements) < maxMeasurements {
			measurements = append(measurements, measurement)
		}
	}
	return measurements
}

var measurementPluginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func validMeasurementName(name string) bool {
	plugin, metric, found := strings.Cut(name, ":")
	return found && len(plugin) <= maxMeasurementNamePart && measurementPluginPattern.MatchString(plugin) &&
		metric != "" && len(metric) <= maxMeasurementNamePart &&
		!strings.HasPrefix(metric, ".") && !strings.HasSuffix(metric, ".") && !strings.Contains(metric, "..") &&
		!strings.ContainsFunc(metric, func(r rune) bool { return r == ':' || unicode.IsSpace(r) || unicode.IsControl(r) })
}

// A short "sk-" token must fill the value, so that "sk-ops@example.com" and "acme-sk-prod" stay ordinary names.
var obviousKeyPattern = regexp.MustCompile(`(?i:(?:^|:)sk-[\w-]+$)|(?:^|[^A-Za-z0-9])(?:(?i:sk-[\w-]{12}|bearer\s)|AIza[\w-]{20}|xai-[A-Za-z0-9]{20}|gh[opsur]_[A-Za-z0-9]{20}|github_pat_\w{20}|eyJ[\w-]{10,}\.)`)

// Shorter secrets only match a whole value, so that they do not reject ordinary names.
const minEmbeddedSecretLength = 6

// secretFilter holds known secrets, lowercased.
type secretFilter []string

func newSecretFilter(secrets ...string) secretFilter {
	var filter secretFilter
	for _, secret := range secrets {
		if secret = strings.ToLower(strings.TrimSpace(secret)); secret != "" {
			filter = append(filter, secret)
		}
	}
	return filter
}

func (f secretFilter) contains(text string) bool {
	text = strings.ToLower(text)
	for _, secret := range f {
		if len(secret) >= minEmbeddedSecretLength {
			if strings.Contains(text, secret) {
				return true
			}
		} else if text == secret || strings.HasPrefix(text, secret+":") || strings.HasSuffix(text, ":"+secret) {
			return true
		}
	}
	return false
}

// exposedBy also recognizes keys the record does not name.
func (f secretFilter) exposedBy(text string) bool {
	return text != "" && (f.contains(text) || obviousKeyPattern.MatchString(text))
}

// secretSource returns Source unless it is an email or names the provider or plugin itself.
func (record UsageRecord) secretSource() string {
	source := strings.TrimSpace(record.Source)
	if isAPIKeyType(record.AuthType) {
		return source
	}
	plugin, _ := pluginExecutor(record.ExecutorType)
	if accountEmailPattern.MatchString(source) || strings.EqualFold(source, strings.TrimSpace(record.Provider)) ||
		strings.EqualFold(source, plugin) {
		return ""
	}
	return source
}

func pluginExecutor(executorType string) (string, bool) {
	return strings.CutPrefix(strings.ToLower(strings.TrimSpace(executorType)), "plugin:")
}

func isAPIKeyType(authType string) bool {
	switch strings.ToLower(strings.TrimSpace(authType)) {
	case "apikey", "api_key", "api-key":
		return true
	}
	return false
}

var accountEmailPattern = regexp.MustCompile(`^[\p{L}\p{N}._%+\-]+@[\p{L}\p{N}\-]+(?:\.[\p{L}\p{N}\-]+)+$`)

// The host reports the caller's own key for a credential without an account: an auth file then uses its title,
// other credentials stay unnamed. Plugin executors report their own Source, trusted only as an email.
func (a *App) usageAccount(record UsageRecord) string {
	account := strings.TrimSpace(record.Source)
	if isAPIKeyType(record.AuthType) {
		if account == strings.TrimSpace(record.APIKey) {
			return ""
		}
		return billing.PreviewKey(account)
	}
	callerKey := newSecretFilter(record.APIKey)
	oauth := strings.EqualFold(strings.TrimSpace(record.AuthType), "oauth")
	_, plugin := pluginExecutor(record.ExecutorType)
	if oauth && account != "" && (!plugin || accountEmailPattern.MatchString(account)) && !callerKey.exposedBy(account) {
		return account
	}
	if plugin {
		return ""
	}
	index := strings.TrimSpace(record.AuthIndex)
	if index == "" {
		return ""
	}
	file, err := a.hostAuthRuntime(index)
	if err != nil || credentialSource(file) != billing.CredentialSourceAuthFiles || isAPIKeyType(file.AccountType) {
		return ""
	}
	title := authFileTitle(file)
	// Source may repeat the project ID, which the host confirms here.
	if callerKey.exposedBy(title) ||
		title != cleanText(file.ProjectID) && newSecretFilter(record.secretSource()).contains(title) {
		return ""
	}
	return title
}
