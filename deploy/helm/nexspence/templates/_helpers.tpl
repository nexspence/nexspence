{{/*
Expand the name of the chart.
*/}}
{{- define "nexspence.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "nexspence.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart label.
*/}}
{{- define "nexspence.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "nexspence.labels" -}}
helm.sh/chart: {{ include "nexspence.chart" . }}
{{ include "nexspence.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "nexspence.selectorLabels" -}}
app.kubernetes.io/name: {{ include "nexspence.name" . }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end }}

{{/*
Service account name.
*/}}
{{- define "nexspence.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "nexspence.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Bundled PostgreSQL Service / StatefulSet name.

Deliberately {release}-postgres, not {release}-postgresql: the former Bitnami
sub-chart owned a StatefulSet of that second name, and Helm would patch it
in place on upgrade (spec.selector / volumeClaimTemplates are immutable).
A new name makes this a create, and leaves the Bitnami PVC available to dump.
*/}}
{{- define "nexspence.postgresql.fullname" -}}
{{- printf "%s-postgres" .Release.Name | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "nexspence.postgresql.selectorLabels" -}}
app.kubernetes.io/name: {{ include "nexspence.name" . }}-postgres
app.kubernetes.io/instance: {{ .Release.Name | quote }}
app.kubernetes.io/component: postgresql
{{- end }}

{{/*
StatefulSet names the former Bitnami sub-chart may have left behind, one per
line.

Bitnami named them through common.names.fullname, which returns the release
name unchanged when it already contains the chart name, truncates to 63
characters otherwise, and — under `architecture: replication` — renames them to
{fullname}-primary and {fullname}-read. Appending "-postgresql" to the release
name therefore misses the legacy StatefulSet in every one of those shapes, and
a missed guard means the upgrade silently points the application at an empty
database. The suffix is truncated as Bitnami truncates it, so a long release
name still yields the name the cluster actually has.

A legacy release renamed through `postgresql.fullnameOverride` /
`postgresql.nameOverride` is not in this list: Helm's `lookup` can only ask
for one exact name. The chart README tells the operator to check those by hand.
*/}}
{{- define "nexspence.postgresql.legacyStatefulSetNames" -}}
{{- $fullname := .Release.Name -}}
{{- if not (contains "postgresql" .Release.Name) -}}
{{- $fullname = printf "%s-postgresql" .Release.Name -}}
{{- end -}}
{{- $fullname = $fullname | trunc 63 | trimSuffix "-" -}}
{{- $names := list -}}
{{- range $suffix := list "" "-primary" "-replica" "-read" -}}
{{- $names = append $names (printf "%s%s" $fullname $suffix | trunc 63 | trimSuffix "-") -}}
{{- end -}}
{{- join "\n" $names -}}
{{- end -}}

{{/*
Secret that holds the bundled Postgres password.
*/}}
{{- define "nexspence.postgresql.secretName" -}}
{{- if .Values.postgresql.auth.existingSecret }}
{{- .Values.postgresql.auth.existingSecret }}
{{- else }}
{{- include "nexspence.postgresql.fullname" . }}
{{- end }}
{{- end }}

{{- define "nexspence.postgresql.secretPasswordKey" -}}
{{- if .Values.postgresql.auth.existingSecret -}}
{{- default "postgres-password" .Values.postgresql.auth.existingSecretPasswordKey -}}
{{- else -}}
postgres-password
{{- end -}}
{{- end }}

{{/*
PostgreSQL DSN — bundled in-chart Postgres or an operator-supplied DSN.
The bundled DSN intentionally omits the password: the Deployment exposes it
through PGPASSWORD, which pgx reads without URI encoding or a cluster lookup.
The username is URL-encoded; urlquery emits "+" for spaces, but pgx treats
that as a literal plus in URI userinfo, so replace it with "%20".
When postgresql.enabled=false and
externalDatabase.existingSecret is set, the DSN is not composed here; the
Deployment reads it from that Secret instead.
*/}}
{{- define "nexspence.databaseDSN" -}}
{{- if .Values.postgresql.enabled }}
{{- printf "postgres://%s@%s:5432/%s?sslmode=disable"
    (.Values.postgresql.auth.username | urlquery | replace "+" "%20")
    (include "nexspence.postgresql.fullname" .)
    .Values.postgresql.auth.database }}
{{- else }}
{{- .Values.externalDatabase.dsn }}
{{- end }}
{{- end }}

{{/*
Redis mutual-exclusion guard — bundled and external are not both allowed.
*/}}
{{- define "nexspence.redisInUse" -}}
{{- if and .Values.redis.enabled .Values.externalRedis.enabled }}
{{- fail "only one of redis.enabled / externalRedis.enabled may be true" }}
{{- end }}
{{- end }}

{{- define "nexspence.redisAddr" -}}
{{- include "nexspence.redisInUse" . }}
{{- if .Values.redis.enabled }}
{{- printf "%s-redis-master:6379" .Release.Name }}
{{- else }}
{{- .Values.externalRedis.addr }}
{{- end }}
{{- end }}

{{- define "nexspence.redisPassword" -}}
{{- if .Values.redis.enabled }}
{{- .Values.redis.auth.password }}
{{- else }}
{{- .Values.externalRedis.password }}
{{- end }}
{{- end }}

{{- define "nexspence.redisDB" -}}
{{- if .Values.redis.enabled }}
{{- 0 }}
{{- else }}
{{- .Values.externalRedis.db }}
{{- end }}
{{- end }}

{{/*
The port the server actually listens on, taken from config.httpAddr
(":8081", "0.0.0.0:8081"). The containerPort, both probes and the Service
read it from here, so changing httpAddr moves all of them together instead
of leaving the pod pointing at a port nothing serves.
*/}}
{{- define "nexspence.httpPort" -}}
{{- $listen := default ":8081" .Values.config.httpAddr -}}
{{- $port := last (splitList ":" $listen) -}}
{{- if not (regexMatch "^[0-9]+$" $port) -}}
{{- fail (printf "config.httpAddr %q has no port; expected something like \":8081\"" $listen) -}}
{{- end -}}
{{- $port -}}
{{- end }}

{{/*
Workload controller kind: Deployment (default) or StatefulSet (#563).
*/}}
{{- define "nexspence.workloadKind" -}}
{{- $kind := .Values.workloadKind | default "Deployment" -}}
{{- if not (has $kind (list "Deployment" "StatefulSet")) -}}
{{- fail (printf "workloadKind must be Deployment or StatefulSet, got %q" $kind) -}}
{{- end -}}
{{- $kind -}}
{{- end }}

{{/*
"true" when each pod gets its own blob volume: a StatefulSet on
chart-managed local storage (no existingClaim).
*/}}
{{- define "nexspence.perPodBlobs" -}}
{{- if and (eq (include "nexspence.workloadKind" .) "StatefulSet") (eq .Values.storage.type "local") (not .Values.storage.local.existingClaim) -}}
true
{{- end -}}
{{- end }}
