package pub_test

import (
	"net/http"
	"os"
	"testing"

	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
)

// TestMain lets the proxy tests reach their loopback httptest upstream, which
// the production SSRF guard refuses.
func TestMain(m *testing.M) {
	repoproxy.UpstreamClient = &http.Client{}
	os.Exit(m.Run())
}
