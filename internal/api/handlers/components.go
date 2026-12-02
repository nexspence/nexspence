package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/nexspence-oss/nexspence/internal/domain"
	"github.com/nexspence-oss/nexspence/internal/repository"
	"github.com/nexspence-oss/nexspence/internal/service"
)

// ComponentHandler handles /service/rest/v1/components endpoints.
type ComponentHandler struct {
	components repository.ComponentRepo
	assets     repository.AssetRepo
	repos      repository.RepositoryRepo
	rbacSvc    *service.RBACService
	baseURL    string
}

// NewComponentHandler constructs a ComponentHandler from the component/asset/repository repos and base URL.
func NewComponentHandler(components repository.ComponentRepo, assets repository.AssetRepo, repos repository.RepositoryRepo, baseURL string) *ComponentHandler {
	return &ComponentHandler{components: components, assets: assets, repos: repos, baseURL: baseURL}
}

// WithRBAC attaches the RBAC service so search/list results are filtered by
// content-selector privileges.
func (h *ComponentHandler) WithRBAC(rbac *service.RBACService) *ComponentHandler {
	h.rbacSvc = rbac
	return h
}

// allowAnonMap loads AllowAnonymous for each unique repository name in the
// result set. One DB call per distinct repo name, called at most once per request.
func (h *ComponentHandler) allowAnonMap(ctx context.Context, repoNames []string) map[string]bool {
	m := make(map[string]bool, len(repoNames))
	for _, name := range repoNames {
		if _, ok := m[name]; ok {
			continue
		}
		if r, err := h.repos.Get(ctx, name); err == nil && r != nil {
			m[name] = r.AllowAnonymous
		}
	}
	return m
}

// maxFilterScanPages bounds how many DB pages one request may drain while
// assembling a filtered page, so a caller who can see almost nothing cannot
// make a single request walk an arbitrarily large table. On hitting the bound
// the partial page is returned with a continuationToken, and the client
// resumes exactly where the scan stopped.
const maxFilterScanPages = 10

// drainFilteredPage assembles one caller-visible page of up to limit items,
// fetching as many DB pages as needed to refill what the RBAC filter removes.
// Filtering used to happen after LIMIT/OFFSET, which handed clients short or
// empty pages with a non-null continuationToken (#296). The returned token is
// the DB offset just past the last row consumed — the same offset-in-disguise
// the repos already emit — so pages stay full until the set is exhausted.
func drainFilteredPage[T any](
	limit, offset int,
	fetch func(limit, offset int) ([]T, *string, error),
	filter func([]T) []T,
	id func(T) string,
) ([]T, *string, error) {
	out := make([]T, 0, limit)
	cur := offset
	for scanned := 0; scanned < maxFilterScanPages; scanned++ {
		items, next, err := fetch(limit, cur)
		if err != nil {
			return nil, nil, err
		}
		kept := filter(items)
		keptSet := make(map[string]struct{}, len(kept))
		for _, k := range kept {
			keptSet[id(k)] = struct{}{}
		}
		for i, it := range items {
			if _, ok := keptSet[id(it)]; !ok {
				continue
			}
			out = append(out, it)
			if len(out) == limit {
				cur += i + 1
				if i+1 < len(items) || next != nil {
					tok := strconv.Itoa(cur)
					return out, &tok, nil
				}
				return out, nil, nil
			}
		}
		cur += len(items)
		if next == nil {
			return out, nil, nil
		}
	}
	tok := strconv.Itoa(cur)
	return out, &tok, nil
}

// componentFilter returns the RBAC filter for a page of components, computing
// the AllowAnonymous map from the repositories actually present in the page.
// When the request was scoped to a group repository, privileges granted to the
// group also match (group-read = all member content), and an anonymous group
// keeps its members visible to anonymous callers.
// With no RBAC service attached it is the identity.
func (h *ComponentHandler) componentFilter(c *gin.Context, groupRepo *domain.Repository) func([]domain.Component) []domain.Component {
	if h.rbacSvc == nil {
		return func(items []domain.Component) []domain.Component { return items }
	}
	userID, _ := c.Get("userID")
	roles, _ := c.Get("roles")
	groupName, groupAllowAnon := groupScope(groupRepo)
	return func(items []domain.Component) []domain.Component {
		if len(items) == 0 {
			return items
		}
		repoSet := make(map[string]struct{}, 4)
		for _, comp := range items {
			repoSet[comp.Repository] = struct{}{}
		}
		repoList := make([]string, 0, len(repoSet))
		for n := range repoSet {
			repoList = append(repoList, n)
		}
		anonMap := h.allowAnonMap(c.Request.Context(), repoList)
		return h.rbacSvc.FilterComponentsForGroup(c.Request.Context(),
			stringVal(userID), stringSliceVal(roles), items, anonMap, groupName, groupAllowAnon)
	}
}

// assetFilter is componentFilter's twin for asset pages.
func (h *ComponentHandler) assetFilter(c *gin.Context, groupRepo *domain.Repository) func([]domain.Asset) []domain.Asset {
	if h.rbacSvc == nil {
		return func(items []domain.Asset) []domain.Asset { return items }
	}
	userID, _ := c.Get("userID")
	roles, _ := c.Get("roles")
	groupName, groupAllowAnon := groupScope(groupRepo)
	return func(items []domain.Asset) []domain.Asset {
		if len(items) == 0 {
			return items
		}
		repoSet := make(map[string]struct{}, 4)
		for _, a := range items {
			repoSet[a.Repository] = struct{}{}
		}
		repoList := make([]string, 0, len(repoSet))
		for n := range repoSet {
			repoList = append(repoList, n)
		}
		anonMap := h.allowAnonMap(c.Request.Context(), repoList)
		return h.rbacSvc.FilterAssetsForGroup(c.Request.Context(),
			stringVal(userID), stringSliceVal(roles), items, anonMap, groupName, groupAllowAnon)
	}
}

// groupScope reduces a group repository to the pair of group-scope values
// the privilege filters take. A non-group (or nil) repository yields "" and
// false: the filter then matches members only, exactly as it always has.
func groupScope(repo *domain.Repository) (string, bool) {
	if repo == nil || repo.Type != domain.TypeGroup {
		return "", false
	}
	return repo.Name, repo.AllowAnonymous
}

// List handles GET /service/rest/v1/components?repository=X
func (h *ComponentHandler) List(c *gin.Context) {
	repoName := c.Query("repository")
	if repoName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "repository parameter is required"})
		return
	}

	limit := 25
	offset := 0
	if l := c.Query("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 {
			limit = v
		}
	}
	// The browse UI pages with ?offset=; the Nexus-compatible clients use
	// ?continuationToken=. Accept both — continuationToken wins when both are sent.
	if off := c.Query("offset"); off != "" {
		if v, err := strconv.Atoi(off); err == nil && v >= 0 {
			offset = v
		}
	}
	if tok := c.Query("continuationToken"); tok != "" {
		// Same guard as ?offset= above: the token is just an offset, and a
		// negative one reaches Postgres as a rejected OFFSET.
		if v, err := strconv.Atoi(tok); err == nil && v >= 0 {
			offset = v
		}
	}

	names, groupRepo, err := expandGroupMemberRepoNames(c.Request.Context(), h.repos, repoName)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if len(names) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"items":             []domain.Component{},
			"continuationToken": nil,
		})
		return
	}

	items, token, err := drainFilteredPage(limit, offset,
		func(l, o int) ([]domain.Component, *string, error) {
			page, err := h.components.ListByRepoNames(c.Request.Context(), names, l, o)
			if err != nil {
				return nil, nil, err
			}
			return page.Items, page.ContinuationToken, nil
		},
		h.componentFilter(c, groupRepo),
		func(comp domain.Component) string { return comp.ID })
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := h.attachAssets(c.Request.Context(), items); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for i := range items {
		h.enrichComponent(c, &items[i])
	}

	c.JSON(http.StatusOK, gin.H{
		"items":             items,
		"continuationToken": token,
	})
}

// attachAssets fills in Assets for every component that doesn't have them yet,
// using a single batched query instead of one per component. Callers that already
// populated Assets (e.g. Get) pay nothing.
//
// The browse UI keys its per-row actions (download, delete) off asset paths, so a
// component listing without assets makes those actions target the component name
// and silently do nothing.
func (h *ComponentHandler) attachAssets(ctx context.Context, items []domain.Component) error {
	var needsAssets []string
	for i := range items {
		if len(items[i].Assets) == 0 {
			needsAssets = append(needsAssets, items[i].ID)
		}
	}
	if len(needsAssets) == 0 {
		return nil
	}
	byID, err := h.assets.ListByComponentIDs(ctx, needsAssets)
	if err != nil {
		return err
	}
	for i := range items {
		if len(items[i].Assets) == 0 {
			items[i].Assets = byID[items[i].ID]
		}
	}
	return nil
}

// Get handles GET /service/rest/v1/components/:id
func (h *ComponentHandler) Get(c *gin.Context) {
	id := c.Param("id")
	comp, err := h.components.Get(c.Request.Context(), id)
	if errors.Is(err, repository.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "component not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	assets, err := h.assets.ListByComponentID(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	comp.Assets = assets
	// The list and search endpoints filter what they return through RBAC; a
	// direct GET by id must answer the same question the same way, or knowing a
	// UUID becomes a key to metadata and scan results the caller has no
	// privilege over (#291). Filtered-out is reported as 404, not 403 — the id
	// should stay unguessable.
	if h.rbacSvc != nil {
		anonMap := h.allowAnonMap(c.Request.Context(), []string{comp.Repository})
		userID, _ := c.Get("userID")
		roles, _ := c.Get("roles")
		visible := h.rbacSvc.FilterComponents(c.Request.Context(),
			stringVal(userID), stringSliceVal(roles), []domain.Component{*comp}, anonMap)
		if len(visible) == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "component not found"})
			return
		}
	}
	h.enrichComponent(c, comp)
	c.JSON(http.StatusOK, comp)
}

// Delete handles DELETE /service/rest/v1/components/:id
func (h *ComponentHandler) Delete(c *gin.Context) {
	id := c.Param("id")
	if err := h.components.Delete(c.Request.Context(), id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.Status(http.StatusNoContent)
}

// SetTags handles PUT /service/rest/v1/components/:id/tags
func (h *ComponentHandler) SetTags(c *gin.Context) {
	id := c.Param("id")
	var body struct {
		Tags []string `json:"tags"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON"})
		return
	}
	if body.Tags == nil {
		body.Tags = []string{}
	}
	clean := make([]string, 0, len(body.Tags))
	for _, t := range body.Tags {
		t = strings.TrimSpace(t)
		if t != "" {
			clean = append(clean, t)
		}
	}
	if err := h.components.SetTags(c.Request.Context(), id, clean); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"tags": clean})
}

// Search handles GET /service/rest/v1/search
func (h *ComponentHandler) Search(c *gin.Context) {
	p := domain.SearchParams{
		Repository:      c.Query("repository"),
		Format:          c.Query("format"),
		Group:           c.Query("group"),
		Name:            c.Query("name"),
		Version:         c.Query("version"),
		SHA256:          c.Query("sha256"),
		Tag:             c.Query("tag"),
		MavenGroupID:    c.Query("maven.groupId"),
		MavenArtifactID: c.Query("maven.artifactId"),
		MavenVersion:    c.Query("maven.baseVersion"),
		DockerImageName: c.Query("docker.imageName"),
		DockerImageTag:  c.Query("docker.imageTag"),
		Limit:           50,
	}
	if tok := c.Query("continuationToken"); tok != "" {
		if v, _ := strconv.Atoi(tok); v > 0 {
			p.Offset = v
		}
	}

	var groupRepo *domain.Repository
	if p.Repository != "" {
		names, repo, err := expandGroupMemberRepoNames(c.Request.Context(), h.repos, p.Repository)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		groupRepo = repo
		if len(names) == 0 {
			c.JSON(http.StatusOK, gin.H{
				"items":             []domain.Component{},
				"continuationToken": nil,
			})
			return
		}
		p.RepositoryNames = names
		p.Repository = ""
	}

	items, token, err := drainFilteredPage(p.Limit, p.Offset,
		func(l, o int) ([]domain.Component, *string, error) {
			q := p
			q.Limit, q.Offset = l, o
			page, err := h.components.Search(c.Request.Context(), q)
			if err != nil {
				return nil, nil, err
			}
			return page.Items, page.ContinuationToken, nil
		},
		h.componentFilter(c, groupRepo),
		func(comp domain.Component) string { return comp.ID })
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// Preload assets in a single batched query instead of one query per component.
	if err := h.attachAssets(c.Request.Context(), items); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for i := range items {
		h.enrichComponent(c, &items[i])
	}

	c.JSON(http.StatusOK, gin.H{
		"items":             items,
		"continuationToken": token,
	})
}

// SearchAssets handles GET /service/rest/v1/search/assets
func (h *ComponentHandler) SearchAssets(c *gin.Context) {
	p := domain.SearchParams{
		Repository: c.Query("repository"),
		Format:     c.Query("format"),
		Name:       c.Query("name"),
		SHA256:     c.Query("sha256"),
		Limit:      50,
	}
	if tok := c.Query("continuationToken"); tok != "" {
		if v, _ := strconv.Atoi(tok); v > 0 {
			p.Offset = v
		}
	}

	var groupRepo *domain.Repository
	if p.Repository != "" {
		names, repo, err := expandGroupMemberRepoNames(c.Request.Context(), h.repos, p.Repository)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		groupRepo = repo
		if len(names) == 0 {
			c.JSON(http.StatusOK, gin.H{
				"items":             []domain.Asset{},
				"continuationToken": nil,
			})
			return
		}
		p.RepositoryNames = names
		p.Repository = ""
	}

	items, token, err := drainFilteredPage(p.Limit, p.Offset,
		func(l, o int) ([]domain.Asset, *string, error) {
			q := p
			q.Limit, q.Offset = l, o
			page, err := h.assets.SearchAssets(c.Request.Context(), q)
			if err != nil {
				return nil, nil, err
			}
			return page.Items, page.ContinuationToken, nil
		},
		h.assetFilter(c, groupRepo),
		func(a domain.Asset) string { return a.ID })
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for i := range items {
		items[i].DownloadURL = h.baseURL + "/repository/" + items[i].Repository + items[i].Path
	}

	c.JSON(http.StatusOK, gin.H{
		"items":             items,
		"continuationToken": token,
	})
}

// SearchAssetsDownload handles GET /service/rest/v1/search/assets/download.
// It resolves the query to exactly one asset and redirects (302) to its
// download URL. Zero matches → 404, multiple matches → 400.
func (h *ComponentHandler) SearchAssetsDownload(c *gin.Context) {
	p := domain.SearchParams{
		Repository: c.Query("repository"),
		Format:     c.Query("format"),
		Name:       c.Query("name"),
		SHA256:     c.Query("sha256"),
		Limit:      2,
	}
	if tok := c.Query("continuationToken"); tok != "" {
		if v, _ := strconv.Atoi(tok); v > 0 {
			p.Offset = v
		}
	}

	var groupRepo *domain.Repository
	if p.Repository != "" {
		names, repo, err := expandGroupMemberRepoNames(c.Request.Context(), h.repos, p.Repository)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		groupRepo = repo
		if len(names) == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "no assets matched the search"})
			return
		}
		p.RepositoryNames = names
		p.Repository = ""
	}

	page, err := h.assets.SearchAssets(c.Request.Context(), p)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	items := page.Items
	if items == nil {
		items = []domain.Asset{}
	}
	if h.rbacSvc != nil && len(items) > 0 {
		repoSet := make(map[string]struct{}, 4)
		for _, a := range items {
			repoSet[a.Repository] = struct{}{}
		}
		repoList := make([]string, 0, len(repoSet))
		for n := range repoSet {
			repoList = append(repoList, n)
		}
		anonMap := h.allowAnonMap(c.Request.Context(), repoList)
		userID, _ := c.Get("userID")
		roles, _ := c.Get("roles")
		groupName, groupAllowAnon := groupScope(groupRepo)
		items = h.rbacSvc.FilterAssetsForGroup(c.Request.Context(),
			stringVal(userID), stringSliceVal(roles), items, anonMap, groupName, groupAllowAnon)
	}

	switch len(items) {
	case 0:
		c.JSON(http.StatusNotFound, gin.H{"error": "no assets matched the search"})
	case 1:
		url := h.baseURL + "/repository/" + items[0].Repository + items[0].Path
		c.Redirect(http.StatusFound, url)
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "search returned multiple assets, refine your query"})
	}
}

func (h *ComponentHandler) enrichComponent(_ *gin.Context, comp *domain.Component) {
	for i := range comp.Assets {
		comp.Assets[i].DownloadURL = h.baseURL + "/repository/" + comp.Repository + comp.Assets[i].Path
	}
}

// GetQuota handles GET /api/v1/repositories/:name/quota
// Returns current storage usage and quota limit for the repository.
func (h *ComponentHandler) GetQuota(c *gin.Context) {
	name := c.Param("name")
	repo, err := h.repos.Get(c.Request.Context(), name)
	if errors.Is(err, repository.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "repository not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Quota is repository-wide capacity metadata, so the gate is the same
	// repo-level check the repository listing uses — a caller who cannot see
	// the repository in a listing should not learn its size either (#295).
	if h.rbacSvc != nil {
		userID, _ := c.Get("userID")
		roles, _ := c.Get("roles")
		visible := h.rbacSvc.FilterRepos(c.Request.Context(),
			stringVal(userID), stringSliceVal(roles), []domain.Repository{*repo})
		if len(visible) == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "repository not found"})
			return
		}
	}

	used, err := h.assets.SumSizeByRepo(c.Request.Context(), name)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	resp := gin.H{
		"repository": name,
		"usedBytes":  used,
		"quotaBytes": repo.QuotaBytes,
	}
	if repo.QuotaBytes != nil && *repo.QuotaBytes > 0 {
		resp["percentUsed"] = float64(used) / float64(*repo.QuotaBytes) * 100
	} else {
		resp["percentUsed"] = nil
	}
	c.JSON(http.StatusOK, resp)
}
