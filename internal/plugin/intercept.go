package plugin

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"cpa-key-billing/internal/billing"
)

// Enforcement runs before auth so an over-quota request never occupies an
// upstream credential.
func (a *App) interceptBeforeAuth(raw []byte) ([]byte, error) {
	var req RequestInterceptRequest
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("Parse request interception parameters: %w", errUnmarshal)
	}
	helper := metadataString(req.Metadata, MetadataSource) == SourcePluginHostModelCallback
	if !a.store.Enabled() {
		return OKEnvelope(RequestInterceptResponse{})
	}
	scope := metadataString(req.Metadata, MetadataCallerScope)
	endpoint := metadataString(req.Metadata, MetadataRequestPath)

	// Reject uncallable models before quota checks can open a subscription period.
	if !helper {
		a.rememberRequestOrigin(req, scope, endpoint)
		routing := a.store.Routing(scope)
		model := a.store.BillingModel(req.Model, req.RequestedModel)
		a.beginRouteLog(req.RequestID, scope, routing, model)
		if !routing.AllowsModel(model) {
			return OKEnvelope(modelForbiddenResponse(req.SourceFormat, routing, model))
		}
		if routing.RestrictsCredentials() {
			// CPA selects credentials by this model when an endpoint overrides the requested one.
			selection := cmp.Or(metadataString(req.Metadata, MetadataAuthSelectionModel), req.Model)
			serves := func(directory credentialDirectory) bool { return directory.serves(routing, selection) }
			directory, err := a.routingDirectory(serves)
			if err != nil {
				// Credential selection and the post-auth check still enforce the rules.
				a.store.AddPluginLog(billing.PluginLogError, "Read upstream credentials for routing: %v", err)
			} else if !serves(directory) {
				a.markRouteUnserved(req.RequestID)
				return OKEnvelope(modelUnservedResponse(req.SourceFormat, selection))
			}
		}
	}

	price, model, priceErr := a.store.ResolveModelPrice(req.Model, req.RequestedModel, true)
	if priceErr != nil {
		return OKEnvelope(priceRefusal(req.SourceFormat, "price_storage_error", "Failed to load model pricing. Please try again later."))
	}
	if price.Source == billing.PriceSourceNone && !a.store.Config().AllowUnpricedModels {
		return OKEnvelope(priceRefusal(req.SourceFormat, "model_price_error", fmt.Sprintf("Model %s has no configured price", model)))
	}
	if helper {
		// Nested plugin helpers follow the same pricing policy because usage.handle
		// can attribute their usage to the client, but consume no extra admission slot.
		return OKEnvelope(RequestInterceptResponse{})
	}
	generate := true
	if value, ok := req.Metadata[MetadataGenerate].(bool); ok {
		generate = value
	}
	if generate {
		slot := a.store.AcquireSlot(scope, req.RequestID)
		if !slot.Allowed {
			return OKEnvelope(concurrencyLimitResponse(req.SourceFormat, slot))
		}
	}

	// A reference price refresh may have taken time; quota and Retry-After share the current instant.
	now := a.store.Now()
	decision := a.store.Authorize(scope, now)
	if !decision.Allowed {
		if generate {
			a.store.ReleaseSlot(req.RequestID)
		}
		a.store.ReportQuotaBlock(scope, endpoint, decision)
		return OKEnvelope(quotaExhaustedResponse(req.SourceFormat, decision, now))
	}

	return OKEnvelope(RequestInterceptResponse{})
}

// Another plugin's scheduler can select a credential these rules deny.
func (a *App) interceptAfterAuth(raw []byte) ([]byte, error) {
	var req RequestInterceptRequest
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("Parse post-auth request interception parameters: %w", errUnmarshal)
	}
	result, detail := "unrestricted", ""
	var response RequestInterceptResponse
	if a.store.Enabled() && metadataString(req.Metadata, MetadataSource) != SourcePluginHostModelCallback {
		if routing := a.store.Routing(metadataString(req.Metadata, MetadataCallerScope)); routing.RestrictsCredentials() {
			result, detail, response = a.checkSelectedCredential(req, routing)
		}
	}
	if id := metadataString(req.Metadata, MetadataSelectedAuth); !response.Terminate && id != "" {
		a.store.AssignSlotCredential(req.RequestID, billing.CredentialFingerprint(id))
	}
	a.observeRouteCredential(req, result, detail)
	return OKEnvelope(response)
}

// The host reports every selection, and a host error must refuse here: CPA ignores a failed interceptor.
func (a *App) checkSelectedCredential(req RequestInterceptRequest, routing billing.RouteRule) (string, string, RequestInterceptResponse) {
	id := metadataString(req.Metadata, MetadataSelectedAuth)
	allows := func(directory credentialDirectory) bool { return directory.allows(id, routing) }
	directory, err := a.routingDirectory(allows, id)
	switch {
	case err != nil:
		detail := "Failed to read upstream credentials to verify the selected one"
		return "unverified", detail, routingErrorResponse(req.SourceFormat, "routing_credential_unverified", detail)
	case !allows(directory):
		detail := "The selected upstream credential is not permitted by this API key's routing rules"
		response := routingErrorResponse(req.SourceFormat, "routing_credential_mismatch", detail)
		if _, known := directory.Credentials[id]; known {
			response.TerminateScope = TerminateScopeCredential
		}
		return "deny", detail, response
	}
	return "allow", "", RequestInterceptResponse{}
}

func (a *App) completeRequest(raw []byte) ([]byte, error) {
	var completion RequestCompletion
	if errUnmarshal := json.Unmarshal(raw, &completion); errUnmarshal != nil {
		return nil, fmt.Errorf("Parse request completion event: %w", errUnmarshal)
	}
	a.store.ReleaseSlot(completion.RequestID)
	a.finishRouteLog(completion)
	return OKEnvelope(struct{}{})
}

func metadataString(metadata map[string]any, key string) string {
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}
