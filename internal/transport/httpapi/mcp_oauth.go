package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/imariman/iapstack/internal/core"
	"github.com/imariman/iapstack/internal/persistence"
)

// mcpOAuthRequestResponse describes one pending MCP OAuth consent request for the dashboard.
type mcpOAuthRequestResponse struct {
	ID             string    `json:"id"`
	ClientID       string    `json:"client_id"`
	ClientName     string    `json:"client_name"`
	RedirectURI    string    `json:"redirect_uri"`
	RedirectHost   string    `json:"redirect_host"`
	RequestedWrite bool      `json:"requested_write"`
	ExpiresAt      time.Time `json:"expires_at"`
	CreatedAt      time.Time `json:"created_at"`
}

// mcpOAuthApproveRequest selects the project and write permission granted to a pending MCP client.
type mcpOAuthApproveRequest struct {
	ProjectID   core.ProjectID `json:"project_id"`
	AllowWrites bool           `json:"allow_writes"`
}

// mcpOAuthDecisionResponse carries the callback redirect URL after approving or denying consent.
type mcpOAuthDecisionResponse struct {
	GrantID     string `json:"grant_id,omitempty"`
	RedirectURL string `json:"redirect_url"`
}

// mcpOAuthGrantCollectionResponse contains one page of secret-free MCP OAuth grant summaries.
type mcpOAuthGrantCollectionResponse struct {
	Grants        []mcpOAuthGrantResponse `json:"grants"`
	NextPageToken string                  `json:"next_page_token,omitempty"`
}

// mcpOAuthGrantResponse describes one MCP OAuth grant without any token or hash material.
type mcpOAuthGrantResponse struct {
	ID                string         `json:"id"`
	ClientID          string         `json:"client_id"`
	ClientName        string         `json:"client_name"`
	ProjectID         core.ProjectID `json:"project_id"`
	AllowWrites       bool           `json:"allow_writes"`
	ApprovedByActorID string         `json:"approved_by_actor_id"`
	CreatedAt         time.Time      `json:"created_at"`
	LastUsedAt        *time.Time     `json:"last_used_at,omitempty"`
	RevokedAt         *time.Time     `json:"revoked_at,omitempty"`
}

// getAdminMCPOAuthRequest returns one pending MCP OAuth consent request for the dashboard UI.
func (api *API) getAdminMCPOAuthRequest(writer http.ResponseWriter, request *http.Request) {
	if _, ok := api.requireAdmin(writer, request); !ok {
		return
	}
	if api.mcpOAuth == nil {
		writeAPIError(writer, request, http.StatusNotFound, "not_found", "MCP OAuth is not configured")
		return
	}
	view, err := api.mcpOAuth.Request(request.Context(), request.PathValue("request_id"))
	if err != nil {
		api.writeMCPOAuthError(writer, request, err)
		return
	}
	writer.Header().Set("Cache-Control", "no-store")
	writeJSON(writer, http.StatusOK, mcpOAuthRequestResponse{
		ID:             view.ID,
		ClientID:       view.ClientID,
		ClientName:     view.ClientName,
		RedirectURI:    view.RedirectURI,
		RedirectHost:   redirectHost(view.RedirectURI),
		RequestedWrite: view.RequestedWrite,
		ExpiresAt:      view.ExpiresAt,
		CreatedAt:      view.CreatedAt,
	})
}

// approveAdminMCPOAuthRequest grants one project-scoped MCP OAuth session and returns its callback URL.
func (api *API) approveAdminMCPOAuthRequest(writer http.ResponseWriter, request *http.Request) {
	principal, ok := api.requireAdmin(writer, request)
	if !ok {
		return
	}
	if api.mcpOAuth == nil {
		writeAPIError(writer, request, http.StatusNotFound, "not_found", "MCP OAuth is not configured")
		return
	}
	actorID := principal.ActorID()
	if actorID == "" {
		writeAPIError(writer, request, http.StatusForbidden, "forbidden",
			"a durable administrator account or stored administrator key is required to approve MCP OAuth grants")
		return
	}
	var input mcpOAuthApproveRequest
	if !api.decode(writer, request, &input) {
		return
	}
	decision, err := api.mcpOAuth.ApproveRequest(
		request.Context(),
		request.PathValue("request_id"),
		input.ProjectID,
		input.AllowWrites,
		actorID,
	)
	if err != nil {
		api.writeMCPOAuthError(writer, request, err)
		return
	}
	writer.Header().Set("Cache-Control", "no-store")
	writeJSON(writer, http.StatusOK, mcpOAuthDecisionResponse{
		GrantID:     decision.GrantID,
		RedirectURL: decision.RedirectURL,
	})
}

// denyAdminMCPOAuthRequest rejects one pending MCP OAuth consent request and returns its access_denied callback URL.
func (api *API) denyAdminMCPOAuthRequest(writer http.ResponseWriter, request *http.Request) {
	if _, ok := api.requireAdmin(writer, request); !ok {
		return
	}
	if api.mcpOAuth == nil {
		writeAPIError(writer, request, http.StatusNotFound, "not_found", "MCP OAuth is not configured")
		return
	}
	decision, err := api.mcpOAuth.DenyRequest(request.Context(), request.PathValue("request_id"))
	if err != nil {
		api.writeMCPOAuthError(writer, request, err)
		return
	}
	writer.Header().Set("Cache-Control", "no-store")
	writeJSON(writer, http.StatusOK, mcpOAuthDecisionResponse{
		RedirectURL: decision.RedirectURL,
	})
}

// listAdminMCPOAuthGrants lists one page of secret-free MCP OAuth grants newest first.
func (api *API) listAdminMCPOAuthGrants(writer http.ResponseWriter, request *http.Request) {
	if _, ok := api.requireAdmin(writer, request); !ok {
		return
	}
	if api.mcpOAuth == nil {
		writer.Header().Set("Cache-Control", "no-store")
		writeJSON(writer, http.StatusOK, mcpOAuthGrantCollectionResponse{Grants: []mcpOAuthGrantResponse{}})
		return
	}
	page, err := api.mcpOAuth.Grants(request.Context(), request.URL.Query().Get("page_token"))
	if err != nil {
		api.writeMCPOAuthError(writer, request, err)
		return
	}
	grants := make([]mcpOAuthGrantResponse, 0, len(page.Grants))
	for _, grant := range page.Grants {
		grants = append(grants, mcpOAuthGrantFromSummary(grant))
	}
	writer.Header().Set("Cache-Control", "no-store")
	writeJSON(writer, http.StatusOK, mcpOAuthGrantCollectionResponse{
		Grants:        grants,
		NextPageToken: page.NextPageToken,
	})
}

// revokeAdminMCPOAuthGrant idempotently revokes one MCP OAuth grant.
func (api *API) revokeAdminMCPOAuthGrant(writer http.ResponseWriter, request *http.Request) {
	if _, ok := api.requireAdmin(writer, request); !ok {
		return
	}
	if api.mcpOAuth == nil {
		writeAPIError(writer, request, http.StatusNotFound, "not_found", "MCP OAuth is not configured")
		return
	}
	summary, err := api.mcpOAuth.RevokeGrant(request.Context(), request.PathValue("grant_id"))
	if err != nil {
		api.writeMCPOAuthError(writer, request, err)
		return
	}
	writer.Header().Set("Cache-Control", "no-store")
	writeJSON(writer, http.StatusOK, mcpOAuthGrantFromSummary(summary))
}

// writeMCPOAuthError maps MCP OAuth consent expiry and consumption errors onto the v1 error contract.
func (api *API) writeMCPOAuthError(writer http.ResponseWriter, request *http.Request, err error) {
	switch {
	case errors.Is(err, persistence.ErrMCPOAuthConsumed):
		writeAPIError(writer, request, http.StatusConflict, "conflict", "this authorization request was already completed")
	case errors.Is(err, persistence.ErrMCPOAuthExpired):
		writeAPIError(writer, request, http.StatusConflict, "conflict", "this authorization request has expired")
	default:
		api.writeError(writer, request, err)
	}
}

// mcpOAuthGrantFromSummary converts one persistence grant summary into its public v1 representation.
func mcpOAuthGrantFromSummary(summary persistence.MCPOAuthGrantSummary) mcpOAuthGrantResponse {
	return mcpOAuthGrantResponse{
		ID:                summary.ID,
		ClientID:          summary.ClientID,
		ClientName:        summary.ClientName,
		ProjectID:         summary.ProjectID,
		AllowWrites:       summary.AllowWrites,
		ApprovedByActorID: summary.ApprovedByActorID,
		CreatedAt:         summary.CreatedAt,
		LastUsedAt:        summary.LastUsedAt,
		RevokedAt:         summary.RevokedAt,
	}
}

// redirectHost extracts the host from a validated redirect URI for display in the consent screen.
func redirectHost(rawURI string) string {
	parsed, err := url.Parse(rawURI)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Host
}
