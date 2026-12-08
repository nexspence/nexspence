package group_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
	"github.com/nexspence-oss/nexspence/internal/formats/apt"
	"github.com/nexspence-oss/nexspence/internal/formats/group"
	"github.com/nexspence-oss/nexspence/internal/testutil"
)

// An XZ-only upstream mimics the Ubuntu archive: plain Packages is a
// checksum entry in Release, not necessarily a downloadable resource.
const aptProxyPackages = "Package: upstream-demo\nVersion: 1.0\nArchitecture: amd64\nFilename: pool/main/u/upstream-demo/upstream-demo_1.0_amd64.deb\nDescription: example package\n\n"
const aptProxyXZ = "/Td6WFoAAATm1rRGAgAhARYAAAB0L+Wj4ACVAHNdACgYSGbb2jCF/hbxb9Hl9JX72cRGDRs/RtiNadAPjCdPc9WroWC0MGOdoB8bjQQffgCU+5fWqqApXHM9J7rJ5BWytnNFzpXU2PW8X5VkVNlaIErit5wTc8LEdH//6jcQntroQep2yI7S+6ajEHvbuieGFgAAACZ7SgcpRLZZAAGPAZYBAAAvjzqIscRn+wIAAAAABFla"

// A real minimal Debian archive built with dpkg-deb -Zgzip, containing a
// synthetic control file. Explicit suite uploads require valid DEB metadata.
const aptHostedDeb = "ITxhcmNoPgpkZWJpYW4tYmluYXJ5ICAgMCAgICAgICAgICAgMCAgICAgMCAgICAgMTAwNjQ0ICA0ICAgICAgICAgYAoyLjAKY29udHJvbC50YXIuZ3ogIDAgICAgICAgICAgIDAgICAgIDAgICAgIDEwMDY0NCAgMjM5ICAgICAgIGAKH4sIAAAAAAACA+3RTWrDMBAFYK11irlAHdvYDphSGug2EGjoXsjTWCS2jDSG5PZVsgz9oQsXCu8DaQSamc3LVmpxebKu61tN7usn73VTl4pq9QfmKCYQqeC9fNf30/8/la2sHyX408L5N1X1Zf5lcZd/UZRVoyhH/ovbGXs0B26p91G4e+h48PqNQ3R+bKnIcr0JtnfCVuaQ2szQNZXeGjdKOhxa2nMUepR0P/PZDNOJM+uHJ/3C0QY3yW3R62WUnsVZ2uz2dAh+nug6Qu/ufF2sFQAAAAAAAAAAAAAAAAAAAAAA/NoHg1JNLwAoAAAKZGF0YS50YXIuZ3ogICAgIDAgICAgICAgICAgIDAgICAgIDAgICAgIDEwMDY0NCAgOTEgICAgICAgIGAKH4sIAAAAAAACA+3KsQmAMAAEwIySCVSEmHmcIBB1f4OliFamumv+4X8Yw++mJqd0ZXPPh56XNIeYQgfHtq81xlBL2d9+XzsAAAAAAAAAAAB0dALwuNW4ACgAAAo="

func TestGroupMerge_AptCompressedProxyIndexes(t *testing.T) {
	for _, encoding := range []string{"xz", "gz"} {
		t.Run(encoding, func(t *testing.T) {
			var compressed []byte
			if encoding == "xz" {
				var err error
				compressed, err = base64.StdEncoding.DecodeString(aptProxyXZ)
				require.NoError(t, err)
			} else {
				var buf bytes.Buffer
				gw := gzip.NewWriter(&buf)
				_, err := gw.Write([]byte(aptProxyPackages))
				require.NoError(t, err)
				require.NoError(t, gw.Close())
				compressed = buf.Bytes()
			}
			upstream := http.NewServeMux()
			upstream.HandleFunc("/dists/noble/Release", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, "Origin: Ubuntu\nSuite: noble\nCodename: noble\nDate: Wed, 05 Aug 2026 11:00:00 UTC\nArchitectures: amd64\nComponents: main\nSHA256:\n %x %d main/binary-amd64/Packages.%s\n", sha256.Sum256(compressed), len(compressed), encoding)
			})
			upstream.HandleFunc("/dists/noble/main/binary-amd64/Packages."+encoding, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(compressed)
			})
			upstream.HandleFunc("/dists/noble/Release.gpg", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "upstream signature")
			})
			srv := httptest.NewServer(upstream)
			t.Cleanup(srv.Close)

			proxy := &domain.Repository{
				ID: "repo-aptproxy", Name: "aptproxy", Format: "apt",
				Type: domain.TypeProxy, Online: true,
				ProxyConfig: map[string]any{"remote_url": srv.URL},
			}
			groupRepo := &domain.Repository{
				ID: "repo-aptgroup", Name: "aptgroup", Format: "apt",
				Type: domain.TypeGroup, Online: true,
				FormatConfig: map[string]any{"member_names": []any{proxy.Name}},
			}
			mixedRepo := &domain.Repository{
				ID: "repo-aptmixed", Name: "aptmixed", Format: "apt",
				Type: domain.TypeGroup, Online: true,
				FormatConfig: map[string]any{"member_names": []any{"apthosted", proxy.Name}},
			}
			repos := testutil.NewRepoRepo(proxy, groupRepo, mixedRepo, testutil.SimpleRepo("apthosted", "apt"))
			d := formats.Deps{
				Repos: repos, Blobs: testutil.NewBlobStoreRepo(),
				Components: testutil.NewComponentRepo(), Assets: testutil.NewAssetRepo(),
				BlobStore: testutil.NewBlobStore(), BaseURL: "http://localhost:8080",
			}
			aptH := apt.New(d)
			groupH := group.New(d, map[string]formats.FormatHandler{"apt": aptH})
			r := gin.New()
			r.Any("/repository/:repoName/*path", func(c *gin.Context) {
				repo, _ := repos.Get(c.Request.Context(), c.Param("repoName"))
				if repo != nil && repo.Type == domain.TypeGroup {
					groupH.ServeHTTP(c)
					return
				}
				aptH.ServeHTTP(c)
			})
			const index = "/dists/noble/main/binary-amd64/Packages"
			direct := get(r, "/repository/aptproxy"+index+"."+encoding)
			require.Equal(t, http.StatusOK, direct.Code)
			assert.Equal(t, compressed, direct.Body.Bytes(), "the proxy remains byte-for-byte transparent")

			for _, name := range []string{"aptgroup", "aptmixed"} {
				base := "/repository/" + name
				plain := get(r, base+index)
				require.Equal(t, http.StatusOK, plain.Code, plain.Body.String())
				assert.Contains(t, plain.Body.String(), aptProxyPackages)
				gz := get(r, base+index+".gz")
				require.Equal(t, http.StatusOK, gz.Code)
				zr, err := gzip.NewReader(bytes.NewReader(gz.Body.Bytes()))
				require.NoError(t, err)
				unzipped, err := io.ReadAll(zr)
				require.NoError(t, err)
				require.NoError(t, zr.Close())
				assert.Equal(t, plain.Body.Bytes(), unzipped)

				rel := get(r, base+"/dists/noble/Release")
				require.Equal(t, http.StatusOK, rel.Code, rel.Body.String())
				sha := releaseChecksums(rel.Body.String(), "SHA256")
				assert.Equal(t, fmt.Sprintf("%x %d", sha256.Sum256(plain.Body.Bytes()), plain.Body.Len()), sha["main/binary-amd64/Packages"])
				assert.Equal(t, fmt.Sprintf("%x %d", sha256.Sum256(gz.Body.Bytes()), gz.Body.Len()), sha["main/binary-amd64/Packages.gz"])
				assert.NotContains(t, sha, "main/binary-amd64/Packages.xz")
				assert.Equal(t, http.StatusNotFound, get(r, base+index+".xz").Code)
				assert.Equal(t, http.StatusNotFound, get(r, base+"/dists/noble/Release.gpg").Code)
				assert.Equal(t, http.StatusNotFound, get(r, base+"/public.gpg").Code)
			}
			// The hosted member must actually contribute to the mixed group.
			payload, err := base64.StdEncoding.DecodeString(aptHostedDeb)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPut, "/repository/apthosted/pool/main/h/hosted-demo_1.0_amd64.deb?suite=noble", bytes.NewReader(payload))
			req.ContentLength = int64(len(payload))
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Contains(t, []int{http.StatusCreated, http.StatusOK}, w.Code, w.Body.String())
			mixed := get(r, "/repository/aptmixed"+index)
			require.Equal(t, http.StatusOK, mixed.Code, mixed.Body.String())
			assert.Contains(t, mixed.Body.String(), "upstream-demo")
			assert.Contains(t, mixed.Body.String(), "Package: hosted-demo\n")
			rel := get(r, "/repository/aptmixed/dists/noble/Release")
			require.Equal(t, http.StatusOK, rel.Code, rel.Body.String())
			assert.Equal(t, fmt.Sprintf("%x %d", sha256.Sum256(mixed.Body.Bytes()), mixed.Body.Len()),
				releaseChecksums(rel.Body.String(), "SHA256")["main/binary-amd64/Packages"])
			assert.Equal(t, http.StatusOK, get(r, "/repository/aptproxy/dists/noble/Release.gpg").Code)
		})
	}
}

// A routing rule must judge the candidate paths too. The group asks a proxy
// member for the plain path and, when that is absent, for the compressed
// ones — so a rule that refuses the compressed path must be honored there as
// well, or the group's own fallback would carry a path the rule forbids.
func TestGroupMerge_AptCandidatesRespectTheRoutingRule(t *testing.T) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write([]byte(aptProxyPackages))
	_ = gw.Close()
	compressed := buf.Bytes()

	var asked []string
	var mu sync.Mutex
	upstream := http.NewServeMux()
	upstream.HandleFunc("/dists/noble/Release", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "Origin: Ubuntu\nSuite: noble\nCodename: noble\nDate: Wed, 05 Aug 2026 11:00:00 UTC\nArchitectures: amd64\nComponents: main\nSHA256:\n %x %d main/binary-amd64/Packages.gz\n",
			sha256.Sum256(compressed), len(compressed))
	})
	upstream.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path)
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, ".gz") {
			_, _ = w.Write(compressed)
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)

	ruleID := "rule-gz"
	rule := &domain.RoutingRule{ID: ruleID, Name: ruleID, Mode: "BLOCK", Matchers: []string{`\.gz$`}}
	rrRepo := testutil.NewRoutingRuleRepo()
	require.NoError(t, rrRepo.Create(context.Background(), rule))

	proxy := &domain.Repository{
		ID: "repo-aptproxy", Name: "aptproxy", Format: "apt",
		Type: domain.TypeProxy, Online: true,
		ProxyConfig: map[string]any{"remote_url": srv.URL}, RoutingRuleID: &ruleID,
	}
	groupRepo := &domain.Repository{
		ID: "repo-aptgroup", Name: "aptgroup", Format: "apt",
		Type: domain.TypeGroup, Online: true,
		FormatConfig: map[string]any{"member_names": []any{proxy.Name}},
	}
	repos := testutil.NewRepoRepo(proxy, groupRepo)
	d := formats.Deps{
		Repos: repos, Blobs: testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(), Assets: testutil.NewAssetRepo(),
		BlobStore: testutil.NewBlobStore(), BaseURL: "http://localhost:8080",
		RoutingRules: rrRepo,
	}
	aptH := apt.New(d)
	groupH := group.New(d, map[string]formats.FormatHandler{"apt": aptH})
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		repo, _ := repos.Get(c.Request.Context(), c.Param("repoName"))
		if repo != nil && repo.Type == domain.TypeGroup {
			groupH.ServeHTTP(c)
			return
		}
		aptH.ServeHTTP(c)
	})

	const index = "/dists/noble/main/binary-amd64/Packages"
	plain := get(r, "/repository/aptgroup"+index)
	require.Equal(t, http.StatusNotFound, plain.Code, plain.Body.String())
	assert.NotContains(t, plain.Body.String(), aptProxyPackages,
		"a rule that refuses the compressed path must keep the group from it")

	mu.Lock()
	defer mu.Unlock()
	for _, p := range asked {
		assert.NotContains(t, p, ".gz", "the refused candidate must never be requested upstream")
	}
}

// The gzipped index the group serves must be the same document every time.
// apt fetches the Release and the index separately and compares the checksum
// in the Release against the bytes it downloaded, so a gzip stream that
// carries a timestamp or an OS byte would make every apt update fail with a
// hash mismatch — the Release would vouch for bytes the client never got.
func TestGroupMerge_AptPackagesGzIsByteStableAcrossRequests(t *testing.T) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write([]byte(aptProxyPackages))
	_ = gw.Close()
	compressed := buf.Bytes()

	upstream := http.NewServeMux()
	upstream.HandleFunc("/dists/noble/Release", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "Origin: Ubuntu\nSuite: noble\nCodename: noble\nDate: Wed, 05 Aug 2026 11:00:00 UTC\nArchitectures: amd64\nComponents: main\nSHA256:\n %x %d main/binary-amd64/Packages.gz\n",
			sha256.Sum256(compressed), len(compressed))
	})
	upstream.HandleFunc("/dists/noble/main/binary-amd64/Packages.gz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(compressed)
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)

	proxy := &domain.Repository{
		ID: "repo-aptproxy", Name: "aptproxy", Format: "apt",
		Type: domain.TypeProxy, Online: true,
		ProxyConfig: map[string]any{"remote_url": srv.URL},
	}
	groupRepo := &domain.Repository{
		ID: "repo-aptgroup", Name: "aptgroup", Format: "apt",
		Type: domain.TypeGroup, Online: true,
		FormatConfig: map[string]any{"member_names": []any{proxy.Name}},
	}
	repos := testutil.NewRepoRepo(proxy, groupRepo)
	d := formats.Deps{
		Repos: repos, Blobs: testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(), Assets: testutil.NewAssetRepo(),
		BlobStore: testutil.NewBlobStore(), BaseURL: "http://localhost:8080",
	}
	aptH := apt.New(d)
	groupH := group.New(d, map[string]formats.FormatHandler{"apt": aptH})
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		repo, _ := repos.Get(c.Request.Context(), c.Param("repoName"))
		if repo != nil && repo.Type == domain.TypeGroup {
			groupH.ServeHTTP(c)
			return
		}
		aptH.ServeHTTP(c)
	})

	const gzPath = "/repository/aptgroup/dists/noble/main/binary-amd64/Packages.gz"
	first := get(r, gzPath)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	second := get(r, gzPath)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	assert.Equal(t, first.Body.Bytes(), second.Body.Bytes(),
		"the group must serve the same gzipped index on every request")

	// The gzip header must not carry the time of the request. A stream stamped
	// with the current second is byte-identical to itself within that second
	// and different in the next one, so comparing two requests cannot catch
	// it — the header is what says it.
	require.GreaterOrEqual(t, len(first.Body.Bytes()), 10, "a gzip stream starts with a 10-byte header")
	assert.Equal(t, []byte{0, 0, 0, 0}, first.Body.Bytes()[4:8],
		"the gzip header must not carry a modification time: the index must be the same document every time")

	// And the Release must vouch for exactly those bytes.
	rel := get(r, "/repository/aptgroup/dists/noble/Release")
	require.Equal(t, http.StatusOK, rel.Code, rel.Body.String())
	sha := releaseChecksums(rel.Body.String(), "SHA256")
	assert.Equal(t, fmt.Sprintf("%x %d", sha256.Sum256(first.Body.Bytes()), first.Body.Len()),
		sha["main/binary-amd64/Packages.gz"],
		"the Release checksum must match the bytes the group actually serves")
}

// The independent manifests include overlapping main indexes and disjoint
// components, plus two suites only Ubuntu provides. A request for an index
// outside the member's manifest is an error in the test, not a benign 404.
func TestGroupMerge_AptFiveProxyManifestDiscovery(t *testing.T) {
	type source struct {
		name, component string
	}
	sources := []source{
		{"ubuntu", "main"}, {"microsoft", "main"}, {"hashicorp", "main"},
		{"docker", "stable"}, {"nginx", "nginx"},
	}
	var repos []*domain.Repository
	var names []any
	var unexpected atomic.Int64
	for _, src := range sources {
		src := src
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			pieces := strings.Split(strings.TrimPrefix(req.URL.Path, "/"), "/")
			if len(pieces) < 3 || pieces[0] != "dists" {
				unexpected.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			suite := pieces[1]
			if suite != "noble" && (src.name != "ubuntu" ||
				(suite != "noble-updates" && suite != "noble-backports" && suite != "broken" && suite != "unsupported")) {
				http.NotFound(w, req)
				return
			}
			rel := src.component + "/binary-amd64/Packages"
			body := fmt.Sprintf("Package: %s-demo\nVersion: 1\nArchitecture: amd64\nFilename: pool/%s/%s.deb\n\n", src.name, src.component, src.name)
			switch strings.Join(pieces[2:], "/") {
			case "Release", "InRelease":
				declared := rel
				if suite == "unsupported" {
					declared += ".zst"
				}
				_, _ = fmt.Fprintf(w, "Suite: %s\nDate: Wed, 05 Aug 2026 11:00:00 UTC\nArchitectures: amd64 arm64\nComponents: %s\nSHA256:\n %x %d %s\n",
					suite, src.component, sha256.Sum256([]byte(body)), len(body), declared)
				if src.name == "ubuntu" {
					// The archive and ports mirrors share Release metadata,
					// but this mirror has no arm64 index in any encoding.
					_, _ = fmt.Fprintf(w, " %x %d main/binary-arm64/Packages.xz\n %x %d main/binary-arm64/Packages\n",
						sha256.Sum256([]byte(body)), len(body), sha256.Sum256([]byte(body)), len(body))
				}
			case "main/binary-arm64/Packages.xz", "main/binary-arm64/Packages":
				if src.name != "ubuntu" {
					unexpected.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				http.NotFound(w, req)
			case rel:
				if suite == "broken" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = io.WriteString(w, body)
			default:
				unexpected.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		t.Cleanup(srv.Close)
		repos = append(repos, &domain.Repository{
			ID: "repo-" + src.name, Name: src.name, Type: domain.TypeProxy,
			Format: "apt", Online: true, ProxyConfig: map[string]any{"remote_url": srv.URL},
		})
		names = append(names, src.name)
	}
	repos = append(repos, &domain.Repository{
		ID: "repo-five", Name: "five", Type: domain.TypeGroup, Format: "apt", Online: true,
		FormatConfig: map[string]any{"member_names": names},
	})
	repoRepo := testutil.NewRepoRepo(repos...)
	d := formats.Deps{
		Repos: repoRepo, Blobs: testutil.NewBlobStoreRepo(),
		Components: testutil.NewComponentRepo(), Assets: testutil.NewAssetRepo(),
		BlobStore: testutil.NewBlobStore(), BaseURL: "http://localhost:8080",
	}
	aptH := apt.New(d)
	groupH := group.New(d, map[string]formats.FormatHandler{"apt": aptH})
	r := gin.New()
	r.Any("/repository/:repoName/*path", func(c *gin.Context) {
		groupH.ServeHTTP(c)
	})

	for _, suite := range []string{"noble", "noble-updates", "noble-backports"} {
		base := "/repository/five/dists/" + suite + "/"
		rel := get(r, base+"InRelease")
		require.Equal(t, http.StatusOK, rel.Code, rel.Body.String())
		assert.Equal(t, "amd64 all", releaseField(t, rel.Body.String(), "Architectures"))
		assert.Equal(t, http.StatusNotFound, get(r, base+"main/binary-arm64/Packages").Code)
		hashes := releaseChecksums(rel.Body.String(), "SHA256")
		components := []string{"main"}
		if suite == "noble" {
			components = append(components, "stable", "nginx")
		}
		require.Len(t, hashes, 2*len(components))
		for _, component := range components {
			p := component + "/binary-amd64/Packages"
			plain := get(r, base+p)
			require.Equal(t, http.StatusOK, plain.Code, plain.Body.String())
			assert.Equal(t, fmt.Sprintf("%x %d", sha256.Sum256(plain.Body.Bytes()), plain.Body.Len()), hashes[p])
			gz := get(r, base+p+".gz")
			require.Equal(t, http.StatusOK, gz.Code, gz.Body.String())
			assert.Equal(t, fmt.Sprintf("%x %d", sha256.Sum256(gz.Body.Bytes()), gz.Body.Len()), hashes[p+".gz"])
			for _, src := range sources {
				if src.component == component && (suite == "noble" || src.name == "ubuntu") {
					assert.Contains(t, plain.Body.String(), "Package: "+src.name+"-demo\n")
				} else {
					assert.NotContains(t, plain.Body.String(), "Package: "+src.name+"-demo\n")
				}
			}
		}
	}
	// Failure of a declared index must not become a successful partial
	// Release or a successful empty Packages answer.
	broken := "/repository/five/dists/broken/"
	require.Equal(t, http.StatusBadGateway, get(r, broken+"InRelease").Code)
	require.Equal(t, http.StatusBadGateway, get(r, broken+"main/binary-amd64/Packages").Code)
	unsupported := "/repository/five/dists/unsupported/"
	require.Equal(t, http.StatusBadGateway, get(r, unsupported+"InRelease").Code)
	require.Equal(t, http.StatusBadGateway, get(r, unsupported+"main/binary-amd64/Packages").Code)
	assert.Zero(t, unexpected.Load(), "no upstream index outside a manifest was requested")
}
