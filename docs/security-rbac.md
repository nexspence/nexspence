# Nexspence — Security: Content Selectors, Privileges, Roles

## RBAC Model

```
Content Selector  ──►  Privilege  ──►  Role  ──►  User
  (CEL filter)       (permission)   (permission set)
```

1. **Content Selector** — a CEL expression that describes *which* artifacts the rule applies to (by format, path, or repository name).
2. **Privilege** — a `repository-content-selector` permission always bound to a Content Selector. This is the **only way to create privileges** in Nexspence (unlike Nexus, which has wildcard/application/script types).
3. **Role** — a set of privileges assigned to users.

---

## Privilege Types

Nexspence supports a single privilege type for user-created permissions:

| Type | Description |
|------|-------------|
| `repository-content-selector` | Privilege whose scope is defined by a Content Selector CEL expression |

Built-in privileges may have legacy types (`wildcard`, `repository-view`, etc.) but new privileges of those types cannot be created through the UI.

> **Why?** Nexspence simplifies the access model: instead of two steps (create privilege + attach Content Selector), there is one step — choose a Content Selector when creating the privilege.

---

## CEL Expressions for Content Selectors

A Content Selector holds a CEL (Common Expression Language) expression that
decides which artifacts a privilege covers.

### Supported expressions

The evaluator recognises **three shapes**, and nothing else:

| Shape | Matches |
|---|---|
| `repository == "<name>"` | every artifact of that repository |
| `path.startsWith("/<prefix>")` | every artifact whose path begins with the prefix, in any repository |
| `repository == "<name>" && path.startsWith("/<prefix>")` | the prefix inside that repository |

```cel
# One repository
repository == "maven-hosted"

# A path prefix, in whichever repository holds it
path.startsWith("/org/example/")

# A path prefix inside one repository
repository == "maven-hosted" && path.startsWith("/org/example/")
```

Everything else is **denied**. An expression the evaluator does not recognise
matches nothing, so the privilege grants no access at all — the failure mode is
a silent deny, not a silent grant.

Specifically **not** supported:

| Written as | Why it does not work |
|---|---|
| `format == "maven2"` | `format` is not a variable the evaluator binds |
| `true` | no wildcard form — write the repository name instead |
| `format == "pypi" \|\| format == "npm"` | `\|\|` is not a supported operator |
| `!path.contains("SNAPSHOT")` | neither `!` nor `contains()` is supported |
| `path.contains("…")`, `path.endsWith("…")` | only `startsWith` is implemented |

> **Name a repository, do not name a format.** A "read all Maven" rule is one
> selector per Maven repository — `repository == "maven-hosted"`,
> `repository == "maven-proxy"`, `repository == "maven-group"`. There is no
> format-wide shorthand yet; the evaluator binds `repository` and `path` only.

### Paths for Docker and OCI

Registry paths are normalised before matching: the `/v2/` prefix is stripped and
the path is cut at the `/manifests/`, `/blobs/` or `/tags/` keyword. A request
for `/v2/myteam/app/manifests/1.0` is therefore matched as `/myteam/app/`.

Write the selector against that shape — a selector starting with `/v2/` never
matches:

```cel
# correct
path.startsWith("/myteam/")

# never matches
path.startsWith("/v2/myteam/")
```

### A note on `path` in non-registry formats

For Maven, npm, PyPI and the other path-based formats the path is the artifact
path inside the repository — `/com/example/myapp/1.0.0/myapp-1.0.0.jar` for
Maven, `/my-package` for npm, `/my_package-1.0.0-py3-none-any.whl` for PyPI.

---

## Step-by-Step Setup

### Step 1 — Create a Content Selector

**UI:** Security → Content Selectors → New Content Selector

**API:**
```http
POST /service/rest/v1/security/content-selectors
Content-Type: application/json

{
  "name": "maven-releases-only",
  "description": "Artifacts under org/example in maven-hosted",
  "expression": "repository == \"maven-hosted\" && path.startsWith(\"/org/example/\")"
}
```

The response contains `id` — needed in Step 2.

---

### Step 2 — Create a Privilege

**UI:** Security → Privileges → New Privilege → select Content Selector from the dropdown.
The CEL expression of the selected selector is shown immediately below the dropdown.

**API:**
```http
POST /service/rest/v1/security/privileges
Content-Type: application/json

{
  "name": "view-maven-releases",
  "description": "Read Maven release artifacts",
  "type": "repository-content-selector",
  "contentSelectorId": "<selector-uuid>",
  "attrs": { "actions": ["browse", "read"] }
}
```

The response contains `id` — needed for Step 3.

---

### Step 3 — Create a Role and assign the Privilege

**UI:** Security → Roles → Edit → add privileges via checkboxes.

**API — create role:**
```http
POST /service/rest/v1/security/roles
Content-Type: application/json

{
  "name": "maven-reader",
  "description": "Read-only access to Maven releases",
  "privileges": ["<privilege-id>"]
}
```

---

### Step 4 — Assign the Role to a User

**UI:** Users & Roles → Users → Assign Roles button

**API:**
```http
PUT /service/rest/v1/security/users/{userId}/roles
Content-Type: application/json

{
  "roleIds": ["<role-id>"]
}
```

---

## Common Scenarios by Format

### Maven — Read-only for a specific repository

```json
// 1. Content Selector
{ "name": "maven-releases", "expression": "repository == \"maven-hosted\"" }

// 2. Privilege
{ "name": "nx-maven-releases-read", "type": "repository-content-selector",
  "contentSelectorId": "<uuid>", "attrs": { "actions": ["browse", "read"] } }

// 3. Role
{ "name": "maven-developer", "description": "Read Maven releases" }
```

---

### npm — Package publishing (CI/CD)

```json
// 1. Content Selector
{ "name": "npm-all", "expression": "repository == \"npm-hosted\"" }

// 2. Privilege
{ "name": "nx-npm-all-write", "type": "repository-content-selector",
  "contentSelectorId": "<uuid>", "attrs": { "actions": ["browse", "read", "write"] } }

// 3. Role
{ "name": "npm-publisher", "description": "Publish npm packages" }
```

---

### Docker — Read-only for a team namespace

```json
// 1. Content Selector
{ "name": "docker-myteam", "expression": "repository == \"docker-dev\" && path.startsWith(\"/myteam/\")" }

// 2. Privilege
{ "name": "nx-docker-myteam-read", "type": "repository-content-selector",
  "contentSelectorId": "<uuid>", "attrs": { "actions": ["browse", "read"] } }

// 3. Role
{ "name": "docker-consumer-myteam" }
```

---

### PyPI — Upload access for poetry/twine

```json
// 1. Content Selector
{ "name": "pypi-hosted", "expression": "repository == \"pypi-hosted\"" }

// 2. Privilege
{ "name": "nx-pypi-write", "type": "repository-content-selector",
  "contentSelectorId": "<uuid>", "attrs": { "actions": ["browse", "read", "write"] } }

// 3. Role
{ "name": "pypi-publisher" }
```

---

### Helm — Read-only for deployments

```json
// 1. Content Selector
{ "name": "helm-all", "expression": "repository == \"helm-charts\"" }

// 2. Privilege
{ "name": "nx-helm-read", "type": "repository-content-selector",
  "contentSelectorId": "<uuid>", "attrs": { "actions": ["browse", "read"] } }

// 3. Role
{ "name": "helm-deployer" }
```

---

### Conda — Channel read access

```json
// 1. Content Selector
{ "name": "conda-all", "expression": "repository == \"conda-hosted\"" }

// 2. Privilege
{ "name": "nx-conda-read", "type": "repository-content-selector",
  "contentSelectorId": "<uuid>", "attrs": { "actions": ["browse", "read"] } }

// 3. Role
{ "name": "conda-consumer" }
```

---

### Terraform — Provider registry read access

```json
// 1. Content Selector
{ "name": "terraform-all", "expression": "repository == \"terraform-hosted\"" }

// 2. Privilege
{ "name": "nx-terraform-read", "type": "repository-content-selector",
  "contentSelectorId": "<uuid>", "attrs": { "actions": ["browse", "read"] } }

// 3. Role
{ "name": "terraform-consumer" }
```

---

### Universal read-only role (all formats)

```json
// 1. Content Selector
{ "name": "all-artifacts", "expression": "path.startsWith(\"/\")" }

// 2. Privilege
{ "name": "nx-all-read", "type": "repository-content-selector",
  "contentSelectorId": "<uuid>", "attrs": { "actions": ["browse", "read"] } }

// 3. Role
{ "name": "anonymous-reader", "description": "Read all public repos" }
```

---

### Maven — Block SNAPSHOT artifacts

```json
// 1. Content Selector (releases only, no SNAPSHOT)
{ "name": "maven-releases-only", "expression": "repository == \"maven-hosted\" && path.startsWith(\"/org/example/\")" }

// 2. Privilege
{ "name": "nx-maven-no-snapshot", "type": "repository-content-selector",
  "contentSelectorId": "<uuid>", "attrs": { "actions": ["browse", "read"] } }

// 3. Role
{ "name": "maven-release-reader" }
```

---

## Built-in Roles

| Role | Description |
|------|-------------|
| `nx-admin` | Full access to everything |
| `nx-anonymous` | Anonymous user (read-only public repos) |
| `nx-developer` | Developer — read/write access |
| `nx-deployer` | Deployer — upload artifacts |
| `nx-replication` | Replication service account |

**A built-in role carries no privilege of its own.** The five roles exist on a
fresh instance, but their privilege lists are empty: a user assigned
`nx-deployer` and nothing else can read and write nothing. Grant access by
creating a privilege and attaching it to the role (Steps 1–3 above) — that is
the step people miss, and the symptom is a `403` on a user that authenticated
fine.

Built-in roles are ordinary rows in the API: they can be edited and deleted
like any other role, and there is no guard against removing `nx-anonymous`.
Treat them as templates — copy the shape you need into a role of your own
instead of editing the shared ones, so a second team does not inherit or
remove your permissions by accident.

---

## Promotion (staging → production)

`POST /api/v1/promotion/promote` copies artifacts from a staging repository
into the target repository of a promotion rule. It is not an admin-only
endpoint, so the caller's own privileges decide it:

| Check | Meaning |
|-------|---------|
| `browse` on the **source** repository | the caller may see what is promoted out of it |
| `write` on the **target** repository | the caller may put artifacts into it |

A caller without `write` on the target gets `403 Forbidden` and no promotion
request is filed. `nx-admin` passes every check. The rule's own gates (scan
result, path filter, target write policy) still decide *what* is promoted —
they never substitute for this check.

`GET /api/v1/promotion/requests` lists the requests of the rules the caller
can browse on both sides; administrators see all of them, including requests
whose rule has since been deleted.

---

## Access Check Order

When a request is made for an artifact:

```
1. Authentication (JWT Bearer / API Token / Basic Auth)
2. User roles → list of privileges
3. For each privilege of type repository-content-selector:
   a. Fetch associated Content Selector → CEL expression
   b. Evaluate expression against variables (repository, path)
   c. If true → access granted
4. At least one privilege grants access → 200 OK
   No matching privilege → 403 Forbidden
```

---

## Group Repositories and RBAC

A group repository aggregates hosted/proxy members under one URL. RBAC is
evaluated against the group, but the member that finally serves the request is
checked too, so a grant made against the group never unlocks content the
caller does not own in the member.

### Reading through a group (deliberate, Nexus-3-compatible)

**Group-read = all member content readable.** A caller who may read the group
may read every artifact any member of the group serves, including content
the caller could not reach through the member directly. That is the documented
Nexus-3 group semantics and is deliberate, not a bug. The path selector still
applies: it is evaluated against the group's path, and a member refuses a path
the group's routing rule refuses.

This also covers anonymous callers when the group allows anonymous access:
the instance-wide `auth.anonymous_enabled` switch and the group's
`allow_anonymous` flag agree, and member downloads are then served without a
session — the members themselves are never individually anonymous-checked
because the group is the unit of access. Anonymous writes stay rejected
regardless of either switch.

### Writing through a group (member-gated)

**Group-write requires member-write.** When a write/upload is forwarded to the
writable member (the configured `writable_member`, or the first hosted member
in group order), the caller is checked against the **target member repository**
— `CanAccessRepo(ctx, …, targetMember, path, "write")` — and a failed check
answers `403` before anything is forwarded. A privilege granted to the group
alone does not authorise uploads into the member. Grant member-write
privileges (or admin) to anyone who must publish through the group.

This is a deliberate difference from Nexus, which does not allow group
deploys at all: a group that cannot write simply refuses the forward, the
same way the group's "no hosted member" case answers `405`.

### Searching through a group

Component and asset searches scoped with `?repository=<group>` return the
union of the members' items, and privileges granted to the group match those
items exactly as group-read does — a caller with read on the group sees the
members' results, not just the members they could reach directly. The same
group scope applies to anonymous callers when the group allows anonymous access.

Delete through a group is not a write path: the group answers `405` rather
than fanning out, and deletes go through the member repositories directly.

---

## Credentials for package managers

Use a Nexspence API token for automated package-manager and CI/CD traffic. Tokens work as a Bearer credential or as the password in HTTP Basic authentication, can be scoped and expired independently, and can be revoked without changing the user's password. Basic username/password authentication remains supported for clients that require it.

For local accounts authenticating with Basic, the server reuses a successful password verification for up to 60 seconds per node while loading current account status and roles on every request. API tokens avoid password verification entirely and are the recommended credential for high-volume artifact traffic.

## Brute-force Protection

Two independent throttles sit in front of every password check.

**Per-account failed-login backoff.** Five consecutive failures for an account
are free, so a mistyped password never costs anything. After that each further
failure doubles the wait — 1s, 2s, 4s … capped at 15 minutes — and the account's
next attempt is refused with `429` and a `Retry-After` header *before* the
password is hashed, so the attack stops paying for bcrypt. A successful login
clears the count, and a quiet account forgets it after 30 minutes.

The budget is keyed on the account name rather than the client address,
deliberately: an address is only as trustworthy as `http.trusted_proxies`, and
an attacker rotating addresses still spends the same budget. It applies at every
place credentials are accepted — `/api/v1/login`, Basic auth on `/repository/…`
and `/v2/…`, and the API middleware — so moving the guessing to another endpoint
does not buy a fresh allowance. When Redis is enabled the count is shared across
HA nodes, so spreading attempts over servers does not multiply it.

Failed credentials are logged wherever they occur, including on the paths that
fall through to anonymous access; previously those left no trace at all.

**Request rate limit.** `auth.rate_limit_enabled` (on by default) additionally
buckets requests per authenticated user, or per client address for anonymous
calls. It is coarser and complements, rather than replaces, the per-account
backoff above.

The limiter runs *behind* authentication, because the user it buckets on is
the one the authentication middleware puts in the request context. Requests
without an identity — the login route, the OIDC/SAML flows, the Docker token
endpoint — are counted per client address.

Two routes are deliberately outside the limit: the health probes
(`/healthz`, `/readyz`), because a probe answered with 429 marks the pod
unready and takes the instance out of service, and the frontend fallback,
which serves the SPA's static files.

`auth.rate_limit_rps` (50) and `auth.rate_limit_burst` (100) set the rate and
the burst size. The Helm chart exposes all three as `config.rateLimitEnabled`,
`config.rateLimitRps` and `config.rateLimitBurst`.

---

## Anonymous Access

Two switches must agree before an unauthenticated request is served:

| Switch | Scope | Default |
|---|---|---|
| `auth.anonymous_enabled` | whole instance | `true` |
| repository `allow_anonymous` | one repository | `false` |

Setting `auth.anonymous_enabled: false` refuses every unauthenticated read
regardless of how individual repositories are configured — repository listings,
browse trees, component and asset listings, artifact downloads, and anonymous
tokens from the Docker token endpoint. Anonymous writes are never allowed by
either switch.

### Browsing without signing in

The web UI follows the same two switches. A visitor with no session lands on
Repositories, Browse and Search rather than a login wall, and sees exactly the
repositories both switches agree on — an empty list when the instance-wide
switch is off, or when no repository sets `allow_anonymous`. The sidebar offers
a Sign in link in place of the user pill, and every other page (Users, Cleanup
Policies, System Admin, Security, Audit Log) still redirects to `/login`.

The endpoints behind those three pages accept an unauthenticated caller and let
RBAC decide: repository list and get, the browse trees, component and asset
reads, and search. A repository the caller may not see answers `404`, not
`401` or `403`, so its name stays unguessable. Everything else — writes,
deletes, `/api/v1/me`, tokens, scan results, and the whole admin surface —
still requires a token.

The UI asks for that signed-in-only data (blob-store names, repository quota,
the caller's privileges, scan results) only while a session exists, and offers
promotion and bulk selection only then. A `401` is treated as an expired
session — clearing it and returning to `/login` — only when the request
carried a token; a visitor who never had one is left on the page.

The Docker `/v2/` handshake itself is unconditional: an unauthenticated ping
always answers `401` with a `Bearer` challenge pointing at `/v2/token`.
Clients with credentials trade them there for a user token (this is the
request `docker login` verifies); without credentials the endpoint issues an
anonymous token — carrying no identity, so per-repository RBAC still decides
every read — or refuses it entirely when `auth.anonymous_enabled` is off.

---

## LDAP External Role Mapping

LDAP-backed Basic authentication checks the directory on every request by default. To reduce LDAP load for package-manager downloads, set `ldap.basic_auth_cache_ttl` to a duration from `1s` to `1m`; `0s` (the default) disables this cache and keeps password changes, lockouts, and group changes immediately visible. With caching enabled, successful LDAP credentials can remain accepted for up to the configured TTL after a password change or directory lockout, and LDAP-derived profile and role updates are refreshed when the entry expires. Nexspence still reloads the local user record on every request, so local account disablement and current local authorization state are checked immediately.

```yaml
ldap:
  basic_auth_cache_ttl: 30s
```

On every LDAP login, Nexspence automatically syncs the user's roles from their LDAP group memberships (REPLACE semantics — existing roles are fully replaced each time).

### Mapping strategies (all three applied in order)

| Priority | Strategy | Config |
|----------|----------|--------|
| 1 | `admin_group` → `nx-admin` | `ldap.admin_group` |
| 2 | Explicit group → role mapping | `ldap.role_mappings` |
| 3 | Group name equals role name | automatic |

### Configuration

```yaml
ldap:
  enabled: true
  admin_group: "nexus-administrators"   # plain CN or full DN
  role_mappings:
    "dev-team":  "developers"   # LDAP group → Nexspence role name
    "qa-team":   "testers"
    "ops-group": "operators"
```

### Behavior

- Roles are assigned via `SetUserRoles` (REPLACE): on each login, the user's role list is fully recomputed from their current LDAP groups.
- If an LDAP group is not matched by any strategy, it is silently ignored (no new roles are created).
- `admin_group` accepts both plain CN (`"nexus-administrators"`) and full DN (`"CN=nexus-administrators,OU=Groups,DC=example,DC=com"`) — the first RDN is compared case-insensitively.
- Role sync failure does not block login (best-effort, error is logged).

---

## Troubleshooting

| Problem | Cause | Solution |
|---------|-------|----------|
| 403 when reading an artifact | No privilege whose Content Selector matches the request | Check the expression — it must be one of the three supported shapes, with the `repository` name and `path` prefix spelled exactly as the request carries them |
| Content Selector has no effect | Incorrect CEL expression | `GET /service/rest/v1/security/content-selectors` — verify the `expression` field |
| Role assigned but no access | Privilege not attached to the Role | `PUT /roles/{id}` with the privilege IDs in `privileges` — a role with an empty privilege list grants nothing |
| 403 on every request for a user with a role | The role carries no privilege | Built-in roles ship empty; attach a privilege to the role (Steps 1–3) |
| Docker pull denied | Docker uses `/v2/...` paths | The `/v2/` prefix is stripped before matching — use `path.startsWith("/myteam/")`, not `/v2/myteam/` |
| "No content selectors defined" in UI | A Content Selector must exist before creating a Privilege | Security → Content Selectors → New Selector |
| Conda install fails with 403 | Channel path not matching CEL expression | Verify `repository` and `path` in the selector |
| Terraform init fails with 403 | Provider source path not matching selector | Narrow by `repository == "<name>"` |
