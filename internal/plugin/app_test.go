package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"cpa-key-billing/internal/billing"
)

func TestRegisterNegotiatesTheSchemaPerRequest(t *testing.T) {
	const omitRequestBodies = `"response_interceptor_omit_request_bodies"`
	app := newTestApp(t)
	t.Cleanup(app.Shutdown)
	configs := map[bool][]byte{true: testConfigYAML(t, true), false: testConfigYAML(t, false)}
	// One app serves every case in turn, so a schema kept from an earlier request would show.
	for _, test := range []struct {
		name, method string
		host         any
		enabled      bool
		schema       uint32
		omit         bool
	}{
		{"register at 13", MethodPluginRegister, 13, true, 13, true},
		{"register without the field", MethodPluginRegister, nil, true, 7, false},
		{"register at 7", MethodPluginRegister, 7, true, 7, false},
		{"reconfigure above 13", MethodPluginReconfigure, 14, true, 13, true},
		{"reconfigure at 12", MethodPluginReconfigure, 12, true, 7, false},
		{"reconfigure at 13 while disabled", MethodPluginReconfigure, 13, false, 13, false},
		{"reconfigure at 13", MethodPluginReconfigure, 13, true, 13, true},
		{"reconfigure without the field", MethodPluginReconfigure, nil, true, 7, false},
		{"reconfigure without the field while disabled", MethodPluginReconfigure, nil, false, 7, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := map[string]any{"config_yaml": configs[test.enabled]}
			if test.host != nil {
				request["schema_version"] = test.host
			}
			raw, err := app.HandleMethod(test.method, mustMarshal(t, request))
			if err != nil {
				t.Fatalf("%s error = %v", test.method, err)
			}
			var registration Registration
			decodeResult(t, raw, &registration)
			caps := registration.Capabilities
			if registration.SchemaVersion != test.schema || caps.ResponseInterceptorOmitRequestBodies != test.omit ||
				strings.Contains(string(raw), omitRequestBodies) != test.omit {
				t.Fatalf("schema = %d, want %d; capabilities = %+v, want omit = %v", registration.SchemaVersion, test.schema, caps, test.omit)
			}
			if caps.ResponseInterceptor != test.enabled || !caps.RequestInterceptorOmitBodyBefore || !caps.RequestInterceptorOmitBodyAfter {
				t.Fatalf("capabilities = %+v", caps)
			}
		})
	}
}

func TestRegisterDeclaresExpectedCapabilities(t *testing.T) {
	app := newConfiguredApp(t)
	raw, errHandle := app.HandleMethod(MethodPluginReconfigure, mustMarshal(t, LifecycleRequest{
		ConfigYAML: testConfigYAML(t, true),
	}))
	if errHandle != nil {
		t.Fatalf("plugin.reconfigure error = %v", errHandle)
	}
	var registration Registration
	decodeResult(t, raw, &registration)
	caps := registration.Capabilities
	if !caps.RequestInterceptor || !caps.ResponseInterceptor || !caps.RequestLifecyclePlugin || !caps.UsagePlugin || !caps.ManagementAPI || !caps.Scheduler || !caps.SchedulerAcrossPriorities || !caps.QuotaProvider {
		t.Fatalf("capabilities = %+v, want every hook billing depends on", caps)
	}
	// Admission reads only metadata, so the host need not copy request bodies.
	if !caps.RequestInterceptorOmitBodyBefore || !caps.RequestInterceptorOmitBodyAfter {
		t.Fatalf("capabilities = %+v, want request bodies omitted", caps)
	}
	if registration.Metadata.Name != PluginName || registration.Metadata.Version != Version {
		t.Fatalf("metadata = %+v", registration.Metadata)
	}
	if len(registration.Metadata.ConfigFields) == 0 {
		t.Fatal("ConfigFields is empty, the panel needs them to render the config form")
	}
	fields := make(map[string]ConfigField, len(registration.Metadata.ConfigFields))
	for _, field := range registration.Metadata.ConfigFields {
		fields[field.Name] = field
		if field.Default == nil {
			t.Fatalf("missing default for %s", field.Name)
		}
	}
	if fields["state_file"].Type != "string" || fields["debug"].Type != "boolean" ||
		fields["codex_fast_mode_billing"].Type != "boolean" || fields["allow_unpriced_models"].Type != "boolean" ||
		fields["audio_reference_prices"].Type != "boolean" || fields["audio_reference_prices"].Default != false ||
		fields["mask_api_key_view_emails"].Type != "boolean" || fields["allow_api_key_quota_reset"].Type != "boolean" ||
		fields["cny_per_usd"].Type != "number" || fields["cny_per_usd"].Default != float64(7) ||
		fields["request_event_retention_days"].Type != "integer" || fields["request_event_retention_days"].Default != float64(365) ||
		fields["routing"].Type != "object" || fields["enabled"].Name != "" {
		t.Fatalf("ConfigFields = %+v", registration.Metadata.ConfigFields)
	}
	routing, ok := fields["routing"].Default.(map[string]any)
	if !ok || routing["strategy"] != "round-robin" || routing["session-affinity"] != false || routing["session-affinity-ttl"] != "1h" || len(routing) != 3 {
		t.Fatalf("routing metadata defaults = %+v", fields["routing"].Default)
	}
}

func TestUnknownMethodReturnsErrorEnvelopeNotAnError(t *testing.T) {
	app := newConfiguredApp(t)
	raw, errHandle := app.HandleMethod("does.not.exist", nil)
	if errHandle != nil {
		t.Fatalf("unknown method returned a transport error = %v, want an error envelope", errHandle)
	}
	var envelope Envelope
	if errUnmarshal := json.Unmarshal(raw, &envelope); errUnmarshal != nil {
		t.Fatalf("decode envelope: %v", errUnmarshal)
	}
	if envelope.OK || envelope.Error == nil || envelope.Error.Code != "unknown_method" {
		t.Fatalf("envelope = %+v, want an unknown_method error", envelope)
	}
}

func TestConfigureReportsReferencePricePreloadFailure(t *testing.T) {
	requests := 0
	app := NewApp()
	app.SetHostCaller(func(method string, payload any) (json.RawMessage, error) {
		if method == hostAuthModels {
			return json.RawMessage(`{"credentials":[]}`), nil
		}
		request := payload.(hostHTTPRequest)
		if method != hostHTTPDo || request.Method != http.MethodGet || request.URL != billing.ModelsDevPricesURL || len(request.Headers) != 0 {
			t.Fatalf("unexpected reference price request: %s %+v", method, request)
		}
		requests++
		return mustJSONRaw(t, hostHTTPResponse{StatusCode: http.StatusServiceUnavailable}), nil
	})
	t.Cleanup(app.Shutdown)
	raw, errHandle := app.HandleMethod(MethodPluginRegister, mustMarshal(t, LifecycleRequest{
		ConfigYAML: testConfigYAML(t, true),
	}))
	if errHandle != nil {
		t.Fatalf("plugin.register error = %v", errHandle)
	}
	decodeResult(t, raw, nil)
	if requests != 1 {
		t.Fatalf("reference price preload requests = %d, want 1", requests)
	}
	page, errEvents := app.store.PluginLogsPage(billing.PluginLogQuery{Limit: 500})
	if errEvents != nil {
		t.Fatal(errEvents)
	}
	events := page.Entries
	if len(events) == 0 || events[0].Level != billing.PluginLogError ||
		!strings.Contains(events[0].Message, "Failed to sync models.dev reference prices") {
		t.Fatalf("events = %+v, want the preload failure", events)
	}
}

func TestManagementRegistrationExposesOnlyCurrentEndpoints(t *testing.T) {
	registration := managementRegistration()
	wantRoutes := map[string]bool{}
	for _, value := range []string{
		"GET /keys", "GET /plans", "GET /routes", "GET /credentials", "GET /models", "GET /currency", "GET /prices", "GET /prices/reference",
		"POST /prices/reference/refresh", "PUT /prices", "DELETE /prices", "GET /prices/reference/status",
		"POST /plans", "PATCH /plans", "DELETE /plans", "POST /plans/reset",
		"POST /routes", "PATCH /routes", "DELETE /routes", "PUT /keys/routes",
		"POST /keys/bind", "POST /keys/unbind", "POST /keys/reset",
		"POST /keys/label", "POST /keys/concurrency", "POST /keys/sync",
		"POST /credentials/sync", "GET /credentials/test-model", "POST /credentials/test-model", "POST /credentials/test",
		"GET /analysis", "GET /analysis/speed", "GET /events", "DELETE /events", "GET /events/keys", "GET /errors",
		"GET /plugin-logs", "DELETE /plugin-logs", "GET /auth-files", "GET /auth-files/quota",
		"POST /auth-files/quota/reset", "GET /auth-files/history", "GET /usage/models",
		"GET /ai-providers", "POST /ai-providers/balance", "POST /ai-providers/note",
	} {
		wantRoutes[value] = false
	}
	if len(registration.Routes) != len(wantRoutes) {
		t.Fatalf("routes = %d, want %d: %+v", len(registration.Routes), len(wantRoutes), registration.Routes)
	}
	for _, route := range registration.Routes {
		if !strings.HasPrefix(route.Path, managementBase+"/") || strings.ContainsAny(route.Path, ":*") {
			t.Fatalf("invalid management route: %+v", route)
		}
		key := route.Method + " " + strings.TrimPrefix(route.Path, managementBase)
		if _, ok := wantRoutes[key]; !ok {
			t.Fatalf("unexpected management route %q", key)
		}
		if wantRoutes[key] {
			t.Fatalf("duplicate management route %q", key)
		}
		wantRoutes[key] = true
	}

	wantResources := map[string]bool{
		"/ui": false, "/profile": false, "/subscription": false, "/routing": false, "/currency": false, "/prices": false,
		"/analysis": false, "/analysis/speed": false, "/events": false, "/errors": false,
		"/auth-files": false, "/auth-files/quota": false, "/auth-files/quota/reset": false, "/auth-files/history": false,
		"/usage/models": false, "/ai-providers": false,
	}
	if len(registration.Resources) != len(wantResources) {
		t.Fatalf("resources = %d, want %d: %+v", len(registration.Resources), len(wantResources), registration.Resources)
	}
	menuCount := 0
	for _, resource := range registration.Resources {
		path := strings.TrimPrefix(resource.Path, resourceBase)
		if _, ok := wantResources[path]; !ok {
			t.Fatalf("unexpected resource route %q", path)
		}
		wantResources[path] = true
		if resource.Menu != "" {
			menuCount++
			if path != "/ui" || resource.Menu != MenuLabel {
				t.Fatalf("invalid menu resource: %+v", resource)
			}
		}
	}
	if menuCount != 1 {
		t.Fatalf("menu resources = %d, want 1", menuCount)
	}
}

func TestManagementRejectsLookalikeRoutePrefixes(t *testing.T) {
	app := newTestApp(t)
	for _, path := range []string{managementBase + "-other/keys", resourceBase + "-other/ui"} {
		raw, errHandle := app.handleManagement(mustMarshal(t, ManagementRequest{
			Method: http.MethodGet,
			Path:   path,
		}))
		if errHandle != nil {
			t.Fatalf("handleManagement(%q): %v", path, errHandle)
		}
		var envelope Envelope
		if errUnmarshal := json.Unmarshal(raw, &envelope); errUnmarshal != nil {
			t.Fatal(errUnmarshal)
		}
		var response ManagementResponse
		if errUnmarshal := json.Unmarshal(envelope.Result, &response); errUnmarshal != nil {
			t.Fatal(errUnmarshal)
		}
		if response.StatusCode != http.StatusNotFound {
			t.Fatalf("handleManagement(%q) status = %d", path, response.StatusCode)
		}
	}
}

func TestHandleMethodRecoversFromPanic(t *testing.T) {
	app := newTestApp(t)
	t.Cleanup(app.Shutdown)
	app.SetHostCaller(func(string, any) (json.RawMessage, error) { panic("host callback failed") })
	_, errHandle := app.HandleMethod(MethodManagementHandle, mustMarshal(t, ManagementRequest{
		Method: http.MethodGet, Path: managementBase + routeAuthFiles,
	}))
	if errHandle == nil {
		t.Fatal("a panicking handler returned no error")
	}
}

func TestAudioReferencePricesLifecycleAndCompatibility(t *testing.T) {
	catalog := []byte(`{
		"models": {
			"openai/gpt-audio": {}, "openai/gpt-same-audio": {}, "openai/gpt-audio-zero": {},
			"openai/gpt-audio-tiered": {}, "openai/gpt-audio-unsupported-tier": {}
		},
		"providers": {
			"openai": {
				"id": "openai", "name": "OpenAI",
				"models": {
					"gpt-audio": {"id": "gpt-audio", "cost": {"input": 2.5, "output": 10, "cache_read": 1.25, "input_audio": 40, "output_audio": 80}},
					"gpt-same-audio": {"id": "gpt-same-audio", "cost": {"input": 1, "output": 2, "input_audio": 1, "output_audio": 2}},
					"gpt-audio-zero": {"id": "gpt-audio-zero", "cost": {"input": 1, "output": 2, "input_audio": 0}},
					"gpt-audio-tiered": {"id": "gpt-audio-tiered", "cost": {
						"input": 1, "output": 2, "cache_read": 0.25, "input_audio": 3,
						"tiers": [{"input": 2, "output": 4, "cache_read": 0.5, "input_audio": 3, "tier": {"type": "context", "size": 200000}}]
					}},
					"gpt-audio-unsupported-tier": {"id": "gpt-audio-unsupported-tier", "cost": {
						"input": 1, "output": 2, "input_audio": 3,
						"tiers": [{"input": 2, "output": 4, "input_audio": 6, "tier": {"type": "context", "size": 200000}}]
					}}
				}
			},
			"reseller": {
				"id": "reseller",
				"models": {
					"gpt-audio": {"id": "gpt-audio", "cost": {"input": 2.5, "output": 10}},
					"gpt-audio-unsupported-tier": {"id": "gpt-audio-unsupported-tier", "cost": {"input": 1, "output": 2}}
				}
			}
		}
	}`)
	newAudioApp := func() *App {
		app := newApp(billing.NewStore(openRepository, func(context.Context) ([]byte, error) { return catalog, nil }))
		t.Cleanup(app.Shutdown)
		return app
	}
	rateEq := func(p *float64, want float64) bool { return p != nil && *p == want }

	configure := func(t *testing.T, app *App, method, stateFile string, audioRef bool, hostSchema uint32) {
		t.Helper()
		req := map[string]any{
			"config_yaml": []byte("enabled: true\nstate_file: " + strconv.Quote(stateFile) +
				"\naudio_reference_prices: " + strconv.FormatBool(audioRef) + "\n"),
		}
		if hostSchema > 0 {
			req["schema_version"] = hostSchema
		}
		raw, err := app.HandleMethod(method, mustMarshal(t, req))
		if err != nil {
			t.Fatalf("%s error = %v", method, err)
		}
		var reg Registration
		decodeResult(t, raw, &reg)
		wantHostAudio := hostSchema >= 13
		wantSchema := MinSchemaVersion
		if wantHostAudio {
			wantSchema = SchemaVersion
		}
		if reg.SchemaVersion != wantSchema || app.schedulerReject.Load() != wantHostAudio {
			t.Fatalf("schema=%d (want %d), schedulerReject=%t (want %t)", reg.SchemaVersion, wantSchema, app.schedulerReject.Load(), wantHostAudio)
		}
		cfg := app.store.Config()
		if cfg.AudioReferencePrices != audioRef || cfg.HostSupportsAudioTokens != wantHostAudio ||
			cfg.AllowAudioReferencePrices() != (audioRef && wantHostAudio) {
			t.Fatalf("config=%+v, want switch=%t host=%t", cfg, audioRef, wantHostAudio)
		}
	}

	intercept := func(t *testing.T, app *App, model string) RequestInterceptResponse {
		t.Helper()
		raw, err := app.HandleMethod(MethodRequestInterceptBefore, mustMarshal(t, RequestInterceptRequest{
			SourceFormat: "openai", Model: model, RequestedModel: model,
		}))
		if err != nil {
			t.Fatalf("intercept %s: %v", model, err)
		}
		var resp RequestInterceptResponse
		decodeResult(t, raw, &resp)
		return resp
	}

	assertVisibility := func(t *testing.T, app *App, wantAudio bool) {
		t.Helper()
		wantAudioSrc := billing.PriceSourceNone
		if wantAudio {
			wantAudioSrc = billing.PriceSourceReference
		}
		// Exercise ResolveModelPrice twice so LRU cache hits cannot bypass toggles.
		for range 2 {
			for _, tc := range []struct {
				model string
				want  billing.PriceSource
			}{
				{"gpt-audio", wantAudioSrc},
				{"gpt-audio-zero", wantAudioSrc},
				{"gpt-audio-tiered", wantAudioSrc},
				{"gpt-same-audio", billing.PriceSourceReference},
				{"gpt-audio-unsupported-tier", billing.PriceSourceNone},
			} {
				p, _, err := app.store.ResolveModelPrice(tc.model, tc.model, false)
				if err != nil || p.Source != tc.want {
					t.Fatalf("%s price = %+v, err=%v, want source=%s", tc.model, p, err, tc.want)
				}
				if tc.model == "gpt-audio" && wantAudio &&
					(p.CacheReadPer1M != 1.25 || !rateEq(p.AudioInputPer1M, 40) || p.AudioCacheReadPer1M != nil || !rateEq(p.AudioOutputPer1M, 80)) {
					t.Fatalf("gpt-audio rates = %+v", p)
				}
				if tc.model == "gpt-same-audio" && (p.AudioInputPer1M != nil || p.AudioOutputPer1M != nil) {
					t.Fatalf("gpt-same-audio audio rates = %+v", p)
				}
			}
		}

		if resp := intercept(t, app, "gpt-audio"); resp.Terminate == wantAudio {
			t.Fatalf("intercept gpt-audio terminate=%t, want %t", resp.Terminate, !wantAudio)
		}
		if resp := intercept(t, app, "gpt-same-audio"); resp.Terminate {
			t.Fatalf("standard audio-equal model rejected: %+v", resp)
		}

		var rows []billing.PriceRow
		callOK(t, app, http.MethodGet, routePrices,
			url.Values{"model": {"gpt-audio", "gpt-same-audio", "gpt-audio-unsupported-tier"}, "include_custom": {"false"}}, nil, http.StatusOK, &rows)
		if len(rows) != 3 || rows[0].Source != wantAudioSrc ||
			rows[1].Source != billing.PriceSourceReference || rows[2].Source != billing.PriceSourceNone {
			t.Fatalf("GET /prices = %+v, wantAudio=%t", rows, wantAudio)
		}

		var search struct {
			Prices []billing.ReferencePrice `json:"prices"`
		}
		callOK(t, app, http.MethodGet, routePrices+"/reference",
			url.Values{"q": {"openai/gpt-audio"}, "limit": {"20"}}, nil, http.StatusOK, &search)
		hasModel := func(prices []billing.ReferencePrice, model string) bool {
			return slices.ContainsFunc(prices, func(p billing.ReferencePrice) bool {
				return p.ProviderID == "openai" && p.ModelID == model
			})
		}
		if hasModel(search.Prices, "gpt-audio") != wantAudio || hasModel(search.Prices, "gpt-audio-unsupported-tier") {
			t.Fatalf("GET /prices/reference openai/gpt-audio = %+v, wantAudio=%t", search.Prices, wantAudio)
		}
		if !wantAudio && slices.ContainsFunc(search.Prices, func(p billing.ReferencePrice) bool {
			return p.PriceRates != nil && (p.AudioInputPer1M != nil || p.AudioCacheReadPer1M != nil || p.AudioOutputPer1M != nil)
		}) {
			t.Fatalf("GET /prices/reference leaked audio-differential price when disabled: %+v", search.Prices)
		}
		callOK(t, app, http.MethodGet, routePrices+"/reference",
			url.Values{"q": {"gpt-same-audio"}, "limit": {"20"}}, nil, http.StatusOK, &search)
		if len(search.Prices) != 1 || !hasModel(search.Prices, "gpt-same-audio") {
			t.Fatalf("GET /prices/reference gpt-same-audio = %+v", search.Prices)
		}
	}

	dir := t.TempDir()
	state1, state2, state3 := filepath.Join(dir, "state1.db"), filepath.Join(dir, "state2.db"), filepath.Join(dir, "state3.db")
	app, restarted := newAudioApp(), newAudioApp()

	// Exercise hot toggle, schema downgrade/upgrade, DB switches, and reopening persisted audio rates on an older host.
	for _, step := range []struct {
		name       string
		app        *App
		method     string
		state      string
		audioRef   bool
		hostSchema uint32
		wantAudio  bool
	}{
		{"register disabled on schema 13", app, MethodPluginRegister, state1, false, 13, false},
		{"hot enable on schema 13", app, MethodPluginReconfigure, state1, true, 13, true},
		{"hot downgrade to schema 12", app, MethodPluginReconfigure, state1, true, 12, false},
		{"hot upgrade to schema 14", app, MethodPluginReconfigure, state1, true, 14, true},
		{"hot disable on schema 13", app, MethodPluginReconfigure, state1, false, 13, false},
		{"switch db disabled on schema 13", app, MethodPluginReconfigure, state2, false, 13, false},
		{"switch db enabled on schema 12", app, MethodPluginReconfigure, state3, true, 12, false},
		{"reopen persisted db on schema 12", restarted, MethodPluginRegister, state1, true, 12, false},
		{"reconfigure reopened db without schema", restarted, MethodPluginReconfigure, state1, true, 0, false},
	} {
		t.Run(step.name, func(t *testing.T) {
			configure(t, step.app, step.method, step.state, step.audioRef, step.hostSchema)
			assertVisibility(t, step.app, step.wantAudio)
		})
	}

	// User-configured custom audio prices remain active regardless of switch and host schema.
	audioIn, audioRead, audioOut := 12.0, 2.0, 24.0
	if _, err := restarted.store.UpsertPrice(billing.CustomPrice{
		ModelID: "custom-audio",
		PriceRates: billing.PriceRates{
			InputPer1M: 1, OutputPer1M: 2,
			AudioInputPer1M: &audioIn, AudioCacheReadPer1M: &audioRead, AudioOutputPer1M: &audioOut,
		},
	}); err != nil {
		t.Fatal(err)
	}
	p, _, err := restarted.store.ResolveModelPrice("custom-audio", "custom-audio", false)
	if err != nil || p.Source != billing.PriceSourceCustom ||
		!rateEq(p.AudioInputPer1M, 12) || !rateEq(p.AudioCacheReadPer1M, 2) || !rateEq(p.AudioOutputPer1M, 24) {
		t.Fatalf("custom audio price blocked on old host: %+v, err=%v", p, err)
	}
	if resp := intercept(t, restarted, "custom-audio"); resp.Terminate {
		t.Fatalf("custom audio model rejected on old host: %+v", resp)
	}
}
