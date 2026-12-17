package app

import (
	"io"
	"log/slog"
	"testing"

	"github.com/imariman/iapstack/internal/auth"
	"github.com/imariman/iapstack/internal/controlplane"
	"github.com/imariman/iapstack/internal/persistence"
	"github.com/imariman/iapstack/internal/persistence/postgres"
	"github.com/imariman/iapstack/internal/platform/config"
)

// TestNewMCPHandlersIsOptIn verifies the MCP endpoint and its OAuth handler exist only when enabled.
func TestNewMCPHandlersIsOptIn(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var store *postgres.Store
	authentication, err := auth.NewService(store, "", 1)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	mcpOAuth, err := auth.NewMCPOAuthService(store, "https://iap.example.com")
	if err != nil {
		t.Fatalf("NewMCPOAuthService() error = %v", err)
	}

	disabled, disabledOAuth, err := newMCPHandlers(
		config.Config{HTTPBodyLimit: 1024, MCPMaxConcurrentRequestsPerKey: 4},
		store, nil, authentication, mcpOAuth, nil, logger,
	)
	if err != nil || disabled != nil || disabledOAuth != nil {
		t.Fatalf("newMCPHandlers() disabled = (%v, %v, %v), want no handlers", disabled, disabledOAuth, err)
	}
	enabled, withoutOAuth, err := newMCPHandlers(config.Config{
		HTTPBodyLimit: 1024, MCPEnabled: true, MCPMaxConcurrentRequestsPerKey: 4,
	}, store, nil, authentication, mcpOAuth, nil, logger)
	if err != nil || enabled == nil || withoutOAuth != nil {
		t.Fatalf("newMCPHandlers() MCP only = (%v, %v, %v), want MCP handler without OAuth", enabled, withoutOAuth, err)
	}
	withMCP, withOAuth, err := newMCPHandlers(config.Config{
		HTTPBodyLimit: 1024, MCPEnabled: true, MCPOAuthEnabled: true,
		PublicURL: "https://iap.example.com", MCPMaxConcurrentRequestsPerKey: 4,
	}, store, nil, authentication, mcpOAuth, nil, logger)
	if err != nil || withMCP == nil || withOAuth == nil {
		t.Fatalf("newMCPHandlers() MCP+OAuth = (%v, %v, %v), want both handlers", withMCP, withOAuth, err)
	}
}

// TestMCPControlPlaneDependenciesStayNilWithoutServices verifies absent services reach the control plane as
// nil interfaces, so its nil checks answer with an error instead of dereferencing a typed nil pointer.
func TestMCPControlPlaneDependenciesStayNilWithoutServices(t *testing.T) {
	dependencies := mcpControlPlaneDependencies(config.Config{PublicURL: "https://iap.example.com"}, nil, nil, nil)
	if dependencies.Store != nil || dependencies.Operations != nil || dependencies.Admin != nil || dependencies.Setup != nil ||
		dependencies.Protection != nil || dependencies.FinancialReports != nil {
		t.Fatalf("dependencies = %#v, want nil interfaces for absent services", dependencies)
	}
	if dependencies.PublicURL != "https://iap.example.com" {
		t.Fatalf("PublicURL = %q, want the configured URL", dependencies.PublicURL)
	}
	service := controlplane.New(dependencies)
	admin := controlplane.Actor{Role: persistence.APIKeyRoleAdmin, KeyID: "admin-key"}
	if _, err := service.FinancialReports(t.Context(), admin, "project-1"); err == nil {
		t.Fatal("FinancialReports() error = nil, want a missing dependency error")
	}
	if _, err := service.SearchCustomers(t.Context(), admin, controlplane.CustomerSearchInput{
		ProjectID: "project-1", Query: "customer-1",
	}); err == nil {
		t.Fatal("SearchCustomers() error = nil, want a missing dependency error")
	}
	if err := service.PutEntitlement(t.Context(), admin, controlplane.EntitlementInput{
		ProjectID: "project-1", EntitlementID: "entitlement-1", Key: "premium",
	}); err == nil {
		t.Fatal("PutEntitlement() error = nil, want a missing dependency error")
	}
}
