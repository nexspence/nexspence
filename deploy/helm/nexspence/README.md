# Nexspence Helm Chart

Nexspence — open-source universal artifact repository manager (Nexus OSS alternative).

## Requirements

- Helm 3.x
- Kubernetes >= 1.26
- PersistentVolume provisioner (for local blob storage), S3-compatible storage, or Azure Blob Storage

---

## Install from GHCR (OCI) — recommended

Each release publishes the chart as an OCI artifact to GitHub Packages, so you can
install it directly without downloading anything:

```bash
helm install nexspence oci://ghcr.io/nexspence/charts/nexspence \
  --version 1.19.2 \
  -f https://raw.githubusercontent.com/nexspence/nexspence/main/deploy/helm/nexspence/values-examples/nginx.yaml \
  --namespace nexspence --create-namespace
```

`config.jwtSecret` is auto-generated when omitted (see the JWT note below). Pin a
specific chart version with `--version` (omit it to pull the latest). Browse versions:
**[ghcr.io/nexspence/charts/nexspence](https://github.com/nexspence/nexspence/pkgs/container/charts%2Fnexspence)**.

---

## Install from a release bundle

Download the `nexspence-run-essentials-vX.Y.Z.zip` from the latest release and extract it:
**[github.com/nexspence/nexspence/releases](https://github.com/nexspence/nexspence/releases)**

The Helm chart is at `deploy/helm/nexspence/` inside the extracted directory.

Then install with exactly one of the networking options below. The chart
bundles a single-replica PostgreSQL from the official `postgres` image — no
sub-chart download is required.

> **JWT secret:** `config.jwtSecret` is optional. When omitted, the chart auto-generates a unique random secret on first install and reuses it across upgrades (via a `lookup` of the existing Secret). Point `config.jwtSecretExistingSecret` at a Secret you already have instead — the chart then neither generates nor stores the key. Bootstrap admin (`config.adminExistingSecret`) and the OIDC cookie key (`oidc.cookieKeyExistingSecret`) are the same, and `config.bootstrapEnabled=false` keeps the admin credentials out of the Secret entirely. See `values-examples/existing-secrets.yaml`. `--set config.jwtSecret=...` is only needed to pin a known value or share it across clusters.

> **Rendering without a cluster:** the reuse above is a `lookup`, which only a real install/upgrade can answer, so under `helm template` (Argo CD included) every render mints a new JWT secret and cookie key. Use the existing-Secret options there.

### nginx ingress-controller

```bash
helm install nexspence \
  deploy/helm/nexspence \
  -f deploy/helm/nexspence/values-examples/nginx.yaml \
  --set config.jwtSecret="$(openssl rand -hex 32)" \
  --set config.adminPassword="changeme" \
  --namespace nexspence \
  --create-namespace
```

### Traefik (HTTPS via websecure entrypoint)

```bash
# TLS secret: nexspence-tls
helm install nexspence \
  deploy/helm/nexspence \
  -f deploy/helm/nexspence/values-examples/traefik.yaml \
  --set config.jwtSecret="$(openssl rand -hex 32)" \
  --set config.adminPassword="changeme" \
  --namespace nexspence \
  --create-namespace
```

### Cilium ingress-controller (>= 1.12)

```bash
# Requires: Cilium >= 1.12 with ingress controller enabled
helm install nexspence \
  deploy/helm/nexspence \
  -f deploy/helm/nexspence/values-examples/cilium-ingress.yaml \
  --set config.jwtSecret="$(openssl rand -hex 32)" \
  --set config.adminPassword="changeme" \
  --namespace nexspence \
  --create-namespace
```

### Istio Gateway + VirtualService

```bash
# Requires: istioctl install --set profile=default
helm install nexspence \
  deploy/helm/nexspence \
  -f deploy/helm/nexspence/values-examples/istio-gateway.yaml \
  --set config.jwtSecret="$(openssl rand -hex 32)" \
  --set config.adminPassword="changeme" \
  --namespace nexspence \
  --create-namespace
```

To attach the VirtualService to a Gateway that already exists, set
`gateway.istio.existingGateway` (`name` or `namespace/name`). The chart then does not create a Gateway. `gatewaySelector` is only the workload labels on a chart-created Gateway (`spec.selector`), not a Gateway CR name.
```yaml
gateway:
  istio:
    enabled: true
    existingGateway: istio-system/istio-ingressgateway
    hosts:
      - nexspence.example.com
```

See `values-examples/istio-existing-gateway.yaml`.

### Cilium K8s Gateway API (>= 1.14)

```bash
# Requires: Cilium >= 1.14, Gateway API CRDs installed
helm install nexspence \
  deploy/helm/nexspence \
  -f deploy/helm/nexspence/values-examples/cilium-gateway.yaml \
  --set config.jwtSecret="$(openssl rand -hex 32)" \
  --set config.adminPassword="changeme" \
  --namespace nexspence \
  --create-namespace
```

---

## External PostgreSQL

The bundled database is a single-replica convenience instance (official
`docker.io/library/postgres` image). It is not highly available and ships
without replication, backups, or a PodDisruptionBudget. For production,
disable it and point at CloudNativePG, RDS, or another managed Postgres:

```bash
helm install nexspence \
  deploy/helm/nexspence \
  --set postgresql.enabled=false \
  --set externalDatabase.dsn="postgres://user:pass@pg-host:5432/nexspence" \
  -f deploy/helm/nexspence/values-examples/nginx.yaml \
  --namespace nexspence \
  --create-namespace
```

To keep the DSN out of values, put it in a Secret and set
`externalDatabase.existingSecret` (key `dsn` by default, override with
`existingSecretKey`). The bundled chart can likewise take
`postgresql.auth.existingSecret` / `existingSecretPasswordKey` instead of
`postgresql.auth.password`.

### Rotate the bundled PostgreSQL password

`POSTGRES_PASSWORD` is only applied by the official image while `initdb`
initializes an empty data directory. Changing `postgresql.auth.password` or
the referenced Secret later does not change the database role by itself.
Rotate the role first in the running pod:

```bash
kubectl exec -it -n nexspence statefulset/nexspence-postgres -- \
  psql -U nexspence -d postgres
# In psql, use \password nexspence and enter the new password twice.
```

Then update `postgresql.auth.password` with `helm upgrade`, or update the key
in `postgresql.auth.existingSecret`. Helm rolls the application automatically
for the chart-managed password. After changing an existing Secret, restart it
explicitly so the environment variable is refreshed:

```bash
kubectl rollout restart -n nexspence deployment/nexspence
```

---

## Upstream limits

The chart forwards these startup settings through its ConfigMap:

| Helm value | Application key | Default | Meaning |
| --- | --- | --- | --- |
| `config.proxy.maxConnsPerHost` | `proxy.max_conns_per_host` | `64` | TCP connections per upstream host and transport; HTTP/2 streams share connections |
| `config.proxy.maxInflightPerHost` | `proxy.max_inflight_per_host` | `32` | Concurrent upstream requests per host across direct and proxy clients, for HTTP/1.1 and HTTP/2 |

For both values, **0 selects the default, not unlimited**; negative values are
rejected. Limits apply independently per pod. For example:

```yaml
config:
  proxy:
    maxConnsPerHost: 64
    maxInflightPerHost: 16
```

---

## Adding further local blob stores

The chart mounts the blob PVC at `storage.local.mountPath` (default `/blobs`)
and the container root filesystem is otherwise read-only. Additional local blob
stores created in the UI must use a path under that mount; a path such as
`/app/data/blobs/<name>` lands on the read-only root and the first upload
fails.

---

## S3 / MinIO Blob Store

Set `storage.type=s3` and provide bucket + endpoint. Use this
for any multi-replica deployment — a single `ReadWriteOnce` PVC does not scale
horizontally.

```bash
helm install nexspence \
  deploy/helm/nexspence \
  --set storage.type=s3 \
  --set storage.s3.endpoint="https://minio.example.com" \
  --set storage.s3.bucket="nexspence-blobs" \
  --set storage.s3.accessKey="minio" \
  --set storage.s3.secretKey="minio123" \
  -f deploy/helm/nexspence/values-examples/nginx.yaml \
  --namespace nexspence \
  --create-namespace
```

---

## Azure Blob Storage

Set `storage.type=azure` and provide an existing container. Use this
for any multi-replica deployment — a single `ReadWriteOnce` PVC does not scale
horizontally. Exactly one credential path is required: account key,
connection string, SAS token, or the pod's Entra ID identity (leave every
credential empty and set `serviceAccount.annotations` for workload identity).

```bash
helm install nexspence \
  deploy/helm/nexspence \
  --set storage.type=azure \
  --set storage.azure.container="nexspence-blobs" \
  --set storage.azure.accountName="mystorage" \
  --set storage.azure.accountKey="..." \
  -f deploy/helm/nexspence/values-examples/nginx.yaml \
  --namespace nexspence \
  --create-namespace
```

Prefer an existing Secret over putting the key in values:

```yaml
storage:
  type: azure
  azure:
    container: nexspence-blobs
    accountName: mystorage
    existingSecret: nexspence-azure
    existingSecretKind: accountKey   # or connectionString / sasToken
    existingSecretKey: account-key
```

### AKS Workload Identity (recommended for Azure)

For AKS, use a user-assigned managed identity and leave all Azure credential
values empty. The chart already supports the required ServiceAccount
annotations and pod label. Start with
[the ready-to-render example](values-examples/azure-workload-identity.yaml)
and follow the complete [AKS Workload Identity guide](../../../docs/azure-workload-identity.md).
The identity needs `Storage Blob Data Contributor` on the container. Add
`Storage Blob Delegator` on the storage account when Nexspence must generate
user-delegation SAS URLs; the container data role alone does not grant that
account-level action.

---

## Docker Subdomain Connector

Serves each Docker repository on its own hostname, so clients can
`docker pull myrepo.example.com/alpine` instead of
`docker pull nexspence.example.com:8081/repository/myrepo/alpine`. See
[docs/docker-subdomain-connector.md](../../../docs/docker-subdomain-connector.md)
for the full picture.

```bash
helm install nexspence \
  deploy/helm/nexspence \
  --set config.docker.subdomainConnector.enabled=true \
  --set config.docker.subdomainConnector.baseDomain="nexspence.example.com" \
  --namespace nexspence
```

Two things the chart cannot do for you:

- **Wildcard DNS.** `*.nexspence.example.com` has to resolve to the ingress.
- **The `Host` header.** The connector routes on it, so the ingress must pass
  the client's original hostname through rather than rewriting it. Add a
  wildcard host to `ingress.hosts` (and to the TLS certificate) — with nginx
  the default `proxy_set_header Host $host` is already right; Traefik and Istio
  preserve it too.

```yaml
ingress:
  enabled: true
  hosts:
    - host: nexspence.example.com
      paths: [{ path: /, pathType: Prefix }]
    - host: "*.nexspence.example.com"
      paths: [{ path: /, pathType: Prefix }]
```

### Hostname aliases

When a DNS name does not match the repository behind it — a Nexus connector
port being migrated, say — map it explicitly. Any domain works; the hostname
does not have to sit under `baseDomain`:

```yaml
config:
  docker:
    subdomainConnector:
      enabled: true
      baseDomain: "nexspence.example.com"
      aliases:
        docker-hub-proxy.example.com: dockerhub-proxy
        hub.nexspence.example.com: dockerhub-proxy
```

A YAML map has no environment-variable spelling, so setting any alias makes the
chart mount a small config file over the image's `/app/config.yaml`. Every other
setting still arrives as an environment variable, which viper reads last, so
nothing else in the chart changes behaviour.

---

## Google Workspace groups (OIDC)

A Google id_token never carries groups, so `oidc.adminGroup` / role mappings
do nothing for Google logins unless Nexspence looks the groups up itself.
Create a service account with domain-wide delegation for
`admin.directory.group.readonly`, store its JSON key in a Secret, and:

```bash
kubectl create secret generic nexspence-google-sa --from-file=key.json=./sa-key.json
helm upgrade --install nexspence oci://ghcr.io/nexspence/charts/nexspence \
  --set oidc.enabled=true \
  --set oidc.googleAdminSDK.enabled=true \
  --set oidc.googleAdminSDK.serviceAccountKeyExistingSecret=nexspence-google-sa \
  --set oidc.googleAdminSDK.subjectEmail=admin@company.com \
  --set oidc.adminGroup=nexspence-admins@company.com
```

Groups are matched by email. A failed lookup never locks a user out or
strips their roles — see `docs/oidc-setup.md`.

## Scaling (HPA)

```bash
helm install nexspence \
  deploy/helm/nexspence \
  --set autoscaling.enabled=true \
  --set autoscaling.minReplicas=2 \
  --set autoscaling.maxReplicas=10 \
  -f deploy/helm/nexspence/values-examples/nginx.yaml \
  --namespace nexspence \
  --create-namespace
```

For multi-replica deployments, use S3 or Azure storage (see above).

---

## Deployment or StatefulSet

nexspence runs as a Deployment by default. Set `workloadKind: StatefulSet` to run it as a StatefulSet instead:

```yaml
workloadKind: StatefulSet
```

On chart-managed local storage, a StatefulSet gives the pod its own blob volume (`volumeClaimTemplates`, PVC `blobs-<release>-nexspence-0`) and a headless Service. The volume stays with the pod across reschedules, and a rollout never has two pods contending for one `ReadWriteOnce` volume.

Per-pod volumes cannot be shared, so the chart refuses `replicaCount > 1` or `autoscaling.enabled` with that layout. To run several replicas as a StatefulSet, use a shared `storage.local.existingClaim` (`ReadWriteMany`) or S3/Azure storage, together with Redis (see Scaling above).

**Switching an existing install** keeps its blobs in two steps:

```bash
# 1. upgrade to this chart version as a Deployment — marks the blobs PVC to be kept
helm upgrade <release> nexspence/nexspence -f values.yaml
# 2. switch, mounting the existing PVC
helm upgrade <release> nexspence/nexspence -f values.yaml \
  --set workloadKind=StatefulSet \
  --set storage.local.existingClaim=<release>-nexspence-blobs
```

The chart's blobs PVC carries `helm.sh/resource-policy: keep`, so `helm uninstall` leaves it in place as well. Delete it yourself when the data is no longer needed.

## Monitoring (Prometheus)

The pod serves `GET /metrics` on the same port as the API, so it requires a
Bearer token by default. Inside a cluster the Service is usually only reachable
by Prometheus anyway, and then the token is one more secret to rotate:

```bash
helm upgrade nexspence deploy/helm/nexspence \
  --set config.metricsPublic=true \
  --namespace nexspence
```

A matching `ServiceMonitor` (the chart does not ship one — port name is `http`):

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
```

Leaving `config.metricsPublic=false` keeps the token requirement — add an
`authorization:` block pointing at a Secret holding an `nxs_*` token. See
[docs/deployment.md](../../../docs/deployment.md#prometheus).

---

## Image Scanning (Trivy)

The nexspence image contains no scanner. Scanning of Docker and OCI *images*
needs a Trivy binary you supply; package scanning (Maven, npm, PyPI, Cargo)
uses OSV.dev and needs nothing.

```yaml
scanning:
  enabled: true
```

That adds a `trivy-copy` initContainer which copies the binary out of
`aquasec/trivy` into an `emptyDir` shared with the app, and sets
`NEXSPENCE_SCAN_TRIVY_ENABLED` / `NEXSPENCE_SCAN_TRIVY_BIN` for you. Pin the
Trivy version under `scanning.image.tag`, and size the shared volume with
`scanning.volumeSize` (default 300Mi — the binary alone is ~150 MB; the
vulnerability database lands in the existing cache volume).

Check it afterwards: `GET /api/v1/security/scanner` answers `ready` with the
version, or names what is wrong. Full reference: [docs/scanning.md](../../../docs/scanning.md).

---

## Upgrading

```bash
helm upgrade nexspence \
  deploy/helm/nexspence \
  -f your-values.yaml \
  --namespace nexspence
```

Database migrations run automatically on pod start — no manual step needed.

**Leaving the former Bitnami sub-chart:** this chart no longer depends on
Bitnami. The bundled database is now a first-party StatefulSet named
`{release}-postgres` (not `{release}-postgresql`) using
`docker.io/library/postgres:18`. The Bitnami chart 15.5.38 shipped
PostgreSQL **16**; this is a two-major jump, so an in-place upgrade of
`PGDATA` is impossible — use `pg_dump` / `pg_restore`.

The database pods carry different labels than the Bitnami ones, so every
selector you wrote yourself — NetworkPolicy, PodDisruptionBudget, backup
CronJob, ServiceMonitor — now matches nothing and has to be updated:

| Pod label | Bitnami | This chart |
| --- | --- | --- |
| `app.kubernetes.io/name` | `postgresql` | `nexspence-postgres` |
| `app.kubernetes.io/component` | `primary` | `postgresql` |
| `app.kubernetes.io/instance` | `{release}` | `{release}` |
| `helm.sh/chart` | `postgresql-15.5.38` | not set on the pods |

The chart renders a NetworkPolicy for the bundled database with the posture
the Bitnami sub-chart had — ingress on 5432 from anywhere, egress
unrestricted — so a namespace-wide default-deny keeps working. Set
`postgresql.networkPolicy.enabled=false` to manage the policy yourself.

A `helm upgrade` of an existing Bitnami install is **not** a valid
migration path. Helm will not patch the old StatefulSet into the new one
(the names differ on purpose, so the Bitnami PVC stays around to dump).
It also will not magically convert the data directory. Do this instead:

1. Dump from the old instance while it is still running:

   ```bash
   kubectl exec -n nexspence statefulset/nexspence-postgresql -- \
     pg_dump -U nexspence -Fc nexspence > nexspence.dump
   ```

2. Uninstall the release, or delete the old Bitnami StatefulSet / Service /
   Secret. Kubernetes keeps volumeClaimTemplates PVCs when the StatefulSet
   goes away, so `data-nexspence-postgresql-0` remains as a dump source.

   While the Bitnami StatefulSet still exists, `helm upgrade` stops with an
   error instead of starting an empty database. Once you have dumped, re-run
   the upgrade with `--set postgresql.acknowledgeBitnamiMigration=true`:
   Helm then removes the old Bitnami StatefulSet and its Service, while the
   PVC `data-nexspence-postgresql-0` is left behind and stays available as a
   dump source. The check is a cluster lookup: `helm template`, Argo CD and
   Flux never run it, so on GitOps follow these steps by hand.

   The guard looks the legacy StatefulSet up under the names Bitnami would
   have given it — `{release}-postgresql` and its `-primary`, `-replica` and
   `-read` variants, each truncated to 63 characters. A legacy release
   renamed through `postgresql.fullnameOverride` /
   `postgresql.nameOverride` is not among them, because Helm's `lookup` can
   only ask for one exact name: check such an installation by hand before
   upgrading.

3. Re-install this chart. The new StatefulSet is `nexspence-postgres`
   (PVC `data-nexspence-postgres-0`). If you previously set Bitnami values
   under `postgresql.primary.persistence`, move them to
   `postgresql.persistence` — the schema rejects the unsupported old keys so
   a storage setting cannot be silently ignored. If you reuse the Bitnami
   Secret, add `--set postgresql.auth.existingSecretPasswordKey=password`:
   the legacy Secret keeps the *superuser* password under `postgres-password`
   and the application user's password under `password`, and the application
   connects as the application user.

4. Restore into the new pod, then let the app start (or restart it if it
   already ran migrations against an empty cluster):

   ```bash
   kubectl exec -i -n nexspence statefulset/nexspence-postgres -- \
     pg_restore -U nexspence -d nexspence --clean --if-exists < nexspence.dump
   ```

Or skip the bundled database and point `externalDatabase.dsn` (or
`externalDatabase.existingSecret`) at CloudNativePG / RDS / your existing
cluster.

**Upgrading to 2.0.0:** the image no longer bundles Trivy. Image scanning
stops until you set `scanning.enabled: true` (see above); everything else
upgrades unchanged, and scan results already in the database stay visible.

---

## Uninstall

```bash
helm uninstall nexspence -n nexspence
```

This removes all chart-managed resources. Persistent volumes are **not**
deleted by default. To also remove data:

```bash
kubectl delete pvc -l app.kubernetes.io/instance=nexspence -n nexspence
```

---

## Request rate limit

The server limits request rates. Authenticated calls are counted per user, so
several users behind one address (a corporate NAT, a CI runner) do not share a
bucket; anonymous calls are counted per client address.

The defaults mirror the server defaults (`50` requests/second, burst `100`).
A package manager or a CI pipeline that legitimately bursts is best served by
raising them:

```bash
helm upgrade nexspence oci://ghcr.io/nexspence/charts/nexspence \
  --set config.rateLimitRps=200 \
  --set config.rateLimitBurst=400
```

For a setting the chart does not model yet, `extraEnv` passes it straight to
the container:

```yaml
extraEnv:
  - name: NEXSPENCE_SOME_SETTING
    value: "1"
```

## Values Reference

See `values.yaml` — every key is annotated inline.
