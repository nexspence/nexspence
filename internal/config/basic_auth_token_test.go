package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeAuthConfig writes a minimal config file with the given extra auth keys
// and returns its path.
func writeAuthConfig(t *testing.T, authKeys string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"database:\n  dsn: \"postgres://u:p@localhost:5432/db?sslmode=disable\"\n" +
		"auth:\n  jwt_secret: \"a-unique-production-secret-at-least-32b\"\n" +
		authKeys
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// The switch that keeps a domain password out of ~/.m2/settings.xml, .npmrc,
// a docker login and a CI secret is off by default: no existing deployment
// changes behavior until an operator asks for it (#851).
func TestLoad_RequireAPITokenForBasicAuth_DefaultsOff(t *testing.T) {
	cfg, err := Load(writeAuthConfig(t, ""))
	require.NoError(t, err)
	assert.False(t, cfg.Auth.RequireAPITokenForBasicAuth)
}

func TestLoad_RequireAPITokenForBasicAuth_FromFile(t *testing.T) {
	cfg, err := Load(writeAuthConfig(t, "  require_api_token_for_basic_auth: true\n"))
	require.NoError(t, err)
	assert.True(t, cfg.Auth.RequireAPITokenForBasicAuth)
}

// The environment override follows the usual convention: the key with dots
// replaced by underscores, prefixed with NEXSPENCE_.
func TestLoad_RequireAPITokenForBasicAuth_FromEnv(t *testing.T) {
	t.Setenv("NEXSPENCE_AUTH_REQUIRE_API_TOKEN_FOR_BASIC_AUTH", "true")

	cfg, err := Load(writeAuthConfig(t, ""))
	require.NoError(t, err)
	assert.True(t, cfg.Auth.RequireAPITokenForBasicAuth)
	assert.Empty(t, cfg.UnknownKeys)
}

// A key spelled the way a Helm chart spells it matches nothing: viper drops
// it and the switch stays off while the config plainly says otherwise (#660).
// Load names it — and names the key that was meant.
func TestLoad_MisspelledRequireAPITokenKey_IsReportedAsUnknown(t *testing.T) {
	cfg, err := Load(writeAuthConfig(t, "  requireAPITokenForBasicAuth: true\n"))
	require.NoError(t, err)
	assert.False(t, cfg.Auth.RequireAPITokenForBasicAuth,
		"a key viper does not read must not switch the behavior on")
	assert.Contains(t, cfg.UnknownKeys,
		`config key "auth.requireapitokenforbasicauth" is not a setting and is ignored (did you mean "auth.require_api_token_for_basic_auth"?)`)
}

func TestLoad_MisspelledRequireAPITokenEnv_IsReportedAsUnknown(t *testing.T) {
	t.Setenv("NEXSPENCE_AUTH_REQUIREAPITOKENFORBASICAUTH", "true")

	cfg, err := Load(writeAuthConfig(t, ""))
	require.NoError(t, err)
	assert.False(t, cfg.Auth.RequireAPITokenForBasicAuth,
		"a variable viper does not read must not switch the behavior on")
	assert.Contains(t, cfg.UnknownKeys,
		`environment variable NEXSPENCE_AUTH_REQUIREAPITOKENFORBASICAUTH matches no setting and is ignored (did you mean NEXSPENCE_AUTH_REQUIRE_API_TOKEN_FOR_BASIC_AUTH?)`)
}
