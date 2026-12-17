package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/imariman/iapstack/internal/core"
	"github.com/imariman/iapstack/internal/persistence"
	"github.com/imariman/iapstack/internal/validation"
)

const (
	// MCPOAuthAccessTokenPrefix distinguishes MCP OAuth access tokens from static API keys.
	MCPOAuthAccessTokenPrefix = "iapm_"
	// MCPOAuthRefreshTokenPrefix distinguishes MCP OAuth refresh tokens from access tokens and API keys.
	MCPOAuthRefreshTokenPrefix = "iapr_"
	// MCPOAuthScopeRead grants read-only access to the project's MCP tools.
	MCPOAuthScopeRead = "mcp:read"
	// MCPOAuthScopeWrite grants read and write access to the project's MCP tools.
	MCPOAuthScopeWrite = "mcp:write"
	// mcpOAuthIDBytes controls public client, request, and grant identifier length (24 hex chars).
	mcpOAuthIDBytes = 12
	// mcpOAuthSecretBytes controls high-entropy authorization code and token secret length (256 bits).
	mcpOAuthSecretBytes = 32
	// mcpOAuthRequestTTL bounds how long a pending consent request stays valid in the browser.
	mcpOAuthRequestTTL = 10 * time.Minute
	// mcpOAuthCodeTTL bounds single-use authorization code exchange lifetime.
	mcpOAuthCodeTTL = 5 * time.Minute
	// mcpOAuthAccessTokenTTL bounds short-lived MCP OAuth access tokens.
	mcpOAuthAccessTokenTTL = time.Hour
	// mcpOAuthRefreshTokenTTL bounds rolling MCP OAuth refresh tokens.
	mcpOAuthRefreshTokenTTL = 30 * 24 * time.Hour
	// mcpOAuthMaxClientNameLength caps stored client display names.
	mcpOAuthMaxClientNameLength = 120
	// mcpOAuthMaxRedirectURIs caps redirect URIs registered for one dynamic client.
	mcpOAuthMaxRedirectURIs = 10
	// mcpOAuthMaxRedirectURILength caps one registered redirect URI string.
	mcpOAuthMaxRedirectURILength = 2048
	// mcpOAuthMaxStateLength caps client-supplied OAuth state parameters echoed back on redirect.
	mcpOAuthMaxStateLength = 512
	// mcpOAuthDefaultClientName labels clients that omit client_name during dynamic registration.
	mcpOAuthDefaultClientName = "MCP client"
)

// MCPOAuthError carries one RFC 6749 / OAuth 2.1 machine-readable error code and safe description.
type MCPOAuthError struct {
	Code        string
	Description string
	Status      int
}

// MCPOAuthClientRegistration describes one RFC 7591 dynamic client registration request.
type MCPOAuthClientRegistration struct {
	ClientName              string
	RedirectURIs            []string
	GrantTypes              []string
	ResponseTypes           []string
	TokenEndpointAuthMethod string
}

// MCPOAuthClient describes one registered public OAuth 2.1 MCP client.
type MCPOAuthClient struct {
	ClientID                string
	ClientName              string
	RedirectURIs            []string
	GrantTypes              []string
	ResponseTypes           []string
	TokenEndpointAuthMethod string
	IssuedAt                time.Time
}

// MCPOAuthAuthorizeInput carries the query parameters received at /oauth/authorize.
type MCPOAuthAuthorizeInput struct {
	ResponseType        string
	ClientID            string
	RedirectURI         string
	Scope               string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
	Resource            string
}

// MCPOAuthDecisionResult carries the validated redirect URI and optional grant ID after consent.
type MCPOAuthDecisionResult struct {
	GrantID     string
	RedirectURL string
}

// MCPOAuthCodeExchangeInput carries the form fields for an authorization_code token exchange.
type MCPOAuthCodeExchangeInput struct {
	ClientID     string
	Code         string
	RedirectURI  string
	CodeVerifier string
	Resource     string
}

// MCPOAuthRefreshInput carries the form fields for a refresh_token exchange.
type MCPOAuthRefreshInput struct {
	ClientID     string
	RefreshToken string
	Resource     string
}

// MCPOAuthTokenResponse is one OAuth 2.1 token endpoint answer.
type MCPOAuthTokenResponse struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresIn    int64
	Scope        string
}

// MCPOAuthService implements OAuth 2.1 with PKCE, dynamic client registration, and grant lifecycle for /mcp.
type MCPOAuthService struct {
	store     persistence.MCPOAuthStore
	publicURL string
	clock     func() time.Time
}

// Error formats one safe OAuth 2.1 error description without secret material.
func (err *MCPOAuthError) Error() string {
	return err.Code + ": " + err.Description
}

// NewMCPOAuthService constructs the OAuth 2.1 service for the MCP endpoint.
// publicURL may be empty when only administrative grant listing and revocation are used.
func NewMCPOAuthService(store persistence.MCPOAuthStore, publicURL string) (*MCPOAuthService, error) {
	if store == nil {
		return nil, errors.New("MCP OAuth store is required")
	}
	return &MCPOAuthService{
		store:     store,
		publicURL: strings.TrimRight(strings.TrimSpace(publicURL), "/"),
		clock:     time.Now,
	}, nil
}

// SetClock replaces the UTC time source for deterministic unit tests.
func (service *MCPOAuthService) SetClock(clock func() time.Time) {
	if clock != nil {
		service.clock = clock
	}
}

// IsMCPOAuthAccessToken reports whether bearer carries the MCP OAuth access token prefix.
func IsMCPOAuthAccessToken(bearer string) bool {
	return strings.HasPrefix(strings.TrimSpace(bearer), MCPOAuthAccessTokenPrefix)
}

// RegisterClient validates and persists one public RFC 7591 MCP OAuth client.
func (service *MCPOAuthService) RegisterClient(
	ctx context.Context,
	input MCPOAuthClientRegistration,
) (MCPOAuthClient, error) {
	if method := strings.TrimSpace(input.TokenEndpointAuthMethod); method != "" && method != "none" {
		return MCPOAuthClient{}, oauthBadRequest("invalid_client_metadata", "only public clients (token_endpoint_auth_method=none) are supported")
	}
	grantTypes := input.GrantTypes
	if len(grantTypes) == 0 {
		grantTypes = []string{"authorization_code", "refresh_token"}
	}
	hasAuthCode := false
	cleanedGrants := make([]string, 0, len(grantTypes))
	seenGrants := make(map[string]struct{}, len(grantTypes))
	for _, grantType := range grantTypes {
		trimmed := strings.TrimSpace(grantType)
		switch trimmed {
		case "authorization_code":
			hasAuthCode = true
		case "refresh_token":
		default:
			return MCPOAuthClient{}, oauthBadRequest("invalid_client_metadata", "unsupported grant_type requested")
		}
		if _, exists := seenGrants[trimmed]; !exists {
			seenGrants[trimmed] = struct{}{}
			cleanedGrants = append(cleanedGrants, trimmed)
		}
	}
	if !hasAuthCode {
		return MCPOAuthClient{}, oauthBadRequest("invalid_client_metadata", "authorization_code grant_type is required")
	}
	responseTypes := input.ResponseTypes
	if len(responseTypes) == 0 {
		responseTypes = []string{"code"}
	}
	for _, responseType := range responseTypes {
		if strings.TrimSpace(responseType) != "code" {
			return MCPOAuthClient{}, oauthBadRequest("invalid_client_metadata", "only response_type=code is supported")
		}
	}
	if len(input.RedirectURIs) == 0 || len(input.RedirectURIs) > mcpOAuthMaxRedirectURIs {
		return MCPOAuthClient{}, oauthBadRequest("invalid_redirect_uri", "client must register between 1 and 10 redirect_uris")
	}
	redirects := make([]string, 0, len(input.RedirectURIs))
	seenRedirects := make(map[string]struct{}, len(input.RedirectURIs))
	for _, rawURI := range input.RedirectURIs {
		validated, err := validateRedirectURI(rawURI)
		if err != nil {
			return MCPOAuthClient{}, oauthBadRequest("invalid_redirect_uri", err.Error())
		}
		if _, exists := seenRedirects[validated]; !exists {
			seenRedirects[validated] = struct{}{}
			redirects = append(redirects, validated)
		}
	}
	clientName, err := sanitizeClientName(input.ClientName)
	if err != nil {
		return MCPOAuthClient{}, oauthBadRequest("invalid_client_metadata", err.Error())
	}
	clientID, err := randomHexID(mcpOAuthIDBytes)
	if err != nil {
		return MCPOAuthClient{}, fmt.Errorf("generate MCP OAuth client ID: %w", err)
	}
	now := service.clock().UTC()
	record := persistence.MCPOAuthClientRecord{
		ID:           clientID,
		ClientName:   clientName,
		RedirectURIs: redirects,
		CreatedAt:    now,
	}
	if err := service.store.PutMCPOAuthClient(ctx, record); err != nil {
		return MCPOAuthClient{}, fmt.Errorf("store MCP OAuth client: %w", err)
	}
	return MCPOAuthClient{
		ClientID:                clientID,
		ClientName:              clientName,
		RedirectURIs:            redirects,
		GrantTypes:              cleanedGrants,
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: "none",
		IssuedAt:                now,
	}, nil
}

// StartAuthorization validates an OAuth 2.1 authorization request and persists a short-lived consent record.
// Callers must never redirect to redirect_uri when this method returns an error.
func (service *MCPOAuthService) StartAuthorization(
	ctx context.Context,
	input MCPOAuthAuthorizeInput,
) (string, error) {
	clientID := strings.TrimSpace(input.ClientID)
	if !isValidHexID(clientID) {
		return "", oauthBadRequest("invalid_request", "client_id is missing or invalid")
	}
	client, err := service.store.MCPOAuthClient(ctx, clientID)
	if err != nil {
		if errors.Is(err, persistence.ErrNotFound) {
			return "", oauthBadRequest("invalid_client", "unknown client_id")
		}
		return "", fmt.Errorf("load MCP OAuth client: %w", err)
	}
	redirectURI, err := validateRedirectURI(input.RedirectURI)
	if err != nil || !matchesAnyRegisteredRedirectURI(redirectURI, client.RedirectURIs) {
		return "", oauthBadRequest("invalid_redirect_uri", "redirect_uri is not registered for this client")
	}
	if strings.TrimSpace(input.ResponseType) != "code" {
		return "", oauthBadRequest("unsupported_response_type", "only response_type=code is supported")
	}
	if strings.TrimSpace(input.CodeChallengeMethod) != "S256" {
		return "", oauthBadRequest("invalid_request", "PKCE with code_challenge_method=S256 is required")
	}
	challenge := strings.TrimSpace(input.CodeChallenge)
	if !isValidPKCEChallenge(challenge) {
		return "", oauthBadRequest("invalid_request", "code_challenge is missing or malformed")
	}
	resource, err := service.validateResource(input.Resource)
	if err != nil {
		return "", err
	}
	requestedWrite, err := parseRequestedScopes(input.Scope)
	if err != nil {
		return "", err
	}
	if len(input.State) > mcpOAuthMaxStateLength || hasControlChars(input.State) {
		return "", oauthBadRequest("invalid_request", "state parameter is invalid")
	}
	requestID, err := randomHexID(mcpOAuthIDBytes)
	if err != nil {
		return "", fmt.Errorf("generate MCP OAuth request ID: %w", err)
	}
	now := service.clock().UTC()
	if err := service.store.PutMCPOAuthRequest(ctx, persistence.MCPOAuthRequestRecord{
		ID:             requestID,
		ClientID:       client.ID,
		RedirectURI:    redirectURI,
		CodeChallenge:  challenge,
		RequestedWrite: requestedWrite,
		State:          input.State,
		Resource:       resource,
		ExpiresAt:      now.Add(mcpOAuthRequestTTL),
		CreatedAt:      now,
	}); err != nil {
		return "", fmt.Errorf("store MCP OAuth request: %w", err)
	}
	return requestID, nil
}

// Request returns one pending consent request for display in the operations dashboard.
func (service *MCPOAuthService) Request(
	ctx context.Context,
	requestID string,
) (persistence.MCPOAuthRequestView, error) {
	requestID = strings.TrimSpace(requestID)
	if !isValidHexID(requestID) {
		return persistence.MCPOAuthRequestView{}, persistence.ErrNotFound
	}
	view, err := service.store.MCPOAuthRequest(ctx, requestID)
	if err != nil {
		return persistence.MCPOAuthRequestView{}, err
	}
	now := service.clock().UTC()
	if view.ConsumedAt != nil {
		return persistence.MCPOAuthRequestView{}, persistence.ErrMCPOAuthConsumed
	}
	if !view.ExpiresAt.After(now) {
		return persistence.MCPOAuthRequestView{}, persistence.ErrMCPOAuthExpired
	}
	return view, nil
}

// ApproveRequest records administrator consent, creates a project-scoped grant, and builds the callback URL.
func (service *MCPOAuthService) ApproveRequest(
	ctx context.Context,
	requestID string,
	projectID core.ProjectID,
	allowWrites bool,
	approverActorID string,
) (MCPOAuthDecisionResult, error) {
	requestID = strings.TrimSpace(requestID)
	if !isValidHexID(requestID) {
		return MCPOAuthDecisionResult{}, persistence.ErrNotFound
	}
	projectID = core.ProjectID(strings.TrimSpace(string(projectID)))
	if projectID == "" {
		return MCPOAuthDecisionResult{}, validation.Wrap(errors.New("project_id is required"))
	}
	approverActorID = strings.TrimSpace(approverActorID)
	if approverActorID == "" {
		return MCPOAuthDecisionResult{}, validation.Wrap(errors.New("a durable administrator identity is required to approve MCP OAuth grants"))
	}
	grantID, err := randomHexID(mcpOAuthIDBytes)
	if err != nil {
		return MCPOAuthDecisionResult{}, fmt.Errorf("generate MCP OAuth grant ID: %w", err)
	}
	rawCode, codeHash, err := generateOpaqueSecret(mcpOAuthSecretBytes)
	if err != nil {
		return MCPOAuthDecisionResult{}, fmt.Errorf("generate MCP OAuth authorization code: %w", err)
	}
	now := service.clock().UTC()
	approved, err := service.store.ApproveMCPOAuthRequest(ctx, persistence.MCPOAuthApprovalWrite{
		RequestID:         requestID,
		GrantID:           grantID,
		ProjectID:         projectID,
		AllowWrites:       allowWrites,
		ApprovedByActorID: approverActorID,
		CodeHash:          codeHash,
		CodeExpiresAt:     now.Add(mcpOAuthCodeTTL),
		Now:               now,
	})
	if err != nil {
		return MCPOAuthDecisionResult{}, err
	}
	redirectURL, err := appendQueryParams(approved.RedirectURI, map[string]string{
		"code":  rawCode,
		"state": approved.State,
	})
	if err != nil {
		return MCPOAuthDecisionResult{}, fmt.Errorf("build approval redirect URL: %w", err)
	}
	return MCPOAuthDecisionResult{GrantID: approved.GrantID, RedirectURL: redirectURL}, nil
}

// DenyRequest marks one pending consent request denied and builds the OAuth access_denied callback URL.
func (service *MCPOAuthService) DenyRequest(
	ctx context.Context,
	requestID string,
) (MCPOAuthDecisionResult, error) {
	requestID = strings.TrimSpace(requestID)
	if !isValidHexID(requestID) {
		return MCPOAuthDecisionResult{}, persistence.ErrNotFound
	}
	denied, err := service.store.DenyMCPOAuthRequest(ctx, requestID, service.clock().UTC())
	if err != nil {
		return MCPOAuthDecisionResult{}, err
	}
	redirectURL, err := appendQueryParams(denied.RedirectURI, map[string]string{
		"error":             "access_denied",
		"error_description": "the administrator denied the authorization request",
		"state":             denied.State,
	})
	if err != nil {
		return MCPOAuthDecisionResult{}, fmt.Errorf("build denial redirect URL: %w", err)
	}
	return MCPOAuthDecisionResult{RedirectURL: redirectURL}, nil
}

// ExchangeCode verifies PKCE S256, consumes one authorization code, and issues access and refresh tokens.
func (service *MCPOAuthService) ExchangeCode(
	ctx context.Context,
	input MCPOAuthCodeExchangeInput,
) (MCPOAuthTokenResponse, error) {
	clientID := strings.TrimSpace(input.ClientID)
	code := strings.TrimSpace(input.Code)
	redirectURI := strings.TrimSpace(input.RedirectURI)
	verifier := strings.TrimSpace(input.CodeVerifier)
	if !isValidHexID(clientID) || code == "" || redirectURI == "" || !isValidPKCEVerifier(verifier) {
		return MCPOAuthTokenResponse{}, oauthBadRequest("invalid_grant", "authorization code, redirect_uri, client_id, or code_verifier is invalid")
	}
	resource, err := service.validateResource(input.Resource)
	if err != nil {
		return MCPOAuthTokenResponse{}, err
	}
	codeHash := sha256.Sum256([]byte(code))
	verifierDigest := sha256.Sum256([]byte(verifier))
	computedChallenge := base64.RawURLEncoding.EncodeToString(verifierDigest[:])

	accessSecret, accessHash, err := generateOpaqueSecret(mcpOAuthSecretBytes)
	if err != nil {
		return MCPOAuthTokenResponse{}, fmt.Errorf("generate MCP OAuth access token: %w", err)
	}
	refreshSecret, refreshHash, err := generateOpaqueSecret(mcpOAuthSecretBytes)
	if err != nil {
		return MCPOAuthTokenResponse{}, fmt.Errorf("generate MCP OAuth refresh token: %w", err)
	}
	now := service.clock().UTC()
	grant, err := service.store.ConsumeMCPOAuthCode(ctx, persistence.MCPOAuthCodeExchange{
		CodeHash:             codeHash,
		ClientID:             clientID,
		RedirectURI:          redirectURI,
		CodeChallenge:        computedChallenge,
		Resource:             resource,
		AccessTokenHash:      accessHash,
		AccessTokenExpiresAt: now.Add(mcpOAuthAccessTokenTTL),
		RefreshTokenHash:     refreshHash,
		RefreshTokenExpires:  now.Add(mcpOAuthRefreshTokenTTL),
		Now:                  now,
	})
	if err != nil {
		switch {
		case errors.Is(err, persistence.ErrNotFound),
			errors.Is(err, persistence.ErrMCPOAuthExpired),
			errors.Is(err, persistence.ErrMCPOAuthReplayed):
			return MCPOAuthTokenResponse{}, oauthBadRequest("invalid_grant", "authorization code is invalid, expired, or already used")
		default:
			return MCPOAuthTokenResponse{}, fmt.Errorf("exchange MCP OAuth authorization code: %w", err)
		}
	}
	return MCPOAuthTokenResponse{
		AccessToken:  MCPOAuthAccessTokenPrefix + grant.ID + "." + accessSecret,
		RefreshToken: MCPOAuthRefreshTokenPrefix + grant.ID + "." + refreshSecret,
		TokenType:    "Bearer",
		ExpiresIn:    int64(mcpOAuthAccessTokenTTL.Seconds()),
		Scope:        grantedScopeString(grant.AllowWrites),
	}, nil
}

// RefreshToken validates and rotates a refresh token, issuing a new access and refresh token pair.
func (service *MCPOAuthService) RefreshToken(
	ctx context.Context,
	input MCPOAuthRefreshInput,
) (MCPOAuthTokenResponse, error) {
	clientID := strings.TrimSpace(input.ClientID)
	if !isValidHexID(clientID) {
		return MCPOAuthTokenResponse{}, oauthBadRequest("invalid_client", "client_id is missing or invalid")
	}
	if _, err := service.validateResource(input.Resource); err != nil {
		return MCPOAuthTokenResponse{}, err
	}
	grantID, presentedHash, ok := parsePrefixedOAuthToken(input.RefreshToken, MCPOAuthRefreshTokenPrefix)
	if !ok {
		return MCPOAuthTokenResponse{}, oauthBadRequest("invalid_grant", "refresh_token is invalid")
	}
	accessSecret, accessHash, err := generateOpaqueSecret(mcpOAuthSecretBytes)
	if err != nil {
		return MCPOAuthTokenResponse{}, fmt.Errorf("generate MCP OAuth access token: %w", err)
	}
	refreshSecret, refreshHash, err := generateOpaqueSecret(mcpOAuthSecretBytes)
	if err != nil {
		return MCPOAuthTokenResponse{}, fmt.Errorf("generate MCP OAuth refresh token: %w", err)
	}
	now := service.clock().UTC()
	grant, err := service.store.RotateMCPOAuthRefreshToken(ctx, persistence.MCPOAuthRefreshWrite{
		GrantID:                 grantID,
		ClientID:                clientID,
		PresentedRefreshHash:    presentedHash,
		NewAccessTokenHash:      accessHash,
		NewAccessTokenExpiresAt: now.Add(mcpOAuthAccessTokenTTL),
		NewRefreshTokenHash:     refreshHash,
		NewRefreshTokenExpires:  now.Add(mcpOAuthRefreshTokenTTL),
		Now:                     now,
	})
	if err != nil {
		switch {
		case errors.Is(err, persistence.ErrNotFound),
			errors.Is(err, persistence.ErrMCPOAuthExpired),
			errors.Is(err, persistence.ErrMCPOAuthReplayed):
			return MCPOAuthTokenResponse{}, oauthBadRequest("invalid_grant", "refresh_token is invalid, expired, or revoked")
		default:
			return MCPOAuthTokenResponse{}, fmt.Errorf("refresh MCP OAuth token: %w", err)
		}
	}
	return MCPOAuthTokenResponse{
		AccessToken:  MCPOAuthAccessTokenPrefix + grant.ID + "." + accessSecret,
		RefreshToken: MCPOAuthRefreshTokenPrefix + grant.ID + "." + refreshSecret,
		TokenType:    "Bearer",
		ExpiresIn:    int64(mcpOAuthAccessTokenTTL.Seconds()),
		Scope:        grantedScopeString(grant.AllowWrites),
	}, nil
}

// AuthenticateAccessToken validates an MCP OAuth access token and returns its project-scoped agent principal.
func (service *MCPOAuthService) AuthenticateAccessToken(ctx context.Context, bearer string) (Principal, error) {
	grantID, tokenHash, ok := parsePrefixedOAuthToken(bearer, MCPOAuthAccessTokenPrefix)
	if !ok {
		return Principal{}, ErrUnauthorized
	}
	grant, err := service.store.AuthenticateMCPOAuthAccessToken(ctx, grantID, tokenHash, service.clock().UTC())
	if err != nil {
		if errors.Is(err, persistence.ErrNotFound) || errors.Is(err, persistence.ErrMCPOAuthExpired) {
			return Principal{}, ErrUnauthorized
		}
		return Principal{}, fmt.Errorf("authenticate MCP OAuth access token: %w", err)
	}
	return Principal{
		GrantID:     grant.ID,
		Role:        persistence.APIKeyRoleAgent,
		ProjectID:   grant.ProjectID,
		AllowWrites: grant.AllowWrites,
	}, nil
}

// RevokeByToken revokes the grant associated with an access or refresh token for RFC 7009 /oauth/revoke.
func (service *MCPOAuthService) RevokeByToken(ctx context.Context, clientID, token string) error {
	clientID = strings.TrimSpace(clientID)
	if !isValidHexID(clientID) {
		return oauthBadRequest("invalid_client", "client_id is missing or invalid")
	}
	grantID, tokenHash, ok := parsePrefixedOAuthToken(token, MCPOAuthAccessTokenPrefix)
	if !ok {
		grantID, tokenHash, ok = parsePrefixedOAuthToken(token, MCPOAuthRefreshTokenPrefix)
	}
	if !ok {
		return nil
	}
	return service.store.RevokeMCPOAuthGrantByToken(ctx, grantID, clientID, tokenHash, service.clock().UTC())
}

// Grants lists secret-free MCP OAuth grants for the operations dashboard.
func (service *MCPOAuthService) Grants(ctx context.Context, pageToken string) (persistence.MCPOAuthGrantPage, error) {
	return service.store.MCPOAuthGrants(ctx, pageToken)
}

// RevokeGrant idempotently revokes one MCP OAuth grant from the operations dashboard.
func (service *MCPOAuthService) RevokeGrant(ctx context.Context, grantID string) (persistence.MCPOAuthGrantSummary, error) {
	grantID = strings.TrimSpace(grantID)
	if !isValidHexID(grantID) {
		return persistence.MCPOAuthGrantSummary{}, persistence.ErrNotFound
	}
	return service.store.RevokeMCPOAuthGrant(ctx, grantID, service.clock().UTC())
}

// validateResource enforces RFC 8707 resource binding to <public_url>/mcp when provided.
func (service *MCPOAuthService) validateResource(raw string) (string, error) {
	resource := strings.TrimSpace(raw)
	if resource == "" {
		return "", nil
	}
	expected := service.publicURL + "/mcp"
	if service.publicURL == "" || resource != expected {
		return "", oauthBadRequest("invalid_target", "resource must match the configured MCP endpoint URL")
	}
	return resource, nil
}

// oauthBadRequest constructs one 400 Bad Request OAuth 2.1 error.
func oauthBadRequest(code, description string) *MCPOAuthError {
	return &MCPOAuthError{Code: code, Description: description, Status: 400}
}

// grantedScopeString formats the canonical OAuth scope string for one grant's write capability.
func grantedScopeString(allowWrites bool) string {
	if allowWrites {
		return MCPOAuthScopeRead + " " + MCPOAuthScopeWrite
	}
	return MCPOAuthScopeRead
}

// parseRequestedScopes parses OAuth scope tokens and reports whether write access was requested.
func parseRequestedScopes(raw string) (bool, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return false, nil
	}
	requestedWrite := false
	for _, field := range fields {
		switch field {
		case MCPOAuthScopeRead:
		case MCPOAuthScopeWrite:
			requestedWrite = true
		default:
			return false, oauthBadRequest("invalid_scope", "only mcp:read and mcp:write scopes are supported")
		}
	}
	return requestedWrite, nil
}

// validateRedirectURI enforces strict HTTPS or RFC 8252 loopback HTTP redirect URIs without fragments or userinfo.
func validateRedirectURI(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > mcpOAuthMaxRedirectURILength || strings.ContainsAny(trimmed, " \t\r\n") || hasControlChars(trimmed) {
		return "", errors.New("redirect_uri is missing or malformed")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || !parsed.IsAbs() || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || strings.Contains(trimmed, "#") {
		return "", errors.New("redirect_uri must be an absolute URI without credentials or fragment")
	}
	host := parsed.Hostname()
	if host == "" {
		return "", errors.New("redirect_uri must include a host")
	}
	switch parsed.Scheme {
	case "http":
		if !isLoopbackHostname(host) {
			return "", errors.New("http redirect_uri is allowed only for loopback hosts")
		}
	case "https":
		if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() &&
			(ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
			return "", errors.New("https redirect_uri must not target a private or link-local IP address")
		}
	default:
		return "", errors.New("redirect_uri must use https or loopback http")
	}
	return trimmed, nil
}

// matchesAnyRegisteredRedirectURI checks exact equality or RFC 8252 dynamic loopback port matching.
func matchesAnyRegisteredRedirectURI(candidate string, registered []string) bool {
	for _, entry := range registered {
		if candidate == entry {
			return true
		}
		if matchesLoopbackRedirectURI(candidate, entry) {
			return true
		}
	}
	return false
}

// matchesLoopbackRedirectURI implements RFC 8252 section 7.3 loopback dynamic port matching.
func matchesLoopbackRedirectURI(candidate, registered string) bool {
	candURL, err := url.Parse(candidate)
	if err != nil || candURL.Scheme != "http" || !isLoopbackHostname(candURL.Hostname()) {
		return false
	}
	regURL, err := url.Parse(registered)
	if err != nil || regURL.Scheme != "http" || !isLoopbackHostname(regURL.Hostname()) {
		return false
	}
	return strings.EqualFold(candURL.Hostname(), regURL.Hostname()) &&
		candURL.Path == regURL.Path &&
		candURL.RawQuery == regURL.RawQuery
}

// isLoopbackHostname reports whether host names localhost or a loopback IP literal.
func isLoopbackHostname(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// sanitizeClientName validates and normalizes an optional client display name.
func sanitizeClientName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return mcpOAuthDefaultClientName, nil
	}
	if len(trimmed) > mcpOAuthMaxClientNameLength || hasControlChars(trimmed) {
		return "", errors.New("client_name must be printable text up to 120 bytes")
	}
	return trimmed, nil
}

// hasControlChars reports whether value contains ASCII or Unicode control runes.
func hasControlChars(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// isValidHexID verifies one 24-character lowercase hex identifier.
func isValidHexID(value string) bool {
	if len(value) != mcpOAuthIDBytes*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// isValidPKCEChallenge verifies an RFC 7636 S256 base64url challenge string.
func isValidPKCEChallenge(value string) bool {
	if len(value) < 43 || len(value) > 128 {
		return false
	}
	for _, character := range value {
		if !((character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			character == '-' || character == '_') {
			return false
		}
	}
	return true
}

// isValidPKCEVerifier verifies an RFC 7636 code_verifier string.
func isValidPKCEVerifier(value string) bool {
	if len(value) < 43 || len(value) > 128 {
		return false
	}
	for _, character := range value {
		if !((character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			character == '-' || character == '.' || character == '_' || character == '~') {
			return false
		}
	}
	return true
}

// randomHexID generates one cryptographically random hex identifier.
func randomHexID(byteLength int) (string, error) {
	raw := make([]byte, byteLength)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// generateOpaqueSecret generates one 256-bit base64url secret and its SHA-256 digest.
func generateOpaqueSecret(byteLength int) (string, [32]byte, error) {
	raw := make([]byte, byteLength)
	if _, err := rand.Read(raw); err != nil {
		return "", [32]byte{}, err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	zero(raw)
	return encoded, sha256.Sum256([]byte(encoded)), nil
}

// parsePrefixedOAuthToken splits "<prefix><grant_id>.<secret>" and hashes the secret segment.
func parsePrefixedOAuthToken(raw, prefix string) (string, [32]byte, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, prefix) {
		return "", [32]byte{}, false
	}
	parts := strings.Split(strings.TrimPrefix(trimmed, prefix), ".")
	if len(parts) != 2 || !isValidHexID(parts[0]) || parts[1] == "" {
		return "", [32]byte{}, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(decoded) != mcpOAuthSecretBytes {
		zero(decoded)
		return "", [32]byte{}, false
	}
	zero(decoded)
	return parts[0], sha256.Sum256([]byte(parts[1])), true
}

// appendQueryParams appends non-empty query parameters onto a validated redirect URI.
func appendQueryParams(baseURI string, params map[string]string) (string, error) {
	parsed, err := url.Parse(baseURI)
	if err != nil {
		return "", err
	}
	query := parsed.Query()
	for key, value := range params {
		if value != "" {
			query.Set(key, value)
		}
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}
