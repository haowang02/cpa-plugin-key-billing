package billing

import (
	"math"
	"testing"
)

func TestTokenBreakdownValidatesAudioAndMixedModalities(t *testing.T) {
	base := completeBreakdown(500, 400, 100, 500, 200) // NonReasoningTokens = 300
	for _, tc := range []struct {
		name   string
		detail TokenDetail
		valid  bool
	}{
		{
			name: "valid audio only",
			detail: TokenDetail{
				AudioInputTokens: int64Ptr(200), AudioCacheReadTokens: int64Ptr(150), AudioOutputTokens: int64Ptr(300),
			},
			valid: true,
		},
		{
			name: "valid image and audio at exact parent limits",
			detail: TokenDetail{
				ImageInputTokens: int64Ptr(300), AudioInputTokens: int64Ptr(200),
				ImageCacheReadTokens: int64Ptr(250), AudioCacheReadTokens: int64Ptr(150),
				ImageOutputTokens: int64Ptr(100), AudioOutputTokens: int64Ptr(200),
			},
			valid: true,
		},
		{
			name: "valid explicit zeros",
			detail: TokenDetail{
				AudioInputTokens: int64Ptr(0), AudioCacheReadTokens: int64Ptr(0), AudioOutputTokens: int64Ptr(0),
			},
			valid: true,
		},
		{
			name:   "negative audio input",
			detail: TokenDetail{AudioInputTokens: int64Ptr(-1)},
			valid:  false,
		},
		{
			name:   "negative audio cache read",
			detail: TokenDetail{AudioCacheReadTokens: int64Ptr(-1)},
			valid:  false,
		},
		{
			name:   "negative audio output",
			detail: TokenDetail{AudioOutputTokens: int64Ptr(-1)},
			valid:  false,
		},
		{
			name:   "audio input exceeds uncached parent",
			detail: TokenDetail{AudioInputTokens: int64Ptr(501)},
			valid:  false,
		},
		{
			name:   "audio cache read exceeds cache read parent",
			detail: TokenDetail{AudioCacheReadTokens: int64Ptr(401)},
			valid:  false,
		},
		{
			name:   "audio output exceeds non-reasoning output",
			detail: TokenDetail{AudioOutputTokens: int64Ptr(301)},
			valid:  false,
		},
		{
			name:   "image plus audio uncached exceeds parent",
			detail: TokenDetail{ImageInputTokens: int64Ptr(300), AudioInputTokens: int64Ptr(201)},
			valid:  false,
		},
		{
			name:   "image plus audio cache read exceeds parent",
			detail: TokenDetail{ImageCacheReadTokens: int64Ptr(250), AudioCacheReadTokens: int64Ptr(151)},
			valid:  false,
		},
		{
			name:   "image plus audio output exceeds non-reasoning output",
			detail: TokenDetail{ImageOutputTokens: int64Ptr(100), AudioOutputTokens: int64Ptr(201)},
			valid:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := base
			b.Detail = tc.detail
			if got := b.Valid(); got != tc.valid {
				t.Fatalf("Valid() = %t, want %t (detail=%+v)", got, tc.valid, tc.detail)
			}
			if got := b.Billable(); got != tc.valid {
				t.Fatalf("Billable() = %t, want %t", got, tc.valid)
			}
		})
	}

	// Overflow-safe pair checks at MaxInt64 boundaries.
	maxUncached := TokenBreakdown{
		Quality:     TokenAccountingComplete,
		TotalTokens: math.MaxInt64,
		Input:       TokenInputBreakdown{TotalTokens: math.MaxInt64, UncachedTokens: math.MaxInt64},
	}
	maxUncached.Detail = TokenDetail{ImageInputTokens: int64Ptr(math.MaxInt64), AudioInputTokens: int64Ptr(1)}
	if maxUncached.Valid() {
		t.Fatal("accepted overflowing image + audio uncached sum")
	}
	maxUncached.Detail = TokenDetail{ImageInputTokens: int64Ptr(math.MaxInt64), AudioInputTokens: int64Ptr(0)}
	if !maxUncached.Valid() {
		t.Fatal("rejected valid MaxInt64 + 0 pair")
	}
}
