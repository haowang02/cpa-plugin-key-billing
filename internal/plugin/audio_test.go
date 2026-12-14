package plugin

import (
	"encoding/json"
	"math"
	"net/http"
	"reflect"
	"testing"
	"time"

	"cpa-key-billing/internal/billing"
)

func TestAudioUsageDetailsParsing(t *testing.T) {
	count := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		name string
		base UsageDetail
		json string
		want billing.TokenDetail
	}{
		{
			name: "absent",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{}`,
		},
		{
			name: "null",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"AudioInputTokens":null,"CachedAudioTokens":null,"AudioOutputTokens":null}`,
		},
		{
			name: "explicit zero with cache",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"AudioInputTokens":0,"CachedAudioTokens":0,"AudioOutputTokens":0}`,
			want: billing.TokenDetail{AudioInputTokens: count(0), AudioCacheReadTokens: count(0), AudioOutputTokens: count(0)},
		},
		{
			name: "zero cache read infers zero cached audio",
			base: UsageDetail{InputTokens: 100, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"AudioInputTokens":40,"AudioOutputTokens":6}`,
			want: billing.TokenDetail{AudioInputTokens: count(40), AudioCacheReadTokens: count(0), AudioOutputTokens: count(6)},
		},
		{
			name: "ambiguous cached audio omitted while audio output kept",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"AudioInputTokens":50,"CachedTextTokens":20,"ImageInputTokens":30,"CachedImageTokens":10,"AudioOutputTokens":6}`,
			want: billing.TokenDetail{ImageInputTokens: count(20), ImageCacheReadTokens: count(10), AudioOutputTokens: count(6)},
		},
		{
			name: "text plus audio cache infers zero cached image",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"CachedTextTokens":25,"AudioInputTokens":30,"CachedAudioTokens":15,"ImageInputTokens":50}`,
			want: billing.TokenDetail{
				ImageInputTokens: count(50), ImageCacheReadTokens: count(0),
				AudioInputTokens: count(15), AudioCacheReadTokens: count(15),
			},
		},
		{
			name: "audio output capped at non-reasoning output",
			base: UsageDetail{InputTokens: 100, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"AudioOutputTokens":9}`,
		},
		{
			name: "negative audio details ignored",
			base: UsageDetail{InputTokens: 100, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"AudioInputTokens":-1,"CachedAudioTokens":0,"AudioOutputTokens":-1}`,
		},
		{
			name: "cached audio exceeding audio input ignored",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"AudioInputTokens":20,"CachedAudioTokens":21}`,
		},
		{
			name: "cached text plus cached audio exceeding cache read ignored",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"CachedTextTokens":30,"AudioInputTokens":40,"CachedAudioTokens":20}`,
		},
		{
			name: "image plus audio exceeding uncached parent omits both",
			base: UsageDetail{InputTokens: 100, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"ImageInputTokens":70,"AudioInputTokens":40,"ImageOutputTokens":3,"AudioOutputTokens":4}`,
			want: billing.TokenDetail{ImageOutputTokens: count(3), AudioOutputTokens: count(4)},
		},
		{
			name: "image plus audio exceeding non-reasoning output omits both",
			base: UsageDetail{InputTokens: 100, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"ImageInputTokens":30,"AudioInputTokens":20,"ImageOutputTokens":5,"AudioOutputTokens":4}`,
			want: billing.TokenDetail{
				ImageInputTokens: count(30), ImageCacheReadTokens: count(0),
				AudioInputTokens: count(20), AudioCacheReadTokens: count(0),
			},
		},
		{
			name: "malformed json types and int64 overflow do not fail unmarshal or lose image",
			base: UsageDetail{InputTokens: 100, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"ImageInputTokens":30,"AudioInputTokens":9223372036854775808,"CachedAudioTokens":1.5,"AudioOutputTokens":"bad"}`,
			want: billing.TokenDetail{ImageInputTokens: count(30), ImageCacheReadTokens: count(0)},
		},
		{
			name: "isolated cached audio without audio input does not infer image cache",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"CachedTextTokens":25,"CachedAudioTokens":15,"ImageInputTokens":50}`,
		},
		{
			name: "isolated cached image without image input does not infer audio cache",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"CachedTextTokens":25,"CachedImageTokens":15,"AudioInputTokens":50}`,
		},
		{
			name: "negative cached image blocks audio cache inference",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"CachedTextTokens":40,"CachedImageTokens":-1,"AudioInputTokens":20}`,
		},
		{
			name: "image plus audio exceeding cache read omits both",
			base: UsageDetail{InputTokens: 140, CacheReadTokens: 40, OutputTokens: 10, ReasoningTokens: 2},
			json: `{"ImageInputTokens":40,"CachedImageTokens":25,"AudioInputTokens":30,"CachedAudioTokens":20}`,
		},
		{
			name: "max int64 image plus audio overflows safely",
			base: UsageDetail{InputTokens: math.MaxInt64, OutputTokens: 0},
			json: `{"ImageInputTokens":9223372036854775807,"AudioInputTokens":1}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail := tc.base
			if err := json.Unmarshal([]byte(tc.json), &detail); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			got := usageBreakdown(UsageRecord{Provider: "codex", ExecutorType: "CodexExecutor", Detail: detail})
			if got.Quality != billing.TokenAccountingComplete || !got.Valid() || !reflect.DeepEqual(got.Detail, tc.want) {
				t.Fatalf("breakdown = %+v, want detail %+v", got, tc.want)
			}
		})
	}
}

func TestUsageHandleToEventsMixedAudioAndImageBilling(t *testing.T) {
	app := newConfiguredApp(t)

	// Configure a custom price with text, image, and audio rates through the management API.
	callOK(t, app, http.MethodPut, routePrices, nil, map[string]any{
		"model_id":                "gpt-audio-mixed",
		"currency":                "USD",
		"input_per_1m":            2.0,
		"output_per_1m":           10.0,
		"cache_read_per_1m":       0.5,
		"cache_write_per_1m":      2.5,
		"image_input_per_1m":      8.0,
		"image_cache_read_per_1m": 2.0,
		"image_output_per_1m":     30.0,
		"audio_input_per_1m":      12.0,
		"audio_cache_read_per_1m": 3.0,
		"audio_output_per_1m":     40.0,
	}, http.StatusOK, nil)

	// Raw usage.handle payload with mixed text, image, audio, cache, and reasoning tokens.
	// Uncached: 250 text ($2) + 200 image ($8) + 150 audio ($12) = $0.0039
	// CacheRead: 150 text ($0.5) + 50 image ($2) + 100 audio ($3) = $0.000475
	// CacheWrite: 100 ($2.5) = $0.00025
	// Output: 200 text+reasoning ($10) + 100 image ($30) + 200 audio ($40) = $0.0130
	// Total: $0.017625
	publishRawUsage(t, app, `{
		"Provider":"codex","ExecutorType":"CodexExecutor","Model":"gpt-audio-mixed","Alias":"gpt-audio-mixed",
		"APIKey":"`+testAPIKey+`","RequestedAt":"`+app.store.Now().Format(time.RFC3339Nano)+`",
		"Detail":{
			"InputTokens":1000,"CacheReadTokens":300,"CacheCreationTokens":100,
			"OutputTokens":500,"ReasoningTokens":100,"TotalTokens":1500,
			"ImageInputTokens":250,"CachedImageTokens":50,"ImageOutputTokens":100,
			"AudioInputTokens":250,"CachedAudioTokens":100,"AudioOutputTokens":200
		}
	}`)

	var view billing.RequestEventView
	callOK(t, app, http.MethodGet, routeEvents, nil, nil, http.StatusOK, &view)
	if len(view.Entries) != 1 {
		t.Fatalf("entries = %+v", view.Entries)
	}
	cost := view.Entries[0].Cost
	if cost.UncachedInputTokens != 600 || cost.CacheReadTokens != 300 || cost.CacheWriteTokens != 100 || cost.BilledOutputTokens != 500 {
		t.Fatalf("parent tokens = %+v", cost)
	}
	if cost.AudioInputTokens == nil || *cost.AudioInputTokens != 150 ||
		cost.AudioCacheReadTokens == nil || *cost.AudioCacheReadTokens != 100 ||
		cost.AudioOutputTokens == nil || *cost.AudioOutputTokens != 200 ||
		cost.AppliedAudioInputPer1M != 12 || cost.AppliedAudioCacheReadPer1M != 3 || cost.AppliedAudioOutputPer1M != 40 {
		t.Fatalf("audio cost fields = %+v", cost)
	}
	assertCostClose(t, cost.AudioInput, 0.0018)
	assertCostClose(t, cost.AudioCacheRead, 0.0003)
	assertCostClose(t, cost.AudioOutput, 0.0080)
	assertCostClose(t, cost.UncachedInput, 0.0039)
	assertCostClose(t, cost.CacheRead, 0.000475)
	assertCostClose(t, cost.CacheWrite, 0.00025)
	assertCostClose(t, cost.Output, 0.0130)
	assertCostClose(t, cost.Total, 0.017625)

	// Verify malformed audio fields in raw usage.handle do not reject the record or lose billing.
	publishRawUsage(t, app, `{
		"Provider":"codex","ExecutorType":"CodexExecutor","Model":"gpt-audio-mixed","Alias":"gpt-audio-mixed",
		"APIKey":"`+testAPIKey+`","RequestedAt":"`+app.store.Now().Format(time.RFC3339Nano)+`",
		"Detail":{
			"InputTokens":100,"OutputTokens":50,"TotalTokens":150,
			"AudioInputTokens":"invalid","CachedAudioTokens":true,"AudioOutputTokens":{}
		}
	}`)
	callOK(t, app, http.MethodGet, routeEvents, nil, nil, http.StatusOK, &view)
	if len(view.Entries) != 2 {
		t.Fatalf("entries after malformed audio = %d, want 2", len(view.Entries))
	}
	assertCostClose(t, view.Entries[0].Cost.Total, (100*2+50*10)/1e6)
}
