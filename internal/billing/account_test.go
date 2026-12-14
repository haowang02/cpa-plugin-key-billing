package billing

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func newAccountStore(t *testing.T, now time.Time) *Store {
	store, _ := newAccountStoreWithRepository(t, now)
	return store
}

func newAccountStoreWithRepository(t *testing.T, now time.Time) (*Store, *memoryRepository) {
	t.Helper()
	store, repo := newStoreWithRepository(t)
	store.now = func() time.Time { return now }
	store.ReplaceAll(func(state *State) {
		state.Prices = map[string]CustomPrice{"gpt-5.5": {
			ModelID: "gpt-5.5", Currency: USD, PriceRates: PriceRates{InputPer1M: 1,
				OutputPer1M:     2,
				CacheReadPer1M:  floatPtr(0.1),
				CacheWritePer1M: floatPtr(1.25)},
		}}
	})
	return store, repo
}

func subsetEvent(scope string, at time.Time) UsageEvent {
	return UsageEvent{
		Scope: scope, KeyPreview: "sk-tes…0001", AuthIndex: "auth-codex", ExecutorType: "CodexExecutor",
		ReasoningEffort: "high", ServiceTier: "auto", At: at, RequestedAt: at,
		UpstreamModel: "gpt-5.5", RouteModel: "gpt-5.5",
		Breakdown: completeBreakdown(500, 400, 100, 500, 200),
	}
}

func admittedEvent(store *Store, scope string, at time.Time) UsageEvent {
	store.Authorize(scope, at)
	return subsetEvent(scope, at)
}

const wantSubsetCost = 0.0005 + 0.00004 + 0.000125 + 0.001

func TestRecordUsageSeparatesNormalAndErrorEvents(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store, repo := newAccountStoreWithRepository(t, now)
	if _, err := store.ClearPluginLogs(); err != nil {
		t.Fatal(err)
	}
	store.RecordUsage(subsetEvent("scope-a", now))
	store.RecordUsageError(subsetEvent("scope-a", now.Add(time.Hour)), RequestError{StatusCode: 502})

	entries := mustRequestEvents(t, store, RequestEventQuery{}).Entries
	if len(entries) != 2 || len(repo.requestEvents) != 1 || len(repo.requestErrors) != 1 {
		t.Fatalf("request events = %d, normal writes = %d, error writes = %d", len(entries), len(repo.requestEvents), len(repo.requestErrors))
	}
	if !entries[0].Failed || entries[1].Failed {
		t.Fatalf("request events = %+v", entries)
	}
	errors, err := store.RequestErrors(RequestErrorQuery{})
	if err != nil || len(errors.Entries) != 1 || errors.Entries[0].StatusCode != 502 {
		t.Fatalf("request errors = %+v, err = %v", errors.Entries, err)
	}
	if logs := mustPluginLogs(t, store); len(logs) != 0 {
		t.Fatalf("usage events leaked into plugin logs: %+v", logs)
	}
}

func newRedeliveryStore(t *testing.T, now time.Time) (*Store, *memoryRepository) {
	store, repo := newAccountStoreWithRepository(t, now)
	store.ReplaceAll(func(state *State) {
		state.Plans = []Plan{{ID: "p", Currency: USD, Windows: []QuotaWindow{{ID: "w", Name: "额度", Amount: 5, PeriodSeconds: 3600}}}}
		state.Keys["scope-a"] = &KeyState{PlanID: "p"}
	})
	store.Authorize("scope-a", now)
	return store, repo
}

func executionEvent(scope, requestID string, at time.Time) UsageEvent {
	event := subsetEvent(scope, at)
	event.Execution = ExecutionMetadata{RequestID: requestID, TraceID: "trace", SelectionID: "selection"}
	return event
}

func assertCharged(t *testing.T, store *Store, events int, spent float64, requests int64) {
	t.Helper()
	if entries := mustRequestEvents(t, store, RequestEventQuery{}).Entries; len(entries) != events {
		t.Fatalf("request events = %d, want %d", len(entries), events)
	}
	store.Read(func(state *State) {
		cycle := state.Keys["scope-a"].Cycles["w"]
		assertClose(t, "cycle spending", cycle.Spending.USD, spent)
		if int64(cycle.UsedRequests) != requests {
			t.Fatalf("cycle requests = %d, want %d", cycle.UsedRequests, requests)
		}
	})
}

func TestRedeliveredExecutionKeepsTheFirstRecord(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	success := func(store *Store) error { return store.RecordUsage(executionEvent("scope-a", " execution ", now)) }
	failure := func(store *Store) error {
		return store.RecordUsageError(executionEvent("scope-a", "execution", now), RequestError{StatusCode: 502})
	}
	zero := func(store *Store) error {
		event := executionEvent("scope-a", "execution", now)
		event.Breakdown = TokenBreakdown{}
		return store.RecordUsage(event)
	}
	for _, test := range []struct {
		name       string
		deliveries []func(*Store) error
		failed     bool
		spent      float64
		requests   int64
	}{
		{"success first", []func(*Store) error{success, success, failure, zero}, false, wantSubsetCost, 1},
		{"failure first", []func(*Store) error{failure, success, failure, zero}, true, wantSubsetCost, 0},
		{"zero usage first", []func(*Store) error{zero, success, failure}, false, 0, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, _ := newRedeliveryStore(t, now)
			for _, deliver := range test.deliveries {
				if err := deliver(store); err != nil {
					t.Fatal(err)
				}
				assertCharged(t, store, 1, test.spent, test.requests)
			}
			if entry := mustRequestEvents(t, store, RequestEventQuery{}).Entries[0]; entry.Failed != test.failed {
				t.Fatalf("a redelivery replaced the first record: %+v", entry)
			}
		})
	}
}

func TestConcurrentRedeliveryChargesOnce(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store, _ := newRedeliveryStore(t, now)
	var group sync.WaitGroup
	for range 16 {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := store.RecordUsage(executionEvent("scope-a", "execution", now)); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	assertCharged(t, store, 1, wantSubsetCost, 1)
}

func TestDistinctExecutionsAreAllCharged(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store, repo := newRedeliveryStore(t, now)
	for _, id := range []string{"first", "second"} { // One trace may run several executions.
		if err := store.RecordUsage(executionEvent("scope-a", id, now)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RecordUsage(executionEvent("scope-b", "first", now)); err != nil {
		t.Fatal(err)
	}
	assertCharged(t, store, 3, 2*wantSubsetCost, 2)

	lookups := repo.lookups
	for _, id := range []string{"", " "} {
		if err := store.RecordUsage(executionEvent("scope-a", id, now)); err != nil {
			t.Fatal(err)
		}
	}
	assertCharged(t, store, 5, 4*wantSubsetCost, 4)
	if repo.lookups != lookups {
		t.Fatal("a record without an execution ID was looked up")
	}
}

func TestRedeliveryAfterFailedSaveRetriesWithoutCharging(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store, repo := newRedeliveryStore(t, now)
	repo.fail = errors.New("disk full")
	for range 2 {
		if err := store.RecordUsage(executionEvent("scope-a", "success", now)); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordUsageError(executionEvent("scope-a", "failure", now), RequestError{StatusCode: 502}); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.dirty.NormalRequestEvents) != 1 || len(store.dirty.RequestErrorEvents) != 1 {
		t.Fatalf("pending events = %+v", store.dirty)
	}
	repo.fail = nil
	if err := store.RecordUsage(executionEvent("scope-a", "success", now)); err != nil {
		t.Fatal(err)
	}
	if !store.dirty.empty() || len(repo.requestEvents) != 1 || len(repo.requestErrors) != 1 {
		t.Fatal("the redelivery did not flush the pending events exactly once")
	}
	assertCharged(t, store, 2, 2*wantSubsetCost, 1)
}

func TestFailedExecutionLookupIsReportedWithoutCharging(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store, repo := newRedeliveryStore(t, now)
	repo.lookupFail = errors.New("disk I/O error")
	if err := store.RecordUsage(executionEvent("scope-a", "execution", now)); !errors.Is(err, repo.lookupFail) {
		t.Fatalf("RecordUsage error = %v", err)
	}
	assertCharged(t, store, 0, 0, 0)
	repo.lookupFail = nil
	if err := store.RecordUsage(executionEvent("scope-a", "execution", now)); err != nil {
		t.Fatal(err)
	}
	assertCharged(t, store, 1, wantSubsetCost, 1)
}

func TestCodexFastModeFollowsOutboundTier(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store := newAccountStore(t, now)
	store.cfg.CodexFastModeBilling = true
	store.ReplaceAll(func(state *State) {
		price := state.Prices["gpt-5.5"]
		price.ImageInputPer1M, price.ImageCacheReadPer1M, price.ImageOutputPer1M = floatPtr(3), floatPtr(.2), floatPtr(8)
		state.Prices["gpt-5.5"] = price
	})
	for i, tiers := range []struct{ client, outbound string }{{"priority", ""}, {"auto", "priority"}} {
		event := subsetEvent("scope-a", now.Add(time.Duration(i)*time.Minute))
		event.Provider, event.AuthType = "codex", "oauth"
		event.ServiceTier, event.EffectiveServiceTier = tiers.client, tiers.outbound
		event.Breakdown.Detail = TokenDetail{
			ImageInputTokens: int64Ptr(200), ImageCacheReadTokens: int64Ptr(100), ImageOutputTokens: int64Ptr(250),
			CacheWrite5mTokens: int64Ptr(25), CacheWrite1hTokens: int64Ptr(75),
		}
		store.RecordUsage(event)
	}
	entries := mustRequestEvents(t, store, RequestEventQuery{}).Entries
	if len(entries) != 2 || entries[0].Cost.Multiplier != CodexFastModeMultiplier || entries[1].Cost.Multiplier != 0 ||
		*entries[0].EffectiveServiceTier != "priority" || *entries[1].EffectiveServiceTier != "" {
		t.Fatalf("request events = %+v", entries)
	}
	fast, base := entries[0].Cost, entries[1].Cost
	assertClose(t, "base total", base.Total, .00363125)
	assertClose(t, "fast total", fast.Total, base.Total*2.5)
	assertClose(t, "fast image input", fast.ImageInput, .0015)
	assertClose(t, "fast cached image", fast.ImageCacheRead, .00005)
	assertClose(t, "fast image output", fast.ImageOutput, .005)
	assertClose(t, "fast 1h write", fast.CacheWrite1h, .000375)
	if fast.AppliedImageInputPer1M != 7.5 || fast.AppliedImageCacheReadPer1M != .5 || fast.AppliedImageOutputPer1M != 20 ||
		fast.AppliedCacheWrite1hPer1M != 5 || *fast.ImageInputTokens != 200 || *fast.ImageCacheReadTokens != 100 ||
		*fast.ImageOutputTokens != 250 || *fast.CacheWrite1hTokens != 75 {
		t.Fatalf("fast detail = %+v", fast)
	}
}

func TestRecordUsageGroupsAndPricesByBillingModel(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store := newAccountStore(t, now)
	store.ReplaceAll(func(state *State) {
		state.Prices["claude/gpt-latest"] = CustomPrice{
			ModelID: "claude/gpt-latest", Currency: USD, PriceRates: PriceRates{InputPer1M: 3, OutputPer1M: 4},
		}
	})
	event := subsetEvent("scope-a", now)
	event.RouteModel = "claude/gpt-latest"
	store.RecordUsage(event)

	entries := mustRequestEvents(t, store, RequestEventQuery{}).Entries
	if len(entries) != 1 || entries[0].UpstreamModel != "gpt-5.5" || entries[0].BillingModel != "claude/gpt-latest" {
		t.Fatalf("request events = %+v", entries)
	}
	assertClose(t, "Total", entries[0].Cost.Total, 0.0015+0.0012+0.0003+0.002)
}

func TestRecordUsagePreservesHostModelAndDurationValues(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store := newAccountStore(t, now)
	event := subsetEvent("scope-a", now)
	event.UpstreamModel = "gpt-5.5(high)"
	event.RouteModel = "gpt-5.5(high)"
	event.Latency = 999 * time.Microsecond
	event.TTFT = 1500 * time.Microsecond
	store.RecordUsage(event)

	entries := mustRequestEvents(t, store, RequestEventQuery{}).Entries
	if len(entries) != 1 {
		t.Fatalf("request events = %+v", entries)
	}
	entry := entries[0]
	if entry.UpstreamModel != "gpt-5.5(high)" || entry.BillingModel != "gpt-5.5" ||
		entry.LatencyMS != 0 || entry.TTFTMS != 1 {
		t.Fatalf("request event = %+v", entry)
	}
}

func TestUsageRequestTimesPreserveWindowAttribution(t *testing.T) {
	start := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	store := newAccountStore(t, start)
	store.ReplaceAll(func(state *State) {
		state.Plans = []Plan{{ID: "p", Currency: USD, Windows: []QuotaWindow{
			{ID: "short", Name: "短时", Amount: 5, PeriodSeconds: 3600},
			{ID: "long", Name: "预算", Amount: 10, PeriodSeconds: 86400},
		}}}
		state.Keys["scope-a"] = &KeyState{PlanID: "p"}
	})
	store.Authorize("scope-a", start)
	store.Authorize("scope-a", start.Add(2*time.Hour))
	event := subsetEvent("scope-a", start.Add(150*time.Minute))
	wantShort := QuotaCycle{PlanID: "p", StartAt: start.Add(2 * time.Hour), EndAt: start.Add(3 * time.Hour)}
	wantLong := QuotaCycle{PlanID: "p", StartAt: start, EndAt: start.Add(24 * time.Hour),
		Spending: Spending{USD: wantSubsetCost}, UsedTokens: 1500, UsedRequests: 1}
	for _, requestedAt := range []time.Time{start, {}, start.Add(48 * time.Hour)} {
		event.RequestedAt = requestedAt
		store.RecordUsage(event)
		store.Read(func(state *State) {
			cycles := state.Keys["scope-a"].Cycles
			if len(cycles) != 2 || cycles["short"] != wantShort || cycles["long"] != wantLong {
				t.Fatalf("request time %s changed current cycles: %+v", requestedAt, cycles)
			}
		})
	}
	if rows := mustRequestEvents(t, store, RequestEventQuery{}).Entries; len(rows) != 3 {
		t.Fatal("usage history lost")
	}
	found := false
	for _, entry := range mustPluginLogs(t, store) {
		found = found || strings.Contains(entry.Message, "request time")
	}
	if !found {
		t.Fatal("missing time was not diagnosed")
	}
}

func TestUsageAfterAdministrativeChange(t *testing.T) {
	for _, mode := range []string{"independent", "unified", "shared"} {
		unified := mode != "independent"
		for _, operation := range []string{"reset", "rebind", "schedule"} {
			t.Run(fmt.Sprintf("%s/%s", mode, operation), func(t *testing.T) {
				start := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
				now := start
				store := newAccountStore(t, start)
				store.now = func() time.Time { return now }
				store.ReplaceAll(func(state *State) {
					state.Plans = []Plan{
						{ID: "daily", Currency: USD, Windows: []QuotaWindow{{ID: "default", Name: "额度", Amount: 5, PeriodSeconds: 86400}}},
						{ID: "weekly", Currency: USD, Windows: []QuotaWindow{{ID: "default", Name: "额度", Amount: 5, PeriodSeconds: 604800}}},
					}
					if unified {
						for i := range state.Plans {
							state.Plans[i].SharedQuota = mode == "shared"
							w := &state.Plans[i].Windows[0]
							w.CycleAnchorAt = start.Add(time.Duration(w.PeriodSeconds) * time.Second)
						}
					}
					state.Keys["scope-a"] = &KeyState{PlanID: "daily"}
				})
				store.Authorize("scope-a", now)
				store.RecordUsage(subsetEvent("scope-a", start))
				now = start.Add(time.Hour)
				var err error
				switch operation {
				case "reset":
					_, err = store.ResetQuota(ResetRequest{Mode: "all", Scopes: []string{"scope-a"}})
				case "rebind":
					err = store.BindKey("scope-a", "weekly")
				case "schedule":
					windows := append([]QuotaWindow(nil), store.state.Plans[0].Windows...)
					if unified {
						windows[0].CycleAnchorAt = now.Add(12 * time.Hour)
					} else {
						windows[0].PeriodSeconds = 43200
					}
					_, err = store.UpdatePlanWithBindings(PlanPatch{ID: "daily", Windows: &windows}, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				late := subsetEvent("scope-a", now)
				late.RequestedAt = start
				store.RecordUsage(late)
				if store.state.Keys["scope-a"].Cycles["default"].Spending.USD != 0 {
					t.Fatal("old completion restored cleared usage")
				}
				store.Authorize("scope-a", now)
				before := store.state.Keys["scope-a"].Cycles["default"]
				store.RecordUsage(late)
				if after := store.state.Keys["scope-a"].Cycles["default"]; after != before {
					t.Fatalf("old request charged replacement cycle: %+v", after)
				}
				store.RecordUsage(subsetEvent("scope-a", now))
				cycle := store.state.Keys["scope-a"].Cycles["default"]
				if cycle.Spending.USD != wantSubsetCost || cycle.UsedRequests != 1 || cycle.UsedTokens != 1500 {
					t.Fatalf("new usage lost: %+v", cycle)
				}
				if mode == "shared" {
					plan := store.state.FindPlan(store.state.Keys["scope-a"].PlanID)
					if pool := plan.Cycles["default"]; pool.Spending != cycle.Spending || pool.UsedRequests != 1 || pool.UsedTokens != 1500 {
						t.Fatalf("shared pool charged old usage: %+v", pool)
					}
				}
				if len(mustRequestEvents(t, store, RequestEventQuery{}).Entries) != 4 {
					t.Fatal("administrative change lost request history")
				}
			})
		}
	}
}

func TestReferenceUsageLogsAppliedTierRatesAndBillingModel(t *testing.T) {
	store, _ := newReferencePriceStore(t, 0)
	if _, err := store.ClearPluginLogs(); err != nil {
		t.Fatal(err)
	}
	store.RecordUsage(UsageEvent{
		UpstreamModel: "gpt-5.6-sol", RouteModel: "codex/gpt-5.6-sol(xhigh)", At: store.Now(),
		Breakdown: completeBreakdown(300000, 0, 0, 100, 0),
	})
	logs := mustPluginLogs(t, store)
	if len(logs) != 1 || logs[0].Level != PluginLogDebug {
		t.Fatalf("reference usage logs = %+v", logs)
	}
	for _, want := range []string{`billing_model="codex/gpt-5.6-sol"`, "input=$10", "output=$45", "cost=$3.00450000"} {
		if !strings.Contains(logs[0].Message, want) {
			t.Fatalf("reference usage log missing %q: %s", want, logs[0].Message)
		}
	}
}
