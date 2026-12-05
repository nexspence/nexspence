package group_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
			putDeb(t, r, "apthosted", "curl_8.0.0_amd64.deb")
			// The existing fixture uploads to the default suite, so only the
			// proxy contributes to noble until a package is assigned to noble.
			assert.Contains(t, get(r, "/repository/aptmixed"+index).Body.String(), "upstream-demo")
			assert.Equal(t, http.StatusOK, get(r, "/repository/aptproxy/dists/noble/Release.gpg").Code)
		})
	}
}
