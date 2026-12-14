package billing

import (
	"fmt"
	"testing"
)

const unpricedModel = "cpa-key-billing-test-unpriced-model"

func TestReferencePricesCarriesSingleLongContextTier(t *testing.T) {
	rule, known := MatchReferencePrice("gpt-5.6-sol", fixtureReferencePrices(t))
	if !known || rule.LongContext == nil || rule.LongContext.ThresholdInputTokens != 272000 ||
		rule.LongContext.InputPer1M != 10 || rule.LongContext.OutputPer1M != 45 {
		t.Fatalf("tiered default = %+v, known=%v", rule, known)
	}
}

func TestParsedReferencePricesRejectsUnsupportedCosts(t *testing.T) {
	for _, cost := range []string{
		`{"input": 1}`,
		`{"input": 1, "output": 2, "cache_read": -1}`,
		`{"input": 1, "output": 2, "input_audio": -1}`,
		`{"input": 1, "output": 2, "output_audio": -0.5}`,
		`{"input": 1, "output": 2, "input_audio": 3, "reasoning": 5}`,
		`{"input": 1, "output": 2, "tiers": [{"input": 3, "output": 4, "tier": {"type": "other", "size": 100}}]}`,
		`{"input": 1, "output": 2, "tiers": [{"input": 3, "output": 4, "tier": {"type": "context", "size": 0}}]}`,
		`{"input": 1, "output": 2, "tiers": [{"input": 3, "output": 4, "reasoning": 5, "tier": {"type": "context", "size": 100}}]}`,
		`{"input": 1, "output": 2, "input_audio": 3, "tiers": [{"input": 3, "output": 4, "tier": {"type": "context", "size": 100}}]}`,
		`{"input": 1, "output": 2, "input_audio": 3, "tiers": [{"input": 2, "output": 4, "input_audio": 6, "tier": {"type": "context", "size": 100}}]}`,
		`{"input": 1, "output": 2, "output_audio": 8, "tiers": [{"input": 2, "output": 4, "output_audio": 12, "tier": {"type": "context", "size": 100}}]}`,
		`{"input": 1, "output": 2, "tiers": [{"input": 2, "output": 4, "input_audio": 1, "tier": {"type": "context", "size": 100}}]}`,
		`{"input": 1, "output": 2, "tiers": [{"input": 2, "output": 4, "output_audio": 6, "tier": {"type": "context", "size": 100}}]}`,
		`{"input": 1, "output": 2, "input_audio": 3, "tiers": [{"input": 2, "output": 4, "input_audio": -1, "tier": {"type": "context", "size": 100}}]}`,
		`{"input": 1, "output": 2, "tiers": [
            {"input": 3, "output": 4, "tier": {"type": "context", "size": 100}},
            {"input": 5, "output": 6, "tier": {"type": "context", "size": 200}}
        ]}`,
	} {
		raw := fmt.Sprintf(`{
            "models": {"maker/chat": {}},
            "providers": {
                "maker": {"models": {"chat": {"cost": %s}}},
                "reseller": {"models": {"chat": {"cost": {"input": 1, "output": 2}}}}
            }
        }`, cost)
		prices, err := parseModelsDevPrices([]byte(raw))
		if err != nil || len(prices) != 2 || !prices[0].IsCanonical || prices[0].PriceRates != nil {
			t.Fatalf("unsupported cost %s lost its canonical entry: %+v, %v", cost, prices, err)
		}
		if price, found := MatchReferencePrice("chat", prices); found {
			t.Fatalf("unsupported cost %s selected reseller rates: %+v", cost, price)
		}
		if price, found := matchReferenceEntries(referenceEntries(prices, referencePriceKeys("chat", "chat"))); found {
			t.Fatalf("unsupported cost %s matched even with audio enabled: %+v", cost, price)
		}
	}
}

func fixtureReferencePrices(t *testing.T) []ReferencePrice {
	t.Helper()
	prices, err := parseModelsDevPrices(referencePricesJSON(t))
	if err != nil {
		t.Fatal(err)
	}
	return prices
}

func TestParsedReferencePricesPreservesProviderModelIdentity(t *testing.T) {
	raw := []byte(`{
        "models": {"maker/Family/Chat": {}, "maker/unsupported": {}},
        "providers": {
            "maker": {"id": "maker", "models": {
                "Family/Chat": {"id": "Family/Chat", "cost": {"input": 2, "output": 4}},
                "unsupported": {"id": "unsupported", "cost": {"input": 2, "output": 4, "reasoning": 9}},
                "priced": {"id": "priced", "cost": {"input": 0, "output": 0}},
                "unknown": {"id": "unknown"}
            }},
            "reseller": {"id": "reseller", "models": {
                "Family/Chat": {"id": "Family/Chat", "cost": {"input": 5, "output": 10}},
                "unsupported": {"id": "unsupported", "cost": {"input": 1, "output": 2}},
                "literal*": {"id": "literal*", "cost": {"input": 3, "output": 6}}
            }}
        }
    }`)
	prices, err := parseModelsDevPrices(raw)
	if err != nil || len(prices) != 7 {
		t.Fatalf("reference price rows=%+v err=%v", prices, err)
	}
	ids := map[string]bool{}
	for _, price := range prices {
		identity := price.ProviderID + "/" + price.ModelID
		if ids[identity] || price.ModelID == "Chat" || price.ModelID == "family/chat" {
			t.Fatalf("identity merged, rewritten or synthesized: %+v", price)
		}
		ids[identity] = true
	}
	for _, test := range []struct {
		model    string
		provider string
		found    bool
		input    float64
	}{
		{"Chat", "maker", true, 2},
		{"FAMILY/CHAT", "maker", true, 2},
		{"reseller/Family/Chat", "maker", true, 2},
		{"unsupported", "", false, 0},
		{"unknown", "", false, 0},
		{"priced", "maker", true, 0},
		{"literal-other", "", false, 0},
		{"literal*", "reseller", true, 3},
	} {
		price, found := MatchReferencePrice(test.model, prices)
		if found != test.found || (found && (price.ProviderID != test.provider || price.InputPer1M != test.input)) {
			t.Fatalf("lookup %q: %+v found=%t", test.model, price, found)
		}
	}
}

func TestParsedReferencePricesAudioRates(t *testing.T) {
	raw := []byte(`{
		"models": {
			"maker/audio-both": {},
			"maker/audio-zero": {},
			"maker/audio-same": {},
			"maker/audio-all-zero": {},
			"maker/audio-tiered-same": {},
			"maker/audio-tiered-static": {},
			"maker/audio-tiered-base-match": {},
			"maker/audio-tiered-zero": {}
		},
		"providers": {
			"maker": {"id": "maker", "models": {
				"audio-both": {"id": "audio-both", "cost": {"input": 1, "output": 2, "cache_read": 0.25, "input_audio": 3, "output_audio": 10}},
				"audio-zero": {"id": "audio-zero", "cost": {"input": 1, "output": 2, "input_audio": 0, "output_audio": 0}},
				"audio-same": {"id": "audio-same", "cost": {"input": 1, "output": 2, "input_audio": 1, "output_audio": 2}},
				"audio-all-zero": {"id": "audio-all-zero", "cost": {"input": 0, "output": 0, "input_audio": 0, "output_audio": 0}},
				"audio-tiered-same": {"id": "audio-tiered-same", "cost": {
					"input": 1, "output": 2, "input_audio": 1, "output_audio": 2,
					"tiers": [{"input": 2, "output": 4, "input_audio": 2, "output_audio": 4, "tier": {"type": "context", "size": 200000}}]
				}},
				"audio-tiered-static": {"id": "audio-tiered-static", "cost": {
					"input": 1, "output": 2, "cache_read": 0.25, "input_audio": 3, "output_audio": 10,
					"tiers": [{"input": 2, "output": 4, "cache_read": 0.5, "input_audio": 3, "output_audio": 10, "tier": {"type": "context", "size": 200000}}]
				}},
				"audio-tiered-base-match": {"id": "audio-tiered-base-match", "cost": {
					"input": 1, "output": 2, "input_audio": 1,
					"tiers": [{"input": 2, "output": 4, "input_audio": 1, "tier": {"type": "context", "size": 200000}}]
				}},
				"audio-tiered-zero": {"id": "audio-tiered-zero", "cost": {
					"input": 1, "output": 2, "input_audio": 0,
					"tiers": [{"input": 2, "output": 4, "input_audio": 0, "tier": {"type": "context", "size": 200000}}]
				}}
			}},
			"reseller": {"id": "reseller", "models": {
				"audio-both": {"id": "audio-both", "cost": {"input": 1, "output": 2}}
			}}
		}
	}`)
	prices, err := parseModelsDevPrices(raw)
	if err != nil {
		t.Fatalf("parseModelsDevPrices: %v", err)
	}
	assertOptRate := func(t *testing.T, label string, got, want *float64) {
		t.Helper()
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Fatalf("%s = %v, want %v", label, got, want)
		}
	}
	for _, tc := range []struct {
		model        string
		audioIn      *float64
		audioOut     *float64
		wantDefault  bool
		wantTiered   bool
		wantCacheIn  *float64
		wantTierRead *float64
	}{
		{model: "audio-both", audioIn: float64Ptr(3), audioOut: float64Ptr(10), wantDefault: false, wantCacheIn: float64Ptr(0.25)},
		{model: "audio-zero", audioIn: float64Ptr(0), audioOut: float64Ptr(0), wantDefault: false},
		{model: "audio-same", wantDefault: true},
		{model: "audio-all-zero", wantDefault: true},
		{model: "audio-tiered-same", wantDefault: true, wantTiered: true},
		{model: "audio-tiered-static", audioIn: float64Ptr(3), audioOut: float64Ptr(10), wantDefault: false, wantTiered: true, wantCacheIn: float64Ptr(0.25), wantTierRead: float64Ptr(0.5)},
		{model: "audio-tiered-base-match", audioIn: float64Ptr(1), wantDefault: false, wantTiered: true},
		{model: "audio-tiered-zero", audioIn: float64Ptr(0), wantDefault: false, wantTiered: true},
	} {
		t.Run(tc.model, func(t *testing.T) {
			entries := referenceEntries(prices, referencePriceKeys(tc.model, tc.model))
			if _, found := MatchReferencePrice(tc.model, prices); found != tc.wantDefault {
				t.Fatalf("default MatchReferencePrice(%q) found=%t, want %t", tc.model, found, tc.wantDefault)
			}
			matched, found := matchReferenceEntries(entries)
			if !found || matched.ProviderID != "maker" || matched.PriceRates == nil {
				t.Fatalf("matchReferenceEntries(%q) = %+v, found=%t", tc.model, matched, found)
			}
			assertOptRate(t, "AudioInputPer1M", matched.AudioInputPer1M, tc.audioIn)
			assertOptRate(t, "AudioCacheReadPer1M", matched.AudioCacheReadPer1M, nil)
			assertOptRate(t, "AudioOutputPer1M", matched.AudioOutputPer1M, tc.audioOut)
			assertOptRate(t, "CacheReadPer1M", matched.CacheReadPer1M, tc.wantCacheIn)
			if (matched.LongContext != nil) != tc.wantTiered {
				t.Fatalf("LongContext = %+v, wantTiered=%t", matched.LongContext, tc.wantTiered)
			}
			if tc.wantTierRead != nil {
				assertOptRate(t, "LongContext.CacheReadPer1M", matched.LongContext.CacheReadPer1M, tc.wantTierRead)
			}
		})
	}
}
