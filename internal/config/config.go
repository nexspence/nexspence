package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

// Config is the root application configuration loaded from file and env overrides.
type Config struct {
	HTTP      HTTPConfig      `mapstructure:"http"`
	Database  DatabaseConfig  `mapstructure:"database"`
	Storage   StorageConfig   `mapstructure:"storage"`
	Auth      AuthConfig      `mapstructure:"auth"`
	LDAP      LDAPConfig      `mapstructure:"ldap"`
	OIDC      OIDCConfig      `mapstructure:"oidc"`
	SAML      SAMLConfig      `mapstructure:"saml"`
	Bootstrap BootstrapConfig `mapstructure:"bootstrap"`
	Log       LogConfig       `mapstructure:"log"`
	Search    SearchConfig    `mapstructure:"search"`
	Cleanup   CleanupConfig   `mapstructure:"cleanup"`
	GC        GCConfig        `mapstructure:"gc"`
	Scan      ScanConfig      `mapstructure:"scan"`
	SBOM      SBOMConfig      `mapstructure:"sbom"`
	Promotion PromotionConfig `mapstructure:"promotion"`
	Audit     AuditConfig     `mapstructure:"audit"`
	Docker    DockerConfig    `mapstructure:"docker"`
	Helm      HelmConfig      `mapstructure:"helm"`
	Redis     RedisConfig     `mapstructure:"redis"`
	Terraform TerraformConfig `mapstructure:"terraform"`
	Proxy     ProxyConfig     `mapstructure:"proxy"`
	Outbound  OutboundConfig  `mapstructure:"outbound"`
	Metrics   MetricsConfig   `mapstructure:"metrics"`
	Tracing   TracingConfig   `mapstructure:"tracing"`

	// UnknownKeys describes config file keys and NEXSPENCE_* environment
	// variables that match no setting (see UnknownKeys). Load fills it; the
	// server logs each entry at startup.
	UnknownKeys []string `mapstructure:"-"`
}

// TracingConfig governs OpenTelemetry distributed tracing (#302). Disabled by
// default, like Trivy and signing: nexspence ships no trace backend, the
// operator brings one (Jaeger, Tempo, any OTLP receiver) the same way they
// bring Prometheus for /metrics. The "always keep error traces" guarantee is
// tail-sampling in the operator's collector, not a head sampler here — a head
// sampler decides before the handler has produced a status and cannot see
// errors.
type TracingConfig struct {
	Enabled bool `mapstructure:"enabled"`
	// OTLPEndpoint is the host:port of the OTLP receiver (4317 grpc, 4318 http).
	OTLPEndpoint string `mapstructure:"otlp_endpoint"`
	// OTLPProtocol selects the exporter transport: "grpc" (default) or "http".
	OTLPProtocol string `mapstructure:"otlp_protocol"`
	// OTLPInsecure sends plaintext instead of TLS — for a collector on the
	// same host or an internal network.
	OTLPInsecure bool `mapstructure:"otlp_insecure"`
	// SampleRatio head-samples root spans at this ratio (0..1). Child spans
	// follow their parent. Conservative default: full sampling is not viable
	// at real volume.
	SampleRatio float64 `mapstructure:"sample_ratio"`
	// ServiceName is the service.name resource attribute; distinguishes
	// instances when several nexspence deployments share one backend.
	ServiceName string `mapstructure:"service_name"`
	// Environment becomes the deployment.environment resource attribute.
	Environment string `mapstructure:"environment"`
}

// MetricsConfig governs the Prometheus scrape endpoint at /metrics.
type MetricsConfig struct {
	// Public serves /metrics without authentication. It defaults to false
	// because the endpoint shares the public listener with the API, so an
	// anonymous scrape hands out install size, artifact and download counts
	// and the Go runtime fingerprint. Turn it on when the listener is only
	// reachable from a trusted network — a cluster-internal Service, a
	// localhost bind, a reverse proxy that blocks /metrics from outside —
	// and a scrape token would just be one more secret to rotate.
	Public bool `mapstructure:"public"`
}

// OutboundConfig governs where the server is allowed to make requests when the
// target URL comes from configuration: proxy upstreams, webhook endpoints and
// replication targets.
type OutboundConfig struct {
	// AllowedInternalCIDRs lists internal ranges that may be reached anyway.
	// By default every loopback, private, link-local, CGNAT, multicast and
	// broadcast address is refused, which is what stops a proxy repository
	// pointed at a cloud metadata endpoint from turning repo-admin into
	// credential theft. On-prem deployments that genuinely proxy an internal
	// registry name that range here.
	AllowedInternalCIDRs []string `mapstructure:"allowed_internal_cidrs"`
}

// ProxyConfig configures proxy metadata buffering and the server-wide outbound
// proxy used to fetch from upstream registries. Empty outbound proxy fields
// honor the standard HTTP_PROXY/HTTPS_PROXY/NO_PROXY environment variables.
// Per-repository proxy_config overrides the outbound proxy defaults.
type ProxyConfig struct {
	// MaxConnsPerHost bounds TCP connections per host and transport, not HTTP/2 streams.
	// Zero selects 64; negative values are invalid.
	MaxConnsPerHost int `mapstructure:"max_conns_per_host"`
	// MaxInflightPerHost bounds concurrent requests per upstream host across
	// direct and proxy clients, for HTTP/1.1 and HTTP/2. Zero selects 32.
	MaxInflightPerHost int `mapstructure:"max_inflight_per_host"`
	// MaxRewrittenMetadataBytes bounds buffered proxy metadata on cache fill
	// and cache hit. Must be positive; the reader reserves one overflow byte.
	MaxRewrittenMetadataBytes int64  `mapstructure:"max_rewritten_metadata_bytes"`
	HTTPProxy                 string `mapstructure:"http_proxy"`
	HTTPSProxy                string `mapstructure:"https_proxy"`
	SOCKS5Proxy               string `mapstructure:"socks5_proxy"`
	NoProxy                   string `mapstructure:"no_proxy"`
	Username                  string `mapstructure:"username"`
	Password                  string `mapstructure:"password"`
}

// BootstrapConfig holds the admin account that is created/synced on every startup.
type BootstrapConfig struct {
	// Enabled runs the startup admin bootstrap. It defaults to true so a fresh
	// install has an account to log in as. Turn it off once real accounts exist
	// and the admin credentials no longer belong in the config file: the whole
	// bootstrap block can then be deleted without the shipped admin/admin123
	// defaults quietly coming back (#243).
	Enabled        bool   `mapstructure:"enabled"`
	AdminUsername  string `mapstructure:"admin_username"`
	AdminPassword  string `mapstructure:"admin_password"`
	AdminEmail     string `mapstructure:"admin_email"`
	AdminFirstName string `mapstructure:"admin_first_name"`
	// Recreate creates the admin account again when its row is missing on an
	// instance that already has other users. It is off by default: a missing
	// admin row there means the account was deleted on purpose, and recreating
	// it would hand the account — and with it nx-admin — back to whoever knows
	// the configured password.
	Recreate bool `mapstructure:"recreate"`
}

// HTTPConfig configures the HTTP server (listen address, timeouts, body limit, TLS).
type HTTPConfig struct {
	Addr            string    `mapstructure:"addr"`
	ReadTimeoutSec  int       `mapstructure:"read_timeout_sec"`
	WriteTimeoutSec int       `mapstructure:"write_timeout_sec"`
	MaxBodyMB       int       `mapstructure:"max_body_mb"`
	CORSOrigins     []string  `mapstructure:"cors_origins"`
	TLS             TLSConfig `mapstructure:"tls"`
	BaseURL         string    `mapstructure:"base_url"`
	// TrustedProxies lists the peers (IPs or CIDRs) allowed to speak for the
	// client: they may set X-Forwarded-For, and — for a request that came
	// from one of them — X-Forwarded-Host and X-Forwarded-Proto, which name
	// the public host and scheme the client reached the instance on. Empty —
	// the default — trusts nobody, so the audit log and the rate limiter see
	// the real peer address and the public URL is http.base_url alone. Use
	// "*" to trust every hop, which is only safe when the server is
	// unreachable except through a proxy you control.
	TrustedProxies []string `mapstructure:"trusted_proxies"`
	// CSP overrides the Content-Security-Policy served with the UI. Empty uses
	// the built-in policy; the literal "off" omits the header, for deployments
	// whose reverse proxy sets its own. Artifact paths (/repository/, /v2/)
	// always carry a sandbox policy — the setting does not apply to them.
	CSP string `mapstructure:"csp"`
}

// TLSConfig holds the optional server certificate and key for HTTPS.
type TLSConfig struct {
	Enabled  bool   `mapstructure:"enabled"`
	CertFile string `mapstructure:"cert_file"`
	KeyFile  string `mapstructure:"key_file"`
}

// DatabaseConfig holds the PostgreSQL DSN and connection pool settings.
type DatabaseConfig struct {
	DSN        string `mapstructure:"dsn"`
	MaxConns   int    `mapstructure:"max_conns"`
	MinConns   int    `mapstructure:"min_conns"`
	MaxIdleSec int    `mapstructure:"max_idle_sec"`

	// MaxConnsSet and MinConnsSet report whether the operator set the value
	// (config file or environment) rather than inheriting the default: pool
	// sizing clamps a defaulted min_conns to the effective maximum, but
	// refuses a pair the operator set inconsistently.
	MaxConnsSet bool `mapstructure:"-"`
	MinConnsSet bool `mapstructure:"-"`
}

// StorageConfig selects the default blob store backend and its local/S3/Azure settings.
type StorageConfig struct {
	// Default blob store type: "local", "s3" or "azure"
	DefaultType string      `mapstructure:"default_type"`
	Local       LocalConfig `mapstructure:"local"`
	S3          S3Config    `mapstructure:"s3"`
	Azure       AzureConfig `mapstructure:"azure"`
}

// LocalConfig holds the base path for the local filesystem blob store.
type LocalConfig struct {
	BasePath string `mapstructure:"base_path"`
}

// S3Config holds credentials and endpoint settings for the S3-compatible blob store.
type S3Config struct {
	Bucket          string `mapstructure:"bucket"`
	Region          string `mapstructure:"region"`
	Endpoint        string `mapstructure:"endpoint"`
	AccessKeyID     string `mapstructure:"access_key_id"`
	SecretAccessKey string `mapstructure:"secret_access_key"`
	ForcePathStyle  bool   `mapstructure:"force_path_style"`
	// SkipTLSVerify disables certificate verification against the endpoint,
	// for an on-prem S3 fronted by a private CA (#403). Off by default.
	SkipTLSVerify bool `mapstructure:"skip_tls_verify"`
}

// AzureConfig holds credentials and endpoint settings for the Azure Blob
// Storage backend. Exactly one credential path is required: ConnectionString,
// AccountKey (with AccountName), SASToken, or an ambient Entra ID identity
// via DefaultAzureCredential (which still needs AccountName).
type AzureConfig struct {
	Container        string `mapstructure:"container"`
	AccountName      string `mapstructure:"account_name"`
	AccountKey       string `mapstructure:"account_key"`
	ConnectionString string `mapstructure:"connection_string"`
	SASToken         string `mapstructure:"sas_token"`
	Endpoint         string `mapstructure:"endpoint"`
	// SkipTLSVerify mirrors the S3 option of the same name for an
	// endpoint behind a private CA. Off by default.
	SkipTLSVerify bool `mapstructure:"skip_tls_verify"`
}

// AuthConfig holds JWT, bcrypt, anonymous-access, and token-expiry settings.
type AuthConfig struct {
	JWTSecret         string  `mapstructure:"jwt_secret"`
	JWTExpiryHours    int     `mapstructure:"jwt_expiry_hours"`
	AnonymousEnabled  bool    `mapstructure:"anonymous_enabled"`
	PasswordMinLength int     `mapstructure:"password_min_length"`
	BcryptCost        int     `mapstructure:"bcrypt_cost"`
	TokenMaxDays      int     `mapstructure:"token_max_days"`
	RateLimitEnabled  bool    `mapstructure:"rate_limit_enabled"`
	RateLimitRPS      float64 `mapstructure:"rate_limit_rps"`
	RateLimitBurst    float64 `mapstructure:"rate_limit_burst"`

	// RequireAPITokenForBasicAuth makes the artifact endpoints answer Basic
	// auth only with an API token (nxs_*): a real LDAP or local password is
	// refused there instead of verified, so it can never end up in a
	// ~/.m2/settings.xml, a .npmrc, a `docker login` or a CI secret (#851).
	// The Web UI and the management API keep taking the real password — that
	// is where a user creates and revokes the tokens in the first place.
	// Off by default: no existing deployment changes behavior.
	RequireAPITokenForBasicAuth bool `mapstructure:"require_api_token_for_basic_auth"`

	// AllowInsecureDefaults permits the server to start even when the shipped
	// default JWT secret or admin password ("admin123") is in use. Intended for
	// local dev / quick-start only; production must leave this false.
	AllowInsecureDefaults bool `mapstructure:"allow_insecure_defaults"`
	// EncryptionKey is an optional dedicated key (base64, 32 bytes) for sealing
	// replication credentials. Empty = derive from JWTSecret (legacy).
	EncryptionKey string `mapstructure:"encryption_key"`
}

// LogConfig configures the structured logger level and output format.
type LogConfig struct {
	Level  string `mapstructure:"level"`  // debug, info, warn, error
	Format string `mapstructure:"format"` // json, text
}

// LDAPConfig configures LDAP/Active Directory authentication.
type LDAPConfig struct {
	Enabled            bool            `mapstructure:"enabled"`
	BasicAuthCacheTTL  time.Duration   `mapstructure:"basic_auth_cache_ttl"`
	Host               string          `mapstructure:"host"`
	Port               int             `mapstructure:"port"`
	UseTLS             bool            `mapstructure:"use_tls"`   // LDAPS (port 636)
	StartTLS           bool            `mapstructure:"start_tls"` // STARTTLS on plain conn
	InsecureSkipVerify bool            `mapstructure:"insecure_skip_verify"`
	BindDN             string          `mapstructure:"bind_dn"`
	BindPassword       string          `mapstructure:"bind_password"`
	SearchBase         string          `mapstructure:"search_base"`
	SearchFilter       string          `mapstructure:"search_filter"` // {0} → username
	UserAttributes     LDAPUserAttrMap `mapstructure:"user_attributes"`
	GroupBase          string          `mapstructure:"group_base"`
	GroupFilter        string          `mapstructure:"group_filter"`    // {dn} → user DN
	GroupAttribute     string          `mapstructure:"group_attribute"` // attr holding group name
	AutoCreateUsers    bool            `mapstructure:"auto_create_users"`
	TimeoutSec         int             `mapstructure:"timeout_sec"`
	// AdminGroup, when set, automatically grants the nx-admin role to any LDAP user
	// whose group membership includes this group name.
	AdminGroup string `mapstructure:"admin_group"`
	// RoleMappings maps LDAP group names to Nexspence role names (like OIDC/SAML).
	RoleMappings map[string]string `mapstructure:"role_mappings"`
}

// LDAPUserAttrMap maps LDAP attribute names to user profile fields.
type LDAPUserAttrMap struct {
	Email     string `mapstructure:"email"`
	FirstName string `mapstructure:"first_name"`
	LastName  string `mapstructure:"last_name"`
}

// OIDCConfig configures OIDC / OAuth2 SSO authentication.
// One provider per deployment; coexists with local + LDAP.
type OIDCConfig struct {
	Enabled         bool     `mapstructure:"enabled"`
	DisplayName     string   `mapstructure:"display_name"` // button text: "Sign in with {DisplayName}"
	Issuer          string   `mapstructure:"issuer"`
	ClientID        string   `mapstructure:"client_id"`
	ClientSecret    string   `mapstructure:"client_secret"`
	RedirectURL     string   `mapstructure:"redirect_url"`
	FrontendBaseURL string   `mapstructure:"frontend_base_url"`
	Scopes          []string `mapstructure:"scopes"`

	// Provisioning: jit (default) | allowlist | manual.
	Provisioning   string   `mapstructure:"provisioning"`
	EmailAllowlist []string `mapstructure:"email_allowlist"` // glob patterns (path.Match)

	// Role resolution.
	GroupsClaim  string            `mapstructure:"groups_claim"`  // default "groups"
	AdminGroup   string            `mapstructure:"admin_group"`   // claim value → nx-admin
	RoleMappings map[string]string `mapstructure:"role_mappings"` // claim value → Nexspence role name

	// GoogleAdminSDK looks group membership up in the Workspace directory,
	// since a Google id_token never carries a groups claim. Group emails
	// then flow through admin_group / role_mappings like a claim would.
	GoogleAdminSDK GoogleAdminSDKConfig `mapstructure:"google_admin_sdk"`

	// Claim name overrides (provider-specific).
	UsernameClaim string `mapstructure:"username_claim"`
	EmailClaim    string `mapstructure:"email_claim"`
	NameClaim     string `mapstructure:"name_claim"`

	ShowLoginButton    bool   `mapstructure:"show_login_button"`
	CookieSecure       bool   `mapstructure:"cookie_secure"`
	CookieKey          string `mapstructure:"cookie_key"` // base64 32 bytes
	AllowedSkewSeconds int    `mapstructure:"allowed_skew_seconds"`

	// PublicIssuerURL, when set, replaces the internal Issuer URL in auth redirect
	// and SLO URLs sent to the browser. Needed when the IdP is reachable inside the
	// container network under a different hostname than in the browser (e.g., Keycloak
	// in Docker: internal=http://keycloak:8080/realms/x, public=http://localhost:8180/realms/x).
	// Token validation always uses the internal Issuer so iss-claim checks still pass.
	PublicIssuerURL string `mapstructure:"public_issuer_url"`
}

// GoogleAdminSDKConfig configures Admin SDK Directory API group lookups for
// Google Workspace OIDC logins (#483). The service account needs domain-wide
// delegation for admin.directory.group.readonly and impersonates SubjectEmail.
type GoogleAdminSDKConfig struct {
	Enabled               bool   `mapstructure:"enabled"`
	ServiceAccountKey     string `mapstructure:"service_account_key"`      // JSON key, inline (env/secret friendly)
	ServiceAccountKeyFile string `mapstructure:"service_account_key_file"` // or a path; inline wins when both set
	SubjectEmail          string `mapstructure:"subject_email"`            // Workspace user to impersonate
}

const exampleJWTSecret = "CHANGE_ME_AT_LEAST_32_CHARACTERS_LONG" //nolint:gosec // G101 false positive: this is the known-bad placeholder string we reject at startup, not an actual credential
const jwtSecretMinLen = 32

// DevDefaultJWTSecret is the bootable-but-insecure secret shipped in the
// docker-compose and Helm defaults. Unlike exampleJWTSecret it passes
// ValidateAuth (long enough, not the fatal placeholder) so quick-start works,
// but cmd/server warns at startup when it is in use.
const DevDefaultJWTSecret = "nexspence-dev-default-secret-change-me-in-production" //nolint:gosec // G101 false positive: this is the recognizable dev-default we warn about at startup, not a production credential

// IsDevDefaultJWTSecret reports whether s is the shipped development default.
func IsDevDefaultJWTSecret(s string) bool { return s == DevDefaultJWTSecret }

// DevDefaultOIDCCookieKey is the OIDC state-cookie key hard-coded in the
// docker-compose files and config.yaml.example (base64 of
// "abcdefghijklmnopqrstuvwxyz123456"). It seals the state cookie that protects
// the login flow from CSRF, so an attacker who knows it can forge a state
// cookie matching their own state parameter — cmd/server refuses to start with
// it once OIDC is enabled.
const DevDefaultOIDCCookieKey = "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXoxMjM0NTY=" //nolint:gosec // G101: this is the recognizable dev default we refuse to boot with, not a production credential

// IsDevDefaultOIDCCookieKey reports whether s is the shipped development default.
func IsDevDefaultOIDCCookieKey(s string) bool { return s == DevDefaultOIDCCookieKey }

// EncryptionKeyBytes returns the decoded dedicated encryption key, or nil when
// unset. Load() has already validated the encoding and length.
func (a AuthConfig) EncryptionKeyBytes() []byte {
	if a.EncryptionKey == "" {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(a.EncryptionKey)
	if err != nil {
		return nil
	}
	return b
}

// ValidateStorage rejects an unknown storage.default_type. Viper has no notion
// of an enum, so a typo ("S3", "azue") used to fall through to the local
// backend and every push landed on a container filesystem nobody was watching —
// with the configured bucket or container sitting there empty.
func ValidateStorage(s StorageConfig) error {
	switch s.DefaultType {
	case "", "local", "s3", "azure":
		return nil
	default:
		return fmt.Errorf("storage.default_type must be \"local\", \"s3\" or \"azure\", got %q", s.DefaultType)
	}
}

// ValidateAuth rejects an empty, placeholder, or too-short JWT signing secret.
func ValidateAuth(a AuthConfig) error {
	if a.JWTSecret == "" {
		return fmt.Errorf("auth.jwt_secret is required (or set NEXSPENCE_AUTH_JWT_SECRET)")
	}
	if a.JWTSecret == exampleJWTSecret {
		return fmt.Errorf("auth.jwt_secret is set to the example placeholder; set a unique secret of at least %d characters", jwtSecretMinLen)
	}
	if len(a.JWTSecret) < jwtSecretMinLen {
		return fmt.Errorf("auth.jwt_secret must be at least %d characters", jwtSecretMinLen)
	}
	if a.EncryptionKey != "" {
		keyBytes, err := base64.StdEncoding.DecodeString(a.EncryptionKey)
		if err != nil || len(keyBytes) != 32 {
			return fmt.Errorf("auth.encryption_key must be base64-encoded 32 bytes")
		}
	}
	return nil
}

// ValidateOIDC returns nil when the OIDC config is usable.
// Called from Load() after unmarshal; exported for unit tests.
func ValidateOIDC(c OIDCConfig) error {
	if !c.Enabled {
		return nil
	}
	if c.Issuer == "" {
		return fmt.Errorf("oidc.issuer is required when oidc.enabled=true")
	}
	if c.ClientID == "" || c.ClientSecret == "" {
		return fmt.Errorf("oidc.client_id and oidc.client_secret are required when oidc.enabled=true")
	}
	if c.RedirectURL == "" || c.FrontendBaseURL == "" {
		return fmt.Errorf("oidc.redirect_url and oidc.frontend_base_url are required when oidc.enabled=true")
	}
	if c.Provisioning == "allowlist" && len(c.EmailAllowlist) == 0 {
		return fmt.Errorf("oidc.email_allowlist must be non-empty when oidc.provisioning=allowlist")
	}
	keyBytes, err := base64.StdEncoding.DecodeString(c.CookieKey)
	if err != nil || len(keyBytes) != 32 {
		return fmt.Errorf("oidc.cookie_key must be base64-encoded 32 bytes")
	}
	if g := c.GoogleAdminSDK; g.Enabled {
		if g.SubjectEmail == "" {
			return fmt.Errorf("oidc.google_admin_sdk.subject_email is required when oidc.google_admin_sdk.enabled=true")
		}
		if g.ServiceAccountKey == "" && g.ServiceAccountKeyFile == "" {
			return fmt.Errorf("oidc.google_admin_sdk.service_account_key or service_account_key_file is required when oidc.google_admin_sdk.enabled=true")
		}
	}
	return nil
}

// SAMLConfig configures SAML 2.0 SP-initiated SSO.
// One IdP per deployment; coexists with local, LDAP, and OIDC.
type SAMLConfig struct {
	Enabled         bool   `mapstructure:"enabled"`
	DisplayName     string `mapstructure:"display_name"`
	ShowLoginButton bool   `mapstructure:"show_login_button"`
	FrontendBaseURL string `mapstructure:"frontend_base_url"`

	// IdP metadata source — one of these is required when enabled=true.
	IDPMetadataURL string `mapstructure:"idp_metadata_url"`
	IDPMetadataXML string `mapstructure:"idp_metadata_xml"`

	// SP identity.
	SPEntityID string `mapstructure:"sp_entity_id"`
	ACSURL     string `mapstructure:"acs_url"`

	// SP signing key pair. If empty, an ephemeral RSA-2048 pair is generated at startup.
	SPCertPEM string `mapstructure:"sp_cert_pem"`
	SPKeyPEM  string `mapstructure:"sp_key_pem"`

	// Provisioning: jit (default) | allowlist | manual.
	Provisioning   string   `mapstructure:"provisioning"`
	EmailAllowlist []string `mapstructure:"email_allowlist"`

	// SAML attribute names.
	GroupsAttribute   string `mapstructure:"groups_attribute"`
	EmailAttribute    string `mapstructure:"email_attribute"`
	UsernameAttribute string `mapstructure:"username_attribute"`
	NameAttribute     string `mapstructure:"name_attribute"`

	// Role resolution.
	AdminGroup   string            `mapstructure:"admin_group"`
	RoleMappings map[string]string `mapstructure:"role_mappings"`

	// HMACKey is base64-encoded 32 bytes for signing RelayState. Auto-generated if empty.
	HMACKey string `mapstructure:"hmac_key"`
}

// ValidateSAML returns nil when the SAML config is usable.
func ValidateSAML(c SAMLConfig) error {
	if !c.Enabled {
		return nil
	}
	if c.SPEntityID == "" {
		return fmt.Errorf("saml.sp_entity_id is required when saml.enabled=true")
	}
	if c.ACSURL == "" {
		return fmt.Errorf("saml.acs_url is required when saml.enabled=true")
	}
	if c.IDPMetadataURL == "" && c.IDPMetadataXML == "" {
		return fmt.Errorf("saml.idp_metadata_url or saml.idp_metadata_xml is required when saml.enabled=true")
	}
	if c.Provisioning == "allowlist" && len(c.EmailAllowlist) == 0 {
		return fmt.Errorf("saml.email_allowlist must be non-empty when saml.provisioning=allowlist")
	}
	return nil
}

// SearchConfig configures the built-in PostgreSQL full-text search.
type SearchConfig struct {
	// Full-text search is built into PostgreSQL — no external deps
	// MinQueryLen is the minimum characters before trigram search kicks in
	MinQueryLen int `mapstructure:"min_query_len"`
}

// CleanupConfig holds the default cron schedule for cleanup policies.
type CleanupConfig struct {
	DefaultSchedule string `mapstructure:"default_schedule"`
}

// PromotionConfig tunes automatic promotion on publish (#542), which each
// promotion rule turns on with auto_promote. The worker runs on every replica;
// the queue it drains is shared through the database.
type PromotionConfig struct {
	// AutoSettleWindow is how long a published component must go without a
	// new asset before an auto-promoting rule evaluates it, so a multi-file
	// upload (Maven jar+pom+sources, several wheels) is promoted once, whole.
	AutoSettleWindow time.Duration `mapstructure:"auto_settle_window"`
	// AutoScanWait is how long a rule with require_scan_pass waits for a scan
	// of the publish before the automatic promotion is recorded as blocked.
	AutoScanWait time.Duration `mapstructure:"auto_scan_wait"`
	// AutoPollInterval is how often the worker looks for components due for
	// evaluation.
	AutoPollInterval time.Duration `mapstructure:"auto_poll_interval"`
}

// GCConfig configures scheduled blob garbage collection.
type GCConfig struct {
	Enabled  bool          `mapstructure:"enabled"`
	Schedule string        `mapstructure:"schedule"`
	MinAge   time.Duration `mapstructure:"min_age"`
}

// ScanConfig configures automatic vulnerability scanning of stored artifacts.
type ScanConfig struct {
	// Enabled queues every upload for a background scan and runs the periodic
	// re-scan. Off, scanning stays entirely on-demand.
	Enabled bool `mapstructure:"enabled"`
	// Schedule is the cron expression for the full bulk re-scan, which covers
	// artifacts uploaded before auto-scan was on and re-checks already-scanned
	// ones against newly published CVEs. Empty disables the periodic run while
	// leaving scan-on-upload in place.
	Schedule string `mapstructure:"schedule"`
	// Trivy governs image scanning, which nexspence does not ship a scanner for.
	Trivy TrivyConfig `mapstructure:"trivy"`
}

// SBOMConfig configures explicit OCI SBOM generation and local image signing.
type SBOMConfig struct {
	Enabled        bool          `mapstructure:"enabled"`
	Syft           SyftConfig    `mapstructure:"syft"`
	Timeout        time.Duration `mapstructure:"timeout"`
	MaxOutputBytes int64         `mapstructure:"max_output_bytes"`
	DefaultFormat  string        `mapstructure:"default_format"`
	Signing        SigningConfig `mapstructure:"signing"`
}

// SyftConfig points Nexspence at an operator-supplied Syft executable.
type SyftConfig struct {
	Bin string `mapstructure:"bin"`
}

// SigningConfig holds the path to a local PEM private key. Key bytes are never
// copied into the API or persisted by Nexspence.
type SigningConfig struct {
	Enabled        bool   `mapstructure:"enabled"`
	PrivateKeyPath string `mapstructure:"private_key_path"`
	Password       string `mapstructure:"password"`
}

func validateSBOM(c SBOMConfig) error {
	if c.Timeout <= 0 {
		return fmt.Errorf("sbom.timeout must be greater than zero")
	}
	if c.MaxOutputBytes <= 0 {
		return fmt.Errorf("sbom.max_output_bytes must be greater than zero")
	}
	if c.DefaultFormat != "spdx-json" && c.DefaultFormat != "cyclonedx-json" {
		return fmt.Errorf("sbom.default_format must be spdx-json or cyclonedx-json")
	}
	if c.Signing.Enabled && strings.TrimSpace(c.Signing.PrivateKeyPath) == "" {
		return fmt.Errorf("sbom.signing.private_key_path is required when signing is enabled")
	}
	return nil
}

// TrivyConfig points nexspence at a Trivy binary the operator supplies, and at
// the vulnerability database that binary should read.
//
// Nexspence ships no scanner: the image carries no Trivy and no wrapper for
// one. Enabled=false is the default because a product must not offer what it
// does not deliver — see docs/scanning.md for how an operator supplies it.
//
// Every database and cache field is empty by default and an empty value means
// "do not pass the flag at all", so Trivy's own defaults apply. Restating them
// here would freeze a copy that rots the first time upstream changes one.
// Bin is the exception: it defaults to "trivy" resolved through PATH, since an
// empty bin is not a flag omission but a missing executable to run.
type TrivyConfig struct {
	Enabled          bool     `mapstructure:"enabled"`
	Bin              string   `mapstructure:"bin"`
	DBRepository     []string `mapstructure:"db_repository"`
	JavaDBRepository []string `mapstructure:"java_db_repository"`
	SkipDBUpdate     bool     `mapstructure:"skip_db_update"`
	CacheDir         string   `mapstructure:"cache_dir"`
}

// AuditConfig controls audit-log retention, soft cap, and partition rotation.
type AuditConfig struct {
	RetentionDays    int           `mapstructure:"retention_days"`
	SoftCap          int64         `mapstructure:"soft_cap"`
	RotationInterval time.Duration `mapstructure:"rotation_interval"`
	LookaheadMonths  int           `mapstructure:"lookahead_months"`
}

// DockerConfig holds Docker-specific settings such as the subdomain connector.
type DockerConfig struct {
	SubdomainConnector SubdomainConnectorConfig `mapstructure:"subdomain_connector"`
	// MaxUploadBytes caps a single staged blob upload. The /v2/ upload paths
	// are exempt from http.max_body_mb so large image layers survive intact,
	// which leaves this as their only bound. 0 disables the cap.
	MaxUploadBytes int64 `mapstructure:"max_upload_bytes"`
}

// HelmConfig holds Helm-specific settings.
type HelmConfig struct {
	// IndexCacheTTL is how long a Helm proxy reuses an upstream index.yaml it
	// already fetched when resolving where a chart tarball comes from. Every
	// uncached .tgz needs that lookup, so without it the first pull through a
	// group costs one index download per proxy member — and an index like
	// Bitnami's is tens of megabytes. A published chart version never changes
	// its URL, so the window only delays charts published upstream within it.
	// 0 disables the cache and fetches the index per request.
	//
	// The index served to clients at /index.yaml is never cached: the catalog a
	// client searches must not lag behind upstream.
	IndexCacheTTL time.Duration `mapstructure:"index_cache_ttl"`
}

// TerraformConfig configures the Terraform registry format.
type TerraformConfig struct {
	// SigningKey is the path to an armored OpenPGP private key (the output of
	// `gpg --export-secret-keys --armor`) that signs the checksum document of
	// a hosted provider version. Empty — the default — means no key: the
	// server serves the checksum document unsigned and a Terraform client
	// cannot install a provider through the registry protocol.
	SigningKey string `mapstructure:"signing_key"`
}

// SubdomainConnectorConfig configures per-repository Docker subdomain routing.
//
// Aliases decouple the client-facing hostname from the repository name (#282):
// each entry maps a full hostname (any DNS name the operator wired up — it
// does not have to sit under BaseDomain) to the repository that should answer
// it, the way Nexus lets an arbitrary DNS name point at a connector port.
// Without an alias, a "<sub>.<base_domain>" host still resolves to the
// repository named "<sub>", exactly as before.
type SubdomainConnectorConfig struct {
	Enabled    bool              `mapstructure:"enabled"`
	BaseDomain string            `mapstructure:"base_domain"`
	Aliases    map[string]string `mapstructure:"aliases"`
}

// RedisConfig holds optional Redis connection settings.
type RedisConfig struct {
	Enabled  bool   `mapstructure:"enabled"`
	Addr     string `mapstructure:"addr"`
	Password string `mapstructure:"password"`
	DB       int    `mapstructure:"db"`
}

// Load reads configuration from the given file path, applies defaults and
// NEXSPENCE_* env overrides, validates required fields, and returns the Config.
func Load(path string) (*Config, error) {
	v := viper.New()

	// Defaults
	v.SetDefault("http.addr", ":8081")
	v.SetDefault("http.read_timeout_sec", 1800)
	v.SetDefault("http.write_timeout_sec", 1800)
	v.SetDefault("http.max_body_mb", 1024)
	v.SetDefault("http.cors_origins", []string{})
	v.SetDefault("http.trusted_proxies", []string{})
	v.SetDefault("outbound.allowed_internal_cidrs", []string{})
	v.SetDefault("http.csp", "")
	v.SetDefault("http.base_url", "http://localhost:8081")
	// Viper bug: AutomaticEnv + Unmarshal silently skips keys that have no
	// default/config-file value (not in AllKeys). Empty-string defaults ensure
	// these keys are always resolved from env vars when no config file is present.
	v.SetDefault("database.dsn", "")
	v.SetDefault("auth.jwt_secret", "")
	v.SetDefault("auth.encryption_key", "")
	v.SetDefault("storage.s3.endpoint", "")
	v.SetDefault("storage.s3.bucket", "")
	v.SetDefault("storage.s3.region", "")
	v.SetDefault("storage.s3.access_key_id", "")
	v.SetDefault("storage.s3.secret_access_key", "")
	v.SetDefault("storage.s3.force_path_style", false)
	v.SetDefault("storage.s3.skip_tls_verify", false)
	v.SetDefault("storage.azure.container", "")
	v.SetDefault("storage.azure.account_name", "")
	v.SetDefault("storage.azure.account_key", "")
	v.SetDefault("storage.azure.connection_string", "")
	v.SetDefault("storage.azure.sas_token", "")
	v.SetDefault("storage.azure.endpoint", "")
	v.SetDefault("storage.azure.skip_tls_verify", false)
	// Per instance: replicas multiply it, and PostgreSQL's default
	// max_connections is 100.
	v.SetDefault("database.max_conns", 20)
	v.SetDefault("database.min_conns", 5)
	v.SetDefault("database.max_idle_sec", 300)
	v.SetDefault("storage.default_type", "local")
	v.SetDefault("storage.local.base_path", "./data/blobs")
	v.SetDefault("auth.jwt_expiry_hours", 24)
	v.SetDefault("auth.anonymous_enabled", true)
	v.SetDefault("auth.password_min_length", 8)
	v.SetDefault("auth.bcrypt_cost", 12)
	v.SetDefault("auth.token_max_days", 90)
	v.SetDefault("auth.require_api_token_for_basic_auth", false)
	v.SetDefault("auth.rate_limit_enabled", true)
	v.SetDefault("auth.rate_limit_rps", 50.0)
	v.SetDefault("auth.rate_limit_burst", 100.0)
	v.SetDefault("auth.allow_insecure_defaults", false)
	v.SetDefault("log.level", "info")
	v.SetDefault("log.format", "json")
	v.SetDefault("search.min_query_len", 2)
	v.SetDefault("cleanup.default_schedule", "0 */6 * * *")
	v.SetDefault("gc.enabled", true)
	v.SetDefault("gc.schedule", "0 3 * * 0")
	v.SetDefault("gc.min_age", "24h")
	v.SetDefault("scan.enabled", true)
	v.SetDefault("sbom.enabled", false)
	v.SetDefault("sbom.syft.bin", "syft")
	v.SetDefault("sbom.timeout", "10m")
	v.SetDefault("sbom.max_output_bytes", int64(64<<20))
	v.SetDefault("sbom.default_format", "spdx-json")
	v.SetDefault("sbom.signing.enabled", false)
	v.SetDefault("sbom.signing.private_key_path", "")
	v.SetDefault("sbom.signing.password", "")
	// Nightly, off-peak: a full re-scan re-queries OSV.dev per component and
	// re-runs Trivy per image.
	v.SetDefault("scan.schedule", "0 3 * * *")
	// Every key gets a default even when the default is the zero value: viper's
	// AutomaticEnv + Unmarshal silently skips keys that are absent from
	// AllKeys, so a key with no default is unreachable from an environment
	// variable when no config file is present. The same reason as the
	// database.dsn / auth.jwt_secret block above.
	v.SetDefault("scan.trivy.enabled", false)
	v.SetDefault("scan.trivy.bin", "trivy")
	v.SetDefault("scan.trivy.db_repository", []string{})
	v.SetDefault("scan.trivy.java_db_repository", []string{})
	v.SetDefault("scan.trivy.skip_db_update", false)
	v.SetDefault("scan.trivy.cache_dir", "")
	v.SetDefault("promotion.auto_settle_window", "30s")
	v.SetDefault("promotion.auto_scan_wait", "1h")
	v.SetDefault("promotion.auto_poll_interval", "5s")
	v.SetDefault("audit.retention_days", 90)
	v.SetDefault("audit.soft_cap", int64(1_000_000))
	v.SetDefault("audit.rotation_interval", "24h")
	v.SetDefault("audit.lookahead_months", 2)
	v.SetDefault("docker.subdomain_connector.enabled", false)
	v.SetDefault("docker.subdomain_connector.base_domain", "")
	v.SetDefault("docker.max_upload_bytes", int64(10<<30)) // 10 GiB
	v.SetDefault("helm.index_cache_ttl", "5m")
	// The same viper gap as the database.dsn block above: without a default the
	// key is unreachable from NEXSPENCE_TERRAFORM_SIGNING_KEY when no config
	// file is present.
	v.SetDefault("terraform.signing_key", "")
	v.SetDefault("oidc.enabled", false)
	v.SetDefault("oidc.display_name", "SSO")
	// Zero-value defaults so these stay reachable from the environment when
	// no config file is present (same viper caveat as database.dsn above).
	v.SetDefault("oidc.issuer", "")
	v.SetDefault("oidc.client_id", "")
	v.SetDefault("oidc.client_secret", "")
	v.SetDefault("oidc.redirect_url", "")
	v.SetDefault("oidc.frontend_base_url", "")
	v.SetDefault("oidc.admin_group", "")
	v.SetDefault("oidc.cookie_key", "")
	v.SetDefault("oidc.public_issuer_url", "")
	v.SetDefault("oidc.scopes", []string{"openid", "profile", "email", "groups"})
	v.SetDefault("oidc.provisioning", "jit")
	v.SetDefault("oidc.groups_claim", "groups")
	v.SetDefault("oidc.username_claim", "preferred_username")
	v.SetDefault("oidc.email_claim", "email")
	v.SetDefault("oidc.name_claim", "name")
	v.SetDefault("oidc.show_login_button", true)
	v.SetDefault("oidc.cookie_secure", true)
	v.SetDefault("oidc.allowed_skew_seconds", 60)
	v.SetDefault("oidc.google_admin_sdk.enabled", false)
	v.SetDefault("oidc.google_admin_sdk.service_account_key", "")
	v.SetDefault("oidc.google_admin_sdk.service_account_key_file", "")
	v.SetDefault("oidc.google_admin_sdk.subject_email", "")
	v.SetDefault("saml.enabled", false)
	v.SetDefault("saml.display_name", "SAML SSO")
	v.SetDefault("saml.show_login_button", true)
	v.SetDefault("saml.provisioning", "jit")
	v.SetDefault("saml.groups_attribute", "groups")
	v.SetDefault("saml.email_attribute", "email")
	v.SetDefault("saml.username_attribute", "uid")
	v.SetDefault("saml.name_attribute", "displayName")
	v.SetDefault("ldap.enabled", false)
	v.SetDefault("ldap.basic_auth_cache_ttl", "0s")
	v.SetDefault("ldap.port", 389)
	v.SetDefault("ldap.search_filter", "(uid={0})")
	v.SetDefault("ldap.user_attributes.email", "mail")
	v.SetDefault("ldap.user_attributes.first_name", "givenName")
	v.SetDefault("ldap.user_attributes.last_name", "sn")
	v.SetDefault("ldap.group_attribute", "cn")
	v.SetDefault("ldap.auto_create_users", true)
	v.SetDefault("ldap.timeout_sec", 10)
	v.SetDefault("bootstrap.enabled", true)
	v.SetDefault("bootstrap.admin_username", "admin")
	v.SetDefault("bootstrap.admin_password", "admin123")
	v.SetDefault("bootstrap.admin_email", "admin@example.com")
	v.SetDefault("bootstrap.admin_first_name", "Admin")
	v.SetDefault("metrics.public", false)
	v.SetDefault("tracing.enabled", false)
	v.SetDefault("tracing.otlp_endpoint", "localhost:4317")
	v.SetDefault("tracing.otlp_protocol", "grpc")
	v.SetDefault("tracing.otlp_insecure", false)
	v.SetDefault("tracing.sample_ratio", 0.1)
	v.SetDefault("tracing.service_name", "nexspence")
	v.SetDefault("tracing.environment", "")
	v.SetDefault("redis.enabled", false)
	v.SetDefault("redis.addr", "localhost:6379")
	v.SetDefault("redis.password", "")
	v.SetDefault("redis.db", 0)
	// The same viper gap again: without a default these keys could only be
	// set from a config file, never from NEXSPENCE_* — LDAP, SAML, the
	// outbound proxy and TLS were unconfigurable in env-only deployments.
	// TestLoad_EveryScalarSettingIsReachableFromEnv keeps the list complete.
	v.SetDefault("http.tls.cert_file", "")
	v.SetDefault("http.tls.key_file", "")
	v.SetDefault("ldap.admin_group", "")
	v.SetDefault("ldap.bind_dn", "")
	v.SetDefault("ldap.bind_password", "")
	v.SetDefault("ldap.group_base", "")
	v.SetDefault("ldap.group_filter", "")
	v.SetDefault("ldap.host", "")
	v.SetDefault("ldap.search_base", "")
	v.SetDefault("proxy.http_proxy", "")
	v.SetDefault("proxy.max_conns_per_host", 64)
	v.SetDefault("proxy.max_inflight_per_host", 32)
	v.SetDefault("proxy.max_rewritten_metadata_bytes", int64(32<<20))
	v.SetDefault("proxy.https_proxy", "")
	v.SetDefault("proxy.no_proxy", "")
	v.SetDefault("proxy.password", "")
	v.SetDefault("proxy.socks5_proxy", "")
	v.SetDefault("proxy.username", "")
	v.SetDefault("saml.acs_url", "")
	v.SetDefault("saml.admin_group", "")
	v.SetDefault("saml.frontend_base_url", "")
	v.SetDefault("saml.hmac_key", "")
	v.SetDefault("saml.idp_metadata_url", "")
	v.SetDefault("saml.idp_metadata_xml", "")
	v.SetDefault("saml.sp_cert_pem", "")
	v.SetDefault("saml.sp_entity_id", "")
	v.SetDefault("saml.sp_key_pem", "")

	// Config file
	v.SetConfigFile(path)
	v.SetConfigType("yaml")

	// Env override: NEXSPENCE_DATABASE_DSN, NEXSPENCE_AUTH_JWT_SECRET, etc.
	v.SetEnvPrefix("NEXSPENCE")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	// Without this, viper treats an env var set to "" as unset, so an operator
	// blanking a key that has a non-empty default (oidc.groups_claim is
	// "groups") silently keeps the default — with no error and no way to tell
	// from the outside (#482). Only variables that are genuinely present in
	// the environment are affected; an absent one still yields the default.
	v.AllowEmptyEnv(true)
	v.AutomaticEnv()

	if err := v.ReadInConfig(); err != nil {
		// Config file is optional when all required values come from env.
		// viper.ConfigFileNotFoundError: file not found via search paths.
		// *fs.PathError / errors.Is(ErrNotExist): explicit path given but file absent.
		var cfgNotFound viper.ConfigFileNotFoundError
		if !errors.As(err, &cfgNotFound) && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
	}

	var cfg Config
	// Viper's key delimiter is ".". Hostname keys in
	// docker.subdomain_connector.aliases (docker-hub-proxy.example.com) are
	// therefore split into nested maps, and Unmarshal into map[string]string
	// fails with: aliases[docker-hub-proxy] expected string, got map.
	// Quoting the YAML key does not help — the split happens after parse.
	// Flatten those nested maps back into dotted hostnames. Passing DecodeHook
	// replaces viper's defaults, so keep the duration and comma-slice hooks.
	var md mapstructure.Metadata
	if err := v.Unmarshal(&cfg, viper.DecodeHook(mapstructure.ComposeDecodeHookFunc(
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
		flattenDottedStringMapHook(),
	)), func(dc *mapstructure.DecoderConfig) { dc.Metadata = &md }); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.UnknownKeys = UnknownKeys(md.Unused, os.Environ())
	if cfg.Proxy.MaxConnsPerHost < 0 {
		return nil, fmt.Errorf("proxy.max_conns_per_host must not be negative")
	}
	if cfg.Proxy.MaxInflightPerHost < 0 {
		return nil, fmt.Errorf("proxy.max_inflight_per_host must not be negative")
	}
	if cfg.Proxy.MaxConnsPerHost == 0 {
		cfg.Proxy.MaxConnsPerHost = 64
	}
	if cfg.Proxy.MaxInflightPerHost == 0 {
		cfg.Proxy.MaxInflightPerHost = 32
	}
	if cfg.Proxy.MaxRewrittenMetadataBytes <= 0 || cfg.Proxy.MaxRewrittenMetadataBytes == math.MaxInt64 {
		return nil, fmt.Errorf("proxy.max_rewritten_metadata_bytes must be between 1 and %d", int64(math.MaxInt64-1))
	}
	if cfg.LDAP.BasicAuthCacheTTL < 0 || cfg.LDAP.BasicAuthCacheTTL > time.Minute {
		return nil, fmt.Errorf("ldap.basic_auth_cache_ttl must be between 0s and 1m")
	}

	if cfg.Database.DSN == "" {
		return nil, fmt.Errorf("database.dsn is required (or set NEXSPENCE_DATABASE_DSN)")
	}
	cfg.Database.MaxConnsSet = explicitlySet(v, "database.max_conns")
	cfg.Database.MinConnsSet = explicitlySet(v, "database.min_conns")
	if err := ValidateStorage(cfg.Storage); err != nil {
		return nil, err
	}
	if err := ValidateAuth(cfg.Auth); err != nil {
		return nil, err
	}
	if err := ValidateOIDC(cfg.OIDC); err != nil {
		return nil, err
	}
	if err := ValidateSAML(cfg.SAML); err != nil {
		return nil, err
	}
	if err := validateSBOM(cfg.SBOM); err != nil {
		return nil, err
	}
	if t := cfg.Tracing; t.Enabled {
		if t.SampleRatio < 0 || t.SampleRatio > 1 {
			return nil, fmt.Errorf("tracing.sample_ratio must be within [0, 1], got %v", t.SampleRatio)
		}
		if t.OTLPProtocol != "grpc" && t.OTLPProtocol != "http" {
			return nil, fmt.Errorf("tracing.otlp_protocol must be \"grpc\" or \"http\", got %q", t.OTLPProtocol)
		}
		if t.OTLPEndpoint == "" {
			return nil, fmt.Errorf("tracing.otlp_endpoint is required when tracing is enabled")
		}
	}

	return &cfg, nil
}

// flattenDottedStringMapHook rebuilds map[string]string keys that viper split
// on ".". It only runs when unmarshalling into map[string]string.
func flattenDottedStringMapHook() mapstructure.DecodeHookFunc {
	return func(_ reflect.Type, to reflect.Type, data any) (any, error) {
		if to.Kind() != reflect.Map || to.Key().Kind() != reflect.String || to.Elem().Kind() != reflect.String {
			return data, nil
		}
		flat, ok, err := flattenStringMap(data, "")
		if err != nil || !ok {
			return data, err
		}
		return flat, nil
	}
}

func flattenStringMap(data any, prefix string) (map[string]string, bool, error) {
	switch m := data.(type) {
	case map[string]string:
		if prefix == "" {
			return m, true, nil
		}
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[joinDotted(prefix, k)] = v
		}
		return out, true, nil
	case map[string]any:
		out := map[string]string{}
		for k, v := range m {
			if err := mergeFlattened(out, joinDotted(prefix, k), v); err != nil {
				return nil, false, err
			}
		}
		return out, true, nil
	case map[any]any:
		out := map[string]string{}
		for k, v := range m {
			ks, ok := k.(string)
			if !ok {
				return nil, false, fmt.Errorf("expected string map key, got %T", k)
			}
			if err := mergeFlattened(out, joinDotted(prefix, ks), v); err != nil {
				return nil, false, err
			}
		}
		return out, true, nil
	default:
		return nil, false, nil
	}
}

func mergeFlattened(out map[string]string, key string, v any) error {
	switch child := v.(type) {
	case string:
		out[key] = child
	case map[string]any:
		for ck, cv := range child {
			if err := mergeFlattened(out, joinDotted(key, ck), cv); err != nil {
				return err
			}
		}
	case map[string]string:
		for ck, cv := range child {
			out[joinDotted(key, ck)] = cv
		}
	case map[any]any:
		for ck, cv := range child {
			ks, ok := ck.(string)
			if !ok {
				return fmt.Errorf("%s: expected string map key, got %T", key, ck)
			}
			if err := mergeFlattened(out, joinDotted(key, ks), cv); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s: expected string, got %T", key, v)
	}
	return nil
}

func joinDotted(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

// explicitlySet reports whether key was given in the config file or the
// environment. viper's IsSet also counts SetDefault values, so it cannot tell
// an operator's choice from the default.
func explicitlySet(v *viper.Viper, key string) bool {
	if v.InConfig(key) {
		return true
	}
	val, ok := os.LookupEnv("NEXSPENCE_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_")))
	return ok && val != ""
}
