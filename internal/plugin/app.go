package plugin

import (
	"container/list"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"cpa-key-billing/internal/billing"
	"cpa-key-billing/internal/sqlite"
)

type HostCaller func(method string, payload any) (json.RawMessage, error)

type App struct {
	store              *billing.Store
	hostCaller         HostCaller
	requestOrigins     map[requestOriginKey]*list.Element
	requestOriginOrder list.List
	requestOriginsMu   sync.Mutex
	routingMu          sync.Mutex
	directory          credentialDirectory
	scheduler          subsetScheduler
	schedulerReject    atomic.Bool
	pending            map[string]pendingRouteLog
	pendingSequence    uint64
}

func (a *App) SetHostCaller(caller HostCaller) {
	a.hostCaller = caller
}

func NewApp() *App {
	return newApp(nil)
}

func newApp(store *billing.Store) *App {
	app := &App{
		store:          store,
		requestOrigins: make(map[requestOriginKey]*list.Element),
		pending:        make(map[string]pendingRouteLog),
	}
	if app.store == nil {
		app.store = billing.NewStore(openRepository, app.downloadReferencePrices)
	}
	return app
}

func openRepository(path string) (billing.Repository, error) {
	return sqlite.Open(path, quotaHeaderReport)
}

// HandleMethod keeps panics from crossing the plugin's C ABI boundary.
func (a *App) HandleMethod(method string, request []byte) (response []byte, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			response = nil
			err = fmt.Errorf("Plugin call %s panicked: %v", method, recovered)
			a.store.AddPluginLog(billing.PluginLogError, "%v", err)
		}
	}()
	switch method {
	case MethodPluginRegister, MethodPluginReconfigure:
		registration, errRegister := a.register(request)
		if errRegister != nil {
			a.store.AddPluginLog(billing.PluginLogError, "Failed to apply plugin configuration: %v", errRegister)
			return nil, errRegister
		}
		return OKEnvelope(registration)
	case MethodRequestInterceptBefore:
		return a.interceptBeforeAuth(request)
	case MethodRequestInterceptAfter:
		return a.interceptAfterAuth(request)
	case MethodRequestComplete:
		return a.completeRequest(request)
	case MethodResponseInterceptAfter:
		return a.interceptResponse(request)
	case MethodSchedulerPick:
		return a.pickCredential(request)
	case MethodUsageHandle:
		return a.handleUsage(request)
	case MethodQuotaIdentifier:
		return OKEnvelope(map[string]string{"identifier": PluginID})
	case MethodQuotaDescribe:
		return OKEnvelope(QuotaDescription{SupportedProviders: authQuotaProviders, DisplayName: MenuLabel, SupportsReset: true})
	case MethodQuotaFetch, MethodQuotaReset:
		return a.handleQuota(method, request)
	case MethodManagementRegister:
		return OKEnvelope(managementRegistration())
	case MethodManagementHandle:
		return a.handleManagement(request)
	default:
		return ErrorEnvelope("unknown_method", "Unsupported plugin method: "+method, http.StatusNotFound), nil
	}
}

func (a *App) Shutdown() {
	a.store.Close()
}

// Hosts below schema 13 do not guarantee audio token detail fields on usage.handle.
const audioReferencePricesSchemaVersion uint32 = 13

func (a *App) register(raw []byte) (Registration, error) {
	var req LifecycleRequest
	if len(raw) > 0 {
		if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
			return Registration{}, fmt.Errorf("Parse plugin lifecycle request: %w", errUnmarshal)
		}
	}
	cfg, errDecode := billing.DecodeConfig(req.ConfigYAML)
	if errDecode != nil {
		return Registration{}, errDecode
	}
	schemaVersion := MinSchemaVersion
	if req.SchemaVersion >= ResponseOmitRequestBodiesSchemaVersion {
		schemaVersion = min(req.SchemaVersion, SchemaVersion)
	}
	cfg.HostSupportsAudioTokens = schemaVersion >= audioReferencePricesSchemaVersion
	if errConfigure := a.store.Configure(cfg); errConfigure != nil {
		return Registration{}, errConfigure
	}
	a.scheduler.configure(cfg.Routing, cfg.Enabled)
	// Refresh records its result; a download failure does not disable custom prices.
	_, _ = a.store.EnsureReferencePrices()
	a.schedulerReject.Store(schemaVersion >= SchedulerRejectSchemaVersion)
	return registration(schemaVersion, cfg.Enabled), nil
}

func registration(schemaVersion uint32, enabled bool) Registration {
	defaults := billing.DefaultConfig()
	return Registration{
		SchemaVersion: schemaVersion,
		Metadata: Metadata{
			Name:             PluginName,
			Version:          Version,
			Author:           PluginName,
			GitHubRepository: GitHubRepository,
			Logo:             pluginLogo,
			ConfigFields: []ConfigField{
				{
					Name:        "routing",
					Default:     defaults.Routing,
					Type:        "object",
					Description: "Credential routing: strategy (round-robin, weighted-round-robin, fill-first), session-affinity, and session-affinity-ttl. Applies to credential-restricted routes.",
				},
				{
					Name:        "debug",
					Default:     defaults.Debug,
					Type:        "boolean",
					Description: "Record debug logs, including routing and reference price matching",
				},
				{
					Name:        "codex_fast_mode_billing",
					Default:     defaults.CodexFastModeBilling,
					Type:        "boolean",
					Description: "Bill Codex requests sent upstream at the priority tier at 2.5 times the standard cost",
				},
				{
					Name:        "allow_unpriced_models",
					Default:     defaults.AllowUnpricedModels,
					Type:        "boolean",
					Description: "Admit requests for models without a price and record their usage at zero cost",
				},
				{
					Name:        "audio_reference_prices",
					Default:     defaults.AudioReferencePrices,
					Type:        "boolean",
					Description: "Use models.dev reference prices with separate audio token rates when the host supports schema 13 or newer",
				},
				{
					Name:        "cny_per_usd",
					Default:     defaults.CNYPerUSD,
					Type:        "number",
					Description: "Exchange rate in CNY per USD, used to convert amounts between currencies",
				},
				{
					Name:        "mask_api_key_view_emails",
					Default:     defaults.MaskAPIKeyViewEmails,
					Type:        "boolean",
					Description: "Mask email addresses in API key account responses",
				},
				{
					Name:        "allow_api_key_quota_reset",
					Default:     defaults.AllowAPIKeyQuotaReset,
					Type:        "boolean",
					Description: "Allow API key users to reset Codex and Claude auth file quotas using upstream resets",
				},
				{
					Name:        "request_event_retention_days",
					Default:     defaults.RequestEventRetentionDays,
					Type:        "integer",
					Description: "Days to keep request and error events",
				},
				{
					Name:        "state_file",
					Default:     defaults.StateFile,
					Type:        "string",
					Description: "Billing database file path",
				},
			},
		},
		Capabilities: Capabilities{
			RequestInterceptor:                   true,
			RequestInterceptorOmitBodyBefore:     true,
			RequestInterceptorOmitBodyAfter:      true,
			ResponseInterceptor:                  enabled,
			ResponseInterceptorOmitRequestBodies: enabled && schemaVersion >= ResponseOmitRequestBodiesSchemaVersion,
			RequestLifecyclePlugin:               true,
			UsagePlugin:                          true,
			ManagementAPI:                        true,
			Scheduler:                            true,
			SchedulerAcrossPriorities:            true,
			QuotaProvider:                        true,
		},
	}
}
