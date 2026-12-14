package billing

import (
	"fmt"
	"testing"
)

func TestResolveCustomPrice(t *testing.T) {
	state := NewState()
	state.Prices = map[string]CustomPrice{
		"gpt-5.5":      {ModelID: "gpt-5.5", Currency: USD, PriceRates: PriceRates{InputPer1M: 1, OutputPer1M: 2}},
		"team/gpt-5.5": {ModelID: "team/gpt-5.5", Currency: CNY, PriceRates: PriceRates{InputPer1M: 5}},
	}
	price := state.ResolveCustomPrice("team/gpt-5.5")
	if price.Currency != CNY || price.InputPer1M != 5 || price.CacheReadPer1M != 5 || price.CacheWritePer1M != 5 {
		t.Fatalf("billing model price or cache fallback is wrong: %+v", price)
	}
	price = state.ResolveCustomPrice("gpt-5.5")
	if price.InputPer1M != 1 {
		t.Fatalf("model price is wrong: %+v", price)
	}
	price = state.ResolveCustomPrice("unknown")
	if price.Source != PriceSourceNone {
		t.Fatalf("unknown model has a custom price: %+v", price)
	}
}

func TestResolveBuiltinPrice(t *testing.T) {
	var price Price
	for _, model := range []string{"gpt-image-1.5", "gpt-image-2", "gpt-image-2.5", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "vendor/gpt-image-2.5"} {
		price = ResolveBuiltinPrice(model)
		output, imageOutput := 30., 30.
		if model == "gpt-image-1.5" {
			output, imageOutput = 10, 32
		}
		if price.Source != PriceSourceBuiltin || price.InputPer1M != 5 || price.OutputPer1M != output || price.CacheReadPer1M != 1.25 ||
			price.ImageInputPer1M == nil || *price.ImageInputPer1M != 8 || price.ImageCacheReadPer1M == nil || *price.ImageCacheReadPer1M != 2 ||
			price.ImageOutputPer1M == nil || *price.ImageOutputPer1M != imageOutput {
			t.Fatalf("%s builtin price = %+v", model, price)
		}
	}
	for _, model := range []string{"deepseek-flash", "vendor/nested/deepseek-flash"} {
		price = ResolveBuiltinPrice(model)
		if price.Source != PriceSourceBuiltin || price.InputPer1M != 0.15 || price.OutputPer1M != 0.6 || price.CacheReadPer1M != 0.003 {
			t.Fatalf("%s builtin price = %+v", model, price)
		}
	}
	if price := ResolveBuiltinPrice("vendor/deepseek-flash-v2"); price.Source != PriceSourceNone {
		t.Fatalf("non-exact model matched builtin price: %+v", price)
	}
	price = ResolveBuiltinPrice("codex-auto-review")
	if price.Source != PriceSourceBuiltin || price.InputPer1M != 0 || price.OutputPer1M != 0 ||
		price.CacheReadPer1M != 0 || price.CacheWritePer1M != 0 || price.LongContext != nil {
		t.Fatalf("codex-auto-review builtin price = %+v", price)
	}
	if price := ResolveBuiltinPrice("unknown"); price.Source != PriceSourceNone {
		t.Fatalf("unknown model has a builtin price: %+v", price)
	}
}

func TestCustomPriceOverridesBuiltinPrice(t *testing.T) {
	store := NewStore(nil, nil)
	if _, err := store.UpsertPrice(CustomPrice{
		ModelID:    "gpt-image-1.5",
		PriceRates: PriceRates{InputPer1M: 7, OutputPer1M: 8},
	}); err != nil {
		t.Fatal(err)
	}
	price, model, err := store.ResolveModelPrice("gpt-image-1.5", "", false)
	if err != nil || model != "gpt-image-1.5" || price.Source != PriceSourceCustom || price.InputPer1M != 7 || price.OutputPer1M != 8 {
		t.Fatalf("custom price did not override builtin: price=%+v model=%q err=%v", price, model, err)
	}
}

func TestCustomAudioPriceUnaffectedByReferenceSwitch(t *testing.T) {
	store := NewStore(nil, nil)
	if store.Config().AllowAudioReferencePrices() {
		t.Fatalf("expected audio reference prices disabled by default: %+v", store.Config())
	}
	for _, cp := range []CustomPrice{
		{ModelID: "house/audio-model", PriceRates: PriceRates{
			InputPer1M: 1, OutputPer1M: 2, CacheReadPer1M: float64Ptr(0.25),
			AudioInputPer1M: float64Ptr(3), AudioCacheReadPer1M: float64Ptr(0.5), AudioOutputPer1M: float64Ptr(10),
		}},
		{ModelID: "house/audio-zero", PriceRates: PriceRates{
			InputPer1M: 1, OutputPer1M: 2, CacheReadPer1M: float64Ptr(0.25), AudioInputPer1M: float64Ptr(0),
		}},
	} {
		if _, err := store.UpsertPrice(cp); err != nil {
			t.Fatal(err)
		}
	}
	p, model, err := store.ResolveModelPrice("house/audio-model", "", false)
	if err != nil || model != "house/audio-model" || p.Source != PriceSourceCustom ||
		p.AudioInputPer1M == nil || *p.AudioInputPer1M != 3 ||
		p.AudioCacheReadPer1M == nil || *p.AudioCacheReadPer1M != 0.5 ||
		p.AudioOutputPer1M == nil || *p.AudioOutputPer1M != 10 {
		t.Fatalf("custom audio price = %+v, model=%q, err=%v", p, model, err)
	}
	zp, _, err := store.ResolveModelPrice("house/audio-zero", "", false)
	if err != nil || zp.Source != PriceSourceCustom || zp.CacheReadPer1M != 0.25 ||
		zp.AudioInputPer1M == nil || *zp.AudioInputPer1M != 0 ||
		zp.AudioCacheReadPer1M != nil || zp.AudioOutputPer1M != nil {
		t.Fatalf("custom zero audio price = %+v, err=%v", zp, err)
	}
	rows, err := store.ModelPriceRows([]string{"house/audio-model", "house/audio-zero"}, false)
	if err != nil || len(rows) != 2 ||
		rows[0].Source != PriceSourceCustom || rows[0].AudioInputPer1M == nil || *rows[0].AudioInputPer1M != 3 ||
		rows[1].Source != PriceSourceCustom || rows[1].AudioInputPer1M == nil || *rows[1].AudioInputPer1M != 0 {
		t.Fatalf("custom audio rows = %+v, err=%v", rows, err)
	}
}

func TestResolveBillingModel(t *testing.T) {
	state := NewState()
	state.Prices = map[string]CustomPrice{
		"grok-4.5":              {ModelID: "grok-4.5"},
		"claude/deepseek-flash": {ModelID: "claude/deepseek-flash"},
		"configured(low)":       {ModelID: "configured(low)"},
	}
	tests := []struct {
		name     string
		upstream string
		route    string
		want     string
	}{
		{name: "model", upstream: "grok-4.5", route: "grok-4.5", want: "grok-4.5"},
		{name: "thinking", upstream: "grok-4.5", route: "grok-4.5(high)", want: "grok-4.5"},
		{name: "route", upstream: "deepseek-v4-flash", route: "claude/deepseek-flash", want: "claude/deepseek-flash"},
		{name: "route thinking", upstream: "deepseek-v4-flash", route: "claude/deepseek-flash(high)", want: "claude/deepseek-flash"},
		{name: "configured suffix", upstream: "upstream-low", route: "configured(low)", want: "configured(low)"},
		{name: "request suffix", upstream: "upstream-high", route: "configured(high)", want: "configured"},
		{name: "auto", upstream: "gpt-5.5", route: "auto(high)", want: "gpt-5.5"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := state.ResolveBillingModel(test.upstream, test.route); got != test.want {
				t.Fatalf("ResolveBillingModel(%q, %q) = %q, want %q", test.upstream, test.route, got, test.want)
			}
		})
	}
}

func TestModelWithoutThinkingSuffixPreservesModelIdentity(t *testing.T) {
	for _, test := range []struct{ input, want string }{
		{" codex/gpt-5.6-sol(xhigh) ", "codex/gpt-5.6-sol"},
		{"claude/model(32768)", "claude/model"},
		{"provider/model(custom)(high)", "provider/model(custom)"},
		{"model(high", "model(high"},
		{"model(high)-vision-exp", "model(high)-vision-exp"},
		{" MODEL ", "MODEL"},
		{"", ""},
	} {
		if got := ModelWithoutThinkingSuffix(test.input); got != test.want {
			t.Fatalf("ModelWithoutThinkingSuffix(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}

func BenchmarkCustomPriceLookup(b *testing.B) {
	for _, count := range []int{10, 1000, 100000} {
		b.Run(fmt.Sprintf("models=%d", count), func(b *testing.B) {
			store := NewStore(nil, nil)
			for i := range count {
				model := fmt.Sprintf("provider/model-%d", i)
				store.state.Prices[model] = CustomPrice{ModelID: model, PriceRates: PriceRates{InputPer1M: 1}}
			}
			requested := fmt.Sprintf("provider/model-%d(high)", count-1)
			b.ReportAllocs()
			for b.Loop() {
				price, _, err := store.ResolveModelPrice("upstream", requested, false)
				if err != nil || price.Source != PriceSourceCustom {
					b.Fatalf("lookup failed: %+v, %v", price, err)
				}
			}
		})
	}
}
