# Nexspence — Deployment Guide

## Download

All releases — Docker images, `docker-compose.yml`, `config.yaml.example` — are at:

**[github.com/nexspence/nexspence/releases](https://github.com/nexspence/nexspence/releases)**

Download `docker-compose.yml` and `config.yaml.example` from the latest release, then follow the relevant section below.

---

## Docker Compose — Standard

```bash
# 1. Download files from the latest release:
#    https://github.com/nexspence/nexspence/releases/latest
#    → docker-compose.yml
#    → config.yaml.example  (rename to config.yaml and edit)

cp config.yaml.example config.yaml

# 2. Edit config.yaml — change at minimum:
#      auth.jwt_secret        (min 32 characters)
#      bootstrap.admin_password

# 3. Start PostgreSQL + Nexspence (auto-migrates schema on first run)
docker compose up -d

# 4. Verify
docker compose ps
docker compose logs -f nexspence
```

| Service | URL | Default credentials |
|---------|-----|---------------------|
| Web UI & REST API | http://localhost:8081 | `admin` / `admin123` |
| Docker / OCI registry | http://localhost:8081/v2/ | same credentials |
| PostgreSQL | localhost:5437 | `nexspence` / `nexspence` |

> Change the admin password immediately after first login via **Admin → Security → Users**.

## Testing the latest main-branch image

Every merge to `main` publishes a multi-architecture image to GHCR with two tags: `main` and the short commit SHA. These tags track development builds; they do not move `latest`, which remains the latest versioned release.

```bash
docker pull ghcr.io/nexspence/nexspence:main
# Pin a specific main commit instead of following the branch:
docker pull ghcr.io/nexspence/nexspence:<short-commit-sha>
```

Use the versioned release image (or `latest`) for production deployments.

---

## Docker Compose — With MinIO (S3)

MinIO is included in `docker-compose.yml` as an optional profile:

```bash
# Start with MinIO as the default blob store
NEXSPENCE_STORAGE_DEFAULT_TYPE=s3 \
  docker compose up -d

# MinIO S3 API:    http://localhost:9000
# MinIO console:   http://localhost:9001  (minioadmin / minioadmin)
# Nexspence UI:    http://localhost:8081
```

---

## Docker Compose — HA Cluster

`docker-compose.ha.yml` (included in the release) runs 2 Nexspence nodes, nginx (`least_conn` load balancer), Redis, MinIO, and PostgreSQL. All nodes are stateless — shared state lives in PostgreSQL, Redis, and S3.

```bash
# Download docker-compose.ha.yml from the latest release, then:
docker compose -f docker-compose.ha.yml up -d

# Load balancer:  http://localhost:8080
# 2 x Nexspence + nginx LB + Redis + MinIO + PostgreSQL
```

Enable Redis in `config.yaml` for each node:

```yaml
redis:
  enabled: true
  addr: "redis:6379"
  password: ""
  db: 0
```

See [docs/ha-setup.md](ha-setup.md) for the full HA guide including Kubernetes probe examples.

---

## Docker Compose — With Keycloak SSO

Starts a pre-configured Keycloak dev instance with the `nexspence` realm imported. "Sign in with Keycloak" appears on the login page automatically.

```bash
OIDC_ENABLED=true \
  docker compose --profile keycloak up -d

# Nexspence UI:    http://localhost:8081  (admin / admin123)
# Keycloak admin:  http://localhost:8180  (admin / admin)
# Test SSO user:   testuser / testpass (mapped to nx-admin role)
```

See [docs/oidc-setup.md](oidc-setup.md) for manual OIDC config and all supported providers (Keycloak, Google, Entra ID, Okta).

---

## Native Install (no Docker)

Run Nexspence directly on Linux (`.deb`/`.rpm`), macOS, or Windows with systemd /
launchd / Windows-service integration. The single binary embeds the web UI and requires
only an external PostgreSQL. See the full guide — including reverse-proxy and multi-node
load-balancer configs — in [install-local.md](install-local.md).

---

## Kubernetes (Helm)

```bash
helm install nexspence \
  deploy/helm/nexspence \
  -f deploy/helm/nexspence/values-examples/nginx.yaml \
  --set config.jwtSecret="$(openssl rand -hex 32)" \
  --set config.adminPassword="changeme" \
  --namespace nexspence \
  --create-namespace
```

> `config.jwtSecret` is optional — when omitted, the chart auto-generates a unique random secret on first install and persists it across upgrades. Set it explicitly only to pin a known value or share it across clusters.

Five networking options (nginx, Traefik, Cilium ingress, Istio Gateway, Cilium Gateway API), external PostgreSQL, S3 or Azure blob storage, and HPA — see [deploy/helm/nexspence/README.md](../deploy/helm/nexspence/README.md). For AKS with Azure Blob Storage, use the [Workload Identity guide](azure-workload-identity.md).

---

## Image scanning (Trivy)

Image scanning is not included. Nexspence ships no scanner binary; to scan
Docker and OCI images you supply Trivy yourself — see [scanning.md](scanning.md)
for the complete per-deployment procedure (Helm: `scanning.enabled: true`;
compose: `docker compose --profile scanning up -d` with
`NEXSPENCE_SCAN_TRIVY_ENABLED=true`). Scanning of Maven/npm/PyPI/Cargo packages
uses OSV.dev and works with nothing installed.

---

## Configuration Reference

`config.yaml` is the primary configuration file. Every key can be overridden via an environment variable using the pattern `NEXSPENCE_<SECTION>_<KEY>` (uppercase, underscore-separated).

| Key | Default | Description |
|-----|---------|-------------|
| `http.addr` | `:8081` | Listen address |
| `http.base_url` | `http://localhost:8081` | Public URL used in download links |
| `http.trusted_proxies` | `[]` | Peers (IPs/CIDRs) whose `X-Forwarded-For` is believed, and — for a request that actually came from one of them — whose `X-Forwarded-Host` and `X-Forwarded-Proto` are believed too. The latter is what makes an absolute link (npm's `dist.tarball`) name the host and scheme the client reached instead of the one in `http.base_url`. Empty trusts nobody, so the audit log and rate limiter see the real peer and the public URL is `http.base_url` alone. Set it to your reverse proxy when you run behind one; `["*"]` trusts every hop. |
| `http.csp` | `""` | Content-Security-Policy for UI/API responses. Empty uses the built-in policy; `"off"` omits the header. Artifact paths (`/repository/`, `/v2/`) always carry a `sandbox allow-downloads allow-modals` policy instead — they are not exempt from CSP, and the setting does not apply to them. |
| `http.cors_origins` | `[]` | Origins allowed to read API responses from a browser. Empty sends no CORS header — correct when the bundled UI shares this origin. `["*"]` lets any site read responses; opt in only for a public instance. |
| `terraform.signing_key` | `""` | Path to an armored OpenPGP private key that signs the checksum document of a hosted Terraform provider version. The Terraform client installs a provider only when it can verify that signature against the key the registry publishes, so without this setting a hosted provider cannot be installed through the registry protocol. A path that names a file that cannot be read or parsed stops the instance from starting. Generate it with `gpg --quick-generate-key` and export it with `gpg --armor --export-secret-keys`; see [the Terraform guide](guides/terraform.md). |
| `database.dsn` | `postgres://nexspence:nexspence@localhost:5437/nexspence` | PostgreSQL connection string |
| `storage.default_type` | `local` | `local`, `s3` or `azure`. Anything else is refused at startup — a typo used to fall back to `local` while the configured bucket or container stayed empty. Switching this on an installation that already holds blobs needs a migration — see [Switching an existing installation to Azure](#switching-an-existing-installation-to-azure). |
| `storage.local.base_path` | `./data/blobs` | Filesystem path for the default local blob store. Additional local stores created in the UI must live under this directory — on Kubernetes it is the blob PVC (`storage.local.mountPath`); a path outside it lands on the read-only container root. |
| `storage.s3.bucket` | — | S3 bucket name (required when type=s3) |
| `storage.s3.endpoint` | — | S3 endpoint URL (e.g. `http://minio:9000`) |
| `storage.s3.force_path_style` | `true` | Required for MinIO / non-AWS S3 |
| `storage.s3.skip_tls_verify` | `false` | Accept the endpoint's TLS certificate without verifying it. For an on-prem S3 behind a private CA whose root you cannot install into the container's trust store; the connection carries the credentials and every blob, so prefer trusting the CA. Per-blob-store stores set the same thing with `skip_tls_verify` in their config (System Admin → Blob Stores → *Skip TLS certificate verification*). |
| `storage.azure.container` | — | Azure blob container (required when type=azure); must already exist |
| `storage.azure.account_name` | — | Storage account; pair with `account_key`, or leave credentials empty for Entra ID |
| `storage.azure.account_key` | — | Shared key (enables presigning). Env: `NEXSPENCE_STORAGE_AZURE_ACCOUNT_KEY` |
| `storage.azure.connection_string` | — | Wins over account name/key/SAS. Env: `NEXSPENCE_STORAGE_AZURE_CONNECTION_STRING` |
| `storage.azure.sas_token` | — | Pre-generated SAS; disables presigning |
| `storage.azure.endpoint` | — | Optional custom endpoint (Azurite). Empty uses `https://<account>.blob.core.windows.net` |
| `storage.azure.skip_tls_verify` | `false` | Same meaning as the S3 option, for an emulator / private CA |
| `auth.jwt_secret` | — | JWT signing key. **From source / native install: set this (min 32 chars) before production.** The Docker image and Helm chart auto-generate a unique secret when it is unset. |
| `auth.encryption_key` | — | Optional base64 32-byte key for replication credentials (decouples them from `jwt_secret`; existing rows are re-encrypted automatically at startup). Generate: `openssl rand -base64 32` |
| `auth.jwt_expiry_hours` | `24` | JWT token lifetime |
| `auth.password_min_length` | `8` | Minimum length enforced on every locally-set password (user creation, self-service change in the profile modal, admin reset). The UI mirrors the value from `/api/v1/auth/config` so the forms state the rule, but the service layer is what enforces it. LDAP / OIDC / SAML accounts have no local password and are excluded. |
| `auth.anonymous_enabled` | `true` | Instance-wide switch for unauthenticated reads. `false` refuses them everywhere, overriding any repository's `allow_anonymous`. |
| `auth.token_max_days` | `180` | Maximum lifetime for user API tokens (`nxs_*`) |
| `auth.require_api_token_for_basic_auth` | `false` | Answer HTTP Basic auth on the artifact endpoints (`/repository/*`, `/v2/*`) with an API token only. A real LDAP or local password is refused there with a 401 that names the token prefix instead of being verified, so it can never end up in a `~/.m2/settings.xml`, a `.npmrc`, a `docker login` or a CI secret. The Web UI and the management API keep accepting the real password, because that is where a user creates and revokes the tokens. A client that sent a token which was refused (expired, revoked, unknown) gets a separate message — "invalid or expired token" — so a stale token is not mistaken for a missing one. The 401 reaches the client, but a CLI may rewrite it: the server log is the reliable channel. Env: `NEXSPENCE_AUTH_REQUIRE_API_TOKEN_FOR_BASIC_AUTH` |
| `outbound.allowed_internal_cidrs` | `[]` | Internal ranges the SSRF guard may reach for proxy, webhook and replication targets. Empty refuses every loopback/private/link-local/CGNAT address. |
| `proxy.http_proxy` / `proxy.https_proxy` / `proxy.socks5_proxy` / `proxy.no_proxy` | `""` | Instance-wide outbound proxy, used by every proxy repository that sets no proxy fields of its own. The overlay is per key. `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` are the fallback and apply only when the instance sets no proxy URL and no `no_proxy` and the repository sets no proxy field of its own (a URL, a bypass list or credentials). See [Outbound proxy defaults](#outbound-proxy-defaults). |
| `proxy.username` / `proxy.password` | `""` | Credentials for the instance-wide outbound proxy above. They apply only when a proxy URL is configured — without one they authenticate nothing, and the API does not report them. The password is never returned by the API — only a `password_set` marker. |
| `auth.rate_limit_enabled` | `true` | Token-bucket throttle per user (per client address when anonymous). Turning it off leaves `/api/v1/login` unmetered. |
| `auth.rate_limit_rps` / `auth.rate_limit_burst` | `50` / `100` | Sustained rate and burst for the above |
| `bootstrap.enabled` | `true` | Create the admin account on start. Set to `false` once real accounts exist to stop keeping admin credentials in the config — see [Removing the bootstrap admin credentials](#removing-the-bootstrap-admin-credentials). |
| `bootstrap.admin_password` | `admin123` | Auto-created admin password — **change this** |
| `scan.trivy.enabled` | `false` | Image scanning switch. Requires a Trivy binary you supply — see [scanning.md](scanning.md). |
| `scan.trivy.bin` | `trivy` | Path to the Trivy binary, or a name resolved through `PATH` |
| `cleanup.default_schedule` | `0 2 * * *` | Default cron for cleanup policies |
| `audit.retention_days` | `90` | Audit log partition retention |
| `metrics.public` | `false` | Serve `GET /metrics` without authentication. Default requires a Bearer token; see [Prometheus](#prometheus). |
| `redis.enabled` | `false` | Enable Redis (required for HA) |
| `redis.addr` | `localhost:6379` | Redis address |

---

## Switching an existing installation to Azure

Setting `storage.default_type: azure` does not move any blobs. On start Nexspence reconciles the two seed blob stores — `default` and `docker` — onto the configured container, so that no local store silently keeps capturing writes. That reconciliation only touches a seed store that is still untouched and empty.

If either store already holds data, is assigned to a repository, or was edited by hand, **the server refuses to start**:

```
azure blob store sync failed: refusing automatic Azure blob-store target change
for "default" is already used or referenced; create a new store and use the
blob-store migration endpoint for repositories that need to move
```

The same refusal applies with `"default" has an individual configuration or a different storage target` when the store was given a custom path, a quota, or already points somewhere else.

This is deliberate. Repointing a store that holds blobs would leave every existing asset row naming a container that does not have the bytes — reads would come back empty and deletes would silently miss. Move the data explicitly instead:

1. Start the server again with the previous `storage.default_type` so it comes up.
2. Create a new blob store of type `azure` — System Admin → Blob Stores → Create, or `POST /service/rest/v1/blobstores/azure`.
3. Migrate each repository onto it: `POST /api/v1/repositories/<repo>/migrate-blob-store` with `{"targetStoreId": "<new-store-id>"}`. Follow progress via `GET /api/v1/repositories/<repo>/blob-store-migration`.
4. Once no repository references the old seed stores and they are empty, set `storage.default_type: azure`.

A fresh install is unaffected: its seed stores are empty, so they are converted on the first start.

Changing only the credential of a store that already points at the same container (for example rotating an account key, or moving from an account key to workload identity) is **not** a target change and is applied automatically on start.

---

## Removing the bootstrap admin credentials

On every start Nexspence creates the `bootstrap.admin_username` account if it is missing. That is what gives a fresh install someone to log in as — but it also means the admin username and password sit in the config file for the life of the deployment, long after real accounts exist.

To take them out, turn the bootstrap off:

```yaml
bootstrap:
  enabled: false
```

The four `admin_*` keys can then be deleted. Existing accounts — including the admin — are left exactly as they are; bootstrap never overwrites a password that has been set.

Two things to know:

- **Do this only after the admin password has been set** (first login, or any rotation in the UI / over the API). A freshly migrated database seeds the admin row with a placeholder hash that no password matches, so disabling bootstrap before that leaves nobody able to log in. The server logs a warning at startup when it detects exactly this.
- **Deleting the `bootstrap` block on its own is not enough.** The shipped defaults (`admin` / `admin123`) apply to any key you omit, and the startup security check then refuses to boot on the default password. `enabled: false` is what makes omitting the rest safe.

Under Kubernetes the same switch is `config.bootstrapEnabled: false` in the Helm values, which also lets you drop `adminPassword` from the chart's Secret. Setting it through the environment works too: `NEXSPENCE_BOOTSTRAP_ENABLED=false`.

To remove the local bootstrap account as well, first sign in with another administrator account (for example a Keycloak/OIDC account with the `nx-admin` role) and verify that it can manage users. Set `bootstrap.enabled: false` and restart to apply it, then delete the local account under Administration → Users. You cannot delete your own account from the UI; sign in as the other administrator first. If bootstrap remains enabled, deleting its configured `bootstrap.admin_username` account only removes it until the next server start, when it is created again.

If you would rather keep the bootstrap on but stop storing the password in the file, leave `enabled: true` and pass it as `NEXSPENCE_BOOTSTRAP_ADMIN_PASSWORD` instead.

---

## Prometheus

Nexspence exposes the Prometheus text format at `GET /metrics`, on the same listener as the API.

That shared listener is why the endpoint requires a Bearer token by default: an anonymous scrape publishes install size, artifact and download counts and the Go runtime fingerprint to anyone who can reach the instance.

**Authenticated scrape (default).** Create a user token in the UI (Profile → Tokens) and hand it to Prometheus:

```yaml
scrape_configs:
  - job_name: nexspence
    authorization:
      type: Bearer
      credentials: nxs_...
    static_configs:
      - targets: ["nexspence:8081"]
```

With a `ServiceMonitor`, put the token in a Secret instead:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: nexspence
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: nexspence
  endpoints:
    - port: http
      path: /metrics
      interval: 30s
      authorization:
        type: Bearer
        credentials:
          name: nexspence-metrics-token   # Secret with key `token` = nxs_...
          key: token
```

**Anonymous scrape.** When the listener is only reachable from a trusted network — a cluster-internal `Service`, a localhost bind, or a reverse proxy that blocks `/metrics` from outside — a scrape token is just one more secret to rotate. Turn it off:

```yaml
metrics:
  public: true
```

or `NEXSPENCE_METRICS_PUBLIC=true`, or `--set config.metricsPublic=true` for the Helm chart. The `authorization:` block then drops out of the scrape config.

The endpoint serves `nexspence_requests_total`, `nexspence_request_duration_seconds`, `nexspence_artifacts_total`, `nexspence_bytes_stored_bytes`, `nexspence_downloads_total`, `nexspence_goroutines` and `nexspence_memory_alloc_bytes`, plus the standard Go and process collectors. `/healthz` and `/readyz` are always unauthenticated and are the right targets for probes.

### Upstream connection and request limits

`proxy.max_conns_per_host` bounds TCP connections per upstream host and transport
(default 64). HTTP/2 multiplexes streams on a connection, so this setting does
not bound concurrent requests. `ForceAttemptHTTP2` remains enabled on both direct
and explicit proxy transports; both retain up to 32 idle connections per host.

`proxy.max_inflight_per_host` bounds simultaneous upstream requests per normalized
host (default 32), independently of HTTP/1.1 or HTTP/2. Direct and per-repository
proxy clients share the same process-local semaphore; a slot is released when
the response body is closed. Requests waiting for a slot respect cancellation.
Replicas enforce these limits independently. Both settings are startup-only;
**0 means the default, not unlimited**, and negative values are rejected.

```yaml
proxy:
  max_conns_per_host: 64
  max_inflight_per_host: 32
```

Environment overrides are `NEXSPENCE_PROXY_MAX_CONNS_PER_HOST` and
`NEXSPENCE_PROXY_MAX_INFLIGHT_PER_HOST`. With Helm, use
`config.proxy.maxConnsPerHost` and `config.proxy.maxInflightPerHost`.

### Outbound proxy defaults

`proxy.http_proxy`, `proxy.https_proxy`, `proxy.socks5_proxy` and `proxy.no_proxy`
are the instance-wide outbound proxy — the proxy every **proxy repository** fetches
its upstream through, unless that repository sets proxy fields of its own.
`proxy.username` and `proxy.password` are the credentials for it.

```yaml
proxy:
  http_proxy: "http://proxy.internal:3128"
  https_proxy: ""
  socks5_proxy: ""
  no_proxy: "localhost,.internal.example.com"
  username: ""
  password: ""
```

Environment overrides are `NEXSPENCE_PROXY_HTTP_PROXY`,
`NEXSPENCE_PROXY_HTTPS_PROXY`, `NEXSPENCE_PROXY_SOCKS5_PROXY`,
`NEXSPENCE_PROXY_NO_PROXY`, `NEXSPENCE_PROXY_USERNAME` and
`NEXSPENCE_PROXY_PASSWORD`.

The overlay is **per key**: a repository that sets only `http_proxy` still
inherits `no_proxy` from the instance default, and a repository that sets
nothing inherits all of it. `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` from the
environment are the last fallback — they apply only when the instance sets no
proxy URL and no `no_proxy` and the repository sets no proxy field of its own
(a URL, a bypass list or credentials). Instance credentials alone do not switch
the fallback off: without a proxy URL they authenticate nothing. Only then do
the repositories use the client that reads those environment variables, so the
traffic may still go through a proxy. `proxy.no_proxy` on its own is not a
proxy: a bypass list routes nothing, and it switches that fallback off as
well, so the traffic goes out directly.

In the GUI (**Repositories → Outbound proxy**) an empty field means *inherit*:
the fields stay empty on purpose, so the repository keeps following the
instance default instead of pinning a copy of it. The section states the
effective instance default ("Server default: …", or "none (no proxy URL
configured)", with the bypass list on a line of its own), and the repository
list carries a **Proxy source** column that says where each repository's proxy
comes from:

| Source | Meaning |
|---|---|
| `custom` | the repository sets at least one proxy field of its own |
| `default` | the repository sets none, and the instance has a proxy URL |
| `direct` | the repository sets none, and the instance has no proxy URL but a `no_proxy` bypass list — the bypass list switches the environment fallback off, so the traffic goes out directly |
| `environment` | the repository sets none, and the instance has neither a proxy URL nor a `no_proxy` list — the environment variables decide |

The instance default is read-only: it is a configuration setting of the
installation, not a per-repository one. The password is never shown and never
leaves the server — the API reports `password_set` for the instance default and
`proxy_password_set` for a repository, a boolean instead of the secret.
