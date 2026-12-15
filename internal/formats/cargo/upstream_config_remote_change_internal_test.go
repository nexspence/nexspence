package cargo

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/repoproxy"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// The download base comes from the current remote's config.json: after
// remote_url changes, downloads — and the credentials trusted on their host —
// do not go to the previous remote's download host (#887).
func TestUpstreamConfig_FollowsRemoteURL(t *testing.T) {
	orig := repoproxy.UpstreamClient
	repoproxy.UpstreamClient = &http.Client{}
	t.Cleanup(func() { repoproxy.UpstreamClient = orig })
	serve := func(dl string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"dl":%q}`, dl)
		}))
	}
	oldUp, newUp := serve("https://old.invalid/dl"), serve("https://new.invalid/dl")
	defer oldUp.Close()
	defer newUp.Close()

	repo := &domain.Repository{ID: "c", Name: "cargo-proxy", Format: domain.FormatCargo, Type: domain.TypeProxy,
		ProxyConfig: map[string]any{"remote_url": oldUp.URL}}
	h := New(formats.Deps{Repos: testutil.NewRepoRepo(repo)})
	assert.Equal(t, "https://old.invalid/dl", h.upstreamDlBase(t.Context(), repo))

	repo.ProxyConfig["remote_url"] = newUp.URL
	assert.Equal(t, "https://new.invalid/dl", h.upstreamDlBase(t.Context(), repo))
}
