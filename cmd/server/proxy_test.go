package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/nexspence-oss/nexspence/internal/config"
	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
	"github.com/nexspence-oss/nexspence/internal/logger"
)

// resetGlobalProxy clears the process-wide proxy default around a case: the
// settings are global, so without the reset the order of the tests would
// decide the outcome.
func resetGlobalProxy(t *testing.T) {
	t.Helper()
	repoproxy.SetGlobalProxy("", "", "", "", "", "")
	t.Cleanup(func() { repoproxy.SetGlobalProxy("", "", "", "", "", "") })
}

// clientForRepoWithoutProxy returns the client a repository that sets no
// proxy field of its own would fetch through. It is the shared UpstreamClient
// exactly while the instance-wide default is empty — that client asks the
// environment — while a dedicated proxy client built from the credentials
// alone resolves to no proxy and sends the traffic out directly.
// ClientFor(nil) answers the shared client unconditionally, so the question
// is asked with a repository instead.
func clientForRepoWithoutProxy() *http.Client {
	return repoproxy.ClientFor(&domain.Repository{})
}

// A routing field of nothing but blanks must configure nothing: the
// instance-wide default stays empty, the environment fallback keeps deciding,
// and the column in the UI — which reads the same trimmed values — may call
// the source the environment. While the gate compared the raw config value
// the credentials of such a config were enough to install a proxy client
// whose transport resolves to no proxy: the traffic went out directly and the
// environment was never asked.
func TestConfigureUpstreamProxy_BlankRoutingField_KeepsEnvironmentFallback(t *testing.T) {
	resetGlobalProxy(t)

	cfg := &config.Config{}
	cfg.Proxy.NoProxy = "   "
	cfg.Proxy.Username = "u"
	cfg.Proxy.Password = "p"

	if err := configureUpstreamProxy(cfg, logger.New("error", "json")); err != nil {
		// The connection limits are installed once per process, so the gate
		// is reachable only on the first call.
		if strings.Contains(err.Error(), "already been configured") {
			t.Skip("the upstream connection limits are installed once per process")
		}
		t.Fatalf("configureUpstreamProxy: %v", err)
	}

	if got := clientForRepoWithoutProxy(); got != repoproxy.UpstreamClient {
		t.Fatal("a blank routing field installed a proxy client: the environment fallback stays switched off")
	}
}

// The gate must fire only on a routing value that survives the trim the rest
// of the stack applies to it: a real URL, a real bypass list and a value
// with blanks around its content all configure the instance proxy, while a
// value of nothing but blanks configures nothing.
func TestInstallInstanceProxy_Gate(t *testing.T) {
	cases := []struct {
		name      string
		proxy     config.ProxyConfig
		wantProxy bool
	}{
		{
			name:  "no routing field at all",
			proxy: config.ProxyConfig{Username: "u", Password: "p"},
		},
		{
			name:  "a no_proxy of blanks with credentials",
			proxy: config.ProxyConfig{NoProxy: "   ", Username: "u", Password: "p"},
		},
		{
			name:  "an http_proxy of blanks with credentials",
			proxy: config.ProxyConfig{HTTPProxy: "   ", Username: "u", Password: "p"},
		},
		{
			name:      "a real no_proxy",
			proxy:     config.ProxyConfig{NoProxy: "example.com"},
			wantProxy: true,
		},
		{
			name:      "a real http_proxy",
			proxy:     config.ProxyConfig{HTTPProxy: "http://proxy.example:3128"},
			wantProxy: true,
		},
		{
			name:      "a real http_proxy with credentials",
			proxy:     config.ProxyConfig{HTTPProxy: "http://proxy.example:3128", Username: "u", Password: "p"},
			wantProxy: true,
		},
		{
			name:      "blanks around a real http_proxy",
			proxy:     config.ProxyConfig{HTTPProxy: "  http://proxy.example:3128  "},
			wantProxy: true,
		},
		{
			name:      "blanks around a real no_proxy",
			proxy:     config.ProxyConfig{NoProxy: "  example.com  "},
			wantProxy: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetGlobalProxy(t)

			installInstanceProxy(tc.proxy, logger.New("error", "json"))

			got := clientForRepoWithoutProxy()
			if tc.wantProxy && got == repoproxy.UpstreamClient {
				t.Fatal("expected a dedicated proxy client, got the shared UpstreamClient")
			}
			if !tc.wantProxy && got != repoproxy.UpstreamClient {
				t.Fatal("expected the shared UpstreamClient (the environment decides), got a dedicated proxy client")
			}
		})
	}
}
