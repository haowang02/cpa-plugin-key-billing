package plugin

import (
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

// The host rejects a plugin that declares a newer schema than its own.
const (
	ABIVersion       uint32 = 1
	MinSchemaVersion uint32 = 7
	SchemaVersion    uint32 = 13

	// Hosts accept response_interceptor_omit_request_bodies from this schema on.
	ResponseOmitRequestBodiesSchemaVersion uint32 = 13
	// Some hosts below this schema already accept SchedulerPickResponse.Reject, but not all of them keep
	// RejectHTTPStatus. 13 is the conservative negotiated level at which the 403 or 503 is sure to survive.
	SchedulerRejectSchemaVersion uint32 = 13
)

// PluginID is also the library file name, the plugins.configs key and the route segment.
const (
	PluginID   = "cpa-key-billing"
	PluginName = "cpa-key-billing"
	Version    = "1.5.5"

	MenuLabel       = "CPA Key Billing"
	MenuDescription = "Manage downstream API key routing, billing, concurrency limits, subscription quotas, and usage"

	GitHubRepository = "https://github.com/haowang02/cpa-plugin-key-billing"
)

const (
	MethodPluginRegister    = "plugin.register"
	MethodPluginReconfigure = "plugin.reconfigure"

	MethodRequestInterceptBefore = "request.intercept_before"
	MethodRequestInterceptAfter  = "request.intercept_after"
	MethodRequestComplete        = "request.complete"
	MethodSchedulerPick          = "scheduler.pick"
	MethodResponseInterceptAfter = "response.intercept_after"

	MethodUsageHandle = "usage.handle"

	MethodManagementRegister = "management.register"
	MethodManagementHandle   = "management.handle"
	MethodQuotaIdentifier    = "quota.identifier"
	MethodQuotaDescribe      = "quota.describe"
	MethodQuotaFetch         = "quota.fetch"
	MethodQuotaReset         = "quota.reset"
)

const (
	// MetadataCallerScope is hex sha256("cli-proxy-api:caller-scope:v1\x00"+apiKey), the only downstream key
	// identifier at interception, covering keys sent in query strings as well as headers.
	MetadataCallerScope        = "caller_scope"
	MetadataGenerate           = "generate"
	MetadataSource             = "source"
	MetadataRequestPath        = "request_path"
	MetadataAuthSelectionModel = "auth_selection_model"
	MetadataSelectedAuth       = "selected_auth_id"
	// Nested plugin-initiated executions bypass client model and quota checks.
	SourcePluginHostModelCallback = "plugin_host_model_callback"
)

const (
	ResponseKindExecution   = "execution"
	ResponseKindCountTokens = "count_tokens"
	ResponseKindModelList   = "model_list"
)

type Envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *EnvelopeError  `json:"error,omitempty"`
}

type EnvelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

type LifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type Registration struct {
	SchemaVersion uint32       `json:"schema_version"`
	Metadata      Metadata     `json:"metadata"`
	Capabilities  Capabilities `json:"capabilities"`
}

type Metadata struct {
	Name             string        `json:"Name"`
	Version          string        `json:"Version"`
	Author           string        `json:"Author"`
	GitHubRepository string        `json:"GitHubRepository"`
	Logo             string        `json:"Logo"`
	ConfigFields     []ConfigField `json:"ConfigFields"`
}

type ConfigField struct {
	Name        string `json:"Name"`
	Type        string `json:"Type"`
	Default     any    `json:"Default"`
	Description string `json:"Description"`
}

type Capabilities struct {
	RequestInterceptor                   bool `json:"request_interceptor"`
	RequestInterceptorOmitBodyBefore     bool `json:"request_interceptor_omit_body_before"`
	RequestInterceptorOmitBodyAfter      bool `json:"request_interceptor_omit_body_after"`
	ResponseInterceptor                  bool `json:"response_interceptor"`
	ResponseInterceptorOmitRequestBodies bool `json:"response_interceptor_omit_request_bodies,omitempty"`
	RequestLifecyclePlugin               bool `json:"request_lifecycle_plugin"`
	UsagePlugin                          bool `json:"usage_plugin"`
	ManagementAPI                        bool `json:"management_api"`
	Scheduler                            bool `json:"scheduler"`
	SchedulerAcrossPriorities            bool `json:"scheduler_across_priorities"`
	QuotaProvider                        bool `json:"quota_provider"`
}

type SchedulerPickRequest struct {
	Provider string `json:"Provider"`
	Model    string `json:"Model"`
	Options  struct {
		Metadata map[string]any `json:"Metadata"`
	} `json:"Options"`
	Candidates []SchedulerAuthCandidate `json:"Candidates"`
}

type SchedulerAuthCandidate struct {
	ID         string            `json:"ID"`
	Priority   int               `json:"Priority"`
	Attributes map[string]string `json:"Attributes"`
}

// SchedulerPickResponse ends the request without a scheduling retry only when both Handled and Reject are set.
type SchedulerPickResponse struct {
	AuthID           string `json:"AuthID,omitempty"`
	Handled          bool   `json:"Handled"`
	Reject           bool   `json:"Reject,omitempty"`
	RejectReason     string `json:"RejectReason,omitempty"`
	RejectCode       string `json:"RejectCode,omitempty"`
	RejectHTTPStatus int    `json:"RejectHTTPStatus,omitempty"`
}

type RequestCompletion struct {
	RequestID  string `json:"RequestID"`
	Outcome    string `json:"Outcome"`
	StatusCode int    `json:"StatusCode"`
	Error      string `json:"Error"`
}

type RequestInterceptRequest struct {
	RequestID      string         `json:"RequestID"`
	TraceID        string         `json:"TraceID"`
	Headers        http.Header    `json:"Headers"`
	SourceFormat   string         `json:"SourceFormat"`
	Model          string         `json:"Model"`
	RequestedModel string         `json:"RequestedModel"`
	Metadata       map[string]any `json:"Metadata"`
}

// TerminateScopeCredential refuses only the selected credential; hosts without the field end the request.
const TerminateScopeCredential = "credential"

type RequestInterceptResponse struct {
	Terminate       bool        `json:"Terminate,omitempty"`
	TerminateScope  string      `json:"TerminateScope,omitempty"`
	StatusCode      int         `json:"StatusCode,omitempty"`
	ResponseHeaders http.Header `json:"ResponseHeaders,omitempty"`
	ResponseBody    []byte      `json:"ResponseBody,omitempty"`
}

type ResponseInterceptRequest struct {
	Kind           string         `json:"Kind"`
	Model          string         `json:"Model"`
	RequestedModel string         `json:"RequestedModel"`
	RequestHeaders http.Header    `json:"RequestHeaders"`
	Body           []byte         `json:"Body"`
	Metadata       map[string]any `json:"Metadata"`
}

// ResponseInterceptResponse leaves the response unchanged when Body is empty.
type ResponseInterceptResponse struct {
	Body []byte `json:"Body,omitempty"`
}

type UsageRecord struct {
	RequestID            string        `json:"RequestID"`
	TraceID              string        `json:"TraceID"`
	Provider             string        `json:"Provider"`
	BaseURL              string        `json:"BaseURL"`
	ExecutorType         string        `json:"ExecutorType"`
	Model                string        `json:"Model"`
	Alias                string        `json:"Alias"`
	APIKey               string        `json:"APIKey"`
	IsNativeKey          bool          `json:"IsNativeKey"`
	AccessProvider       string        `json:"AccessProvider"`
	SessionID            string        `json:"SessionID"`
	ParentSessionID      string        `json:"ParentSessionID"`
	AuthID               string        `json:"AuthID"`
	AuthIndex            string        `json:"AuthIndex"`
	AuthType             string        `json:"AuthType"`
	Source               string        `json:"Source"`
	ReasoningEffort      string        `json:"ReasoningEffort"`
	ServiceTier          string        `json:"ServiceTier"`
	EffectiveServiceTier string        `json:"EffectiveServiceTier"`
	ResponseServiceTier  string        `json:"ResponseServiceTier"`
	ResponseModel        string        `json:"ResponseModel"`
	ResponseHeaders      http.Header   `json:"ResponseHeaders"`
	Stream               bool          `json:"Stream"`
	RequestedAt          time.Time     `json:"RequestedAt"`
	Latency              time.Duration `json:"Latency"`
	TTFT                 time.Duration `json:"TTFT"`
	Failed               bool          `json:"Failed"`
	Failure              UsageFailure  `json:"Failure"`
	Detail               UsageDetail   `json:"Detail"`

	// Kept raw so that a malformed optional value cannot reject the whole record.
	Generate    json.RawMessage `json:"Generate"`
	SelectionID json.RawMessage `json:"SelectionID"`
}

type UsageFailure struct {
	StatusCode int    `json:"StatusCode"`
	Body       string `json:"Body"`
}

type UsageDetail struct {
	InputTokens         int64 `json:"InputTokens"`
	OutputTokens        int64 `json:"OutputTokens"`
	ReasoningTokens     int64 `json:"ReasoningTokens"`
	CachedTokens        int64 `json:"CachedTokens"`
	CacheReadTokens     int64 `json:"CacheReadTokens"`
	CacheCreationTokens int64 `json:"CacheCreationTokens"`
	TotalTokens         int64 `json:"TotalTokens"`

	CacheCreation5mTokens *int64 `json:"CacheCreation5mTokens"`
	CacheCreation1hTokens *int64 `json:"CacheCreation1hTokens"`
	ImageInputTokens      *int64 `json:"ImageInputTokens"`
	CachedImageTokens     *int64 `json:"CachedImageTokens"`
	CachedTextTokens      *int64 `json:"CachedTextTokens"`
	ImageOutputTokens     *int64 `json:"ImageOutputTokens"`

	// Kept raw like UsageRecord.Generate so a malformed optional value cannot reject the whole record.
	AudioInputTokens  json.RawMessage `json:"AudioInputTokens,omitempty"`
	CachedAudioTokens json.RawMessage `json:"CachedAudioTokens,omitempty"`
	AudioOutputTokens json.RawMessage `json:"AudioOutputTokens,omitempty"`

	// Kept raw like UsageRecord.Generate.
	Measurements json.RawMessage `json:"measurements"`
}

type ManagementRegistrationResponse struct {
	Routes    []ManagementRoute `json:"routes,omitempty"`
	Resources []ResourceRoute   `json:"resources,omitempty"`
}

type ManagementRoute struct {
	Method      string `json:"Method"`
	Path        string `json:"Path"`
	Description string `json:"Description,omitempty"`
}

type ResourceRoute struct {
	Path        string `json:"Path"`
	Menu        string `json:"Menu,omitempty"`
	Description string `json:"Description,omitempty"`
}

type ManagementRequest struct {
	Method         string      `json:"Method"`
	Path           string      `json:"Path"`
	Headers        http.Header `json:"Headers"`
	Query          url.Values  `json:"Query"`
	Body           []byte      `json:"Body"`
	HostCallbackID string      `json:"host_callback_id,omitempty"`
}

type ManagementResponse struct {
	StatusCode int         `json:"StatusCode,omitempty"`
	Headers    http.Header `json:"Headers,omitempty"`
	Body       []byte      `json:"Body,omitempty"`
}

type QuotaRequest struct {
	AuthIndex      string `json:"auth_index"`
	AuthID         string `json:"auth_id"`
	Provider       string `json:"provider"`
	HostCallbackID string `json:"host_callback_id"`
}

type QuotaResponse struct {
	Subscription *QuotaSubscription `json:"subscription,omitempty"`
	Summary      []QuotaMetric      `json:"summary,omitempty"`
	Groups       []QuotaGroup       `json:"groups,omitempty"`
}
type QuotaSubscription struct {
	Plan string `json:"plan,omitempty"`
}
type QuotaMetric struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	Value    float64 `json:"value"`
	Format   string  `json:"format,omitempty"`
	Currency string  `json:"currency,omitempty"`
}
type QuotaGroup struct {
	DisplayName string        `json:"displayName,omitempty"`
	Buckets     []QuotaBucket `json:"buckets,omitempty"`
}
type QuotaBucket struct {
	Window            string  `json:"window,omitempty"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime,omitempty"`
}

type QuotaDescription struct {
	SupportedProviders []string `json:"supported_providers"`
	DisplayName        string   `json:"display_name"`
	SupportsReset      bool     `json:"supports_reset"`
}
type QuotaResetResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}
