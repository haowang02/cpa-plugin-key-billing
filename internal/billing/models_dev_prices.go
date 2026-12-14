package billing

import (
	"cmp"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const ModelsDevPricesURL = "https://models.dev/catalog.json"

type modelsDevResponse struct {
	Models    map[string]json.RawMessage   `json:"models"`
	Providers map[string]modelsDevProvider `json:"providers"`
}

type modelsDevProvider struct {
	ID     string                     `json:"id"`
	Name   string                     `json:"name"`
	Models map[string]json.RawMessage `json:"models"`
}

type modelsDevModel struct {
	ID               string         `json:"id"`
	CanonicalModelID string         `json:"canonical_model_id"`
	Cost             *modelsDevCost `json:"cost"`
}

type modelsDevCost struct {
	Input       *float64            `json:"input"`
	Output      *float64            `json:"output"`
	Reasoning   *float64            `json:"reasoning"`
	CacheRead   *float64            `json:"cache_read"`
	CacheWrite  *float64            `json:"cache_write"`
	InputAudio  *float64            `json:"input_audio"`
	OutputAudio *float64            `json:"output_audio"`
	Tiers       []modelsDevCostTier `json:"tiers"`
}

type modelsDevCostTier struct {
	Input       *float64 `json:"input"`
	Output      *float64 `json:"output"`
	Reasoning   *float64 `json:"reasoning"`
	CacheRead   *float64 `json:"cache_read"`
	CacheWrite  *float64 `json:"cache_write"`
	InputAudio  *float64 `json:"input_audio"`
	OutputAudio *float64 `json:"output_audio"`
	Tier        struct {
		Type string `json:"type"`
		Size int64  `json:"size"`
	} `json:"tier"`
}

func parseModelsDevPrices(raw []byte) ([]ReferencePrice, error) {
	var source modelsDevResponse
	if errUnmarshal := json.Unmarshal(raw, &source); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	canonicalModels := make(map[string]struct{}, len(source.Models))
	for name := range source.Models {
		canonicalModels[NormalizeModelID(name)] = struct{}{}
	}
	labNames := make(map[string]string, len(source.Providers))
	for providerKey, provider := range source.Providers {
		name := strings.TrimSpace(provider.Name)
		// A lab takes its own provider's name without an endpoint qualifier such as " (minimax.io)".
		if open := strings.LastIndex(name, " ("); open > 0 && strings.HasSuffix(name, ")") {
			name = name[:open]
		}
		labNames[NormalizeModelID(modelsDevID(provider.ID, providerKey))] = name
	}

	prices := []ReferencePrice{}
	pricedModels := 0
	seen := map[string]bool{}
	for providerKey, provider := range source.Providers {
		providerID := modelsDevID(provider.ID, providerKey)
		for modelKey, rawModel := range provider.Models {
			var model modelsDevModel
			if err := json.Unmarshal(rawModel, &model); err != nil {
				return nil, fmt.Errorf("Read models.dev model %s/%s: %w", providerID, modelKey, err)
			}
			modelID := modelsDevID(model.ID, modelKey)
			identity := providerID + "\x00" + modelID
			if seen[identity] {
				return nil, fmt.Errorf("Duplicate models.dev model identity: %s/%s", providerID, modelID)
			}
			seen[identity] = true
			// The top-level model namespace identifies the originating provider.
			_, canonical := canonicalModels[NormalizeModelID(providerID+"/"+modelID)]
			price := ReferencePrice{ProviderID: providerID, ModelID: modelID, IsCanonical: canonical}
			canonicalModelID := model.CanonicalModelID
			if canonical {
				canonicalModelID = providerID + "/" + modelID
			}
			if lab, _, found := strings.Cut(NormalizeModelID(canonicalModelID), "/"); found && lab != "" {
				price.Lab = ModelLab{ID: lab, Name: cmp.Or(labNames[lab], lab)}
			}
			if err := price.Validate(); err != nil {
				return nil, err
			}
			// Keep models without supported rates, especially canonical entries:
			// a missing canonical price must not select a reseller's price instead.
			if rates := modelsDevPriceRates(model.Cost); rates != nil && rates.validate(modelID) == nil {
				price.PriceRates = rates
				pricedModels++
			}
			prices = append(prices, price)
		}
	}
	if pricedModels == 0 {
		return nil, fmt.Errorf("models.dev returned no usable reference prices")
	}
	sort.Slice(prices, func(i, j int) bool {
		if prices[i].ProviderID != prices[j].ProviderID {
			return prices[i].ProviderID < prices[j].ProviderID
		}
		return prices[i].ModelID < prices[j].ModelID
	})
	return prices, nil
}

func modelsDevID(id, defaultID string) string {
	if strings.TrimSpace(id) != "" {
		return id
	}
	return defaultID
}

func modelsDevPriceRates(value *modelsDevCost) *PriceRates {
	// Billing supports one context threshold, optional static audio rates, and no separate reasoning rates.
	if value == nil || value.Input == nil || value.Output == nil || len(value.Tiers) > 1 ||
		!optionalPriceMatches(value.Reasoning, value.Output) {
		return nil
	}
	var tier modelsDevCostTier
	var longContext *LongContextPrice
	if len(value.Tiers) == 1 {
		tier = value.Tiers[0]
		if tier.Tier.Type != "context" || tier.Tier.Size <= 0 || tier.Input == nil || tier.Output == nil ||
			!optionalPriceMatches(tier.Reasoning, tier.Output) {
			return nil
		}
		longContext = &LongContextPrice{
			ThresholdInputTokens: tier.Tier.Size,
			InputPer1M:           *tier.Input,
			OutputPer1M:          *tier.Output,
			CacheReadPer1M:       tier.CacheRead,
			CacheWritePer1M:      tier.CacheWrite,
		}
	}
	audioInput, ok := modelsDevAudioRate(value.Input, value.InputAudio, tier.Input, tier.InputAudio)
	if !ok {
		return nil
	}
	audioOutput, ok := modelsDevAudioRate(value.Output, value.OutputAudio, tier.Output, tier.OutputAudio)
	if !ok {
		return nil
	}
	return &PriceRates{
		InputPer1M:       *value.Input,
		OutputPer1M:      *value.Output,
		CacheReadPer1M:   value.CacheRead,
		CacheWritePer1M:  value.CacheWrite,
		AudioInputPer1M:  audioInput,
		AudioOutputPer1M: audioOutput,
		LongContext:      longContext,
	}
}

// Only rates that inherit each tier's standard rate or share one static audio rate across tiers are representable.
func modelsDevAudioRate(baseStandard, baseAudio, tierStandard, tierAudio *float64) (*float64, bool) {
	if (baseAudio != nil && invalidAmount(*baseAudio)) || (tierAudio != nil && invalidAmount(*tierAudio)) {
		return nil, false
	}
	if optionalPriceMatches(baseAudio, baseStandard) && (tierStandard == nil || optionalPriceMatches(tierAudio, tierStandard)) {
		return nil, true
	}
	if tierStandard == nil || (baseAudio != nil && tierAudio != nil && *baseAudio == *tierAudio) {
		return baseAudio, true
	}
	return nil, false
}

func optionalPriceMatches(special, standard *float64) bool {
	return special == nil || (standard != nil && *special == *standard)
}
