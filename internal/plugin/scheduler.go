package plugin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cpa-key-billing/internal/billing"
)

const maxPoolsPerKey = 256
const maxCredentialsPerPool = 1024

type subsetScheduleState struct {
	LastUsed   time.Time
	LastPicked string
	Current    map[string]int64
	Weights    map[string]int64
}

type subsetScheduler struct {
	mu       sync.Mutex
	strategy string
	keys     map[string]map[string]*subsetScheduleState
	sessions sessionBindings
}

func (s *subsetScheduler) configure(cfg billing.RoutingConfig, enabled bool) {
	var ttl time.Duration
	if cfg.SessionAffinity {
		ttl, _ = time.ParseDuration(cfg.SessionAffinityTTL) // Validated before configuration.
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if enabled && s.strategy == cfg.Strategy && s.sessions.ttl == ttl {
		return
	}
	s.strategy = cfg.Strategy
	s.keys = nil
	s.sessions = sessionBindings{ttl: ttl}
}

func candidateWeight(candidate SchedulerAuthCandidate) int64 {
	raw := strings.TrimSpace(candidate.Attributes["weight"])
	if raw == "" {
		return 1
	}
	weight, _ := strconv.ParseInt(raw, 10, 64)
	return max(0, weight)
}

func routingPoolKey(provider, model string, routing billing.RouteRule) string {
	// Route permissions isolate both rotation progress and session bindings. A
	// model-only policy change does not alter credential selection for this model.
	policy := routing
	policy.Models, policy.DeniedModels = nil, nil
	raw, _ := json.Marshal(policy)
	sum := sha256.Sum256(raw)
	return strings.ToLower(strings.TrimSpace(provider)) + "\x00" + billing.ModelWithoutThinkingSuffix(model) + "\x00" + hex.EncodeToString(sum[:])
}

func (s *subsetScheduler) pick(scope, pool string, metadata map[string]any, candidates []SchedulerAuthCandidate, now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	key, preferred := s.sessions.lookup(scope, pool, metadata, now)
	selected := s.selectCredential(scope, pool, preferred, candidates, now)
	if key.Session != "" && selected != "" {
		s.sessions.bind(key, selected, now)
	}
	return selected
}

func (s *subsetScheduler) selectCredential(scope, pool, preferred string, candidates []SchedulerAuthCandidate, now time.Time) string {
	highest := make([]SchedulerAuthCandidate, 0, len(candidates))
	priority := math.MinInt
	for _, candidate := range candidates {
		if s.strategy == "weighted-round-robin" && candidateWeight(candidate) == 0 {
			continue
		}
		// Affinity outranks priority and leaves rotation untouched.
		if preferred != "" && candidate.ID == preferred {
			if state := s.keys[scope][pool]; state != nil {
				state.LastUsed = now
			}
			return preferred
		}
		if candidate.Priority > priority {
			priority = candidate.Priority
			highest = highest[:0]
		}
		if candidate.Priority == priority {
			highest = append(highest, candidate)
		}
	}
	if len(highest) == 0 {
		return ""
	}
	sort.Slice(highest, func(i, j int) bool { return highest[i].ID < highest[j].ID })
	return s.pool(scope, pool, now).pick(s.strategy, highest)
}

func (s *subsetScheduler) pool(scope, pool string, now time.Time) *subsetScheduleState {
	if s.keys == nil {
		s.keys = make(map[string]map[string]*subsetScheduleState)
	}
	pools := s.keys[scope]
	if pools == nil {
		pools = make(map[string]*subsetScheduleState)
		s.keys[scope] = pools
	}
	state := pools[pool]
	if state == nil {
		if len(pools) >= maxPoolsPerKey {
			var oldest string
			for key, candidate := range pools {
				if oldest == "" || candidate.LastUsed.Before(pools[oldest].LastUsed) {
					oldest = key
				}
			}
			delete(pools, oldest)
		}
		state = &subsetScheduleState{}
		pools[pool] = state
	}
	state.LastUsed = now
	return state
}

func (state *subsetScheduleState) pick(strategy string, candidates []SchedulerAuthCandidate) string {
	if strategy == "fill-first" {
		return candidates[0].ID
	}
	if strategy != "weighted-round-robin" {
		// Resume after the last credential identity even if the candidate set
		// shrinks on retry or during cooldown; a slice index would skip accounts.
		index := sort.Search(len(candidates), func(i int) bool { return candidates[i].ID > state.LastPicked })
		if index == len(candidates) {
			index = 0
		}
		state.LastPicked = candidates[index].ID
		return state.LastPicked
	}
	if state.Current == nil {
		state.Current = make(map[string]int64)
	}
	if state.Weights == nil {
		state.Weights = make(map[string]int64)
	}
	weights := make(map[string]int64, len(candidates))
	changed := false
	for _, candidate := range candidates {
		weight := candidateWeight(candidate)
		weights[candidate.ID] = weight
		if previous, ok := state.Weights[candidate.ID]; ok && previous != weight {
			changed = true
		}
		state.Weights[candidate.ID] = weight
	}
	if changed {
		clear(state.Current)
	}
	// Missing candidates are often temporary. Retain their credits, bounding
	// both maps so weight changes cannot leave an unbounded history behind.
	if len(state.Current) > maxCredentialsPerPool || len(state.Weights) > maxCredentialsPerPool {
		for id := range state.Current {
			if _, ok := weights[id]; !ok {
				delete(state.Current, id)
			}
		}
		for id := range state.Weights {
			if _, ok := weights[id]; !ok {
				delete(state.Weights, id)
			}
		}
	}
	selected := ""
	highest, total := int64(0), int64(0)
	for _, candidate := range candidates {
		weight := weights[candidate.ID]
		total = schedulingScore(total, weight)
		state.Current[candidate.ID] = schedulingScore(state.Current[candidate.ID], weight)
		score := state.Current[candidate.ID]
		if selected == "" || score > highest {
			selected, highest = candidate.ID, score
		}
	}
	state.Current[selected] = schedulingScore(state.Current[selected], -total)
	return selected
}

func schedulingScore(value, delta int64) int64 {
	if delta > 0 && value > math.MaxInt64-delta {
		return math.MaxInt64
	}
	if delta < 0 && value < math.MinInt64-delta {
		return math.MinInt64
	}
	return value + delta
}

func (s *subsetScheduler) prune(scopes map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for scope := range s.keys {
		if _, ok := scopes[scope]; !ok {
			delete(s.keys, scope)
		}
	}
	for key, element := range s.sessions.byKey {
		if _, ok := scopes[key.Scope]; !ok {
			s.sessions.remove(element)
		}
	}
}

func (a *App) pickCredential(raw []byte) ([]byte, error) {
	var req SchedulerPickRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("Parse upstream credential scheduling parameters: %w", err)
	}
	if !a.store.Enabled() {
		return OKEnvelope(SchedulerPickResponse{Handled: false})
	}
	if metadataString(req.Options.Metadata, MetadataSource) == SourcePluginHostModelCallback {
		return OKEnvelope(SchedulerPickResponse{Handled: false})
	}
	scope := metadataString(req.Options.Metadata, MetadataCallerScope)
	if scope == "" {
		return OKEnvelope(SchedulerPickResponse{Handled: false})
	}
	routing := a.store.Routing(scope)
	if !routing.RestrictsCredentials() {
		return OKEnvelope(SchedulerPickResponse{Handled: false})
	}
	ids := make([]string, len(req.Candidates))
	for i, candidate := range req.Candidates {
		ids[i] = candidate.ID
	}
	directory, err := a.routingDirectory(func(directory credentialDirectory) bool {
		return slices.ContainsFunc(ids, func(id string) bool { return directory.allows(id, routing) })
	}, ids...)
	if err != nil {
		return nil, fmt.Errorf("Read upstream credentials: %w", err)
	}
	allowed := slices.DeleteFunc(req.Candidates, func(candidate SchedulerAuthCandidate) bool {
		return !directory.allows(candidate.ID, routing)
	})
	pool := routingPoolKey(req.Provider, req.Model, routing)
	if id := a.scheduler.pick(scope, pool, req.Options.Metadata, allowed, a.store.Now()); id != "" {
		return OKEnvelope(SchedulerPickResponse{AuthID: id, Handled: true})
	}
	shortfall := routeUnavailable
	if !directory.serves(routing, req.Model) {
		shortfall = routeNoCredential
	}
	const code = "no_routed_credential"
	if a.schedulerReject.Load() {
		return OKEnvelope(SchedulerPickResponse{
			Handled: true, Reject: true,
			RejectReason: shortfall.message(req.Model), RejectCode: code, RejectHTTPStatus: shortfall.status,
		})
	}
	return ErrorEnvelope(code, shortfall.message(req.Model), shortfall.status), nil
}
