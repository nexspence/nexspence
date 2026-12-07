package group_test

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An APT group's members are upstream archives, and one archive being down is
// an everyday event — not a reason to make the group unusable. The group
// serves what its remaining members hold (#848).
func TestGroupMerge_AptBrokenMemberDoesNotDecideWhatTheGroupServes(t *testing.T) {
	upstream := refusingUpstream(t, http.StatusBadGateway)
	r := buildAptGroupEngine(t, "agfo",
		aptHostedMember("afh1"), aptProxyMember("afp1", upstream.URL))
	putDeb(t, r, "afh1", "curl_8.0.0_amd64.deb")

	w := get(r, "/repository/agfo/dists/stable/main/binary-amd64/Packages")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "Package: curl",
		"the healthy member's package must reach the client")
	assert.Equal(t, "afh1", w.Header().Get("X-Nexspence-Source"),
		"the group must name the member it served the index from")
}

// The group's Release describes the group, so a member that is down must not
// take it down either — and the Release must vouch for the Packages the group
// actually serves.
func TestGroupMerge_AptBrokenMemberLeavesTheGroupsReleaseAnswering(t *testing.T) {
	upstream := refusingUpstream(t, http.StatusBadGateway)
	r := buildAptGroupEngine(t, "agfo2",
		aptHostedMember("afh2"), aptProxyMember("afp2", upstream.URL))
	putDeb(t, r, "afh2", "curl_8.0.0_amd64.deb")

	w := get(r, "/repository/agfo2/dists/stable/Release")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	release := w.Body.String()
	assert.Contains(t, strings.Fields(releaseField(t, release, "Architectures")), "amd64",
		"the Release must describe the architecture the group serves")

	served := get(r, "/repository/agfo2/dists/stable/main/binary-amd64/Packages")
	require.Equal(t, http.StatusOK, served.Code, served.Body.String())
	sums := releaseChecksums(release, "SHA256")
	require.Contains(t, sums, "main/binary-amd64/Packages")
	assert.Equal(t, fmt.Sprintf("%x %d", sha256.Sum256(served.Body.Bytes()), served.Body.Len()),
		sums["main/binary-amd64/Packages"],
		"the Release must vouch for the Packages the group actually serves")
}

// A group in which no member could serve the index must say what broke. A 404
// would claim the index does not exist, while the truth is that nobody could
// be asked — and a 200 with an empty index would claim the group has nothing
// to offer.
func TestGroupMerge_AptGroupWithNoServingMemberSaysWhatBroke(t *testing.T) {
	upstream := refusingUpstream(t, http.StatusBadGateway)
	r := buildAptGroupEngine(t, "agns",
		aptProxyMember("afn1", upstream.URL), aptProxyMember("afn2", upstream.URL))

	w := get(r, "/repository/agns/dists/stable/main/binary-amd64/Packages")
	require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "afn1",
		"the answer must name the member that could not answer")
	assert.Contains(t, w.Body.String(), "502",
		"the answer must name the status that broke it")
	assert.NotContains(t, w.Body.String(), "index not found in any member",
		"a broken member is not an absent index")
}

// A member that answers 404 has nothing to contribute — an ordinary miss, not
// a broken member. Rule 2 must not turn every empty index into a 502.
func TestGroupMerge_AptGroupWithOnlyAbsentMembersIsAPlainMiss(t *testing.T) {
	upstream := refusingUpstream(t, http.StatusNotFound)
	r := buildAptGroupEngine(t, "agmiss", aptProxyMember("afm1", upstream.URL))

	w := get(r, "/repository/agmiss/dists/stable/main/binary-amd64/Packages")
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "index not found in any member")
	assert.NotContains(t, w.Body.String(), "upstream",
		"nothing broke, so nothing may be blamed")
}

// A merge that cannot be completed is a 502 with the group's own error, never
// a degradation to one member's raw document: that document's checksums and
// signature describe the member, not the group.
func TestGroupMerge_AptMergeFailureIsStillABadGateway(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Release") {
			_, _ = fmt.Fprint(w, "Suite: stable\nDate: Wed, 05 Aug 2026 11:00:00 UTC\n"+
				"Architectures: amd64\nComponents: main\nSHA256:\n")
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)
	r := buildAptGroupEngine(t, "agmf", aptProxyMember("afmf1", upstream.URL))

	w := get(r, "/repository/agmf/dists/stable/Release")
	require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "could not be merged",
		"the group must answer with its own error")
	assert.NotContains(t, w.Body.String(), "Architectures: amd64",
		"the group must not relay a member's Release as its own")
}

// aptCorruptIndexUpstream serves a Release that advertises a gzipped index and
// then serves bytes that are not a gzip stream — a member whose index body the
// group cannot use.
func aptCorruptIndexUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	corrupt := []byte("this is not a gzip stream")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Release"), strings.HasSuffix(r.URL.Path, "/InRelease"):
			_, _ = fmt.Fprintf(w, "Suite: stable\nDate: Wed, 05 Aug 2026 11:00:00 UTC\n"+
				"Architectures: amd64\nComponents: main\nSHA256:\n %x %d main/binary-amd64/Packages.gz\n",
				sha256.Sum256(corrupt), len(corrupt))
		case strings.HasSuffix(r.URL.Path, "/Packages.gz"):
			_, _ = w.Write(corrupt)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A member whose index body cannot be used is a member that could not serve:
// what that means is the merger's decision. APT is fail-open, so the member is
// skipped and the group serves what its remaining members hold.
func TestGroupMerge_AptUndecodableMemberIndexIsSkipped(t *testing.T) {
	upstream := aptCorruptIndexUpstream(t)
	r := buildAptGroupEngine(t, "agbad",
		aptHostedMember("afbh1"), aptProxyMember("afbp1", upstream.URL))
	putDeb(t, r, "afbh1", "curl_8.0.0_amd64.deb")

	w := get(r, "/repository/agbad/dists/stable/main/binary-amd64/Packages")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "Package: curl")
	assert.Equal(t, "afbh1", w.Header().Get("X-Nexspence-Source"))
}

// The same member in a group that has nobody else to serve the index: the
// group cannot claim the index does not exist — it could not be read.
func TestGroupMerge_AptUndecodableMemberIndexIsReportedAsBroken(t *testing.T) {
	upstream := aptCorruptIndexUpstream(t)
	r := buildAptGroupEngine(t, "agbad2", aptProxyMember("afbp2", upstream.URL))

	w := get(r, "/repository/agbad2/dists/stable/main/binary-amd64/Packages")
	require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "afbp2",
		"the answer must name the member that could not answer")
	assert.NotContains(t, w.Body.String(), "index not found in any member",
		"a member that could not be read is not an absent index")
}

// aptPartialIndexUpstream serves a Release that advertises two architectures
// and fails one of the indexes it advertised: the member is up, but not for
// everything it promised.
func aptPartialIndexUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	amd64 := "Package: upstream-demo\nVersion: 1.0\nArchitecture: amd64\n" +
		"Filename: pool/main/u/upstream-demo/upstream-demo_1.0_amd64.deb\nDescription: example package\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/InRelease"), strings.HasSuffix(r.URL.Path, "/Release"):
			_, _ = fmt.Fprintf(w, "Origin: upstream\nSuite: stable\nCodename: stable\n"+
				"Date: Wed, 05 Aug 2026 11:00:00 UTC\nArchitectures: amd64 arm64\nComponents: main\n"+
				"SHA256:\n %x %d main/binary-amd64/Packages\n %x %d main/binary-arm64/Packages\n",
				sha256.Sum256([]byte(amd64)), len(amd64), sha256.Sum256([]byte(amd64)), len(amd64))
		case strings.HasSuffix(r.URL.Path, "/main/binary-amd64/Packages"):
			_, _ = w.Write([]byte(amd64))
		case strings.HasSuffix(r.URL.Path, "/main/binary-arm64/Packages"):
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A member that is up for its Release but fails one of the indexes it
// advertised must not take the group's Release down either. The group vouches
// for the indexes it could produce and drops the architecture it could not —
// otherwise one archive being down still makes the whole suite unusable, which
// is the outcome fail-open exists to prevent (#848).
func TestGroupMerge_AptBrokenMemberIndexLeavesTheGroupsReleaseUsable(t *testing.T) {
	upstream := aptPartialIndexUpstream(t)
	r := buildAptGroupEngine(t, "agpi", aptProxyMember("afpp1", upstream.URL))

	rel := get(r, "/repository/agpi/dists/stable/Release")
	require.Equal(t, http.StatusOK, rel.Code, rel.Body.String())
	archs := strings.Fields(releaseField(t, rel.Body.String(), "Architectures"))
	assert.Contains(t, archs, "amd64",
		"the Release must still describe the architecture the group serves")
	assert.NotContains(t, archs, "arm64",
		"the Release must not vouch for an index the group could not produce")

	served := get(r, "/repository/agpi/dists/stable/main/binary-amd64/Packages")
	require.Equal(t, http.StatusOK, served.Code, served.Body.String())
	sums := releaseChecksums(rel.Body.String(), "SHA256")
	require.Contains(t, sums, "main/binary-amd64/Packages")
	assert.Equal(t, fmt.Sprintf("%x %d", sha256.Sum256(served.Body.Bytes()), served.Body.Len()),
		sums["main/binary-amd64/Packages"],
		"the Release must vouch for the Packages the group actually serves")
}
