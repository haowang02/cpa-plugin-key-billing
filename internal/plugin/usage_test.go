package plugin

import (
	"encoding/json"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"cpa-key-billing/internal/billing"
)

func TestUsageBreakdownMatchesCurrentHostSemantics(t *testing.T) {
	tests := []struct {
		name   string
		record UsageRecord
		want   billing.TokenBreakdown
	}{
		{
			name: "openai subset",
			record: UsageRecord{Provider: "codex", ExecutorType: "CodexExecutor", Detail: UsageDetail{
				InputTokens: 1000, OutputTokens: 500, ReasoningTokens: 200,
				CacheReadTokens: 400, CacheCreationTokens: 100, TotalTokens: 1500,
			}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingComplete, TotalTokens: 1500,
				Input:  billing.TokenInputBreakdown{TotalTokens: 1000, UncachedTokens: 500, CacheReadTokens: 400, CacheWriteTokens: 100},
				Output: billing.TokenOutputBreakdown{TotalTokens: 500, NonReasoningTokens: 300, ReasoningTokens: 200},
			},
		},
		{
			name: "plugin executor name does not override the provider",
			record: UsageRecord{Provider: "openai", ExecutorType: "plugin:claude-tools", Detail: UsageDetail{
				InputTokens: 1000, OutputTokens: 500, ReasoningTokens: 200,
				CacheReadTokens: 400, CacheCreationTokens: 100, TotalTokens: 1500,
			}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingComplete, TotalTokens: 1500,
				Input:  billing.TokenInputBreakdown{TotalTokens: 1000, UncachedTokens: 500, CacheReadTokens: 400, CacheWriteTokens: 100},
				Output: billing.TokenOutputBreakdown{TotalTokens: 500, NonReasoningTokens: 300, ReasoningTokens: 200},
			},
		},
		{
			name: "openai compatible executor takes precedence",
			record: UsageRecord{Provider: "anthropic", ExecutorType: "OpenAICompatExecutor", Detail: UsageDetail{
				InputTokens: 100, OutputTokens: 30, ReasoningTokens: 12,
				CacheReadTokens: 40, CacheCreationTokens: 10, TotalTokens: 130,
			}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingComplete, TotalTokens: 130,
				Input:  billing.TokenInputBreakdown{TotalTokens: 100, UncachedTokens: 50, CacheReadTokens: 40, CacheWriteTokens: 10},
				Output: billing.TokenOutputBreakdown{TotalTokens: 30, NonReasoningTokens: 18, ReasoningTokens: 12},
			},
		},
		{
			name: "claude independent cache",
			record: UsageRecord{Provider: "claude", ExecutorType: "ClaudeExecutor", Detail: UsageDetail{
				InputTokens: 500, OutputTokens: 500, ReasoningTokens: 200,
				CacheReadTokens: 400, CacheCreationTokens: 100, TotalTokens: 1500,
			}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingComplete, TotalTokens: 1500,
				Input:  billing.TokenInputBreakdown{TotalTokens: 1000, UncachedTokens: 500, CacheReadTokens: 400, CacheWriteTokens: 100},
				Output: billing.TokenOutputBreakdown{TotalTokens: 500, NonReasoningTokens: 300, ReasoningTokens: 200},
			},
		},
		{
			name: "direct anthropic record with separate reasoning",
			record: UsageRecord{Provider: "anthropic", Detail: UsageDetail{
				InputTokens: 100, OutputTokens: 30, ReasoningTokens: 12,
				CacheReadTokens: 40, CacheCreationTokens: 10, TotalTokens: 192,
			}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingComplete, TotalTokens: 192,
				Input:  billing.TokenInputBreakdown{TotalTokens: 150, UncachedTokens: 100, CacheReadTokens: 40, CacheWriteTokens: 10},
				Output: billing.TokenOutputBreakdown{TotalTokens: 42, NonReasoningTokens: 30, ReasoningTokens: 12},
			},
		},
		{
			name: "gemini separate reasoning",
			record: UsageRecord{Provider: "gemini", ExecutorType: "GeminiExecutor", Detail: UsageDetail{
				InputTokens: 15, OutputTokens: 2, ReasoningTokens: 3,
				CacheReadTokens: 4, TotalTokens: 20,
			}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingComplete, TotalTokens: 20,
				Input:  billing.TokenInputBreakdown{TotalTokens: 15, UncachedTokens: 11, CacheReadTokens: 4},
				Output: billing.TokenOutputBreakdown{TotalTokens: 5, NonReasoningTokens: 2, ReasoningTokens: 3},
			},
		},
		{
			name: "Meta Responses accounting",
			record: UsageRecord{Provider: "meta", ExecutorType: "MetaExecutor", Detail: UsageDetail{
				InputTokens: 100, CacheReadTokens: 40, OutputTokens: 50, ReasoningTokens: 20, TotalTokens: 150,
			}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingComplete, TotalTokens: 150,
				Input:  billing.TokenInputBreakdown{TotalTokens: 100, UncachedTokens: 60, CacheReadTokens: 40},
				Output: billing.TokenOutputBreakdown{TotalTokens: 50, NonReasoningTokens: 30, ReasoningTokens: 20},
			},
		},
		{
			name: "Devin Interactions accounting",
			record: UsageRecord{Provider: "devin", ExecutorType: "DevinExecutor", Detail: UsageDetail{
				InputTokens: 100, CacheReadTokens: 40, OutputTokens: 50, ReasoningTokens: 20, TotalTokens: 170,
			}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingComplete, TotalTokens: 170,
				Input:  billing.TokenInputBreakdown{TotalTokens: 100, UncachedTokens: 60, CacheReadTokens: 40},
				Output: billing.TokenOutputBreakdown{TotalTokens: 70, NonReasoningTokens: 50, ReasoningTokens: 20},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := usageBreakdown(test.record); got != test.want {
				t.Fatalf("breakdown = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestUsageBreakdownHandlesUnknownOrContradictoryRecords(t *testing.T) {
	// Every semantics agrees when no count depends on it, as with plain plugin executor usage.
	agreed := usageBreakdown(UsageRecord{Provider: "freetier", ExecutorType: "executorAdapter", Detail: UsageDetail{
		InputTokens: 100, OutputTokens: 20, TotalTokens: 120,
	}})
	if agreed.Quality != billing.TokenAccountingComplete || agreed.Input.UncachedTokens != 100 ||
		agreed.Output.NonReasoningTokens != 20 || !agreed.Billable() {
		t.Fatalf("agreed breakdown = %+v", agreed)
	}
	// Without a total, reasoning may be part of the output or separate from it.
	ambiguous := usageBreakdown(UsageRecord{Provider: "future-provider", Detail: UsageDetail{
		InputTokens: 100, OutputTokens: 20, ReasoningTokens: 5,
	}})
	if ambiguous.Quality != billing.TokenAccountingUnclassified || ambiguous.Billable() {
		t.Fatalf("ambiguous breakdown = %+v", ambiguous)
	}
	for _, executor := range []string{"plugin:claude-tools", "plugin:openai-tools", "plugin:gemini-tools"} {
		named := usageBreakdown(UsageRecord{Provider: "future-provider", ExecutorType: executor, Detail: UsageDetail{
			InputTokens: 100, OutputTokens: 20, ReasoningTokens: 5,
		}})
		if named != ambiguous {
			t.Fatalf("%s breakdown = %+v, want %+v", executor, named, ambiguous)
		}
	}
	unknownRemainder := usageBreakdown(UsageRecord{Provider: "future-provider", Detail: UsageDetail{
		InputTokens: 100, OutputTokens: 20, TotalTokens: 125,
	}})
	if unknownRemainder.Quality != billing.TokenAccountingUnclassified || unknownRemainder.UnclassifiedTokens != 125 ||
		unknownRemainder.Billable() {
		t.Fatalf("unknown breakdown with remainder = %+v", unknownRemainder)
	}

	contradictory := usageBreakdown(UsageRecord{Provider: "openai", Detail: UsageDetail{
		InputTokens: 10, OutputTokens: 5, ReasoningTokens: 8, TotalTokens: 15,
	}})
	if contradictory.Quality != billing.TokenAccountingInconsistent || contradictory.Billable() {
		t.Fatalf("contradictory breakdown = %+v", contradictory)
	}
	contradictoryTotal := usageBreakdown(UsageRecord{Provider: "openai", Detail: UsageDetail{
		InputTokens: 10, OutputTokens: 5, TotalTokens: 20,
	}})
	if contradictoryTotal.Quality != billing.TokenAccountingInconsistent || contradictoryTotal.Billable() {
		t.Fatalf("contradictory total breakdown = %+v", contradictoryTotal)
	}

	if zero := usageBreakdown(UsageRecord{Provider: "openai"}); zero != (billing.TokenBreakdown{}) {
		t.Fatalf("zero breakdown = %+v, want an unmeasured record", zero)
	}
}

func TestUsageBreakdownPreservesPartialOpenAIUsage(t *testing.T) {
	totalOnly := usageBreakdown(UsageRecord{Provider: "openai", Detail: UsageDetail{TotalTokens: 120}})
	if totalOnly.Quality != billing.TokenAccountingUnclassified || totalOnly.TotalTokens != 120 || totalOnly.UnclassifiedTokens != 120 {
		t.Fatalf("total-only breakdown = %+v", totalOnly)
	}

	partial := usageBreakdown(UsageRecord{Provider: "openai", Detail: UsageDetail{OutputTokens: 20, TotalTokens: 120}})
	if partial.Quality != billing.TokenAccountingUnclassified || partial.Output.TotalTokens != 20 ||
		partial.UnclassifiedTokens != 100 || partial.Billable() {
		t.Fatalf("partial breakdown = %+v", partial)
	}

	missingParents := usageBreakdown(UsageRecord{Provider: "openai", Detail: UsageDetail{
		CacheReadTokens: 30, ReasoningTokens: 10, TotalTokens: 120,
	}})
	if missingParents.Quality != billing.TokenAccountingUnclassified || missingParents.TotalTokens != 120 ||
		missingParents.UnclassifiedTokens != 120 {
		t.Fatalf("missing-parent breakdown = %+v", missingParents)
	}

	missingInputWithoutTotal := usageBreakdown(UsageRecord{Provider: "openai", Detail: UsageDetail{
		OutputTokens: 20, CacheReadTokens: 30,
	}})
	if missingInputWithoutTotal.Quality != billing.TokenAccountingComplete ||
		missingInputWithoutTotal.Output.NonReasoningTokens != 20 || !missingInputWithoutTotal.Billable() {
		t.Fatalf("missing-input breakdown without total = %+v", missingInputWithoutTotal)
	}
}

func TestUsageSemanticsCoverBuiltinExecutors(t *testing.T) {
	tests := []struct {
		provider string
		executor string
		want     tokenSemantics
	}{
		{"codex", "CodexExecutor", tokenSemanticsSubset},
		{"claude", "ClaudeExecutor", tokenSemanticsIndependent},
		{"kimi", "KimiExecutor", tokenSemanticsSubset},
		{"xai", "XAIExecutor", tokenSemanticsSubset},
		{"gemini", "GeminiExecutor", tokenSemanticsSeparateReasoning},
		{"gemini-interactions", "GeminiExecutor", tokenSemanticsSeparateReasoning},
		{"vertex", "GeminiVertexExecutor", tokenSemanticsSeparateReasoning},
		{"aistudio", "AIStudioExecutor", tokenSemanticsSeparateReasoning},
		{"antigravity", "AntigravityExecutor", tokenSemanticsSeparateReasoning},
		{"custom", "OpenAICompatExecutor", tokenSemanticsSubset},
		{"openai", "plugin:claude-tools", tokenSemanticsSubset},
		{"claude", " Plugin:openai-tools ", tokenSemanticsIndependent},
		{"custom", "plugin:claude-tools", tokenSemanticsUnknown},
		{"unknown", "plugin:codex", tokenSemanticsUnknown},
		{"", "plugin:gemini", tokenSemanticsUnknown},
		{"devin", "DevinExecutor", tokenSemanticsSeparateReasoning},
		{"google-ultra", "GoogleUltraExecutor", tokenSemanticsSeparateReasoning},
		{"google-ultra", "", tokenSemanticsSeparateReasoning},
		{"google-ultra", "plugin:google-ultra", tokenSemanticsUnknown},
		{"custom", "plugin:GoogleUltraExecutor", tokenSemanticsUnknown},
		{"copilot", "CopilotExecutor", tokenSemanticsCopilot},
		{"copilot", "", tokenSemanticsCopilot},
		{"copilot", "plugin:copilot", tokenSemanticsUnknown},
		{"custom", "plugin:CopilotExecutor", tokenSemanticsUnknown},
		{"copilot", "OpenAICompatExecutor", tokenSemanticsSubset},
	}
	for _, test := range tests {
		if got := usageSemantics(test.provider, test.executor); got != test.want {
			t.Errorf("%s/%s semantics = %d, want %d", test.provider, test.executor, got, test.want)
		}
	}
}

func TestUsageBreakdownClassifiesGoogleUltraAndCopilot(t *testing.T) {
	count := func(value int64) *int64 { return &value }
	complete := func(uncached, cacheRead, cacheWrite, output, reasoning int64) billing.TokenBreakdown {
		return completeBreakdown(uncached, cacheRead, cacheWrite, output, reasoning, uncached+cacheRead+cacheWrite+output+reasoning)
	}
	withTTL := complete(10, 1000, 300, 50, 0)
	withTTL.Detail = billing.TokenDetail{CacheWrite5mTokens: count(100), CacheWrite1hTokens: count(200)}
	price := billing.Price{InputPer1M: 3, OutputPer1M: 15, CacheReadPer1M: 0.3, CacheWritePer1M: 3.75}

	for _, test := range []struct {
		name               string
		provider, executor string
		detail             UsageDetail
		want               billing.TokenBreakdown
		microCost          float64
	}{
		{"google ultra reasoning without output", "google-ultra", "GoogleUltraExecutor",
			UsageDetail{InputTokens: 200, ReasoningTokens: 500, TotalTokens: 700},
			complete(200, 0, 0, 0, 500), 8100},
		{"google ultra cache without an executor", "google-ultra", "",
			UsageDetail{InputTokens: 200, CacheReadTokens: 80, OutputTokens: 10, ReasoningTokens: 5, TotalTokens: 215},
			complete(120, 80, 0, 10, 5), 609},
		{"google ultra plugin", "google-ultra", "plugin:google-ultra",
			UsageDetail{InputTokens: 200, ReasoningTokens: 500, TotalTokens: 700},
			unclassifiedBreakdown(700), 0},

		{"claude fully cached", "copilot", "CopilotExecutor",
			UsageDetail{CacheReadTokens: 1000, CachedTokens: 1000, OutputTokens: 50, TotalTokens: 1050},
			complete(0, 1000, 0, 50, 0), 1050},
		{"claude fully cached without an executor", "copilot", "",
			UsageDetail{CacheReadTokens: 1000, OutputTokens: 50, TotalTokens: 1050},
			complete(0, 1000, 0, 50, 0), 1050},
		{"claude fully cached without output", "copilot", "CopilotExecutor",
			UsageDetail{CacheReadTokens: 1000, TotalTokens: 1000},
			complete(0, 1000, 0, 0, 0), 300},
		{"claude without output", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheReadTokens: 40, TotalTokens: 140},
			complete(100, 40, 0, 0, 0), 312},
		{"claude cache TTL", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 10, CacheReadTokens: 1000, CacheCreationTokens: 300, OutputTokens: 50, TotalTokens: 1360,
				CacheCreation5mTokens: count(100), CacheCreation1hTokens: count(200)},
			withTTL, 2655},
		{"claude output includes reasoning", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheReadTokens: 40, OutputTokens: 50, ReasoningTokens: 20, TotalTokens: 190},
			complete(100, 40, 0, 30, 20), 1062},
		{"claude cache exceeding the input without a total", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 10, CacheReadTokens: 1000, OutputTokens: 50},
			complete(10, 1000, 0, 50, 0), 1080},

		{"openai cache and reasoning", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheReadTokens: 40, OutputTokens: 50, ReasoningTokens: 20, TotalTokens: 150},
			complete(60, 40, 0, 30, 20), 942},
		{"openai cache matching aggregate", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 1000, CachedTokens: 500, CacheReadTokens: 500, OutputTokens: 200, TotalTokens: 1200},
			complete(500, 500, 0, 200, 0), 4650},
		{"openai cache creation", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheCreationTokens: 40, OutputTokens: 50, TotalTokens: 150},
			complete(60, 0, 40, 50, 0), 1080},
		{"no cache or total", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, OutputTokens: 50, ReasoningTokens: 20},
			complete(100, 0, 0, 30, 20), 1050},

		{"ambiguous cache without a total", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheReadTokens: 40, OutputTokens: 50},
			unclassifiedBreakdown(150), 0},
		{"cache without an input or total", "copilot", "CopilotExecutor",
			UsageDetail{CacheReadTokens: 1000, OutputTokens: 50},
			unclassifiedBreakdown(1050), 0},
		{"cache without an input in the total", "copilot", "CopilotExecutor",
			UsageDetail{CacheReadTokens: 1000, OutputTokens: 50, TotalTokens: 50},
			unclassifiedBreakdown(50), 0},
		{"only an aggregate cache", "copilot", "CopilotExecutor",
			UsageDetail{CachedTokens: 13},
			unclassifiedBreakdown(13), 0},
		{"aggregate cache without an input", "copilot", "CopilotExecutor",
			UsageDetail{CachedTokens: 1000, OutputTokens: 50, TotalTokens: 50},
			unclassifiedBreakdown(50), 0},
		{"aggregate cache with input and no breakdown", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 1000, CachedTokens: 500, OutputTokens: 200, TotalTokens: 1200},
			unclassifiedBreakdown(1200), 0},
		{"aggregate cache exceeding cache breakdown", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 1000, CachedTokens: 500, CacheReadTokens: 200, CacheCreationTokens: 100, OutputTokens: 200, TotalTokens: 1200},
			unclassifiedBreakdown(1200), 0},
		{"aggregate cache with input and no total", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 1000, CachedTokens: 500, OutputTokens: 200},
			unclassifiedBreakdown(1200), 0},
		{"overflowing cache sum", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheReadTokens: math.MaxInt64, CacheCreationTokens: 1, OutputTokens: 50, TotalTokens: 200},
			inconsistentBreakdown(200, 0), 0},
		{"overflowing cache sum without total", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheReadTokens: math.MaxInt64, CacheCreationTokens: 1, OutputTokens: 50},
			inconsistentBreakdown(0, 0), 0},
		{"overflowing input and output", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: math.MaxInt64, OutputTokens: 1},
			inconsistentBreakdown(0, 0), 0},
		{"negative reasoning with max output", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, OutputTokens: math.MaxInt64, ReasoningTokens: -1},
			inconsistentBreakdown(0, 0), 0},
		{"negative input", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: -1, OutputTokens: 50, TotalTokens: 49},
			inconsistentBreakdown(49, 0), 0},
		{"negative output", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, OutputTokens: -1, TotalTokens: 99},
			inconsistentBreakdown(99, 0), 0},
		{"negative cache read", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheReadTokens: -1, OutputTokens: 50, TotalTokens: 150},
			inconsistentBreakdown(150, 0), 0},
		{"negative cache creation", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheCreationTokens: -1, OutputTokens: 50, TotalTokens: 150},
			inconsistentBreakdown(150, 0), 0},
		{"negative aggregate cache", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CachedTokens: -1, OutputTokens: 50, TotalTokens: 150},
			inconsistentBreakdown(150, 0), 0},
		{"negative total", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, OutputTokens: 50, TotalTokens: -1},
			inconsistentBreakdown(0, 0), 0},
		{"reasoning without an output", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, ReasoningTokens: 20, TotalTokens: 100},
			unclassifiedBreakdown(100), 0},
		{"reasoning added to the total", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, OutputTokens: 50, ReasoningTokens: 20, TotalTokens: 170},
			unclassifiedBreakdown(170), 0},
		{"contradictory total", "copilot", "CopilotExecutor",
			UsageDetail{InputTokens: 100, CacheReadTokens: 40, OutputTokens: 50, TotalTokens: 175},
			unclassifiedBreakdown(175), 0},
		{"only a total", "copilot", "CopilotExecutor",
			UsageDetail{TotalTokens: 120},
			unclassifiedBreakdown(120), 0},

		{"copilot plugin", "copilot", "plugin:copilot",
			UsageDetail{CacheReadTokens: 1000, OutputTokens: 50, TotalTokens: 1050},
			unclassifiedBreakdown(1050), 0},
		{"unknown provider", "future-provider", "FutureExecutor",
			UsageDetail{CacheReadTokens: 1000, OutputTokens: 50, TotalTokens: 1050},
			unclassifiedBreakdown(1050), 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := usageBreakdown(UsageRecord{Provider: test.provider, ExecutorType: test.executor, Detail: test.detail})
			if !reflect.DeepEqual(got, test.want) || !got.Valid() {
				t.Fatalf("breakdown = %+v, want %+v", got, test.want)
			}
			if billable := test.want.Quality == billing.TokenAccountingComplete; got.Billable() != billable {
				t.Fatalf("billable = %t, want %t", got.Billable(), billable)
			}
			if cost := billing.ComputeCost(price, got).Total * 1e6; math.Abs(cost-test.microCost) > 1e-6 {
				t.Fatalf("cost = %v per million, want %v", cost, test.microCost)
			}
		})
	}
}

func TestUsageBreakdownMatchesCurrentHostForAuxiliaryOnlyRecords(t *testing.T) {
	tests := []struct {
		name   string
		record UsageRecord
		want   billing.TokenBreakdown
	}{
		{
			name:   "openai cached only is unclassified",
			record: UsageRecord{Provider: "openai", Detail: UsageDetail{CachedTokens: 13}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingUnclassified, TotalTokens: 13, UnclassifiedTokens: 13,
			},
		},
		{
			name:   "openai reasoning only is unclassified",
			record: UsageRecord{Provider: "openai", Detail: UsageDetail{ReasoningTokens: 12}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingUnclassified, TotalTokens: 12, UnclassifiedTokens: 12,
			},
		},
		{
			name:   "gemini reasoning only is complete",
			record: UsageRecord{Provider: "gemini", Detail: UsageDetail{ReasoningTokens: 12}},
			want: billing.TokenBreakdown{
				Quality: billing.TokenAccountingComplete, TotalTokens: 12,
				Output: billing.TokenOutputBreakdown{TotalTokens: 12, ReasoningTokens: 12},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := usageBreakdown(test.record); got != test.want {
				t.Fatalf("breakdown = %+v, want %+v", got, test.want)
			}
		})
	}
}

const testSelectionID = "0f8fad5b-d9cb-469f-a165-70867728950e"

func publishRawUsage(t *testing.T, app *App, record string) {
	t.Helper()
	raw, err := app.HandleMethod(MethodUsageHandle, []byte(record))
	if err != nil {
		t.Fatalf("usage.handle error = %v", err)
	}
	decodeResult(t, raw, nil)
}

func TestUsageHandlePersistsExecutorMetadataForAdministrators(t *testing.T) {
	const tokens = `"InputTokens":1000,"OutputTokens":500,"TotalTokens":1500`
	for _, test := range []struct {
		name, outcome, tokens string
	}{
		{"success", `"Failed":false`, tokens},
		{"failure", `"Failed":true,"Failure":{"StatusCode":502,"Body":"dummy failure"}`, tokens},
		{"zero tokens", `"Failed":false`, `"TotalTokens":0`},
		{"zero token failure", `"Failed":true,"Failure":{"StatusCode":502,"Body":"dummy failure"}`, `"TotalTokens":0`},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The same record is billed identically with, without and with malformed optional fields.
			handle := func(fields, measurements string) (*App, string, billing.RequestEventRow, []billing.QuotaBalance) {
				app, statePath := newAppWithPriceAndState(t, true)
				if _, err := app.store.SyncKeys([]string{testAPIKey}, false); err != nil {
					t.Fatal(err)
				}
				if _, err := app.store.CreatePlanWithBindings(billing.Plan{
					ID: "p", Name: "Plan", Windows: []billing.QuotaWindow{{Name: "Daily", Amount: 10, TokenLimit: 10000, RequestLimit: 10, PeriodSeconds: 86400}},
				}, []string{flowScope()}); err != nil {
					t.Fatal(err)
				}
				publishRawUsage(t, app, `{"Provider":"openai","ExecutorType":"plugin:test","Model":"gpt-5.5","Alias":"gpt-5.5",
					"APIKey":"`+testAPIKey+`","RequestedAt":"`+app.store.Now().Format(time.RFC3339Nano)+`","TTFT":250000000,`+
					fields+test.outcome+`,"Detail":{`+measurements+test.tokens+`}}`)
				entries := requestEventEntries(t, app)
				if len(entries) != 1 {
					t.Fatalf("entries = %+v", entries)
				}
				keys := app.store.KeyViews()
				if len(keys) != 1 || len(keys[0].Windows) != 1 {
					t.Fatalf("keys = %+v", keys)
				}
				return app, statePath, entries[0], keys[0].Windows[0].Dimensions
			}

			_, _, legacy, legacyQuota := handle("", "")
			if legacy.Execution == nil || legacy.Execution.Generate != nil || legacy.Execution.SelectionID != "" || legacy.Execution.Measurements != nil {
				t.Fatalf("legacy execution = %+v", legacy.Execution)
			}
			if raw := string(mustMarshal(t, legacy)); strings.Contains(raw, `"generate"`) || strings.Contains(raw, `"selection_id"`) || strings.Contains(raw, `"measurements"`) {
				t.Fatalf("legacy event reports absent fields: %s", raw)
			}

			_, _, malformed, malformedQuota := handle(`"Generate":"yes","SelectionID":7,`, `"measurements":{"name":"test:credits"},`)
			if malformed.Execution.Generate != nil || malformed.Execution.SelectionID != "" || malformed.Execution.Measurements != nil {
				t.Fatalf("malformed execution = %+v", malformed.Execution)
			}

			app, statePath, entry, quota := handle(`"Generate":false,"SelectionID":"`+testSelectionID+`",`,
				`"measurements":[{"name":"test:credits","value":1.25,"unit":"credits"}],`)
			for _, other := range []struct {
				row   billing.RequestEventRow
				quota []billing.QuotaBalance
			}{{legacy, legacyQuota}, {malformed, malformedQuota}} {
				if !reflect.DeepEqual(quota, other.quota) || !reflect.DeepEqual(entry.Cost, other.row.Cost) || entry.AccountingQuality != other.row.AccountingQuality ||
					entry.TTFTMS != 250 || other.row.TTFTMS != 250 || entry.Failed != other.row.Failed {
					t.Fatalf("optional fields changed billing: %+v, want %+v", entry, other.row)
				}
			}

			account := callAccount(t, app, routeEvents, testAPIKey, nil)
			var accountView billing.RequestEventView
			if err := json.Unmarshal(account.Body, &accountView); err != nil || len(accountView.Entries) != 1 || accountView.Entries[0].Execution == nil {
				t.Fatalf("account events = %s, err = %v", account.Body, err)
			}
			for _, private := range []string{`"generate"`, `"selection_id"`, `"measurements"`, testSelectionID, "test:credits"} {
				if strings.Contains(string(account.Body), private) {
					t.Fatalf("account events expose %s: %s", private, account.Body)
				}
			}

			app.Shutdown()
			reopened := newTestApp(t)
			t.Cleanup(reopened.Shutdown)
			raw, err := reopened.HandleMethod(MethodPluginRegister, mustMarshal(t, LifecycleRequest{
				ConfigYAML: []byte("enabled: true\nstate_file: \"" + statePath + "\"\n"),
			}))
			if err != nil {
				t.Fatal(err)
			}
			decodeResult(t, raw, nil)
			var view billing.RequestEventView
			callOK(t, reopened, http.MethodGet, routeEvents, nil, nil, http.StatusOK, &view)
			if len(view.Entries) != 1 || view.Entries[0].Execution == nil {
				t.Fatalf("administrator events = %+v", view)
			}
			execution := view.Entries[0].Execution
			if execution.Generate == nil || *execution.Generate || execution.SelectionID != testSelectionID ||
				!reflect.DeepEqual(execution.Measurements, []billing.UsageMeasurement{{Name: "test:credits", Value: 1.25, Unit: "credits"}}) {
				t.Fatalf("persisted execution = %+v", execution)
			}
		})
	}
}

func TestUsageMeasurementsKeepOnlyValidItems(t *testing.T) {
	long := strings.Repeat("a", 128)
	for _, test := range []struct {
		name, json string
		want       []billing.UsageMeasurement
	}{
		{"absent", ``, nil},
		{"null", `null`, nil},
		{"empty", `[]`, nil},
		{"not an array", `"test:credits"`, nil},
		{"finite values", `[{"name":"test:zero","value":0},{"name":"test:negative","value":-2.5,"unit":""},{"name":"test:big","value":1e300,"unit":null}]`,
			[]billing.UsageMeasurement{{Name: "test:zero"}, {Name: "test:negative", Value: -2.5}, {Name: "test:big", Value: 1e300}}},
		{"invalid values", `[{"name":"test:a"},{"name":"test:b","value":null},{"name":"test:c","value":"1"},{"name":"test:d","value":1e999},{"name":"test:e","value":true},null,7,
			{"name":"test:ok","value":1}]`, []billing.UsageMeasurement{{Name: "test:ok", Value: 1}}},
		{"last valid duplicate", `[{"name":"test:a","value":1,"unit":"x"},{"name":"test:b","value":2},{"name":"test:a","value":3,"unit":"y"},{"name":"test:a","value":null}]`,
			[]billing.UsageMeasurement{{Name: "test:a", Value: 3, Unit: "y"}, {Name: "test:b", Value: 2}}},
		{"names", `[{"name":"credits","value":1},{"name":":credits","value":1},{"name":"test:","value":1},{"name":"-test:a","value":1},{"name":"té:a","value":1},
			{"name":"test:a:b","value":1},{"name":"test:a b","value":1},{"name":"test:a\u0007","value":1},{"name":"test:.a","value":1},{"name":"test:a.","value":1},
			{"name":"test:a..b","value":1},{"name":"` + long + `a:a","value":1},{"name":"test:` + long + `a","value":1},
			{"name":"t.e_s-t:积分.已用","value":1},{"name":"` + long + `:` + long + `","value":2}]`,
			[]billing.UsageMeasurement{{Name: "t.e_s-t:积分.已用", Value: 1}, {Name: long + ":" + long, Value: 2}}},
		{"units", `[{"name":"test:a","value":1,"unit":"` + long[:65] + `"},{"name":"test:b","value":1,"unit":"a\nb"},{"name":"test:c","value":1,"unit":3},
			{"name":"test:d","value":1,"unit":"` + long[:64] + `"}]`, []billing.UsageMeasurement{{Name: "test:d", Value: 1, Unit: long[:64]}}},
		{"secrets", `[{"name":"test:` + testAPIKey + `","value":1},{"name":"test:a","value":1,"unit":"` + testAPIKey + `"},
			{"name":"test:used-opaque-upstream-secret","value":1},{"name":"test:b","value":1,"unit":"OPAQUE-upstream-secret"},
			{"name":"test:sk-other","value":1},{"name":"test:c","value":1,"unit":"Bearer abc"},
			{"name":"test:task-credits","value":1,"unit":"disk-tokens"}]`,
			[]billing.UsageMeasurement{{Name: "test:task-credits", Value: 1, Unit: "disk-tokens"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := UsageRecord{APIKey: testAPIKey, AuthType: "api_key", Source: "opaque-upstream-secret",
				Detail: UsageDetail{Measurements: json.RawMessage(test.json)}}
			if got := record.measurements(); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("measurements = %+v, want %+v", got, test.want)
			}
		})
	}

	var items []map[string]any
	for i := range 40 {
		items = append(items, map[string]any{"name": "test:m" + strconv.Itoa(i), "value": i})
	}
	record := UsageRecord{Detail: UsageDetail{Measurements: mustJSONRaw(t, items)}}
	if got := record.measurements(); len(got) != 32 || got[31].Name != "test:m31" {
		t.Fatalf("measurement count = %d", len(got))
	}
	// A source naming the plugin itself is not a secret.
	record = UsageRecord{ExecutorType: "plugin:sample-plugin", AuthType: "oauth", Source: "sample-plugin",
		Detail: UsageDetail{Measurements: json.RawMessage(`[{"name":"sample-plugin:credits","value":1}]`)}}
	if got := record.measurements(); len(got) != 1 {
		t.Fatalf("plugin measurements = %+v", got)
	}
}

func TestUsageSelectionIDAcceptsOnlyUUIDs(t *testing.T) {
	for _, test := range []struct{ raw, apiKey, want string }{
		{`"` + testSelectionID + `"`, testAPIKey, testSelectionID},
		{`"` + strings.ToUpper(testSelectionID) + `"`, testAPIKey, strings.ToUpper(testSelectionID)},
		{`"` + testSelectionID + `"`, testSelectionID, ""},
		{`"` + strings.ReplaceAll(testSelectionID, "-", "") + `"`, testAPIKey, ""},
		{`"{` + testSelectionID + `}"`, testAPIKey, ""},
		{`"` + testSelectionID + `\n"`, testAPIKey, ""},
		{`"sk-dummy-selection"`, testAPIKey, ""},
		{`null`, testAPIKey, ""},
		{`{}`, testAPIKey, ""},
		{``, testAPIKey, ""},
	} {
		record := UsageRecord{APIKey: test.apiKey, SelectionID: json.RawMessage(test.raw)}
		if got := record.selectionID(); got != test.want {
			t.Errorf("selection ID from %s = %q, want %q", test.raw, got, test.want)
		}
	}
}

func TestUsageAccountNeverStoresUntrustedSources(t *testing.T) {
	app := newTestApp(t)
	app.SetHostCaller(authFileHost(`[
		{"auth_index":"file","name":"codex-team.json","path":"/auths/codex-team.json"},
		{"auth_index":"api-key-file","name":"private-title.json","path":"/auths/private-title.json","account_type":"api_key"},
		{"auth_index":"source-file","name":"opaque-upstream-secret.json","path":"/auths/opaque-upstream-secret.json"},
		{"auth_index":"project-file","name":"vertex.json","path":"/auths/vertex.json","project_id":"project-one"},
		{"auth_index":"key-project","name":"vertex.json","path":"/auths/vertex.json","project_id":"sk-disguised"},
		{"auth_index":"caller-project","name":"vertex.json","path":"/auths/vertex.json","project_id":"project-opaque-caller-key"}
	]`))
	const secret = "opaque-upstream-secret"
	const callerKey = "opaque-caller-key"
	for _, test := range []struct {
		name, authType, executor, source, index, want string
	}{
		{"caller key as account", "oauth", "CodexExecutor", callerKey, "file", "codex-team"},
		{"caller key inside an account", "oauth", "CodexExecutor", "team " + callerKey, "file", "codex-team"},
		{"caller key inside a project", "oauth", "GeminiExecutor", "", "caller-project", ""},
		{"caller key inside an unknown type's project", "", "GeminiExecutor", "project-" + callerKey, "caller-project", ""},
		{"caller key inside a plugin email", "oauth", "plugin:test", callerKey + "@example.com", "file", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := UsageRecord{APIKey: callerKey, AuthType: test.authType, ExecutorType: test.executor, Source: test.source, AuthIndex: test.index}
			if got := app.usageAccount(record); got != test.want {
				t.Fatalf("account = %q, want %q", got, test.want)
			}
		})
	}
	for _, test := range []struct {
		name, authType, executor, source, index, want string
	}{
		{"apikey", "apikey", "CodexExecutor", secret, "file", "opaque…cret"},
		{"api_key", "api_key", "CodexExecutor", secret, "file", "opaque…cret"},
		{"api-key", " API-Key ", "CodexExecutor", secret, "file", "opaque…cret"},
		{"plugin api key", "api_key", "plugin:test", secret, "file", "opaque…cret"},
		{"API key without a source", "api_key", "plugin:test", "", "file", ""},
		{"API key reporting the caller's key", "api_key", "plugin:test", testAPIKey, "file", ""},
		{"built-in email", "oauth", "CodexExecutor", "user@example.com", "file", "user@example.com"},
		{"built-in account name", "oauth", "GeminiExecutor", "project-one", "file", "project-one"},
		{"built-in without an account", "oauth", "CodexExecutor", testAPIKey, "file", "codex-team"},
		{"built-in account holding a key", "oauth", "CodexExecutor", "sk-disguised", "file", "codex-team"},
		{"built-in account embedding a key", "oauth", "CodexExecutor", "team sk-disguised-upstream-key", "file", "codex-team"},
		{"built-in account and project holding a key", "oauth", "GeminiExecutor", "sk-disguised", "key-project", ""},
		{"unknown type with a key as project", "", "GeminiVertexExecutor", "", "key-project", ""},
		{"built-in email with a key-like prefix", "oauth", "CodexExecutor", "sk-ops@example.com", "file", "sk-ops@example.com"},
		{"built-in project with a key-like part", "oauth", "GeminiExecutor", "acme-sk-prod", "file", "acme-sk-prod"},
		{"built-in project file", "oauth", "GeminiExecutor", "", "project-file", "project-one"},
		{"built-in API key file", "oauth", "CodexExecutor", "", "api-key-file", ""},
		{"plugin email", "oauth", "plugin:test", "user@example.com", "file", "user@example.com"},
		{"plugin text", "oauth", "plugin:test", secret, "file", ""},
		{"plugin display address", "oauth", "plugin:test", "Key <user@example.com>", "file", ""},
		{"plugin email holding a key", "oauth", "plugin:test", testAPIKey + "@example.com", "file", ""},
		{"plugin without a source", "oauth", "Plugin:Test", "", "api-key-file", ""},
		{"unknown type", "session", "CodexExecutor", secret, "missing", ""},
		{"unknown type with a file", "session", "CodexExecutor", secret, "file", "codex-team"},
		{"unknown type with an API key file", "session", "CodexExecutor", secret, "api-key-file", ""},
		{"unknown type with the source as title", "", "CodexExecutor", secret, "source-file", ""},
		{"unknown type with a confirmed project", "", "GeminiVertexExecutor", "project-one", "project-file", "project-one"},
		{"unknown plugin type", "session", "plugin:test", "user@example.com", "file", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := UsageRecord{APIKey: testAPIKey, AuthType: test.authType, ExecutorType: test.executor, Source: test.source, AuthIndex: test.index}
			if got := app.usageAccount(record); got != test.want {
				t.Fatalf("account = %q, want %q", got, test.want)
			}
		})
	}
}

func TestUsageBreakdownOptionalDetails(t *testing.T) {
	count := func(value int64) *int64 { return &value }
	for _, test := range []struct {
		name         string
		json         string
		want         billing.TokenDetail
		inconsistent bool
	}{
		{name: "absent", json: `{}`},
		{name: "null", json: `{"CacheCreation5mTokens":null,"CacheCreation1hTokens":null,"ImageInputTokens":null,"CachedImageTokens":null,"CachedTextTokens":null,"ImageOutputTokens":null}`},
		{
			name: "zero", json: `{
				"CacheCreation5mTokens":0,"CacheCreation1hTokens":0,
				"ImageInputTokens":0,"CachedImageTokens":0,"ImageOutputTokens":0
			}`,
			want: billing.TokenDetail{CacheWrite5mTokens: count(0), CacheWrite1hTokens: count(0), ImageInputTokens: count(0), ImageCacheReadTokens: count(0), ImageOutputTokens: count(0)},
		},
		{
			name: "image and TTL subsets", json: `{
				"CacheCreation5mTokens":5,"CacheCreation1hTokens":15,
				"ImageInputTokens":70,"CachedImageTokens":30,"ImageOutputTokens":8
			}`,
			want: billing.TokenDetail{CacheWrite5mTokens: count(5), CacheWrite1hTokens: count(15), ImageInputTokens: count(40), ImageCacheReadTokens: count(30), ImageOutputTokens: count(8)},
		},
		{
			name: "known text cache", json: `{"ImageInputTokens":50,"CachedTextTokens":40}`,
			want: billing.TokenDetail{ImageInputTokens: count(50), ImageCacheReadTokens: count(0)},
		},
		{
			name: "unknown image cache", json: `{"ImageInputTokens":50,"ImageOutputTokens":8}`,
			want: billing.TokenDetail{ImageOutputTokens: count(8)},
		},
		{
			name: "partial TTL", json: `{"CacheCreation5mTokens":5,"CacheCreation1hTokens":10}`,
			want: billing.TokenDetail{CacheWrite5mTokens: count(5), CacheWrite1hTokens: count(10)},
		},
		{name: "negative details", json: `{"CacheCreation5mTokens":-1,"ImageInputTokens":-1,"CachedImageTokens":0,"ImageOutputTokens":-1}`},
		{name: "overlapping subsets", json: `{"CacheCreation5mTokens":11,"CacheCreation1hTokens":10,"ImageInputTokens":20,"CachedImageTokens":21,"ImageOutputTokens":9}`},
		{name: "exceeds parents", json: `{"ImageInputTokens":81,"CachedImageTokens":0}`},
		{name: "cached image exceeds parent", json: `{"ImageInputTokens":50,"CachedImageTokens":41}`},
		{name: "overflowing TTL", json: `{"CacheCreation5mTokens":9223372036854775807,"CacheCreation1hTokens":9223372036854775807}`},
		{
			name: "audio and image mixed", json: `{"ImageInputTokens":40,"CachedImageTokens":10,"AudioInputTokens":35,"CachedAudioTokens":15,"ImageOutputTokens":3,"AudioOutputTokens":5}`,
			want: billing.TokenDetail{
				ImageInputTokens: count(30), ImageCacheReadTokens: count(10), ImageOutputTokens: count(3),
				AudioInputTokens: count(20), AudioCacheReadTokens: count(15), AudioOutputTokens: count(5),
			},
		},
		{
			name: "audio cache inferred from text and image cache", json: `{"CachedTextTokens":25,"ImageInputTokens":30,"CachedImageTokens":15,"AudioInputTokens":20}`,
			want: billing.TokenDetail{
				ImageInputTokens: count(15), ImageCacheReadTokens: count(15),
				AudioInputTokens: count(20), AudioCacheReadTokens: count(0),
			},
		},
		{
			name: "malformed audio preserves image", json: `{"ImageInputTokens":50,"CachedTextTokens":40,"AudioInputTokens":"bad","CachedAudioTokens":true,"AudioOutputTokens":{}}`,
			want: billing.TokenDetail{ImageInputTokens: count(50), ImageCacheReadTokens: count(0)},
		},
		{name: "inconsistent parent", inconsistent: true, json: `{"TotalTokens":1,"ImageOutputTokens":8}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			detail := UsageDetail{InputTokens: 140, CacheReadTokens: 40, CacheCreationTokens: 20, OutputTokens: 10, ReasoningTokens: 2}
			if err := json.Unmarshal([]byte(test.json), &detail); err != nil {
				t.Fatal(err)
			}
			got := usageBreakdown(UsageRecord{Provider: "codex", Detail: detail})
			quality := billing.TokenAccountingComplete
			if test.inconsistent {
				quality = billing.TokenAccountingInconsistent
			}
			if got.Quality != quality || !got.Valid() || !reflect.DeepEqual(got.Detail, test.want) {
				t.Fatalf("breakdown = %+v, want quality %s and detail %+v", got, quality, test.want)
			}
		})
	}
}
