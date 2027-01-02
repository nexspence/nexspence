package pub

import (
	"encoding/json"
	"fmt"

	"github.com/nexspence-oss/nexspence/internal/formats"
)

// GroupIndexSourcePath implements formats.GroupIndexMerger: a package's
// version listing is the union of the members' listings.
func (h *Handler) GroupIndexSourcePath(p string) (string, bool) {
	if listingRe.MatchString(p) {
		return p, true
	}
	return "", false
}

// MergeGroupIndex implements formats.GroupIndexMerger. The first member to
// list a version wins, as it does for the download. Members already name the
// group in their archive URLs.
func (h *Handler) MergeGroupIndex(_, _ string, members []formats.GroupIndexPart) ([]byte, string, error) {
	// Package fields such as advisoriesUpdated or isDiscontinued come from the
	// first member that has them.
	doc := map[string]any{}
	merged := listing{}
	seen := map[string]bool{}
	for _, part := range members {
		var l listing
		if err := json.Unmarshal(part.Body, &l); err != nil {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(part.Body, &fields) == nil {
			for k, v := range fields {
				if _, ok := doc[k]; !ok {
					doc[k] = v
				}
			}
		}
		for _, v := range l.Versions {
			version, ok := v["version"].(string)
			if !ok || seen[version] {
				continue
			}
			seen[version] = true
			merged.Versions = append(merged.Versions, v)
		}
	}
	if len(merged.Versions) == 0 {
		return nil, "", fmt.Errorf("pub: no member listed a version")
	}
	sortVersions(merged.Versions)
	doc["versions"], doc["latest"] = merged.Versions, latest(merged.Versions)
	body, err := json.Marshal(doc)
	return body, contentType, err
}

// GroupIndexClaimsName implements formats.GroupIndexNameClaimer: a package a
// hosted member publishes is not looked up upstream, so a public package of
// the same name cannot slip newer versions into it.
func (h *Handler) GroupIndexClaimsName(_ string, body []byte) bool {
	var l listing
	return json.Unmarshal(body, &l) == nil && len(l.Versions) > 0
}
