package dashboard

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

const (
	// dashboardOpenAPIContractPath locates the canonical v1 contract from the dashboard package.
	dashboardOpenAPIContractPath = "../contracts/openapi/v1.yaml"
)

// TestDashboardUsesDocumentedAdminOperations verifies every control-plane workflow stays on the public v1 contract.
func TestDashboardUsesDocumentedAdminOperations(t *testing.T) {
	t.Parallel()

	loader := openapi3.NewLoader()
	loader.IsExternalRefsAllowed = false
	document, err := loader.LoadFromFile(filepath.Clean(dashboardOpenAPIContractPath))
	if err != nil {
		t.Fatalf("LoadFromFile() error = %v", err)
	}
	if err := document.Validate(context.Background()); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	expected := []struct {
		method      string
		path        string
		operationID string
	}{
		{method: http.MethodPost, path: "/v1/admin/dashboard-session", operationID: "createAdminDashboardSession"},
		{method: http.MethodDelete, path: "/v1/admin/dashboard-session", operationID: "deleteAdminDashboardSession"},
		{method: http.MethodGet, path: "/v1/admin/api-keys", operationID: "listApiKeys"},
		{method: http.MethodPost, path: "/v1/admin/api-keys", operationID: "createApiKey"},
		{method: http.MethodDelete, path: "/v1/admin/api-keys/{key_id}", operationID: "revokeApiKey"},
		{method: http.MethodGet, path: "/v1/admin/mcp-oauth/requests/{request_id}", operationID: "getAdminMCPOAuthRequest"},
		{method: http.MethodPost, path: "/v1/admin/mcp-oauth/requests/{request_id}/approve", operationID: "approveAdminMCPOAuthRequest"},
		{method: http.MethodPost, path: "/v1/admin/mcp-oauth/requests/{request_id}/deny", operationID: "denyAdminMCPOAuthRequest"},
		{method: http.MethodGet, path: "/v1/admin/mcp-oauth/grants", operationID: "listAdminMCPOAuthGrants"},
		{method: http.MethodDelete, path: "/v1/admin/mcp-oauth/grants/{grant_id}", operationID: "revokeAdminMCPOAuthGrant"},
		{method: http.MethodGet, path: "/v1/admin/projects", operationID: "listAdminProjects"},
		{method: http.MethodGet, path: "/v1/admin/projects/{project_id}/overview", operationID: "getAdminProjectOverview"},
		{method: http.MethodGet, path: "/v1/admin/projects/{project_id}/subscription-metrics", operationID: "getAdminSubscriptionMetrics"},
		{method: http.MethodPut, path: "/v1/admin/projects/{project_id}", operationID: "putAdminProject"},
		{method: http.MethodPut, path: "/v1/admin/projects/{project_id}/applications/{application_id}", operationID: "putAdminApplication"},
		{method: http.MethodPut, path: "/v1/admin/projects/{project_id}/customers/{customer_id}", operationID: "putAdminCustomer"},
		{method: http.MethodGet, path: "/v1/admin/projects/{project_id}/customers", operationID: "searchAdminCustomers"},
		{method: http.MethodGet, path: "/v1/admin/projects/{project_id}/customers/{customer_id}", operationID: "getAdminCustomer"},
		{method: http.MethodPost, path: "/v1/admin/projects/{project_id}/customers/{customer_id}/manual-grants", operationID: "createAdminManualGrant"},
		{method: http.MethodPost, path: "/v1/admin/projects/{project_id}/customers/{customer_id}/manual-grants/{grant_id}:revoke", operationID: "revokeAdminManualGrant"},
		{method: http.MethodPut, path: "/v1/admin/projects/{project_id}/entitlements/{entitlement_id}", operationID: "putAdminEntitlement"},
		{method: http.MethodPut, path: "/v1/admin/projects/{project_id}/products/{product_id}", operationID: "putAdminProduct"},
		{method: http.MethodPut, path: "/v1/admin/projects/{project_id}/applications/{application_id}/store-products/{provider_product_id}", operationID: "putAdminStoreProduct"},
		{method: http.MethodPut, path: "/v1/admin/projects/{project_id}/applications/{application_id}/credentials/{kind}", operationID: "putAdminCredential"},
		{method: http.MethodPut, path: "/v1/admin/projects/{project_id}/applications/{application_id}/webhook", operationID: "putAdminWebhook"},
		{method: http.MethodGet, path: "/v1/admin/projects/{project_id}/applications/{application_id}/apple-consumption", operationID: "getAdminAppleConsumption"},
		{method: http.MethodPut, path: "/v1/admin/projects/{project_id}/applications/{application_id}/apple-consumption", operationID: "putAdminAppleConsumption"},
	}
	for _, operation := range expected {
		pathItem := document.Paths.Value(operation.path)
		if pathItem == nil {
			t.Errorf("OpenAPI path %q is missing", operation.path)
			continue
		}
		documented := pathItem.GetOperation(operation.method)
		if documented == nil || documented.OperationID != operation.operationID {
			t.Errorf("OpenAPI operation %s %s = %#v, want %q", operation.method, operation.path, documented, operation.operationID)
		}
	}

	script, err := assets.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read embedded app.js: %v", err)
	}
	adminCustomer := document.Components.Schemas["AdminCustomer"]
	if adminCustomer == nil || adminCustomer.Value == nil {
		t.Fatal("AdminCustomer schema is missing")
	}
	for _, field := range []string{"merged_into_customer_id", "alias_count"} {
		if _, exists := adminCustomer.Value.Properties[field]; !exists {
			t.Errorf("overview AdminCustomer is missing %q", field)
		}
	}
	for schema, fields := range map[string][]string{
		"AdminCustomerSearchPage":  {"customers", "next_page_token"},
		"AdminCustomerMatch":       {"match", "external_id", "allowed_count", "entitlement_count"},
		"AdminCustomerDetail":      {"customer", "canonical_customer_id", "aliases", "merges", "entitlements", "manual_grants", "grant_options", "timeline", "timeline_truncated"},
		"AdminCustomerEntitlement": {"source", "source_id", "access", "reason", "effective_ends_at"},
		"ManualGrant":              {"status", "reason", "actor_key_id", "revoked_at", "revocation_reason"},
		"ManualGrantResult":        {"replay", "projections_changed", "webhooks_enqueued"},
		"AdminTimelineEvent":       {"kind", "occurred_at", "status", "previous_lifecycle_state", "source"},
		"MCPOAuthRequest":          {"id", "client_id", "client_name", "redirect_uri", "redirect_host", "requested_write"},
		"MCPOAuthDecision":         {"redirect_url"},
		"MCPOAuthGrantCollection":  {"grants", "next_page_token"},
		"MCPOAuthGrant":            {"id", "client_id", "client_name", "project_id", "allow_writes", "approved_by_actor_id", "created_at", "last_used_at", "revoked_at"},
	} {
		reference := document.Components.Schemas[schema]
		if reference == nil || reference.Value == nil {
			t.Errorf("schema %s used by the customer dialog is missing", schema)
			continue
		}
		for _, field := range fields {
			if _, exists := reference.Value.Properties[field]; !exists {
				t.Errorf("schema %s is missing %q", schema, field)
			}
			if !strings.Contains(string(script), field) {
				t.Errorf("dashboard script does not read %s.%s", schema, field)
			}
		}
	}
	for _, fragment := range []string{
		"merged_into_customer_id",
		"alias_count",
		"/v1/admin/dashboard-session", "/v1/admin/api-keys", "/v1/admin/administrators", "/password",
		"current_password", "password_changed_at", "/v1/admin/projects", "/overview", "/applications/",
		"/customers/", "/entitlements/", "/products/", "/store-products/", "/credentials/", "/webhook",
		"/customers?", "/manual-grants", ":revoke", "page_token", "next_page_token",
		"grant_options", "canonical_customer_id", "idempotency_key", "duration_days", "ends_at",
		"/subscription-metrics?",
		"/apple-consumption",
		"/v1/admin/mcp-oauth/requests/",
		"/v1/admin/mcp-oauth/grants",
		"/approve",
		"/deny",
	} {
		if !strings.Contains(string(script), fragment) {
			t.Errorf("dashboard script is missing documented route fragment %q", fragment)
		}
	}

	metrics := document.Components.Schemas["AdminSubscriptionMetrics"]
	if metrics == nil || metrics.Value == nil {
		t.Fatal("AdminSubscriptionMetrics schema is missing")
	}
	operation := document.Paths.Value("/v1/admin/projects/{project_id}/subscription-metrics").Get
	for _, parameter := range []string{"environment", "window_days"} {
		if operation.Parameters.GetByInAndName("query", parameter) == nil {
			t.Errorf("subscription metrics query parameter %q is not documented", parameter)
		}
		if !strings.Contains(string(script), parameter+":") {
			t.Errorf("dashboard script does not send documented query parameter %q", parameter)
		}
	}
	for _, field := range []string{
		"active_at_end", "active_at_start", "in_trial_at_end", "active_during_window", "new_subscriptions",
		"renewals", "plan_changes", "resubscriptions", "churn", "trials", "breakdown", "breakdown_truncated", "daily_active", "measured_at",
	} {
		if _, exists := metrics.Value.Properties[field]; !exists {
			t.Errorf("AdminSubscriptionMetrics is missing %q", field)
		}
		if !strings.Contains(string(script), "."+field) {
			t.Errorf("dashboard script does not read subscription metrics field %q", field)
		}
	}
}
