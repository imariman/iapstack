package mcp

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/imariman/iapstack/internal/auth"
)

const (
	// OAuthProtectedResourcePath is the RFC 9728 protected-resource metadata route.
	OAuthProtectedResourcePath = "/.well-known/oauth-protected-resource"
	// OAuthProtectedResourceMCPPath is the path-scoped RFC 9728 protected-resource metadata route for /mcp.
	OAuthProtectedResourceMCPPath = "/.well-known/oauth-protected-resource/mcp"
	// OAuthAuthorizationServerPath is the RFC 8414 authorization-server metadata route.
	OAuthAuthorizationServerPath = "/.well-known/oauth-authorization-server"
	// OAuthRegisterPath is the RFC 7591 dynamic client registration route.
	OAuthRegisterPath = "/oauth/register"
	// OAuthAuthorizePath is the OAuth 2.1 authorization endpoint that starts dashboard consent.
	OAuthAuthorizePath = "/oauth/authorize"
	// OAuthTokenPath is the OAuth 2.1 token exchange and refresh endpoint.
	OAuthTokenPath = "/oauth/token"
	// OAuthRevokePath is the RFC 7009 token revocation endpoint.
	OAuthRevokePath = "/oauth/revoke"
	// oauthBodyLimit bounds dynamic registration, token, and revocation request bodies.
	oauthBodyLimit int64 = 16 << 10
	// oauthRateWindow is the fixed window used to bound unauthenticated OAuth mutations.
	oauthRateWindow = time.Minute
	// oauthRegisterPerIPLimit bounds dynamic client registrations per caller address per minute.
	oauthRegisterPerIPLimit = 10
	// oauthRegisterGlobalLimit bounds dynamic client registrations across all callers per minute.
	oauthRegisterGlobalLimit = 60
	// oauthAuthorizePerIPLimit bounds unauthenticated authorization requests per caller address per minute.
	oauthAuthorizePerIPLimit = 30
	// oauthAuthorizeGlobalLimit bounds unauthenticated authorization requests across all callers per minute.
	oauthAuthorizeGlobalLimit = 180
	// oauthTokenPerIPLimit bounds token and revocation calls per caller address per minute.
	oauthTokenPerIPLimit = 60
	// oauthRateMaxEntries caps in-memory per-IP buckets to prevent memory growth under IP floods.
	oauthRateMaxEntries = 4096
)

// OAuthOptions configures the public OAuth 2.1 HTTP handler for /mcp.
type OAuthOptions struct {
	Service   *auth.MCPOAuthService
	PublicURL string
	Logger    *slog.Logger
}

// OAuthHandler serves RFC 9728 / RFC 8414 discovery, RFC 7591 DCR, and OAuth 2.1 endpoints for /mcp.
type OAuthHandler struct {
	service        *auth.MCPOAuthService
	publicURL      string
	logger         *slog.Logger
	registerLimit  *windowLimiter
	authorizeLimit *windowLimiter
	tokenLimit     *windowLimiter
	clock          func() time.Time
}

// windowLimiter enforces bounded per-key and optional global fixed-window request limits in memory.
type windowLimiter struct {
	mu          sync.Mutex
	windowStart time.Time
	perKeyLimit int
	globalLimit int
	globalCount int
	counts      map[string]int
}

// oauthRegistrationRequest is the RFC 7591 JSON payload accepted by POST /oauth/register.
type oauthRegistrationRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// oauthRegistrationResponse is the RFC 7591 201 Created response body.
type oauthRegistrationResponse struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// oauthTokenPayload is the RFC 6749 JSON token response.
type oauthTokenPayload struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// oauthErrorPayload is the RFC 6749 OAuth error JSON envelope.
type oauthErrorPayload struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description,omitempty"`
}

// protectedResourceMetadata is the RFC 9728 metadata document for /mcp.
type protectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
	ScopesSupported        []string `json:"scopes_supported"`
}

// authorizationServerMetadata is the RFC 8414 metadata document for IAPStack's OAuth 2.1 server.
type authorizationServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	RevocationEndpoint                string   `json:"revocation_endpoint"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	ScopesSupported                   []string `json:"scopes_supported"`
}

// NewOAuthHandler validates options and constructs the public MCP OAuth 2.1 HTTP handler.
func NewOAuthHandler(options OAuthOptions) (*OAuthHandler, error) {
	publicURL := strings.TrimRight(strings.TrimSpace(options.PublicURL), "/")
	if options.Service == nil || publicURL == "" {
		return nil, errors.New("MCP OAuth handler requires a service and public URL")
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &OAuthHandler{
		service:        options.Service,
		publicURL:      publicURL,
		logger:         logger,
		registerLimit:  newWindowLimiter(oauthRegisterPerIPLimit, oauthRegisterGlobalLimit),
		authorizeLimit: newWindowLimiter(oauthAuthorizePerIPLimit, oauthAuthorizeGlobalLimit),
		tokenLimit:     newWindowLimiter(oauthTokenPerIPLimit, 0),
		clock:          time.Now,
	}, nil
}

// ResourceMetadataURL returns the canonical RFC 9728 metadata URL advertised on /mcp 401 responses.
func (handler *OAuthHandler) ResourceMetadataURL() string {
	if handler == nil || handler.publicURL == "" {
		return ""
	}
	return handler.publicURL + OAuthProtectedResourcePath
}

// ServeHTTP dispatches the bounded set of MCP OAuth 2.1 discovery, registration, consent, and token routes.
func (handler *OAuthHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	switch {
	case request.Method == http.MethodGet &&
		(request.URL.Path == OAuthProtectedResourcePath || request.URL.Path == OAuthProtectedResourceMCPPath):
		handler.serveProtectedResourceMetadata(writer)
	case request.Method == http.MethodGet && request.URL.Path == OAuthAuthorizationServerPath:
		handler.serveAuthorizationServerMetadata(writer)
	case request.Method == http.MethodPost && request.URL.Path == OAuthRegisterPath:
		handler.registerClient(writer, request)
	case request.Method == http.MethodGet && request.URL.Path == OAuthAuthorizePath:
		handler.authorize(writer, request)
	case request.Method == http.MethodPost && request.URL.Path == OAuthTokenPath:
		handler.token(writer, request)
	case request.Method == http.MethodPost && request.URL.Path == OAuthRevokePath:
		handler.revoke(writer, request)
	default:
		writeOAuthError(writer, http.StatusMethodNotAllowed, "invalid_request", "unsupported method or path")
	}
}

// serveProtectedResourceMetadata answers RFC 9728 discovery for /mcp.
func (handler *OAuthHandler) serveProtectedResourceMetadata(writer http.ResponseWriter) {
	writeOAuthJSON(writer, http.StatusOK, protectedResourceMetadata{
		Resource:               handler.publicURL + Path,
		AuthorizationServers:   []string{handler.publicURL},
		BearerMethodsSupported: []string{"header"},
		ScopesSupported:        []string{auth.MCPOAuthScopeRead, auth.MCPOAuthScopeWrite},
	})
}

// serveAuthorizationServerMetadata answers RFC 8414 discovery for the OAuth 2.1 server.
func (handler *OAuthHandler) serveAuthorizationServerMetadata(writer http.ResponseWriter) {
	writeOAuthJSON(writer, http.StatusOK, authorizationServerMetadata{
		Issuer:                            handler.publicURL,
		AuthorizationEndpoint:             handler.publicURL + OAuthAuthorizePath,
		TokenEndpoint:                     handler.publicURL + OAuthTokenPath,
		RegistrationEndpoint:              handler.publicURL + OAuthRegisterPath,
		RevocationEndpoint:                handler.publicURL + OAuthRevokePath,
		ResponseTypesSupported:            []string{"code"},
		GrantTypesSupported:               []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported: []string{"none"},
		CodeChallengeMethodsSupported:     []string{"S256"},
		ScopesSupported:                   []string{auth.MCPOAuthScopeRead, auth.MCPOAuthScopeWrite},
	})
}

// registerClient handles RFC 7591 dynamic client registration for public MCP clients.
func (handler *OAuthHandler) registerClient(writer http.ResponseWriter, request *http.Request) {
	if !handler.registerLimit.allow(callerKey(request), handler.clock().UTC()) {
		writer.Header().Set("Retry-After", "60")
		writeOAuthError(writer, http.StatusTooManyRequests, "temporarily_unavailable", "too many client registration requests")
		return
	}
	var payload oauthRegistrationRequest
	if err := decodeOAuthJSON(writer, request, &payload); err != nil {
		writeOAuthError(writer, http.StatusBadRequest, "invalid_client_metadata", "request body must be valid JSON")
		return
	}
	client, err := handler.service.RegisterClient(request.Context(), auth.MCPOAuthClientRegistration{
		ClientName:              payload.ClientName,
		RedirectURIs:            payload.RedirectURIs,
		GrantTypes:              payload.GrantTypes,
		ResponseTypes:           payload.ResponseTypes,
		TokenEndpointAuthMethod: payload.TokenEndpointAuthMethod,
	})
	if err != nil {
		handler.writeServiceError(writer, "register MCP OAuth client", err)
		return
	}
	handler.logger.Info("mcp oauth client registered", "client_id", client.ClientID)
	writeOAuthJSON(writer, http.StatusCreated, oauthRegistrationResponse{
		ClientID:                client.ClientID,
		ClientIDIssuedAt:        client.IssuedAt.Unix(),
		ClientName:              client.ClientName,
		RedirectURIs:            client.RedirectURIs,
		GrantTypes:              client.GrantTypes,
		ResponseTypes:           client.ResponseTypes,
		TokenEndpointAuthMethod: client.TokenEndpointAuthMethod,
	})
}

// authorize validates OAuth 2.1 parameters and redirects the browser to the dashboard consent screen.
func (handler *OAuthHandler) authorize(writer http.ResponseWriter, request *http.Request) {
	if !handler.authorizeLimit.allow(callerKey(request), handler.clock().UTC()) {
		writer.Header().Set("Retry-After", "60")
		writeOAuthError(writer, http.StatusTooManyRequests, "temporarily_unavailable", "too many authorization requests")
		return
	}
	query := request.URL.Query()
	requestID, err := handler.service.StartAuthorization(request.Context(), auth.MCPOAuthAuthorizeInput{
		ResponseType:        query.Get("response_type"),
		ClientID:            query.Get("client_id"),
		RedirectURI:         query.Get("redirect_uri"),
		Scope:               query.Get("scope"),
		State:               query.Get("state"),
		CodeChallenge:       query.Get("code_challenge"),
		CodeChallengeMethod: query.Get("code_challenge_method"),
		Resource:            query.Get("resource"),
	})
	if err != nil {
		handler.writeServiceError(writer, "start MCP OAuth authorization", err)
		return
	}
	consentURL := "/dashboard/?oauth_request=" + url.QueryEscape(requestID)
	http.Redirect(writer, request, consentURL, http.StatusSeeOther)
}

// token handles authorization_code exchanges and refresh_token rotations.
func (handler *OAuthHandler) token(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Pragma", "no-cache")
	if !handler.tokenLimit.allow(callerKey(request), handler.clock().UTC()) {
		writer.Header().Set("Retry-After", "60")
		writeOAuthError(writer, http.StatusTooManyRequests, "temporarily_unavailable", "too many token requests")
		return
	}
	form, err := parseOAuthForm(writer, request)
	if err != nil {
		writeOAuthError(writer, http.StatusBadRequest, "invalid_request", "request body must be application/x-www-form-urlencoded")
		return
	}
	var result auth.MCPOAuthTokenResponse
	switch form.Get("grant_type") {
	case "authorization_code":
		result, err = handler.service.ExchangeCode(request.Context(), auth.MCPOAuthCodeExchangeInput{
			ClientID:     form.Get("client_id"),
			Code:         form.Get("code"),
			RedirectURI:  form.Get("redirect_uri"),
			CodeVerifier: form.Get("code_verifier"),
			Resource:     form.Get("resource"),
		})
	case "refresh_token":
		result, err = handler.service.RefreshToken(request.Context(), auth.MCPOAuthRefreshInput{
			ClientID:     form.Get("client_id"),
			RefreshToken: form.Get("refresh_token"),
			Resource:     form.Get("resource"),
		})
	default:
		writeOAuthError(writer, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
		return
	}
	if err != nil {
		handler.writeServiceError(writer, "issue MCP OAuth token", err)
		return
	}
	writeOAuthJSON(writer, http.StatusOK, oauthTokenPayload{
		AccessToken:  result.AccessToken,
		TokenType:    result.TokenType,
		ExpiresIn:    result.ExpiresIn,
		RefreshToken: result.RefreshToken,
		Scope:        result.Scope,
	})
}

// revoke handles RFC 7009 token revocation.
func (handler *OAuthHandler) revoke(writer http.ResponseWriter, request *http.Request) {
	if !handler.tokenLimit.allow(callerKey(request), handler.clock().UTC()) {
		writer.Header().Set("Retry-After", "60")
		writeOAuthError(writer, http.StatusTooManyRequests, "temporarily_unavailable", "too many revocation requests")
		return
	}
	form, err := parseOAuthForm(writer, request)
	if err != nil {
		writeOAuthError(writer, http.StatusBadRequest, "invalid_request", "request body must be application/x-www-form-urlencoded")
		return
	}
	if err := handler.service.RevokeByToken(request.Context(), form.Get("client_id"), form.Get("token")); err != nil {
		handler.writeServiceError(writer, "revoke MCP OAuth token", err)
		return
	}
	writer.WriteHeader(http.StatusOK)
}

// writeServiceError maps OAuth errors to RFC 6749 responses and hides internal storage details.
func (handler *OAuthHandler) writeServiceError(writer http.ResponseWriter, operation string, err error) {
	var oauthErr *auth.MCPOAuthError
	if errors.As(err, &oauthErr) {
		status := oauthErr.Status
		if status == 0 {
			status = http.StatusBadRequest
		}
		writeOAuthError(writer, status, oauthErr.Code, oauthErr.Description)
		return
	}
	handler.logger.Error(operation, "error_code", "oauth_operation_failed")
	writeOAuthError(writer, http.StatusInternalServerError, "server_error", "the authorization request could not be completed")
}

// decodeOAuthJSON parses one bounded JSON payload without trailing tokens.
func decodeOAuthJSON(writer http.ResponseWriter, request *http.Request, target any) error {
	body := http.MaxBytesReader(writer, request.Body, oauthBodyLimit)
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

// parseOAuthForm parses one bounded application/x-www-form-urlencoded request body.
func parseOAuthForm(writer http.ResponseWriter, request *http.Request) (url.Values, error) {
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(request.Header.Get("Content-Type"), ";")[0]))
	if contentType != "" && contentType != "application/x-www-form-urlencoded" {
		return nil, errors.New("unsupported content type")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, oauthBodyLimit))
	if err != nil {
		return nil, err
	}
	return url.ParseQuery(string(raw))
}

// writeOAuthJSON writes one JSON OAuth response.
func writeOAuthJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(payload)
}

// writeOAuthError writes one RFC 6749 error JSON response.
func writeOAuthError(writer http.ResponseWriter, status int, code, description string) {
	writeOAuthJSON(writer, status, oauthErrorPayload{Error: code, ErrorDescription: description})
}

// callerKey extracts a bounded remote host identity for per-caller rate limiting.
func callerKey(request *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(request.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if trimmed := strings.TrimSpace(request.RemoteAddr); trimmed != "" {
		return trimmed
	}
	return "unknown"
}

// newWindowLimiter creates a fixed-window in-memory rate limiter.
func newWindowLimiter(perKeyLimit, globalLimit int) *windowLimiter {
	return &windowLimiter{
		perKeyLimit: perKeyLimit,
		globalLimit: globalLimit,
		counts:      make(map[string]int),
	}
}

// allow reports whether key may perform one more request in the current one-minute window.
func (limiter *windowLimiter) allow(key string, now time.Time) bool {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if limiter.windowStart.IsZero() || now.Sub(limiter.windowStart) >= oauthRateWindow {
		limiter.windowStart = now
		limiter.globalCount = 0
		clear(limiter.counts)
	}
	if limiter.globalLimit > 0 && limiter.globalCount >= limiter.globalLimit {
		return false
	}
	if _, exists := limiter.counts[key]; !exists && len(limiter.counts) >= oauthRateMaxEntries {
		return false
	}
	if limiter.counts[key] >= limiter.perKeyLimit {
		return false
	}
	limiter.counts[key]++
	limiter.globalCount++
	return true
}
