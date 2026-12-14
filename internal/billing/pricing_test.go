package billing

import (
	"math"
	"reflect"
	"testing"
)

const costEpsilon = 1e-12

func assertClose(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > costEpsilon {
		t.Fatalf("%s = %.12f, want %.12f", label, got, want)
	}
}

func floatPtr(v float64) *float64 { return &v }

func TestCustomPriceRejectsNonFiniteRates(t *testing.T) {
	infinite := math.Inf(1)
	for _, rule := range []CustomPrice{
		{ModelID: "m", PriceRates: PriceRates{InputPer1M: math.NaN()}},
		{ModelID: "m", PriceRates: PriceRates{OutputPer1M: infinite}},
		{ModelID: "m", PriceRates: PriceRates{CacheReadPer1M: &infinite}},
		{ModelID: "m", PriceRates: PriceRates{ImageInputPer1M: floatPtr(math.NaN())}},
		{ModelID: "m", PriceRates: PriceRates{ImageCacheReadPer1M: floatPtr(-1)}},
		{ModelID: "m", PriceRates: PriceRates{ImageOutputPer1M: &infinite}},
		{ModelID: "m", PriceRates: PriceRates{AudioInputPer1M: floatPtr(math.NaN())}},
		{ModelID: "m", PriceRates: PriceRates{AudioCacheReadPer1M: floatPtr(-1)}},
		{ModelID: "m", PriceRates: PriceRates{AudioOutputPer1M: &infinite}},
		{ModelID: "m", PriceRates: PriceRates{LongContext: &LongContextPrice{ThresholdInputTokens: 1, InputPer1M: infinite}}},
	} {
		if rule.Validate() == nil {
			t.Fatalf("invalid price accepted: %+v", rule)
		}
	}
}

func completeBreakdown(uncached, cacheRead, cacheWrite, output, reasoning int64) TokenBreakdown {
	return TokenBreakdown{
		Quality:     TokenAccountingComplete,
		TotalTokens: uncached + cacheRead + cacheWrite + output,
		Input: TokenInputBreakdown{
			TotalTokens:      uncached + cacheRead + cacheWrite,
			UncachedTokens:   uncached,
			CacheReadTokens:  cacheRead,
			CacheWriteTokens: cacheWrite,
		},
		Output: TokenOutputBreakdown{
			TotalTokens:        output,
			NonReasoningTokens: output - reasoning,
			ReasoningTokens:    reasoning,
		},
	}
}

func TestCanonicalBreakdownValidation(t *testing.T) {
	valid := completeBreakdown(500, 400, 100, 500, 200)
	if !valid.Valid() || !valid.Billable() {
		t.Fatalf("valid breakdown rejected: %+v", valid)
	}
	invalid := valid
	invalid.Input.TotalTokens++
	if invalid.Valid() || invalid.Billable() {
		t.Fatalf("invalid breakdown accepted: %+v", invalid)
	}
	for _, detail := range []TokenDetail{
		{CacheWrite5mTokens: int64Ptr(100), CacheWrite1hTokens: int64Ptr(1)},
		{ImageInputTokens: int64Ptr(501)},
		{ImageCacheReadTokens: int64Ptr(-1)},
		{ImageOutputTokens: int64Ptr(301)},
	} {
		invalid := valid
		invalid.Detail = detail
		if invalid.Valid() || invalid.Billable() {
			t.Fatalf("invalid subsets accepted: %+v", detail)
		}
	}
	unclassified := TokenBreakdown{
		Quality:            TokenAccountingUnclassified,
		TotalTokens:        10,
		UnclassifiedTokens: 10,
	}
	if !unclassified.Valid() || unclassified.Billable() {
		t.Fatalf("unclassified breakdown state is wrong: %+v", unclassified)
	}
}

func TestComputeCostUsesCanonicalBucketsExactlyOnce(t *testing.T) {
	price := Price{InputPer1M: 1, OutputPer1M: 2, CacheReadPer1M: 0.1, CacheWritePer1M: 1.25}
	cost := ComputeCost(price, completeBreakdown(500, 400, 100, 500, 200))
	if cost.UncachedInputTokens != 500 || cost.CacheReadTokens != 400 || cost.CacheWriteTokens != 100 || cost.BilledOutputTokens != 500 {
		t.Fatalf("cost buckets = %+v", cost)
	}
	if cost.Tiered || cost.LongContext || cost.ThresholdInputTokens != 0 ||
		cost.AppliedInputPer1M != 1 || cost.AppliedOutputPer1M != 2 ||
		cost.AppliedCacheReadPer1M != 0.1 || cost.AppliedCacheWritePer1M != 1.25 {
		t.Fatalf("non-tiered applied pricing = %+v", cost)
	}
	assertClose(t, "Total", cost.Total, 0.0005+0.00004+0.000125+0.001)
}

func TestComputeCostAppliesLongContextRatesToWholeRequest(t *testing.T) {
	price := Price{
		InputPer1M: 5, OutputPer1M: 30, CacheReadPer1M: 0.5, CacheWritePer1M: 6.25,
		LongContext: &ResolvedLongContextPrice{
			ThresholdInputTokens: 272000,
			InputPer1M:           10, OutputPer1M: 45, CacheReadPer1M: 1, CacheWritePer1M: 12.5,
		},
	}
	short := ComputeCost(price, completeBreakdown(200000, 72000, 0, 20000, 0))
	if short.LongContext || !short.Tiered {
		t.Fatalf("threshold-equal request selected wrong tier: %+v", short)
	}
	assertClose(t, "short total", short.Total, 1+0.036+0.6)

	long := ComputeCost(price, completeBreakdown(228001, 72000, 0, 20000, 0))
	if !long.LongContext || long.ThresholdInputTokens != 272000 {
		t.Fatalf("long request selected wrong tier: %+v", long)
	}
	// The entire 300001 input and all output use long-context prices, not only
	// the single input token above the threshold.
	assertClose(t, "long total", long.Total, 2.28001+0.072+0.9)
	if long.AppliedInputPer1M != 10 || long.AppliedOutputPer1M != 45 {
		t.Fatalf("applied prices = %+v", long)
	}
}

func TestComputeCostRefusesInvalidOrUnclassifiedBreakdown(t *testing.T) {
	price := Price{InputPer1M: 1, OutputPer1M: 2, CacheReadPer1M: 0.1, CacheWritePer1M: 1.25}
	invalid := completeBreakdown(10, 0, 0, 5, 0)
	invalid.TotalTokens++
	if cost := ComputeCost(price, invalid); cost != (Cost{}) {
		t.Fatalf("invalid breakdown cost = %+v", cost)
	}
	unclassified := TokenBreakdown{Quality: TokenAccountingUnclassified, TotalTokens: 10, UnclassifiedTokens: 10}
	if cost := ComputeCost(price, unclassified); cost != (Cost{}) {
		t.Fatalf("unclassified breakdown cost = %+v", cost)
	}
}

func int64Ptr(value int64) *int64 { return &value }

func TestImageTokenPricing(t *testing.T) {
	price := ResolveBuiltinPrice("gpt-image-1.5")
	for _, test := range []struct {
		name      string
		breakdown TokenBreakdown
		detail    TokenDetail
		plain     bool
		amount    float64
	}{
		{
			name: "parent rates", breakdown: completeBreakdown(80, 0, 0, 1056, 0), plain: true,
			detail: TokenDetail{ImageInputTokens: int64Ptr(50), ImageCacheReadTokens: int64Ptr(0), ImageOutputTokens: int64Ptr(1056)},
			amount: (80*5 + 1056*10) / 1e6,
		},
		{
			name: "image generation", breakdown: completeBreakdown(80, 0, 0, 1056, 0),
			detail: TokenDetail{ImageInputTokens: int64Ptr(50), ImageCacheReadTokens: int64Ptr(0), ImageOutputTokens: int64Ptr(1056)},
			amount: (30*5 + 50*8 + 1056*32) / 1e6,
		},
		{
			name: "cached images and reasoning", breakdown: completeBreakdown(80, 40, 0, 10, 2),
			detail: TokenDetail{ImageInputTokens: int64Ptr(40), ImageCacheReadTokens: int64Ptr(30), ImageOutputTokens: int64Ptr(8)},
			amount: (40*5 + 40*8 + 10*1.25 + 30*2 + 2*10 + 8*32) / 1e6,
		},
		{
			name: "reported zero", breakdown: completeBreakdown(80, 0, 0, 10, 0),
			detail: TokenDetail{ImageInputTokens: int64Ptr(0), ImageCacheReadTokens: int64Ptr(0), ImageOutputTokens: int64Ptr(0)},
			amount: (80*5 + 10*10) / 1e6,
		},
		{name: "unreported", breakdown: completeBreakdown(80, 40, 0, 10, 0), amount: (80*5 + 40*1.25 + 10*10) / 1e6},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, b, want := price, test.breakdown, test.detail
			b.Detail = test.detail
			if test.plain {
				p.ImageInputPer1M, p.ImageCacheReadPer1M, p.ImageOutputPer1M = nil, nil, nil
				want = TokenDetail{}
			}
			cost := ComputeCost(p, b)
			if !reflect.DeepEqual(cost.ImageInputTokens, want.ImageInputTokens) ||
				!reflect.DeepEqual(cost.ImageCacheReadTokens, want.ImageCacheReadTokens) ||
				!reflect.DeepEqual(cost.ImageOutputTokens, want.ImageOutputTokens) {
				t.Fatalf("image counts = %+v", cost)
			}
			assertClose(t, "total", cost.Total, test.amount)
			if cost.UncachedInputTokens != b.Input.UncachedTokens || cost.CacheReadTokens != b.Input.CacheReadTokens || cost.BilledOutputTokens != b.Output.TotalTokens {
				t.Fatal("parent tokens changed")
			}
		})
	}
}

func TestTokenDetailRatesAfterTierSelection(t *testing.T) {
	rates := PriceRates{
		InputPer1M: 1, OutputPer1M: 2, CacheWritePer1M: floatPtr(1.25), ImageOutputPer1M: floatPtr(32),
		LongContext: &LongContextPrice{
			ThresholdInputTokens: 100, InputPer1M: 4, OutputPer1M: 8, CacheReadPer1M: floatPtr(.5), CacheWritePer1M: floatPtr(5),
		},
	}
	b := completeBreakdown(80, 40, 20, 10, 2)
	b.Detail = TokenDetail{
		ImageInputTokens: int64Ptr(40), ImageCacheReadTokens: int64Ptr(30), ImageOutputTokens: int64Ptr(8),
		CacheWrite5mTokens: int64Ptr(5), CacheWrite1hTokens: int64Ptr(15),
	}
	cost := ComputeCost(rates.resolve(PriceSourceCustom, USD), b)
	if !cost.LongContext || cost.AppliedImageInputPer1M != 4 || cost.AppliedImageCacheReadPer1M != .5 || cost.AppliedImageOutputPer1M != 32 || cost.AppliedCacheWrite1hPer1M != 8 {
		t.Fatalf("tier rates = %+v", cost)
	}
	assertClose(t, "cache write", cost.CacheWrite, (5*5+15*8)/1e6)
	assertClose(t, "total", cost.Total, (80*4+40*.5+5*5+15*8+2*8+8*32)/1e6)
	rates.ImageInputPer1M = floatPtr(9)
	rates.ImageCacheReadPer1M = floatPtr(3)
	explicit := ComputeCost(rates.resolve(PriceSourceCustom, USD), b)
	if explicit.AppliedImageInputPer1M != 9 || explicit.AppliedImageCacheReadPer1M != 3 {
		t.Fatal("explicit image rates used tier", explicit)
	}
	rates.ImageOutputPer1M = nil
	inheritedOutput := ComputeCost(rates.resolve(PriceSourceCustom, USD), b)
	if inheritedOutput.AppliedImageOutputPer1M != 8 {
		t.Fatal("output did not inherit tier", inheritedOutput)
	}
	short := b
	short.Input.UncachedTokens = 30
	short.Input.TotalTokens = 90
	short.TotalTokens = 100
	short.Detail.ImageInputTokens = int64Ptr(0)
	standard := ComputeCost(rates.resolve(PriceSourceCustom, USD), short)
	if standard.LongContext || standard.AppliedCacheWrite1hPer1M != 2 {
		t.Fatal("standard TTL rate", standard)
	}
}

func TestCacheWriteTTLReportedPresenceAndUnpriced(t *testing.T) {
	for _, detail := range []TokenDetail{
		{CacheWrite5mTokens: int64Ptr(20)}, {CacheWrite1hTokens: int64Ptr(20)},
		{CacheWrite5mTokens: int64Ptr(0), CacheWrite1hTokens: int64Ptr(0)},
		{CacheWrite5mTokens: int64Ptr(5), CacheWrite1hTokens: int64Ptr(10)},
	} {
		b := completeBreakdown(10, 0, 20, 2, 0)
		b.Detail = detail
		for _, p := range []Price{{Source: PriceSourceNone}, {CacheWritePer1M: 1.25}} {
			cost := ComputeCost(p, b)
			if !reflect.DeepEqual(cost.CacheWrite5mTokens, detail.CacheWrite5mTokens) || !reflect.DeepEqual(cost.CacheWrite1hTokens, detail.CacheWrite1hTokens) {
				t.Fatalf("lost TTL presence: %+v", cost)
			}
			hour := tokenCount(detail.CacheWrite1hTokens)
			assertClose(t, "TTL amount", cost.CacheWrite, (float64(20-hour)*p.CacheWritePer1M+float64(hour)*p.CacheWritePer1M*1.6)/1e6)
		}
	}
}

func TestAudioTokenPricing(t *testing.T) {
	rates := PriceRates{
		InputPer1M: 2, OutputPer1M: 10, CacheReadPer1M: floatPtr(0.5), CacheWritePer1M: floatPtr(2.5),
		ImageInputPer1M: floatPtr(8), ImageCacheReadPer1M: floatPtr(2), ImageOutputPer1M: floatPtr(30),
		AudioInputPer1M: floatPtr(12), AudioCacheReadPer1M: floatPtr(3), AudioOutputPer1M: floatPtr(40),
	}
	price := rates.resolve(PriceSourceCustom, USD)

	// Without audio rates, audio details are neither priced nor recorded in Cost.
	plain := price
	plain.AudioInputPer1M, plain.AudioCacheReadPer1M, plain.AudioOutputPer1M = nil, nil, nil
	mixed := completeBreakdown(600, 300, 100, 500, 100)
	mixed.Detail = TokenDetail{
		ImageInputTokens: int64Ptr(200), ImageCacheReadTokens: int64Ptr(50), ImageOutputTokens: int64Ptr(100),
		AudioInputTokens: int64Ptr(150), AudioCacheReadTokens: int64Ptr(100), AudioOutputTokens: int64Ptr(200),
	}
	plainCost := ComputeCost(plain, mixed)
	if plainCost.AudioInputTokens != nil || plainCost.AudioCacheReadTokens != nil || plainCost.AudioOutputTokens != nil ||
		plainCost.AudioInput != 0 || plainCost.AudioCacheRead != 0 || plainCost.AudioOutput != 0 ||
		plainCost.AppliedAudioInputPer1M != 0 || plainCost.AppliedAudioCacheReadPer1M != 0 || plainCost.AppliedAudioOutputPer1M != 0 {
		t.Fatalf("audio recorded without audio rates: %+v", plainCost)
	}
	assertClose(t, "plain total", plainCost.Total, (400*2+200*8+250*0.5+50*2+100*2.5+400*10+100*30)/1e6)

	// Mixed text + image + audio + reasoning: subsets are not double-counted.
	mixedCost := ComputeCost(price, mixed)
	if *mixedCost.AudioInputTokens != 150 || *mixedCost.AudioCacheReadTokens != 100 || *mixedCost.AudioOutputTokens != 200 ||
		mixedCost.AppliedAudioInputPer1M != 12 || mixedCost.AppliedAudioCacheReadPer1M != 3 || mixedCost.AppliedAudioOutputPer1M != 40 {
		t.Fatalf("mixed audio detail = %+v", mixedCost)
	}
	assertClose(t, "audio input", mixedCost.AudioInput, 0.0018)
	assertClose(t, "audio cache read", mixedCost.AudioCacheRead, 0.0003)
	assertClose(t, "audio output", mixedCost.AudioOutput, 0.0080)
	assertClose(t, "uncached input", mixedCost.UncachedInput, 0.0039)
	assertClose(t, "cache read", mixedCost.CacheRead, 0.000475)
	assertClose(t, "cache write", mixedCost.CacheWrite, 0.00025)
	assertClose(t, "output", mixedCost.Output, 0.0130)
	assertClose(t, "mixed total", mixedCost.Total, 0.017625)

	// 2.5x multiplier scales audio amounts and applied rates without scaling token counts.
	fast := mixedCost
	fast.multiply(CodexFastModeMultiplier)
	assertClose(t, "fast total", fast.Total, mixedCost.Total*CodexFastModeMultiplier)
	assertClose(t, "fast audio input", fast.AudioInput, 0.0018*CodexFastModeMultiplier)
	assertClose(t, "fast audio cache read", fast.AudioCacheRead, 0.0003*CodexFastModeMultiplier)
	assertClose(t, "fast audio output", fast.AudioOutput, 0.0080*CodexFastModeMultiplier)
	if fast.AppliedAudioInputPer1M != 30 || fast.AppliedAudioCacheReadPer1M != 7.5 || fast.AppliedAudioOutputPer1M != 100 ||
		*fast.AudioInputTokens != 150 || *fast.AudioCacheReadTokens != 100 || *fast.AudioOutputTokens != 200 {
		t.Fatalf("fast audio detail = %+v", fast)
	}

	// Explicit zero rate stays zero; nil inherits parent rate; CNY currency is preserved.
	zeroRates := PriceRates{InputPer1M: 5, OutputPer1M: 20, CacheReadPer1M: floatPtr(1), AudioInputPer1M: floatPtr(0)}
	zeroCost := ComputeCost(zeroRates.resolve(PriceSourceCustom, CNY), completeBreakdown(100, 40, 0, 50, 0))
	if zeroCost.Currency != CNY || zeroCost.AudioInputTokens != nil || zeroCost.AppliedAudioInputPer1M != 0 {
		t.Fatalf("unreported audio with zero rate = %+v", zeroCost)
	}
	withAudio := completeBreakdown(100, 40, 0, 50, 0)
	withAudio.Detail = TokenDetail{AudioInputTokens: int64Ptr(60), AudioCacheReadTokens: int64Ptr(10), AudioOutputTokens: int64Ptr(20)}
	zeroAudioCost := ComputeCost(zeroRates.resolve(PriceSourceCustom, CNY), withAudio)
	if zeroAudioCost.Currency != CNY || zeroAudioCost.AppliedAudioInputPer1M != 0 ||
		zeroAudioCost.AppliedAudioCacheReadPer1M != 1 || zeroAudioCost.AppliedAudioOutputPer1M != 20 {
		t.Fatalf("zero/inherited audio rates = %+v", zeroAudioCost)
	}
	assertClose(t, "zero audio input cost", zeroAudioCost.AudioInput, 0)
	assertClose(t, "zero audio total", zeroAudioCost.Total, (40*5+60*0+30*1+10*1+30*20+20*20)/1e6)

	// Reported zero tokens keep presence and applied rate.
	reportedZero := completeBreakdown(100, 0, 0, 50, 0)
	reportedZero.Detail = TokenDetail{AudioInputTokens: int64Ptr(0), AudioCacheReadTokens: int64Ptr(0), AudioOutputTokens: int64Ptr(0)}
	reportedZeroCost := ComputeCost(price, reportedZero)
	if *reportedZeroCost.AudioInputTokens != 0 || *reportedZeroCost.AudioCacheReadTokens != 0 || *reportedZeroCost.AudioOutputTokens != 0 ||
		reportedZeroCost.AppliedAudioInputPer1M != 12 || reportedZeroCost.AppliedAudioCacheReadPer1M != 3 || reportedZeroCost.AppliedAudioOutputPer1M != 40 {
		t.Fatalf("reported zero audio = %+v", reportedZeroCost)
	}
}

func TestAudioRatesAfterTierSelectionAndEquality(t *testing.T) {
	rates := PriceRates{
		InputPer1M: 1, OutputPer1M: 2, AudioOutputPer1M: floatPtr(40),
		LongContext: &LongContextPrice{
			ThresholdInputTokens: 100, InputPer1M: 4, OutputPer1M: 8, CacheReadPer1M: floatPtr(0.5),
		},
	}
	b := completeBreakdown(80, 40, 0, 10, 2)
	b.Detail = TokenDetail{AudioInputTokens: int64Ptr(30), AudioCacheReadTokens: int64Ptr(20), AudioOutputTokens: int64Ptr(5)}
	cost := ComputeCost(rates.resolve(PriceSourceCustom, USD), b)
	if !cost.LongContext || cost.AppliedAudioInputPer1M != 4 || cost.AppliedAudioCacheReadPer1M != 0.5 || cost.AppliedAudioOutputPer1M != 40 {
		t.Fatalf("long-context audio rates = %+v", cost)
	}
	assertClose(t, "long-context audio total", cost.Total, (80*4+40*0.5+5*8+5*40)/1e6)

	a := PriceRates{InputPer1M: 1, OutputPer1M: 2}
	bZero := PriceRates{InputPer1M: 1, OutputPer1M: 2, AudioInputPer1M: floatPtr(0)}
	bZero2 := PriceRates{InputPer1M: 1, OutputPer1M: 2, AudioInputPer1M: floatPtr(0)}
	bPaid := PriceRates{InputPer1M: 1, OutputPer1M: 2, AudioInputPer1M: floatPtr(12)}
	if samePriceRates(a, bZero) || !samePriceRates(bZero, bZero2) || samePriceRates(bZero, bPaid) {
		t.Fatal("samePriceRates did not distinguish audio rates")
	}
}
