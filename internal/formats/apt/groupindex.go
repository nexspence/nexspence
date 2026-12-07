package apt

// Group index merging (#99 phase 2): the Packages index answers 200-empty
// for members without matching debs, shadowing later members under
// first-non-404 fan-out, and a single member's index hides the others'
// packages. Stanzas are unioned, deduped by Filename.
//
// Release/InRelease (#221) are rebuilt rather than relayed: a member's own
// document describes that member's indexes, while the group serves the union,
// so its Architectures line and checksums would describe something the client
// never downloads — a hash-sum mismatch, or an architecture apt never looks
// for. Detached signatures and public keys belong to the group itself, never
// to an individual member whose Release describes different bytes.

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/xi2/xz"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats"
)

// GroupIndexSourcePath implements formats.GroupIndexMerger. The .gz flavor
// fans out on the PLAIN document — members serve plain text, the merger
// gzips the merged result.
func (h *Handler) GroupIndexSourcePath(p string) (string, bool) {
	if !strings.HasPrefix(p, "/dists/") || !validDist(p) {
		// Not merged: a malformed suite would be echoed into the group's own
		// Release. The plain fan-out reaches members that refuse it.
		return "", false
	}
	switch path.Base(p) {
	case "Packages", "Packages.gz":
		return strings.TrimSuffix(p, ".gz"), true
	case "Release.gpg":
		return strings.TrimSuffix(p, ".gpg"), true
	}
	// The members' own Release documents are the source: they are what names
	// the architectures and components the group has to cover.
	switch path.Base(p) {
	case "Release", "InRelease":
		return p, true
	}
	return "", false
}

// GroupIndexMemberPaths resolves a canonical plain Packages index from a
// proxy that publishes only a compressed representation (e.g. Ubuntu).
// The actual variant is requested through the usual proxy cache, not stored
// under a different path, so direct proxy clients still receive original bytes.
func (h *Handler) GroupIndexMemberPaths(source string) []string {
	switch path.Base(source) {
	case "Packages":
		return []string{source, source + ".xz", source + ".gz"}
	case "Release":
		return []string{source, path.Join(path.Dir(source), "InRelease")}
	case "InRelease":
		return []string{source, path.Join(path.Dir(source), "Release")}
	default:
		return []string{source}
	}
}

// GroupIndexDiscoveryPath selects metadata for a direct Packages request.
// Release and InRelease can both describe the same suite; a 404 on one
// permits falling back to the other.
func (h *Handler) GroupIndexDiscoveryPath(source string) (string, bool) {
	pieces := strings.Split(strings.TrimPrefix(source, "/"), "/")
	if len(pieces) != 5 || pieces[0] != "dists" || pieces[4] != "Packages" ||
		!strings.HasPrefix(pieces[3], "binary-") || !validDist(source) {
		return "", false
	}
	return "/dists/" + pieces[1] + "/InRelease", true
}

// GroupIndexMemberPlan uses actual checksum paths, not the Cartesian product
// of every member's Architectures and Components. Prefer an advertised
// compressed representation: upstreams often advertise plain checksums but
// only serve compressed files. A member with old/checksum-less metadata keeps
// the existing probing fallback. A missing suite contributes no proxy index.
func (h *Handler) GroupIndexMemberPlan(metadata []formats.GroupIndexPart) formats.GroupIndexMemberPlan {
	type manifest struct {
		indexes map[string]map[string]bool
	}
	members := make(map[string]manifest, len(metadata))
	for _, part := range metadata {
		m := manifest{indexes: make(map[string]map[string]bool)}
		inChecksums := false
		for _, line := range strings.Split(string(part.Body), "\n") {
			if line == "" {
				continue
			}
			if line[0] != ' ' && line[0] != '\t' {
				switch strings.TrimSpace(line) {
				case "MD5Sum:", "SHA1:", "SHA256:", "SHA512:":
					inChecksums = true
				default:
					inChecksums = false
				}
				continue
			}
			if !inChecksums {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) != 3 {
				continue
			}
			rel := fields[2]
			pieces := strings.Split(rel, "/")
			if len(pieces) != 3 || !releaseName.MatchString(pieces[0]) ||
				!strings.HasPrefix(pieces[1], "binary-") || !releaseName.MatchString(pieces[1]) {
				continue
			}
			switch pieces[2] {
			case "Packages", "Packages.xz", "Packages.gz", "Packages.bz2", "Packages.zst", "Packages.lz4":
			default:
				continue
			}
			key := strings.Join(pieces[:2], "/") + "/Packages"
			if m.indexes[key] == nil {
				m.indexes[key] = make(map[string]bool)
			}
			m.indexes[key][rel] = true
		}
		members[part.Member] = m
	}
	return func(member, source string) ([]string, bool, error) {
		m, exists := members[member]
		if !exists {
			return nil, true, nil
		}
		if len(m.indexes) == 0 {
			return nil, false, nil
		}
		pieces := strings.Split(strings.TrimPrefix(source, "/"), "/")
		if len(pieces) != 5 || pieces[4] != "Packages" {
			return nil, false, nil
		}
		key := strings.Join(pieces[2:], "/")
		variants, exists := m.indexes[key]
		if !exists {
			return nil, true, nil
		}
		var paths []string
		for _, suffix := range []string{".xz", ".gz", ""} {
			if variants[key+suffix] {
				paths = append(paths, source+suffix)
			}
		}
		if len(paths) == 0 {
			// Unsupported encoding must not turn into a silent omission.
			return nil, true, fmt.Errorf("no supported encoding for %s", source)
		}
		return paths, true, nil
	}
}

// GroupIndexMemberFailureIsFatal implements formats.GroupIndexStrictMerger.
//
// Always false: an APT group's members are upstream archives, and one archive
// being down is an everyday event — a member whose upstream failed must not
// decide what the group serves (#848). The group serves what its remaining
// members hold.
//
// Implementing the interface at all is what routes APT's merge failures
// through the group layer's strict branch (an honest 502) instead of its
// default degrade-to-the-first-member's-document behavior: the two failure
// modes are independent, and this format only needs to opt into the second one.
func (h *Handler) GroupIndexMemberFailureIsFatal(_ string, _ int) bool {
	return false
}

// Bound the expanded index and the XZ dictionary independently. Ubuntu's
// universe index is substantially larger than a typical package's metadata.
const (
	maxGroupPackagesBytes = 256 << 20
	maxGroupXzDictionary  = 64 << 20
)

// DecodeGroupIndexMember decodes a member's index into the plain document the
// merger works on. A compressed member (an Ubuntu archive publishes Packages.xz
// and Packages.gz but no plain Packages) is expanded here; a plain member is
// taken as it is.
func (h *Handler) DecodeGroupIndexMember(p string, body []byte) ([]byte, error) {
	switch path.Base(p) {
	case "Packages":
		if len(body) > maxGroupPackagesBytes || bytes.IndexByte(body, 0) >= 0 {
			return nil, fmt.Errorf("invalid or oversized plain Packages index")
		}
		return body, nil
	case "Packages.xz", "Packages.gz":
		var reader io.Reader
		if strings.HasSuffix(p, ".xz") {
			xr, err := xz.NewReader(bytes.NewReader(body), maxGroupXzDictionary)
			if err != nil {
				return nil, fmt.Errorf("packages.xz: %w", err)
			}
			reader = xr
		} else {
			gr, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				return nil, fmt.Errorf("packages.gz: %w", err)
			}
			defer func() { _ = gr.Close() }()
			reader = gr
		}
		plain, err := io.ReadAll(io.LimitReader(reader, maxGroupPackagesBytes+1))
		if err != nil {
			return nil, fmt.Errorf("compressed Packages index: %w", err)
		}
		if len(plain) > maxGroupPackagesBytes || bytes.IndexByte(plain, 0) >= 0 {
			return nil, fmt.Errorf("invalid or oversized expanded Packages index")
		}
		return plain, nil
	default:
		return body, nil
	}
}

// ServeGroupIndexLocal keeps group-owned keys and signatures separate from
// members. Groups publish plain and gzip indexes only; other encodings must
// be a real miss, never a 200 response containing incorrectly encoded bytes.
func (h *Handler) ServeGroupIndexLocal(c *gin.Context, repo *domain.Repository, p string) bool {
	if p == "/public.gpg" {
		h.servePublicKey(c, repo)
		return true
	}
	if !strings.HasPrefix(p, "/dists/") || !validDist(p) {
		return false
	}
	name := path.Base(p)
	if strings.HasPrefix(name, "Packages.") && name != "Packages.gz" {
		c.Status(http.StatusNotFound)
		return true
	}
	if name == "Release.gpg" && !signingConfigured(repo) {
		c.Status(http.StatusNotFound)
		return true
	}
	return false
}

// GroupIndexMergeFailureIsFatal implements formats.GroupIndexMergeFailurePolicy.
//
// Never fall back to a member's raw document after an APT merge fails: its
// encoding, checksums or signature may not describe the group.
func (h *Handler) GroupIndexMergeFailureIsFatal(_ string) bool { return true }

// MergeGroupIndex implements formats.GroupIndexMerger.
func (h *Handler) MergeGroupIndex(groupName, p string, parts []formats.GroupIndexPart) ([]byte, string, error) {
	return h.MergeGroupIndexWithFetch(groupName, p, parts, nil)
}

// MergeGroupIndexWithFetch implements formats.GroupIndexDependentMerger.
func (h *Handler) MergeGroupIndexWithFetch(groupName, p string, parts []formats.GroupIndexPart,
	fetch formats.GroupIndexFetcher,
) ([]byte, string, error) {
	switch path.Base(p) {
	case "Release", "InRelease", "Release.gpg":
		return h.mergeRelease(groupName, p, path.Base(p), parts, fetch)
	case "Packages", "Packages.gz":
		return mergePackages(p, parts), packagesContentType(p), nil
	default:
		return nil, "", fmt.Errorf("unsupported APT group index encoding")
	}
}

func packagesContentType(p string) string {
	if strings.HasSuffix(p, ".gz") {
		return "application/x-gzip"
	}
	return "text/plain; charset=utf-8"
}

// mergePackages unions the members' stanzas, deduped by Filename (first member
// wins), and gzips the result for the .gz flavor.
func mergePackages(p string, parts []formats.GroupIndexPart) []byte {
	var stanzas []string
	seen := map[string]bool{}
	for _, part := range parts {
		for _, stanza := range strings.Split(strings.TrimSpace(string(part.Body)), "\n\n") {
			stanza = strings.TrimSpace(stanza)
			if stanza == "" {
				continue
			}
			key := stanzaFilename(stanza)
			if key != "" && seen[key] {
				continue // first member wins per Filename
			}
			if key != "" {
				seen[key] = true
			}
			stanzas = append(stanzas, stanza)
		}
	}

	var sb strings.Builder
	for _, s := range stanzas {
		sb.WriteString(s)
		sb.WriteString("\n\n")
	}
	plain := []byte(sb.String())

	if strings.HasSuffix(p, ".gz") {
		return gzipBytes(plain)
	}
	return plain
}

// mergeRelease builds the group's own Release: every architecture and component
// its members declare, with checksums taken over the merged Packages indexes the
// group itself serves at those paths.
func (h *Handler) mergeRelease(groupName, p, kind string, parts []formats.GroupIndexPart,
	fetch formats.GroupIndexFetcher,
) ([]byte, string, error) {
	const contentType = "text/plain; charset=utf-8"

	dist := releaseDist(p)
	// One slot of the cap is "all", which indexArchs adds to every Release.
	archs := unionReleaseField(parts, "Architectures", maxReleaseArchs-1, func(v string) bool { return v != "all" })
	components := unionReleaseField(parts, "Components", maxReleaseComponents, func(string) bool { return true })
	if len(components) == 0 {
		components = []string{"main"}
	}

	// binary-all is vouched for when a member publishes it — every Nexspence
	// hosted member declares "all", so an all-only group keeps working. Members
	// that never declare it (an Ubuntu archive proxy) are not asked for it: a
	// proxy has no negative cache, so each Release would cost them a live
	// upstream round trip per component for an index that does not exist.
	indexed := archs
	if releaseDeclaresAll(parts) {
		indexed = indexArchs(archs)
	}

	var files []releaseIndexFile
	if fetch != nil {
		for _, component := range components {
			for _, arch := range indexed {
				for _, suffix := range []string{"", ".gz"} {
					rel := component + "/binary-" + arch + "/Packages" + suffix
					body, err := fetch("/dists/" + dist + "/" + rel)
					if err != nil {
						if errors.Is(err, formats.ErrGroupIndexIncomplete) {
							if h.GroupIndexMemberFailureIsFatal(rel, http.StatusBadGateway) {
								return nil, "", err
							}
							// A member that could not answer leaves this
							// index out. The group does not vouch for an
							// index it could not produce, so the
							// architecture it belongs to drops out of the
							// Release below — one archive being down must
							// not make the whole suite unusable (#848).
							continue
						}
						// A path no member serves is a path the group does not
						// serve either, so it belongs in no checksum section.
						continue
					}
					files = append(files, releaseIndexFile{relPath: rel, body: body})
				}
			}
		}
		if len(files) == 0 {
			return nil, "", fmt.Errorf("no package indexes available for group Release")
		}

		// Shared upstream Release files can advertise architectures or
		// components unavailable on this mirror. Publish only concrete
		// architectures and components for which this group served an index.
		servedArchs, servedComponents := map[string]bool{}, map[string]bool{}
		for _, file := range files {
			pieces := strings.Split(file.relPath, "/")
			servedComponents[pieces[0]] = true
			servedArchs[strings.TrimPrefix(pieces[1], "binary-")] = true
		}
		var availableArchs, availableComponents []string
		for _, arch := range archs {
			if servedArchs[arch] {
				availableArchs = append(availableArchs, arch)
			}
		}
		for _, component := range components {
			if servedComponents[component] {
				availableComponents = append(availableComponents, component)
			}
		}
		archs, components = availableArchs, availableComponents
	}

	body := renderRelease(dist, archs, components, h.groupReleaseDate(groupName, parts), files)
	if kind == "Release" {
		return body, contentType, nil
	}

	// Signed with the GROUP's own key, never a member's: a member's key vouches
	// for that member's index, not for a union it never served. An unsigned
	// group keeps serving the plain document, which is what [trusted=yes]
	// sources expect.
	var repo *domain.Repository
	if h.deps.Repos != nil {
		repo, _ = h.deps.Repos.Get(context.Background(), groupName)
	}
	if !signingConfigured(repo) {
		if kind == "Release.gpg" {
			return nil, "", fmt.Errorf("group repository is not signed")
		}
		return body, contentType, nil
	}
	if kind == "Release.gpg" {
		sig, err := detachSign(repo, body)
		return sig, "application/pgp-signature", err
	}
	signed, err := clearSign(repo, body)
	if err != nil {
		return nil, "", err
	}
	return signed, contentType, nil
}

// releaseName is what an architecture or component may be called. A member's
// Release is untrusted input — for a proxy member it is whatever the upstream
// chose to serve — and these values are spliced into the paths the group then
// asks itself for, so anything that is not a plain name is dropped instead of
// becoming a path.
var releaseName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

// The index matrix a group will vouch for is bounded: one member declaring
// thousands of architectures would otherwise turn a single Release request into
// that many fan-outs across every member. Real distributions are far below
// these limits (Debian ships ~10 architectures and 3 components).
const (
	maxReleaseArchs      = 64
	maxReleaseComponents = 32
)

// unionReleaseField collects the values of a space-separated Release header
// across members, keeping the well-formed ones that keep reports, sorted so the
// document is stable and capped at limit.
func unionReleaseField(parts []formats.GroupIndexPart, field string, limit int, keep func(string) bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, part := range parts {
		for _, v := range strings.Fields(releaseHeader(string(part.Body), field)) {
			if !releaseName.MatchString(v) || !keep(v) || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// releaseDeclaresAll reports whether any member's Release lists "all" among
// its Architectures, i.e. whether some member publishes a binary-all index.
func releaseDeclaresAll(parts []formats.GroupIndexPart) bool {
	for _, part := range parts {
		for _, v := range strings.Fields(releaseHeader(string(part.Body), "Architectures")) {
			if v == "all" {
				return true
			}
		}
	}
	return false
}

// releaseDateOf is the newest Date the members declare. The document has to be
// byte-identical across requests — apt fetches Release and its signature
// separately and verifies one against the other — so it tracks the members'
// content rather than the wall clock, exactly as a single repository's does.
// groupReleaseDate is the group's Release Date: its members' newest, and never
// earlier than the group's last configuration change — dropping the member
// with the newest Date must not make the group's Release older than the one
// a client cached (#728).
func (h *Handler) groupReleaseDate(groupName string, parts []formats.GroupIndexPart) string {
	date := releaseDateOf(parts)
	if h.deps.Repos == nil {
		return date
	}
	group, err := h.deps.Repos.Get(context.Background(), groupName)
	if err != nil || group == nil {
		return date
	}
	if d, err := time.Parse(releaseDateLayout, date); err == nil && group.UpdatedAt.After(d) {
		return group.UpdatedAt.UTC().Format(releaseDateLayout)
	}
	return date
}

func releaseDateOf(parts []formats.GroupIndexPart) string {
	var newest time.Time
	for _, part := range parts {
		d, err := time.Parse(releaseDateLayout, releaseHeader(string(part.Body), "Date"))
		if err == nil && d.After(newest) {
			newest = d
		}
	}
	if newest.IsZero() {
		return time.Now().UTC().Format(releaseDateLayout)
	}
	return newest.UTC().Format(releaseDateLayout)
}

// releaseHeader reads a single-line "Field: value" header out of a Release
// document, skipping the indented checksum lines.
func releaseHeader(doc, field string) string {
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, " ") {
			continue
		}
		if v, found := strings.CutPrefix(line, field+":"); found {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// stanzaFilename extracts the Filename: field used as the dedup key.
func stanzaFilename(stanza string) string {
	for _, line := range strings.Split(stanza, "\n") {
		if strings.HasPrefix(line, "Filename:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Filename:"))
		}
	}
	return ""
}
