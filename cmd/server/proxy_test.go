package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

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

// The environment variable that tells a re-executed test binary which
// direction of the gate to run, and the marker that child prints to prove it
// ran that direction at all.
const (
	proxyGateCaseEnv   = "NEXSPENCE_TEST_PROXY_GATE_CASE"
	proxyGateCaseMark  = "NEXSPENCE_TEST_PROXY_GATE_CASE_RAN:"
	proxyGateCaseTest  = "TestConfigureUpstreamProxy_InstanceProxyGate"
	proxyGateCaseLimit = 2 * time.Minute
)

// proxyGateCase is one direction of the instance-proxy gate.
type proxyGateCase struct {
	name      string
	proxy     config.ProxyConfig
	wantProxy bool
}

// proxyGateCases are the directions of the gate configureUpstreamProxy has to
// reach. The blank one carries credentials because the credentials alone
// install a proxy client that resolves to no proxy: the traffic would go out
// directly and the environment would never be asked.
var proxyGateCases = []proxyGateCase{
	{
		name:      "a real http_proxy is installed",
		proxy:     config.ProxyConfig{HTTPProxy: "http://proxy.example:3128", Username: "u", Password: "p"},
		wantProxy: true,
	},
	{
		name:  "a blank routing field installs nothing",
		proxy: config.ProxyConfig{NoProxy: "   ", Username: "u", Password: "p"},
	},
}

// The wiring from configureUpstreamProxy to the instance-proxy gate has to be
// reached in both directions: a routing value that survives the trim installs
// the instance proxy, a routing value of nothing but blanks installs nothing
// and leaves the environment fallback in charge. A test that asserts only the
// second direction holds just as well when the gate is never reached at all,
// which would leave the instance-wide proxy silently unused.
//
// The upstream connection limits are installed once per process, so a process
// reaches the gate exactly once. Every direction therefore runs in a process
// of its own: the parent re-executes this test binary with the direction to
// run in the environment.
func TestConfigureUpstreamProxy_InstanceProxyGate(t *testing.T) {
	if name := os.Getenv(proxyGateCaseEnv); name != "" {
		runProxyGateCase(t, name)
		fmt.Println(proxyGateCaseMark + name)
		return
	}

	for _, tc := range proxyGateCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), proxyGateCaseLimit)
			defer cancel()

			args := []string{"-test.run=^" + proxyGateCaseTest + "$", "-test.v"}
			// The child reports its counters into the directory the parent
			// uses, so the statements the gate covers stay part of the
			// package coverage.
			if dir := coverageDir(); dir != "" {
				args = append(args, "-test.gocoverdir="+dir)
			}

			cmd := exec.CommandContext(ctx, os.Args[0], args...)
			cmd.Env = append(os.Environ(), proxyGateCaseEnv+"="+tc.name)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("the %q case failed in a fresh process: %v\n%s", tc.name, err, out)
			}
			// A child that ran no case at all would report success, so the
			// marker it prints is what tells the direction really ran.
			if !strings.Contains(string(out), proxyGateCaseMark+tc.name) {
				t.Fatalf("the %q case did not run in the fresh process:\n%s", tc.name, out)
			}
		})
	}
}

// coverageDir returns the directory the parent writes its coverage counters
// to, empty when the test binary carries no coverage instrumentation.
func coverageDir() string {
	if testing.CoverMode() == "" {
		return ""
	}
	f := flag.Lookup("test.gocoverdir")
	if f == nil {
		return ""
	}
	return f.Value.String()
}

// runProxyGateCase runs one direction of the gate in the current process.
func runProxyGateCase(t *testing.T, name string) {
	t.Helper()

	tc, ok := proxyGateCaseByName(name)
	if !ok {
		t.Fatalf("unknown instance-proxy gate case %q", name)
	}

	resetGlobalProxy(t)

	cfg := &config.Config{}
	cfg.Proxy = tc.proxy

	// The gate is reachable in a fresh process. An error here means the
	// direction was not verified at all, which must not pass silently.
	if err := configureUpstreamProxy(cfg, logger.New("error", "json")); err != nil {
		t.Fatalf("configureUpstreamProxy: %v", err)
	}

	got := clientForRepoWithoutProxy()
	if tc.wantProxy && got == repoproxy.UpstreamClient {
		t.Fatal("the instance proxy was not installed: the repository would fetch directly")
	}
	if !tc.wantProxy && got != repoproxy.UpstreamClient {
		t.Fatal("a proxy client was installed although the routing field says nothing: the environment fallback stays switched off")
	}
}

// proxyGateCaseByName returns the direction of the gate with the given name.
func proxyGateCaseByName(name string) (proxyGateCase, bool) {
	for _, tc := range proxyGateCases {
		if tc.name == name {
			return tc, true
		}
	}
	return proxyGateCase{}, false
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
