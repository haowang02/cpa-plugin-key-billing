package billing

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

type UsageEvent struct {
	RequestOrigin
	Execution            ExecutionMetadata
	Stream               bool
	Scope                string
	KeyPreview           string
	AuthIndex            string
	Provider             string
	ExecutorType         string
	AuthType             string
	Quota                *QuotaReport
	Account              string
	ReasoningEffort      string
	ServiceTier          string
	EffectiveServiceTier string
	ResponseServiceTier  string
	UpstreamModel        string
	ResponseModel        string
	RouteModel           string
	RequestedAt          time.Time
	Latency              time.Duration
	TTFT                 time.Duration
	Breakdown            TokenBreakdown
	At                   time.Time
}

// RecordUsage ignores an execution it already holds; on error nothing is recorded or charged.
func (s *Store) RecordUsage(event UsageEvent) error {
	return s.recordUsage(event, nil)
}

func (s *Store) RecordUsageError(event UsageEvent, failure RequestError) error {
	return s.recordUsage(event, &failure)
}

// Called with mu held. Pending events are checked first: storage does not hold them yet.
func (s *Store) usageRecorded(scope, requestID string) (bool, error) {
	if requestID == "" {
		return false, nil
	}
	matches := func(event RequestEvent) bool {
		return event.Scope == scope && event.Execution != nil && event.Execution.RequestID == requestID
	}
	if slices.ContainsFunc(s.dirty.NormalRequestEvents, matches) ||
		slices.ContainsFunc(s.dirty.RequestErrorEvents, func(event RequestErrorEvent) bool { return matches(event.Event) }) {
		return true, nil
	}
	if s.repo == nil {
		return false, nil
	}
	return s.repo.HasRequestEvent(scope, requestID)
}

func (s *Store) recordUsage(event UsageEvent, failure *RequestError) error {
	scope := strings.TrimSpace(event.Scope)
	event.Execution.RequestID = strings.TrimSpace(event.Execution.RequestID)
	provider := strings.TrimSpace(event.Provider)
	authType := strings.ToLower(strings.TrimSpace(event.AuthType))
	effectiveTier := strings.TrimSpace(event.EffectiveServiceTier)
	at := event.At
	if at.IsZero() {
		at = s.Now()
	}
	price, billingModel, priceErr := s.ResolveModelPrice(event.UpstreamModel, event.RouteModel, false)
	if priceErr != nil {
		s.AddPluginLog(PluginLogError, "Failed to read model pricing; preserving the usage event with zero cost")
	}
	if priceErr != nil || price.Source == PriceSourceNone {
		// Usage already happened: record its tokens and failure details even without a price.
		price = Price{Source: PriceSourceNone, Currency: USD}
	}

	cost := ComputeCost(price, event.Breakdown)
	missingCycleTime := false
	var recorded bool
	var errLookup error
	updateResult(s, func(state *State) (struct{}, Changes) {
		if recorded, errLookup = s.usageRecorded(scope, event.Execution.RequestID); recorded || errLookup != nil {
			return struct{}{}, Changes{}
		}
		// Codex runs fast mode exactly when the outbound request asks for priority; its response reports another tier.
		if s.cfg.CodexFastModeBilling && price.Source != PriceSourceNone && event.Breakdown.Billable() &&
			strings.EqualFold(provider, "codex") && authType == "oauth" && strings.EqualFold(effectiveTier, "priority") {
			cost.multiply(CodexFastModeMultiplier)
		}
		upstreamModel := strings.TrimSpace(event.UpstreamModel)
		if upstreamModel == "" {
			upstreamModel = strings.TrimSpace(event.RouteModel)
		}
		failed := failure != nil
		entryAt := event.RequestedAt
		if entryAt.IsZero() {
			entryAt = at
		}
		entry := RequestEvent{
			RequestOrigin:        event.RequestOrigin,
			Execution:            &event.Execution,
			Stream:               &event.Stream,
			At:                   entryAt,
			Scope:                scope,
			AuthIndex:            event.AuthIndex,
			Provider:             provider,
			Account:              event.Account,
			ExecutorType:         event.ExecutorType,
			ReasoningEffort:      event.ReasoningEffort,
			ServiceTier:          event.ServiceTier,
			EffectiveServiceTier: &effectiveTier,
			ResponseServiceTier:  strings.TrimSpace(event.ResponseServiceTier),
			UpstreamModel:        upstreamModel,
			ResponseModel:        strings.TrimSpace(event.ResponseModel),
			BillingModel:         billingModel,
			Failed:               failed,
			LatencyMS:            event.Latency.Milliseconds(),
			TTFTMS:               event.TTFT.Milliseconds(),
			AccountingQuality:    event.Breakdown.Quality,
			PriceSource:          price.Source,
			Cost:                 cost,
			ReasoningTokens:      event.Breakdown.Output.ReasoningTokens,
			Quota:                event.Quota,
		}
		changes := Changes{RequestEventCutoff: s.cfg.RequestEventRetentionDays.cutoff(at)}
		if key := state.ensureKey(scope, event.KeyPreview); key != nil {
			usage := quotaUsage{Spending: spent(cost.Total, cost.Currency)}
			if !failed {
				usage.Requests = 1
			}
			if event.Breakdown.Valid() && event.Breakdown.Quality != TokenAccountingInconsistent {
				usage.Tokens = event.Breakdown.TotalTokens
			}
			missingCycleTime = event.RequestedAt.IsZero() && len(key.Cycles) > 0 && usage != (quotaUsage{})
			plan := state.FindPlan(key.PlanID)
			if chargeQuota(key, plan, event.RequestedAt, usage) {
				changes.PlanCycles = []string{key.PlanID}
			}
			changes = changes.merge(settleQuota(scope, key, plan, at))
			changes.Keys = []string{scope}
		}
		if failure == nil {
			changes.NormalRequestEvents = []RequestEvent{entry}
		} else {
			changes.RequestErrorEvents = []RequestErrorEvent{{Event: entry, Error: *failure}}
		}
		return struct{}{}, changes
	})
	if errLookup != nil {
		return fmt.Errorf("Check for recorded usage: %w", errLookup)
	}
	if recorded {
		return nil
	}
	if missingCycleTime {
		s.AddPluginLog(PluginLogError, "Usage record has no request time; preserving the event without deducting quota")
	}
	if price.Source == PriceSourceReference {
		s.AddPluginLog(PluginLogDebug,
			"Reference pricing: billing_model=%q, cost=$%.8f, rates per million tokens: input=$%g, output=$%g, cache_read=$%g, cache_write=$%g",
			billingModel, cost.Total, cost.AppliedInputPer1M, cost.AppliedOutputPer1M,
			cost.AppliedCacheReadPer1M, cost.AppliedCacheWritePer1M)
	}
	return nil
}
