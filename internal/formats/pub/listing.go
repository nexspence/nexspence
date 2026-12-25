package pub

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/formats/base"
)

// listing is the version listing document. Versions stay generic maps so that
// fields an upstream adds pass through a proxy or group untouched.
type listing struct {
	Name     string           `json:"name"`
	Latest   map[string]any   `json:"latest,omitempty"`
	Versions []map[string]any `json:"versions"`
}

// hostedVersions lists a package's published versions, oldest first.
func (h *Handler) hostedVersions(ctx context.Context, repoName, repoURL, name string) ([]map[string]any, error) {
	comps, err := base.ExactComponents(ctx, h.deps.Components, domain.SearchParams{Repository: repoName, Name: name})
	if err != nil {
		return nil, err
	}
	assets, err := h.deps.Assets.ListByRepoAndPath(ctx, repoName, archivePrefix+name+"/versions/")
	if err != nil {
		return nil, err
	}
	byPath := make(map[string]domain.Asset, len(assets))
	for _, a := range assets {
		byPath[a.Path] = a
	}
	var out []map[string]any
	for _, comp := range comps {
		asset, ok := byPath[archivePath(name, comp.Version)]
		if !ok {
			continue
		}
		raw, _ := comp.Extra[extraPubspec].(string)
		var spec map[string]any
		if json.Unmarshal([]byte(raw), &spec) != nil {
			spec = map[string]any{"name": name, "version": comp.Version}
		}
		out = append(out, map[string]any{
			"version":        comp.Version,
			"archive_url":    h.archiveURL(repoURL, name, comp.Version),
			"archive_sha256": asset.SHA256,
			"pubspec":        spec,
		})
	}
	sortVersions(out)
	return out, nil
}

func (h *Handler) serveListing(c *gin.Context, repoName, name string) {
	versions, err := h.hostedVersions(c.Request.Context(), repoName, h.repoURL(c, repoName), name)
	if err != nil {
		apiError(c, http.StatusInternalServerError, err.Error())
		return
	}
	if len(versions) == 0 {
		apiError(c, http.StatusNotFound, "package not found: "+name)
		return
	}
	pubJSON(c, http.StatusOK, listing{Name: name, Latest: latest(versions), Versions: versions})
}

func (h *Handler) serveVersion(c *gin.Context, repoName, name, version string) {
	versions, err := h.hostedVersions(c.Request.Context(), repoName, h.repoURL(c, repoName), name)
	if err != nil {
		apiError(c, http.StatusInternalServerError, err.Error())
		return
	}
	i := slices.IndexFunc(versions, func(v map[string]any) bool { return v["version"] == version })
	if i < 0 {
		apiError(c, http.StatusNotFound, "version not found: "+name+" "+version)
		return
	}
	pubJSON(c, http.StatusOK, versions[i])
}

// rewriteListing points every archive_url of an upstream listing at this
// repository. A body that is not a listing is returned unchanged.
func (h *Handler) rewriteListing(body []byte, repoURL, name string) []byte {
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return body
	}
	if latest, ok := doc["latest"].(map[string]any); ok {
		h.rewriteEntry(latest, repoURL, name)
	}
	versions, _ := doc["versions"].([]any)
	for _, v := range versions {
		if entry, ok := v.(map[string]any); ok {
			h.rewriteEntry(entry, repoURL, name)
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}

func (h *Handler) rewriteVersion(body []byte, repoURL, name string) []byte {
	var entry map[string]any
	if json.Unmarshal(body, &entry) != nil {
		return body
	}
	h.rewriteEntry(entry, repoURL, name)
	out, err := json.Marshal(entry)
	if err != nil {
		return body
	}
	return out
}

func (h *Handler) rewriteEntry(entry map[string]any, repoURL, name string) {
	version, ok := entry["version"].(string)
	if ok && versionOK.MatchString(version) && nameRe.MatchString(name) && entry["archive_url"] != nil {
		entry["archive_url"] = h.archiveURL(repoURL, name, version)
	}
}

// latest picks the highest stable, unretracted version, else the highest.
// versions must be sorted and non-empty.
func latest(versions []map[string]any) map[string]any {
	for i := len(versions) - 1; i >= 0; i-- {
		v, _ := versions[i]["version"].(string)
		core, _, _ := strings.Cut(v, "+")
		if !strings.Contains(core, "-") && versions[i]["retracted"] != true {
			return versions[i]
		}
	}
	return versions[len(versions)-1]
}

func sortVersions(versions []map[string]any) {
	slices.SortStableFunc(versions, func(a, b map[string]any) int {
		as, _ := a["version"].(string)
		bs, _ := b["version"].(string)
		return compareVersions(as, bs)
	})
}
