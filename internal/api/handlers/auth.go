package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/auth"
	"github.com/nexspence-oss/nexspence/internal/auth/loginguard"
	"github.com/nexspence-oss/nexspence/internal/config"
	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/logger"
	"github.com/nexspence-oss/nexspence/internal/service"
)

// AuthHandler handles authentication endpoints.
type AuthHandler struct {
	users *service.UserService
	cfg   config.Config
	log   logger.Logger
	guard *loginguard.Guard
}

// NewAuthHandler constructs an AuthHandler backed by the given user service and logger.
func NewAuthHandler(users *service.UserService, log logger.Logger) *AuthHandler {
	return &AuthHandler{users: users, log: log}
}

// WithLoginGuard attaches the per-account failed-login throttle. A nil guard
// disables throttling. Returns the same handler for chaining.
func (h *AuthHandler) WithLoginGuard(g *loginguard.Guard) *AuthHandler {
	h.guard = g
	return h
}

// WithConfig enables the /api/v1/auth/config feature-detection endpoint.
// Returns the same handler for chaining.
func (h *AuthHandler) WithConfig(cfg config.Config) *AuthHandler {
	h.cfg = cfg
	return h
}

// Config exposes the auth-related UI feature flags.
// Unauthenticated, safe to call; used by LoginPage to decide whether to
// show the "Sign in with {provider}" button.
func (h *AuthHandler) Config(c *gin.Context) {
	oidcOn := h.cfg.OIDC.Enabled && h.cfg.OIDC.ShowLoginButton
	samlOn := h.cfg.SAML.Enabled && h.cfg.SAML.ShowLoginButton
	resp := gin.H{
		"oidcEnabled":     oidcOn,
		"oidcDisplayName": h.cfg.OIDC.DisplayName,
		"oidcLoginUrl":    "/api/v1/auth/oidc/login",
		"ldapEnabled":     h.cfg.LDAP.Enabled,
		"samlEnabled":     samlOn,
		"samlDisplayName": h.cfg.SAML.DisplayName,
		"samlLoginUrl":    "/api/v1/auth/saml/login",
		// auth.password_min_length, so the password forms can state the rule
		// instead of letting the user discover it through a 400. The service
		// layer stays the authority — this is a mirror, not the check. Zero
		// means "not wired", which the UI reads as "do not constrain".
		"passwordMinLength": h.cfg.Auth.PasswordMinLength,
	}
	if h.cfg.SAML.Enabled {
		resp["samlEntityId"] = h.cfg.SAML.SPEntityID
		resp["samlAcsUrl"] = h.cfg.SAML.ACSURL
		resp["samlIdpMetadataUrl"] = h.cfg.SAML.IDPMetadataURL
		resp["samlProvisioning"] = h.cfg.SAML.Provisioning
		resp["samlMetadataUrl"] = "/api/v1/auth/saml/metadata"
	}
	c.JSON(http.StatusOK, resp)
}

// Login handles POST /api/v1/login  and  POST /service/rest/v1/security/users/login
func (h *AuthHandler) Login(c *gin.Context) {
	var req struct {
		Username string `json:"username" binding:"required"`
		Password string `json:"password" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Set username in context early so the audit middleware records who attempted the login.
	c.Set("username", req.Username)

	ctx := c.Request.Context()
	// Refuse before hashing: the bcrypt is the expensive half of an attempt, and
	// the answer is identical whether or not the account exists, so a throttled
	// response tells an attacker nothing beyond "keep waiting".
	if wait := h.guard.RetryAfter(ctx, req.Username); wait > 0 {
		h.log.Infow("login throttled", "username", req.Username, "ip", c.ClientIP(), "retryAfter", wait)
		c.Header("Retry-After", strconv.Itoa(retryAfterSeconds(wait)))
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many failed attempts"})
		return
	}

	token, user, err := h.users.Login(ctx, req.Username, req.Password)
	if err != nil {
		h.guard.RecordFailure(ctx, req.Username)
		h.log.Infow("login failed", "username", req.Username, "ip", c.ClientIP(), "err", err)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}
	h.guard.RecordSuccess(ctx, req.Username)

	c.Set("userID", user.ID)
	h.log.Infow("login success", "username", user.Username, "ip", c.ClientIP(), "roles", user.Roles)

	c.JSON(http.StatusOK, gin.H{
		"token": token,
		"user": gin.H{
			"id":        user.ID,
			"username":  user.Username,
			"email":     user.Email,
			"firstName": user.FirstName,
			"lastName":  user.LastName,
			"roles":     user.Roles,
			// The profile modal hides the local-password section for SSO
			// accounts; without source here the UI only learns it after a
			// refresh (when init() refetches /api/v1/me).
			"source": user.Source,
		},
	})
}

// Me handles GET /api/v1/me — returns info about the currently authenticated user.
func (h *AuthHandler) Me(c *gin.Context) {
	var userID string
	if claims, ok := c.Get("claims"); ok {
		userID = claims.(*auth.Claims).UserID
	} else if uid, ok := c.Get("userID"); ok {
		userID, _ = uid.(string)
	}
	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return
	}

	user, err := h.users.GetByID(c.Request.Context(), userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"id":        user.ID,
		"username":  user.Username,
		"email":     user.Email,
		"firstName": user.FirstName,
		"lastName":  user.LastName,
		"roles":     user.Roles,
		"status":    user.Status,
		"source":    user.Source,
	})
}

// AdminRequired aborts with 403 if the authenticated user does not have the nx-admin role.
// Must be placed after AuthMiddleware which populates the "roles" context key.
func AdminRequired() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !IsAdmin(c) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
			return
		}
		c.Next()
	}
}

// IsAdmin reports whether the authenticated caller holds nx-admin. Handlers
// that are dangerous regardless of where they are mounted check this themselves
// instead of relying on the route being wired under AdminRequired.
func IsAdmin(c *gin.Context) bool {
	roles, _ := c.Get("roles")
	list, _ := roles.([]string)
	for _, r := range list {
		if r == "nx-admin" {
			return true
		}
	}
	return false
}

// requireAdmin aborts with 403 unless the caller is an admin, reporting whether
// the request may continue.
func requireAdmin(c *gin.Context) bool {
	if IsAdmin(c) {
		return true
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
	return false
}

// authenticateBearer tries the JWT service first, then falls back to an API
// token if tokens is non-nil. On success it populates gin context keys
// (username, userID, roles) and returns ok=true. When the JWT validated but
// was rejected by the per-user revocation cutoff, it returns ok=false,
// revoked=true so callers can emit a precise "token invalidated" response;
// revoked is false for every other failure (bad/expired JWT, bad API token).
// A JWT exchanged from an API token (tid claim) is also revoked once that
// token is deleted, expired or no longer the user's (#566).
func authenticateBearer(c *gin.Context, users *service.UserService, tokens *service.TokenService, raw string) (ok, revoked bool) {
	if claims, err := users.ValidateToken(raw); err == nil {
		// An anonymous registry token (issued by /v2/token to credential-less
		// docker clients) names no user: skip the revocation lookup — it would
		// cost a DB query per anonymous blob fetch just to fail closed — and
		// leave the request unauthenticated for per-repo RBAC to judge.
		if claims.UserID == "" {
			return false, false
		}
		// Enforce per-user token revocation: a JWT issued before the user's
		// tokens_valid_after cutoff (set on disable, password, or role change)
		// is rejected. Look up the user; on lookup failure, fail closed.
		if !jwtNotRevoked(c, users, claims) {
			return false, true
		}
		// One indexed lookup, only for JWTs traded for an API token. Without
		// a token service nothing can vouch for the token: fail closed.
		if claims.TokenID != "" && (tokens == nil || !tokens.Active(c.Request.Context(), claims.TokenID, claims.UserID)) {
			return false, true
		}
		c.Set("claims", claims)
		c.Set("username", claims.Username)
		c.Set("userID", claims.UserID)
		c.Set("roles", claims.Roles)
		setTokenScopes(c, claims.Scopes)
		return true, false
	}
	if tokens == nil {
		return false, false
	}
	u, tok, err := tokens.AuthenticateToken(c.Request.Context(), raw)
	if err != nil || u == nil {
		return false, false
	}
	setAPITokenAuth(c, u, tok)
	return true, false
}

// setAPITokenAuth populates the context for a request authenticated with an
// nxs_ API token: the owner's identity, the token's scopes, and the token's
// id and expiry ("apiTokenID", "apiTokenExpiresAt" — the latter only when the
// token expires). A handshake that mints a JWT from the credential (Conan's
// authenticate) needs those to bind the JWT to the token, so that deleting
// the token revokes it and it never outlives the token (#566, #567).
func setAPITokenAuth(c *gin.Context, u *domain.User, tok *domain.UserToken) {
	c.Set("username", u.Username)
	c.Set("userID", u.ID)
	c.Set("roles", u.Roles)
	setTokenScopes(c, tok.Scopes)
	c.Set("apiTokenID", tok.ID)
	if tok.ExpiresAt != nil {
		c.Set("apiTokenExpiresAt", tok.ExpiresAt)
	}
}

// setTokenScopes stashes a non-empty scope list for the request's
// authorization checkpoints (scopesAllow in AuthMiddleware and
// RBACMiddleware). Nothing is set for an unscoped token, so the absence of
// the key means "unrestricted" everywhere it is read.
func setTokenScopes(c *gin.Context, scopes []string) {
	if len(scopes) > 0 {
		c.Set("tokenScopes", scopes)
	}
}

// scopesAllow reports whether the request's API-token scopes (if any) permit
// the given action. Scopes are hierarchical — delete ⊃ write ⊃ read — because
// real write flows read on the way (a Docker push HEADs blobs before
// uploading), so a write-only token that cannot read would not be usable for
// the one thing it was scoped to. Unknown scope names grant nothing.
func scopesAllow(c *gin.Context, action string) bool {
	v, ok := c.Get("tokenScopes")
	if !ok {
		return true
	}
	scopes, _ := v.([]string)
	if len(scopes) == 0 {
		return true
	}
	rank := map[string]int{"read": 1, "write": 2, "delete": 3}
	need := rank[action]
	if need == 0 {
		need = rank["read"]
	}
	for _, sc := range scopes {
		if rank[strings.ToLower(strings.TrimSpace(sc))] >= need {
			return true
		}
	}
	return false
}

// enforceTokenScopes aborts with 403 when the request's API-token scopes do
// not cover the action its HTTP method implies. Returns false when aborted.
// This is the management-API checkpoint; artifact routes get the same check
// with a path-aware action inside RBACMiddleware.
func enforceTokenScopes(c *gin.Context) bool {
	if scopesAllow(c, methodToAction(c.Request.Method)) {
		return true
	}
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "token scope does not permit this action"})
	return false
}

// jwtNotRevoked reports whether the JWT's claims pass the per-user
// tokens_valid_after revocation cutoff. It loads the user; on lookup failure it
// fails closed (returns false). A nil IssuedAt or zero-value cutoff passes.
func jwtNotRevoked(c *gin.Context, users *service.UserService, claims *auth.Claims) bool {
	user, err := users.GetByID(c.Request.Context(), claims.UserID)
	if err != nil {
		return false
	}
	if claims.IssuedAt != nil && claims.IssuedAt.Before(user.TokensValidAfter) {
		return false
	}
	return true
}

// AuthMiddleware validates Bearer JWT, Bearer API-token, or Basic auth.
// Tokens may be nil when API tokens are disabled; Bearer then only accepts JWT.
// guard and log may be nil, which disables throttling and logging respectively.
func AuthMiddleware(users *service.UserService, tokens *service.TokenService, guard *loginguard.Guard, log logger.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		var raw string

		// Bearer token
		if a := c.GetHeader("Authorization"); strings.HasPrefix(a, "Bearer ") {
			raw = strings.TrimPrefix(a, "Bearer ")
		}

		// Basic auth fallback
		if raw == "" {
			if username, password, ok := c.Request.BasicAuth(); ok {
				// An API token can also be supplied via Basic auth with any
				// username (convention: username=<token-name-or-user>, password=token).
				if tokens != nil && strings.HasPrefix(password, service.TokenPrefix) {
					if u, tok, err := tokens.AuthenticateToken(c.Request.Context(), password); err == nil && u != nil {
						setAPITokenAuth(c, u, tok)
						if !enforceTokenScopes(c) {
							return
						}
						c.Next()
						return
					}
				}
				ctx := c.Request.Context()
				if wait := guard.RetryAfter(ctx, username); wait > 0 {
					logAuthEvent(log, "authentication throttled", c, username, "retryAfter", wait)
					c.Header("Retry-After", strconv.Itoa(retryAfterSeconds(wait)))
					c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many failed attempts"})
					return
				}
				_, user, err := users.Login(ctx, username, password)
				if err != nil {
					guard.RecordFailure(ctx, username)
					logAuthEvent(log, "authentication failed", c, username, "err", err)
					c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
					return
				}
				guard.RecordSuccess(ctx, username)
				c.Set("username", user.Username)
				c.Set("userID", user.ID)
				c.Set("roles", user.Roles)
				c.Next()
				return
			}
		}

		if raw == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}

		if ok, revoked := authenticateBearer(c, users, tokens, raw); !ok {
			msg := "invalid or expired token"
			if revoked {
				msg = "token invalidated"
			}
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": msg})
			return
		}
		if !enforceTokenScopes(c) {
			return
		}
		c.Next()
	}
}

// dockerChallenge writes the /v2/ ping's WWW-Authenticate header: a Bearer
// challenge pointing at the token endpoint. The token-family clients (docker,
// podman, skopeo, containerd) trade their credentials — or nothing — for a
// token at the realm and retry.
//
// Deliberately Bearer ONLY, no Basic alongside: the distribution client
// applies every challenge it has a handler for and fails the request when any
// of them cannot be satisfied, so a Basic challenge next to Bearer makes a
// credential-less client error with "no basic auth credentials" after it
// already holds a perfectly good anonymous token — breaking anonymous pull.
// (Observed against a live dockerd; it is also why Docker Hub and GHCR
// challenge with Bearer alone.) Clients that only speak Basic are unaffected:
// OptionalAuth accepts Basic on every data route, and the ping accepts it
// too — they just never see a challenge advertising it.
//
// The challenge is marked no-store: it is per-client (the realm echoes the
// client's own view of our address), and a shared cache replaying it across
// clients is the one way that reflection could mislead anybody.
func dockerChallenge(c *gin.Context) {
	c.Header("WWW-Authenticate", `Bearer realm="`+dockerTokenRealm(c.Request)+`",service="nexspence-registry"`)
	c.Header("Cache-Control", "no-store")
}

// dockerTokenRealm resolves the absolute URL of the token endpoint from the
// request itself: the client dials the realm verbatim, so the one address
// guaranteed to work is the one the client just reached us on. Deriving it
// from http.base_url instead would break every remote client on a default
// install — base_url ships as http://localhost:8081, which the docker CLI
// would then resolve against its own machine. The scheme honors a
// TLS-terminating proxy's X-Forwarded-Proto so credentials are never pointed
// at a plaintext URL; a client spoofing that header only misdirects itself.
func dockerTokenRealm(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/v2/token"
}

// DockerV2Auth handles GET/HEAD /v2/ — the OCI Distribution Spec version check.
//
// The unauthenticated ping always answers 401 with a Bearer challenge
// (#260). Answering 200 here — which an earlier revision did whenever any
// repository allowed anonymous access — makes every docker-family client
// select the anonymous scheme for the whole session and silently drop its
// stored credentials, so one public repository broke authenticated push
// registry-wide. Anonymous pull no longer needs that 200: a credential-less
// client follows the Bearer challenge to /v2/token, receives an anonymous
// token, and per-repository RBAC decides its reads exactly as before.
//
//   - Authorization header present → validated; 200 on success, 401 +
//     challenge on invalid credentials. An anonymous token from /v2/token is
//     signature-valid and passes.
//   - No Authorization header → 401 + challenge, unconditionally.
//
// requireAPIToken refuses a Basic credential that is not an API token instead
// of verifying it, so a real password never reaches the directory and never
// ends up in a `docker login` (#851).
func DockerV2Auth(
	users *service.UserService,
	tokens *service.TokenService,
	guard *loginguard.Guard, // nil = no per-account throttling
	log logger.Logger, // nil = no auth logging
	requireAPIToken bool, // true = a Basic credential must be an API token
) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Docker-Distribution-API-Version", "registry/2.0")

		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			dockerChallenge(c)
			c.Status(http.StatusUnauthorized)
			return
		}

		if strings.HasPrefix(authHeader, "Bearer ") {
			raw := strings.TrimPrefix(authHeader, "Bearer ")
			// The anonymous token names no user, so authenticateBearer would
			// leave it unauthenticated; for the ping, signature-valid is enough.
			if claims, err := users.ValidateToken(raw); err == nil && claims.UserID == "" {
				c.Status(http.StatusOK)
				return
			}
			// Every other bearer gets the same revocation checks as the data
			// and management routes: a JWT past its user's cutoff, or traded
			// for an API token since deleted (#566), must not pass the ping.
			if ok, _ := authenticateBearer(c, users, tokens, raw); ok {
				c.Status(http.StatusOK)
				return
			}
		} else if strings.HasPrefix(authHeader, "Basic ") {
			if username, password, ok := c.Request.BasicAuth(); ok {
				if tokens != nil && strings.HasPrefix(password, service.TokenPrefix) {
					if u, _, err := tokens.Authenticate(c.Request.Context(), password); err == nil && u != nil {
						c.Set("username", u.Username)
						c.Set("userID", u.ID)
						c.Status(http.StatusOK)
						return
					}
					// A token was sent and the token was refused: expired,
					// revoked or unknown. Saying "you need a token" would send
					// a client that already has one looking in the wrong place.
					if requireAPIToken {
						logAuthEvent(log, "authentication failed: invalid API token", c, username)
						dockerChallenge(c)
						c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": invalidTokenMessage})
						return
					}
				}
				// The token branch above is the only credential this surface
				// accepts: a password is refused without being checked, so it
				// never reaches the directory and never ends up in a
				// `docker login` (#851).
				if requireAPIToken {
					logAuthEvent(log, "authentication refused: API token required", c, username)
					dockerChallenge(c)
					c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": apiTokenRequiredMessage})
					return
				}
				ctx := c.Request.Context()
				if wait := guard.RetryAfter(ctx, username); wait > 0 {
					logAuthEvent(log, "authentication throttled", c, username, "retryAfter", wait)
					c.Header("Retry-After", strconv.Itoa(retryAfterSeconds(wait)))
					c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many failed attempts"})
					return
				}
				_, user, err := users.Login(ctx, username, password)
				if err == nil {
					guard.RecordSuccess(ctx, username)
					c.Set("username", user.Username)
					c.Set("userID", user.ID)
					c.Status(http.StatusOK)
					return
				}
				guard.RecordFailure(ctx, username)
				logAuthEvent(log, "authentication failed", c, username, "err", err)
			}
		}

		dockerChallenge(c)
		c.AbortWithStatus(http.StatusUnauthorized)
	}
}

// QueryTokenAuth authenticates SSE/EventSource style clients that cannot
// set the Authorization header. It accepts a JWT or API token in `?token=...`.
// Falls back to AuthMiddleware behavior (Bearer/Basic) when the query param
// is absent.
func QueryTokenAuth(users *service.UserService, tokens *service.TokenService, guard *loginguard.Guard, log logger.Logger) gin.HandlerFunc {
	mw := AuthMiddleware(users, tokens, guard, log)
	return func(c *gin.Context) {
		if c.GetHeader("Authorization") == "" {
			if t := c.Query("token"); t != "" {
				c.Request.Header.Set("Authorization", "Bearer "+t)
			}
		}
		mw(c)
	}
}

// apiTokenRequiredMessage is what a client is told when a surface that only
// accepts API tokens refuses a Basic credential that is not a token at all.
// It names the token prefix, so the operator reading the response knows what
// to put in the ~/.m2/settings.xml, the .npmrc or the `docker login` (#851).
const apiTokenRequiredMessage = "basic auth on this endpoint requires an API token (nxs_*)" //nolint:gosec // an error message, not a credential

// invalidTokenMessage is what a client is told when it did send a token and
// the token was refused. It is not the same message as the one above: a
// client with an expired or revoked token has a token, and telling it that
// it needs one sends it looking in the wrong place.
const invalidTokenMessage = "invalid or expired token" //nolint:gosec // an error message, not a credential

// OptionalAuth sets user context if a valid Bearer JWT, Bearer API-token, or
// Basic auth is present, but does not block unauthenticated requests. Basic
// auth is required for Docker clients (`docker login`) so that pushes/cached
// pulls are attributed to a real user instead of "anonymous".
//
// A wrong password here degrades to anonymous rather than returning 401 — that
// is the point of the middleware — but it is still a failed credential, so it
// is logged and charged to the same per-account budget as /api/v1/login.
// Otherwise guessing against /repository/… is invisible to the audit trail
// while costing a bcrypt per try.
//
// requireAPIToken turns this surface into "token or nothing": a Basic
// credential that is not an API token is refused instead of verified, so a
// real password can never end up in a package manager's config file. It is
// set on the artifact endpoints only — the management API keeps taking the
// real password, because that is where a user creates and revokes the tokens
// in the first place (#851).
func OptionalAuth(users *service.UserService, tokens *service.TokenService, guard *loginguard.Guard, log logger.Logger, requireAPIToken bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")

		// Bearer JWT or API token
		if strings.HasPrefix(authHeader, "Bearer ") {
			raw := strings.TrimPrefix(authHeader, "Bearer ")
			authenticateBearer(c, users, tokens, raw)
			c.Next()
			return
		}

		// Basic auth (Docker registry clients, Maven, curl, etc.)
		if username, password, ok := c.Request.BasicAuth(); ok && username != "" {
			ctx := c.Request.Context()
			if tokens != nil && strings.HasPrefix(password, service.TokenPrefix) {
				if u, tok, err := tokens.AuthenticateToken(ctx, password); err == nil && u != nil {
					setAPITokenAuth(c, u, tok)
					c.Next()
					return
				}
				// The client did send a token, and the token was refused —
				// expired, revoked or unknown. That is a different problem
				// from "you sent a password", and telling a client with a
				// broken token that it needs a token sends it looking in the
				// wrong place.
				if requireAPIToken {
					logAuthEvent(log, "authentication failed: invalid API token", c, username)
					c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": invalidTokenMessage})
					return
				}
			}
			// The token branch above is the only credential this surface
			// accepts, so a password is refused without being checked. Refusing
			// before the check is also what closes the throttle hole: a
			// throttled account skips the password check and would otherwise
			// continue as anonymous — a way around the switch.
			if requireAPIToken {
				logAuthEvent(log, "authentication refused: API token required", c, username)
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": apiTokenRequiredMessage})
				return
			}
			// Throttled accounts skip the password check entirely: the request
			// continues as anonymous and RBAC decides, without spending a bcrypt.
			if wait := guard.RetryAfter(ctx, username); wait > 0 {
				logAuthEvent(log, "authentication throttled", c, username, "retryAfter", wait)
				c.Next()
				return
			}
			if user, err := users.AuthenticateBasic(ctx, username, password); err == nil {
				guard.RecordSuccess(ctx, username)
				c.Set("username", user.Username)
				c.Set("userID", user.ID)
				c.Set("roles", user.Roles)
			} else {
				guard.RecordFailure(ctx, username)
				logAuthEvent(log, "authentication failed", c, username, "err", err)
			}
		}
		c.Next()
	}
}

// logAuthEvent records an authentication outcome when a logger is wired up.
func logAuthEvent(log logger.Logger, msg string, c *gin.Context, username string, kv ...any) {
	if log == nil {
		return
	}
	args := append([]any{"username", username, "ip", c.ClientIP(), "path", c.Request.URL.Path}, kv...)
	log.Infow(msg, args...)
}

// retryAfterSeconds renders a wait as the whole seconds a Retry-After header
// needs, never below 1 so clients do not treat it as "retry immediately".
func retryAfterSeconds(d time.Duration) int {
	s := int(d.Round(time.Second) / time.Second)
	if s < 1 {
		return 1
	}
	return s
}
