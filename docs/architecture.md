# Nexspence — System Architecture

## Overview

Nexspence follows a clean layered architecture. Each layer depends only on the layer below it. Format-specific protocol handlers are compiled packages — the binary is self-contained with no external plugin loading required.

```
┌────────────────────────────────────────────────────────────────────────┐
│                              Clients                                   │
│  Maven · npm · pip · docker · go get · helm · cargo · Browser · CI/CD │
└───────────────────────────────┬────────────────────────────────────────┘
                                │ HTTP / HTTPS
┌───────────────────────────────▼────────────────────────────────────────┐
│                         HTTP Layer  (Gin)                              │
│                                                                        │
│  /repository/:name/*     /service/rest/v1/*     /api/v1/*             │
│       Format Router        Nexus-compat API       Native API           │
│                                                                        │
│  Global middleware (in order, internal/api/router.go):                 │
│    Recovery → requestLogger → CORS → securityHeaders → bodyLimit      │
│    → MetricsMiddleware → AuditMiddleware → RateLimitMiddleware        │
│  Auth is per route group, not global:                                  │
│    AuthMiddleware / AdminRequired / RBACMiddleware                     │
└──────────────┬──────────────────────────────┬──────────────────────────┘
               │                              │
┌──────────────▼───────────┐   ┌──────────────▼──────────────────────────┐
│   Format Handler Registry│   │           Service Layer                  │
│  ┌─────────────────────┐ │   │                                          │
│  │ MavenHandler        │ │   │  RepositoryService   CleanupService      │
│  │ NpmHandler          │ │   │  UserService         BackupService       │
│  │ PypiHandler         │ │   │  TokenService        WebhookService      │
│  │ OCIHandler          │ │   │  ContentSelectorSvc  ScanService         │
│  │  (docker + oci)     │ │   │  RoutingRuleService  RBACService         │
│  │ GoModHandler        │ │   │  PromotionService    ReplicationService  │
│  │ NugetHandler        │ │   │  BlobGCService       DownloadCounter     │
│  │ HelmHandler         │ │   │  BlobStoreMigrationService               │
│  │ CargoHandler        │ │   │                                          │
│  │ AptHandler          │ │   │  Authenticators (internal/auth):         │
│  │ YumHandler          │ │   │  LDAP · OIDC · SAML                      │
│  │ ConanHandler        │ │   │                                          │
│  │ CondaHandler        │ │   │                                          │
│  │ TerraformHandler    │ │   │                                          │
│  │ RawHandler          │ │   └────────────────┬─────────────────────────┘
│  │ GroupHandler        │ │                    │
│  └─────────────────────┘ │   ┌────────────────▼─────────────────────────┐
│                          │   │          Repository Layer                │
│  repoproxy is a shared   │   │                                          │
│  proxy layer the handlers│   │  RepositoryRepo   ComponentRepo           │
│  call — not an entry in  │   │  AssetRepo        UserRepo                │
│  the registry            │   │  BlobStoreRepo    RoleRepo                │
└──────────────────────────┘   │  AuditRepo        CleanupPolicyRepo       │
          │                    │  UserTokenRepo    ContentSelectorRepo     │
          │                    │  WebhookRepo      RoutingRuleRepo         │
          │                    │  ScanResultRepo   PromotionRepo           │
          │                    │  ReplicationRepo  PrivilegeRepo           │
          │                    │                                          │
          │                    │  All interfaces in repository/interfaces.go│
          │                    │  Implementations in repository/postgres/  │
          └────────────────────┴────────────────┐
                                                │
              ┌─────────────────────────────────▼──────────────────────┐
              │                    Data Tier                            │
              │                                                        │
              │  ┌───────────────┐  ┌──────────────┐  ┌─────────────┐ │
              │  │  PostgreSQL   │  │  BlobStore   │  │   Redis     │ │
              │  │               │  │              │  │  (optional) │ │
              │  │  Metadata     │  │  local       │  │             │ │
              │  │  Users/Roles  │  │  s3 (MinIO / │  │  dist locks │ │
              │  │  Audit log    │  │  AWS / Ceph /│  │  proxy cache│ │
              │  │  (partitioned)│  │  B2 / GCS)   │  │  login      │ │
              │  │  Scan results │  │  group (fan  │  │  throttle   │ │
              │  │  Full-text    │  │  out over    │  │             │ │
              │  │  tsvector     │  │  members)    │  │  Enables HA │ │
              │  └───────────────┘  └──────────────┘  └─────────────┘ │
              └────────────────────────────────────────────────────────┘
```

---

## Layer Responsibilities

### HTTP Layer

- TLS termination (configure reverse proxy or `config.yaml tls.cert_file`)
- Request routing: format routes vs REST API vs Nexus-compat API
- **Auth middleware** (`internal/api/handlers/auth.go`):
  - JWT Bearer (`Authorization: Bearer <jwt>`)
  - User API tokens — `Authorization: Bearer nxs_…` or Basic password field
  - HTTP Basic with username + password (bcrypt check)
  - `OptionalAuth` variant for artifact endpoints — anonymous reads allowed per repo config
- **Audit middleware** — goroutine write after POST/PUT/DELETE/PATCH on key paths; login events use `action=LOGIN`, `entityName=username` (set by Login handler via `c.Set("username", ...)` before returning)
- **Metrics middleware** — atomic counter increments (requests, errors); cumulative counters (`ArtifactsStored`, `BytesStored`, `DownloadsTotal`) seeded from DB on startup
- **Security headers** — CSP built from config (`cspPolicy`) for UI/API responses; artifact paths (`/repository/`, `/v2/`) always carry a `sandbox allow-downloads allow-modals` policy; plus the usual frame/content-type/referrer set
- **Body limit** — `http.max_body_mb`, skipped for the artifact upload paths that stream; the exempted `/v2/` blob uploads are instead bounded per session by `docker.max_upload_bytes`
- **Rate limiting** — token bucket; enabled by `auth.rate_limit_enabled` (`auth.rate_limit_rps` / `_burst`)
- **[Phase 9]** OTel trace middleware — span per request with format/repo labels

### Format Handlers

Each format lives in `internal/formats/<name>/handler.go`:

```go
// Handler receives shared dependencies — no global state.
type Handler struct{ deps formats.Deps }

// formats.Deps carries all repo interfaces + blob store + base URL:
type Deps struct {
    Repos      repository.RepositoryRepo
    Components repository.ComponentRepo
    Assets     repository.AssetRepo
    Blobs      repository.BlobStoreRepo
    BlobStore  storage.BlobStore  // default / fallback store
    Registry   *storage.Registry  // optional: per-blob-store routing
    BaseURL    string
    Webhooks     WebhookDispatcher   // optional
    Downloads    DownloadCounter     // optional
    RoutingRules repository.RoutingRuleRepo  // optional
    RBAC         RBACChecker         // optional: used where a handler acts on a
                                     // path the middleware did not see, e.g. the
                                     // source of a cross-repository blob mount
}
```

`Deps` is passed **by value** to every handler at construction, so anything it carries must be
built before `formatDeps` is assembled — assigning a field afterwards leaves each handler holding
a nil copy and looks like it works.

**One protocol, two format labels.** `docker` and `oci` are the same OCI Distribution
implementation (`internal/formats/oci`), registered in the format registry under both keys as one
shared instance, so protocol drift between them is impossible. They differ only in presentation:
proxy defaults, colour, command hints. Every place that special-cases a registry format asks
`domain.RepoFormat.IsOCIRegistry()` rather than comparing to `"docker"`.

**Hosted path**: `StoreArtifact` / `FetchArtifact` / `DeleteArtifact` in `base/store.go`
- Checksums (SHA256/SHA1/MD5) computed via `io.MultiWriter` pipe during upload — no buffering
- Blob key = `sha256(repoName + ":" + path)` — deterministic, dedup-safe within a repo
- Metrics counters incremented after successful store/fetch/delete

**Proxy path**: `repoproxy.ServeGET`
- Cache hit → serve from blob store immediately
- Cache miss → stream upstream + blob store + response writer simultaneously (one pass, zero copy)
- Mutable metadata (indexes, packuments, `Release`, OCI tag manifests, …) older than `proxy_config.metadata_max_age` is revalidated with `If-Modified-Since`. Each stored copy records the remote it was fetched from (`assets.source_remote`). A copy from a remote other than the current `remote_url` is fetched again in full from the current one, whatever its age and for HEAD too, and a 401/403/404/410 there is a miss rather than the old copy, which a 404/410 drops (an OCI tag is untagged, the manifest staying reachable by digest); an upstream failure still serves the stored copy (#887). Copies stored before sources were recorded count, should `remote_url` change, as fetched from the remote each proxy had then, which the migration that added the column kept in `proxy_config.legacy_source_remote`; until they are refetched they are revalidated without `If-Modified-Since`, which repairs any an earlier version kept from an even earlier remote. Immutable artifacts stay cached — a version is the same file on any mirror — and so does everything a raw proxy cached, since raw files are all treated as immutable
- Upstream auth: Docker Hub uses anonymous bearer token; `[Phase 8]` configurable upstream credentials per proxy repo
- Private registries with a same-host token realm (ACR, Harbor, GHCR, Quay): the Bearer token request carries `remote_username` / `remote_password` only when the realm is on `remote_url`'s host and not an https→http downgrade; a realm on another host (Docker Hub, GitLab) is asked anonymously, and the retry carries the Bearer alone. A realm that rejects the credentials (401/403) is asked once more anonymously, so stale credentials do not break a public image. Token redirects remove credentials on host/port changes or TLS downgrades and never restore them later in the chain; same-origin redirects preserve them

**OCI proxy manifests** (`docker` and `oci`): tag responses, `Docker-Content-Digest`
and subsequent digest pulls identify the same verified bytes. Tags refer to immutable
digest objects; replacing a tag preserves earlier digests, and legacy cache entries
are pinned before being served or replaced. PostgreSQL locks protect cache reads,
repairs and persistence across instances. All upstream requests, including digest
availability checks, run outside these locks; persistence rechecks the current tag
after acquiring the lock again. Proxy pulls spool manifests to temporary files and
stream them to storage and clients, so upstream and existing cached manifests above
4 MiB remain pullable with bounded memory. Digest verification, quotas, stored-byte
accounting, physical store selection and both pull gates still apply. The hosted
manifest push limit remains 4 MiB.

**Group path**: `group.Handler`
- Fans out to each member's full `FormatHandler.ServeHTTP`: hosted members first, then proxy
  members, each kind in `member_names` order, so a path a hosted member can serve is never
  fetched from a proxy upstream (#642)
- First non-404 wins; sets `X-Nexspence-Source` header
- Uses `httptest.ResponseRecorder` + `gin.CreateTestContext` isolation
- A member whose **upstream** failed — a mirror that refused the request or answered with an
  error — is a miss, not an answer: the group asks the next member instead of serving the
  failure (#847). The proxy marks such an answer on the member's context
  (`formats.UpstreamFailureKey`), so the group can report what broke when no member can serve
  the path — a `502` naming the member and the upstream's status, not a `404` that claims the
  artifact does not exist. A member's own refusal (a pull gate, a policy) is still relayed.
- A member that does not answer within `memberAnswerTimeout` (15s) is abandoned and the group
  moves on: a mirror that hangs must not hold the group. The bound covers the member's *answer*,
  not the transfer that follows it, so a slow-but-working mirror is never cut off.
- The **index** path keeps the same memory: a member that could not answer leaves a fault behind,
  and a merged index that no member could serve answers a `502` naming that member and the reason,
  not a `404` that claims the index does not exist. A member that answers `404` is an ordinary
  absence and blames nothing.

First-non-404 is right for content addressed by name or digest and **wrong for an aggregated
listing**, where the first member shadows every later one. Formats whose index documents must be
combined implement one to three optional interfaces in `internal/formats/group_merge.go`:

| Interface | What it changes |
| --- | --- |
| `GroupIndexMerger` | the path is recognised as an index and member bodies are merged instead of first-wins |
| `GroupIndexStrictMerger` | a format says what a member's failure means — where it answers that the failure is fatal, the member is **relayed** rather than skipped, so a listing is never quietly short; implementing the interface also makes a merge that cannot be completed an error instead of a degradation to one member's document |
| `GroupIndexPaginator` | members are queried unpaginated and the *merged* document is paged — paging each member truncates its contribution and makes the entries past its cut unreachable by any later cursor |
| `GroupIndexNameClaimer` | a per-package index that a hosted member answers with content is merged from the hosted members alone; proxy members are not asked, so a local name never reaches a public upstream (#642) |

maven implements the first (merged `maven-metadata.xml`); the OCI handler implements all three for
`tags/list`, `_catalog` and `referrers`. Maven, npm, PyPI, Go, NuGet and Terraform implement
`GroupIndexNameClaimer` for their per-package indexes; repository-wide indexes are never claimed.

apt and CRAN implement `GroupIndexStrictMerger` but answer that a member's failure is not fatal:
an upstream archive or a mirror being down is an everyday event, and the group keeps serving
what its remaining members hold (#848).

**Blob store usage accounting**: `blob_stores.used_bytes` and the repository quota both count
**stored bytes**, not asset rows. Several paths register more than one asset against one blob key
— an OCI manifest push registers the tag and its `sha256:` digest alias, a cross-repository mount
registers a second asset on a blob already present — so usage moves when the *blob* is first
stored and moves back only when the physical object is actually removed. `DeleteArtifact` keeps a
blob any other asset still references (`AssetRepo.CountByBlobKey`); blob GC decrements what it
frees. `POST /api/v1/blobstores/recompute-usage` re-derives every counter from distinct blob keys
when drift is suspected.

### Service Layer

Pure business logic; no HTTP concerns; depend only on repository interfaces.

| Service | Responsibility |
|---------|----------------|
| `RepositoryService` | CRUD + group member validation + proxy URL validation + cleanup policy ID validation + quota field persistence |
| `UserService` | User CRUD, bcrypt password, role assignment, JWT issuance; LDAP login reloads roles from DB after sync. Password writes (`Create`/`ChangePassword`/`SetPassword`) enforce `auth.password_min_length` and are local-source-only — ldap/oidc/saml credentials belong to the identity provider. The handler picks the verb by route, not by role: the self route (`/api/v1/me/change-password`) always verifies the current password, the admin route (`:userId`) never asks for one |
| `TokenService` | `nxs_*` token issuance (SHA-256 hash stored); `TouchLastUsed` |
| `CleanupService` | Stale asset scan; batched blob delete; scheduler (6h); manual run |
| `BackupService` | Full tar.gz export (metadata + blobs); non-destructive restore with UUID remapping |
| `ContentSelectorService` | CEL program compilation + cache; Variant B gate evaluation |
| `WebhookService` | Async delivery with HMAC-SHA256; retry; inactive hook skip |
| `ScanService` | Trivy (operator-supplied, see [scanning.md](scanning.md)) for `docker`/`oci`, OSV.dev for `maven`/`npm`/`pypi`/`cargo`; auto-scan queued on upload plus a nightly bulk re-scan; results cached in `components.extra` and persisted to `scan_results`; CSV/JSON export |
| `RBACService` | Role → privilege → content-selector evaluation for a caller, path and action |
| `RoutingRuleService` | Path allow/block rules: on a group, applied to the member fan-out; on a proxy, a refused path is never served or fetched from the remote ([routing-rules.md](routing-rules.md)) |
| `PromotionService` | Staging → production promotion with a scan-pass gate and optional manual approval |
| `ReplicationService` | Push-on-publish to a secondary instance via streaming blob copy; per-rule cron |
| `BlobGCService` | `ListAllBlobRefs` (key + store) vs `BlobStore.ListKeys` → delete blobs no asset references *in that store*; dry-run |
| `BlobStoreMigrationService` | Move a repository's blobs between stores, resumable after a restart |
| `NexusMigrationService` | Import a live Nexus OSS instance over its REST API — repositories, artifacts, privileges, roles, users, routing rules — one goroutine per job, pausable, and re-attached on startup |
| `DownloadCounter` | In-memory download aggregation, flushed to the DB every 10s |
| Authenticators (`internal/auth`) | `LDAPService` bind + group sync · `OIDCService` id_token exchange + PKCE · `SAMLService` |
| `SBOMService` | On-demand Syft SBOM generation and local Cosign-compatible digest signing; both publish OCI 1.1 referrers. See [OCI SBOM and local signing](oci-sbom-signing.md). |
| **[Phase 9]** `AnalyticsService` | Not built. Would give daily download buckets, top-N packages, bandwidth |

### Repository Layer

All DB access through interfaces in `internal/repository/interfaces.go`. Implementations in `internal/repository/postgres/`. In-memory mocks for all interfaces in `internal/testutil/mocks.go`.

```
interfaces.go declares:
  RepositoryRepo    BlobStoreRepo    ComponentRepo    AssetRepo
  UserRepo          RoleRepo         CleanupPolicyRepo AuditRepo
  UserTokenRepo     ContentSelectorRepo  RoutingRuleRepo  WebhookRepo
```

### Storage Layer

```go
type BlobStore interface {
    Put(ctx context.Context, key string, r io.Reader, size int64) error
    Get(ctx context.Context, key string) (io.ReadCloser, int64, error)
    Delete(ctx context.Context, key string) error
    Exists(ctx context.Context, key string) (bool, error)
    Size(ctx context.Context, key string) (int64, error)
    UsedBytes(ctx context.Context) (int64, error)
    ListKeys(ctx context.Context) ([]string, error)  // for blob GC
}
```

Implementations:
- `LocalBlobStore` — atomic writes via temp file + rename; `storage/local.go`
- `S3BlobStore` — AWS SDK v2; works with MinIO, AWS, Ceph, Backblaze, GCS; `storage/s3.go`
- `AzureBlobStore` — azblob block blobs in one container per store; shared key,
  connection string, SAS token or Entra ID; streaming `Put`, presign via SAS,
  O(N) chunked append via staged blocks + `.append-meta` side-blob;
  `storage/azure.go`. Lifecycle expiry is refused (account-scoped on Azure —
  manage it filtered to the container); aborting an append leaves staged
  blocks for the service's ~7-day autocleanup instead of freeing them now.
  Block IDs are padded to a uniform 64-byte width because Azure rejects a
  commit list that mixes widths (Azurite does not — no emulator test can
  catch it), and an Entra ID store caches its user delegation key rather
  than minting one per presigned URL.

---

## Nexus API Compatibility

| Path prefix | Purpose |
|-------------|---------|
| `/service/rest/v1/` | Nexus v1 REST API — 100% drop-in compatible |
| `/service/rest/beta/` | Nexus beta endpoints — partial |
| `/api/v1/` | Native Nexspence API |
| `/repository/:name/*` | Artifact protocol endpoints |
| `/v2/repository/:name/*` | Docker OCI Distribution Spec v2 |

---

## Security: RBAC Model

Nexspence uses a three-level access model:

```
Content Selector ──► Privilege ──► Role ──► User
```

- **Content Selector** — CEL expression filtering artifacts by `format`, `path`, `repository`.
- **Privilege** — a `repository-content-selector` permission bound to a Content Selector with a set of actions (`browse`, `read`, `write`, `delete`).
- **Role** — a set of Privileges assigned to users via `PUT /service/rest/v1/security/users/{userId}/roles`.

Built-in roles (`nx-admin`, `nx-anonymous`, `nx-developer`) are `readOnly: true` and cannot be deleted.

See [docs/security-rbac.md](security-rbac.md) for full setup guide and CEL expression examples.

API routes:
| Route | Description |
|-------|-------------|
| `GET/POST /service/rest/v1/security/content-selectors` | CRUD Content Selectors |
| `GET/POST/PUT/DELETE /service/rest/v1/security/privileges` | CRUD Privileges |
| `GET/POST /service/rest/v1/security/roles` | CRUD Roles |
| `PUT /service/rest/v1/security/roles/:id/privileges` | Assign privileges to role |
| `PUT /service/rest/v1/security/users/:userId/roles` | Assign roles to user |

---

## Planned Architecture Additions (Phases 9–10)

### Phase 8 — Security & Compliance

Shipped: OIDC (with PKCE), SAML, LDAP bind + group sync, rate limiting, and
vulnerability scanning — an operator-supplied Trivy for `docker`/`oci` images and OSV.dev for
`maven`/`npm`/`pypi`/`cargo`, queued automatically on upload with a nightly bulk
re-scan, results in `components.extra` and the `scan_results` table.

Still outstanding:

```
                    ┌───────────────────────────────────┐
                    │       Supply Chain Security        │
                    │                                    │
                    │  K8s SA Token ←→  kube-apiserver   │
                    │  SBOMService   →  SPDX / CycloneDX │
                    │  CosignVerify  →  Sigstore PKI     │
                    └───────────────────────────────────┘
```

### Phase 9 — Developer Experience

```
                    ┌───────────────────────────────────────┐
                    │         Developer Tooling              │
                    │                                        │
                    │  nexctl CLI  →  /api/v1/*              │
                    │  OTel traces →  OTLP (Jaeger/Tempo)    │
                    │  Badge API   →  SVG for README         │
                    │  Config-as-code: repositories.yaml     │
                    │     PUT /api/v1/config/apply           │
                    │  Analytics: per-repo download trends   │
                    └───────────────────────────────────────┘
```

### Phase 10 — Scale & Reliability

```
┌─────────────────────────────────────────────────────────────────┐
│                    Multi-Node Deployment                         │
│                                                                  │
│   Nexspence-1  Nexspence-2  Nexspence-3   (all stateless)       │
│        │            │            │                               │
│        └────────────┼────────────┘                               │
│                     │                                            │
│             ┌───────▼────────┐     ┌──────────────────────┐     │
│             │  PostgreSQL    │     │  S3-compatible store │     │
│             │  (shared state)│     │  (shared blobs)      │     │
│             └────────────────┘     └──────────────────────┘     │
│                                                                  │
│   Proxy fill waits remain process-local on each replica        │
│   Healthcheck /service/rest/v1/status/check → load balancer     │
└─────────────────────────────────────────────────────────────────┘

                    ┌──────────────────────────────────┐
                    │        Observability Stack        │
                    │                                   │
                    │  /metrics (Prometheus text)       │
                    │  → Prometheus scrape              │
                    │  → Grafana dashboard              │
                    │  → Alerts: high error rate,       │
                    │    quota breach, CVE severity      │
                    │                                   │
                    │  OTel traces → Jaeger / Tempo      │
                    └──────────────────────────────────┘
```

---

## Request Flow Examples

### Artifact upload (hosted)

```
curl PUT /repository/my-maven/com/example/lib/1.0/lib.jar
  → OptionalAuth   (sets userID in context)
  → AuditMiddleware (queued; fires after handler)
  → format router  (repo.format=maven2, repo.type=hosted)
  → maven.Handler.ServeHTTP → base.StoreArtifact
      → checkQuota (pre-write: declared size)
      → BlobStore.Put (streaming: hash writers + blob store)
      → checkQuota (post-write: actual size, if not declared)
      → ComponentRepo.Create + AssetRepo.Create
      → BlobStoreRepo.UpdateUsedBytes
      → metrics.ArtifactsStored.Add(1), BytesStored.Add(size)
      → WebhookService.Dispatch(artifact.published)
  → 201 Created
  → AuditMiddleware goroutine: Write(action=CREATE, domain=REPOSITORY)
```

### Proxy cache miss

```
go get github.com/some/lib@v1.2.3
  → GET /repository/go-proxy/github.com/some/lib/@v/v1.2.3.zip
  → OptionalAuth
  → format router: type=proxy → gomod.Handler → repoproxy.ServeGET
      → AssetRepo.GetByPath → nil (cache miss)
      → HTTP GET https://proxy.golang.org/... → 200
      → io.MultiWriter: gin.ResponseWriter + BlobStore.Put pipe + hash writers
      → base.RegisterStoredBlob (component + asset rows)
      → metrics.ArtifactsStored.Add(1) + DownloadsTotal.Add(1)
  → response streamed to client (zero buffering)
```

### Group fan-out

```
mvn GET /repository/maven-all/com/google/guava/...
  → format router: type=group, member_names=[maven-releases, maven-snapshots, maven-central]
  → group.Handler:
      try maven-releases  → httptest recorder → 404
      try maven-snapshots → httptest recorder → 404
      try maven-central   → repoproxy.ServeGET → cache miss → upstream fetch → 200
  → copy recorder response to real writer
  → set X-Nexspence-Source: maven-central
```

### LDAP login flow

```
POST /api/v1/login  {username, password}
  → Login handler: c.Set("username", req.Username)   ← for audit + logging
  → UserService.Login → user.Source=ldap → loginLDAP
      → ldap.Authenticate(ctx, username, password)    ← service bind + user bind
      → upsert user record (Create or Update)
      → syncLDAPAdminRole → SetUserRoles (DB)
      → GetUserRoles (DB reload)  ← critical: updates existing.Roles
      → GenerateToken(id, username, roles)
  → c.Set("userID", user.ID)
  → log.Infow("login success", username, ip, roles)
  → AuditMiddleware goroutine: Write(action=LOGIN, entityName=username, result=success)
```

### Server startup sequence

```
main.go serve:
  1. config.Load
  2. db.Migrate (goose up)
  3. db.Connect → log "database connected host=..."
  4. log storage type (local path or S3 bucket)
  5. if LDAP enabled: log host; NewLDAPService.TestConnection → log OK / FAILED
  6. SELECT COUNT/SUM FROM assets → metrics.Seed()
  7. bootstrapAdmin (upsert admin user + nx-admin role)
  8. api.NewRouter (wires all handlers + starts cleanup scheduler)
  9. http.Server.ListenAndServe
```

---

## Concurrency Model

- Gin: N worker goroutines (GOMAXPROCS × 4 default)
- Proxy cache dedup: a process-local fill registry keyed by blob key plus normalized
  `Accept` and `If-None-Match` headers. The owner releases the fill immediately after
  blob and asset registration, independently of client streaming. Waiters retry the
  cache lookup; an uncached 4xx/5xx outcome is relayed without another upstream
  request. Transport failures, 304 responses and quota skips may require independent
  fetches. Stale metadata uses a separate `revalidate:` key: waiters serve the cache
  after the owner's attempt, even if it is still stale, without revalidating again.
  Replicas deduplicate independently. Atomic blob puts and `RegisterStoredBlob`
  preserve correctness across fills; no database connection is pinned by a lock
  during a download.
- Proxy streaming fills: a goroutine with `context.WithoutCancel` streams the upstream
  into blob storage and hashes. A non-blocking client tee queues at most 4 MiB per
  fill. When a client lags, the fill continues; after registration the client reopens
  the blob, skips the already queued bytes and streams the remainder. The store has
  no range-get interface, so this may read the blob twice (including a second Azure
  download). HEAD uses `io.Discard`. Client cancellation does not cancel the fill.
  Active upstream fills have a tee budget of 4 MiB ×
  `proxy.max_inflight_per_host` per upstream host. After a fill completes, a slow
  response may retain its queued bytes until drained (at most 4 MiB per response);
  the upstream request limit does not bound these remaining response queues.
- Upstream transports: 32 idle and 64 total TCP connections per host and transport
  by default (`proxy.max_conns_per_host` overrides the latter). HTTP/2 remains
  enabled: its streams are not bounded by the TCP connection limit. A shared
  process-local semaphore bounds concurrent upstream requests per normalized host
  to 32 (`proxy.max_inflight_per_host`), across direct and per-repository proxy
  clients and both HTTP versions. The slot lasts until response-body close.
  Both settings are initialized once at startup; 0 selects the default rather than
  unlimited, and negatives are rejected.
- Blob writes: streaming via `io.Pipe` + goroutine — no full buffer in memory
- Audit writes: goroutine fire-and-forget (non-blocking on handler path)
- Webhook delivery: goroutine per dispatch; HTTP client with 10s timeout
- Cleanup scheduler: `time.Ticker` goroutine started at server boot
- DB pool: pgx pooled connections (max 100 by default; configurable)

---

## Data Model Summary

```
repositories        — name, format, type, online, blob_store_id, cleanup_policy_ids[], quota_bytes, format_config JSONB
components          — repository_id, format, group, name, version, extra JSONB (scan_result, etc.)
assets              — component_id, repository_id, path, blob_key, blob_store_id, size_bytes, sha256, content_type
users               — username, password_hash, email, status, source (local|ldap|oidc)
user_tokens         — user_id, name, token_hash, last_used_at
roles               — id, name, description, privilege_ids[]
user_roles          — user_id, role_id
blob_stores         — name, type (local|s3|group|azure), config JSONB, used_bytes, quota_bytes
cleanup_policies    — name, format, criteria JSONB (age_days, last_downloaded_days), schedule_cron
audit_events        — partitioned by month; user_id, domain, action, entity_type, entity_name, result
migration_jobs      — source_url, source_user, sealed source_password, status, per-scope flags, repo/asset progress, error_count
routing_rules       — name, mode (ALLOW|BLOCK), matchers[]
content_selectors   — name, expression (CEL)
webhooks            — name, url, events[], secret, active
scan_results        — component_id, scanner (trivy|osv), status, malicious/critical/high/medium/low/unknown/total counts, scanned_at, raw JSONB, error
ldap_servers        — host, port, bind_dn, search_base, group_map JSONB
```
