{{/* vim: set filetype=mustache: */}}

{{- define "streamy.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "streamy.fullname" -}}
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
A component's resource name: <fullname>-<component>. The release part is cut
to fit, not the component, so two components of a long-named release never
end up with one name.
*/}}
{{- define "streamy.componentName" -}}
{{- $room := int (max 1 (sub 62 (len .component))) -}}
{{- printf "%s-%s" (include "streamy.fullname" .root | trunc $room | trimSuffix "-") .component | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "streamy.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Labels. Called with (dict "root" $ "component" "<name>"). */}}
{{- define "streamy.labels" -}}
helm.sh/chart: {{ include "streamy.chart" .root }}
{{ include "streamy.selectorLabels" . }}
app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
app.kubernetes.io/part-of: streamy
streamy.io/architecture: {{ .root.Values.mode }}
{{- with .root.Values.global.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{- define "streamy.selectorLabels" -}}
app.kubernetes.io/name: {{ include "streamy.name" .root }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{/* An image reference from {repository, tag, digest}; tag defaults to appVersion. */}}
{{- define "streamy.image" -}}
{{- $image := .image -}}
{{- if $image.digest -}}
{{- if $image.tag -}}
{{- printf "%s:%s@%s" $image.repository $image.tag $image.digest -}}
{{- else -}}
{{- printf "%s@%s" $image.repository $image.digest -}}
{{- end -}}
{{- else -}}
{{- printf "%s:%s" $image.repository (default .root.Chart.AppVersion (toString $image.tag)) -}}
{{- end -}}
{{- end }}

{{- define "streamy.imagePullSecrets" -}}
{{- with .Values.global.imagePullSecrets }}
imagePullSecrets:
{{- toYaml . | nindent 2 }}
{{- end }}
{{- end }}

{{/* ------------------------------------------------------------------ */}}
{{/* Database                                                            */}}
{{/* ------------------------------------------------------------------ */}}

{{- define "streamy.postgresql.fullname" -}}
{{- include "streamy.componentName" (dict "root" . "component" "postgresql") }}
{{- end }}

{{- define "streamy.database.host" -}}
{{- if .Values.postgresql.enabled -}}
{{- include "streamy.postgresql.fullname" . -}}
{{- else -}}
{{- required "database.host is required when postgresql.enabled is false" .Values.database.host -}}
{{- end -}}
{{- end }}

{{- define "streamy.database.port" -}}
{{- if .Values.postgresql.enabled }}5432{{ else }}{{ .Values.database.port }}{{ end -}}
{{- end }}

{{- define "streamy.database.secretName" -}}
{{- default (include "streamy.componentName" (dict "root" . "component" "database")) .Values.database.auth.existingSecret -}}
{{- end }}

{{/*
The databases the bundled PostgreSQL creates: both builds', whichever is
installed, so its environment does not change, and the server does not
restart, when a release switches between them.
*/}}
{{- define "streamy.database.names" -}}
{{- $names := list .Values.database.name -}}
{{- range $module, $_ := .Values.microservices.modules -}}
{{- $names = append $names (include "streamy.database.moduleName" (dict "root" $ "module" $module)) -}}
{{- end -}}
{{- $names | sortAlpha | uniq | join " " -}}
{{- end }}

{{/* A module's database in micro-services mode. Called with (dict "root" $ "module" <name>). */}}
{{- define "streamy.database.moduleName" -}}
{{- default (printf "streamy_%s" .module) (get .root.Values.database.perModule .module) -}}
{{- end }}

{{/* ------------------------------------------------------------------ */}}
{{/* Object storage                                                      */}}
{{/* ------------------------------------------------------------------ */}}

{{- define "streamy.garage.fullname" -}}
{{- include "streamy.componentName" (dict "root" . "component" "garage") }}
{{- end }}

{{- define "streamy.garage.secretName" -}}
{{- default (include "streamy.componentName" (dict "root" . "component" "garage")) .Values.garage.auth.existingSecret -}}
{{- end }}

{{/* Where clients read the public bucket: Garage's website endpoint. */}}
{{- define "streamy.storage.publicBaseURL" -}}
{{- if .Values.storage.publicBaseURL -}}
{{- trimSuffix "/" .Values.storage.publicBaseURL -}}
{{- else if .Values.garage.enabled -}}
{{- printf "http://%s:%d" (include "streamy.garage.fullname" .) (int .Values.garage.service.webPort) -}}
{{- end -}}
{{- end }}

{{/*
The hosts the public bucket answers to on the website endpoint, which picks
a bucket by the request's Host (port aside): publicBaseURL's host, the
in-cluster Service, and storage.publicHosts.
*/}}
{{- define "streamy.garage.publicAliases" -}}
{{- $hosts := list (include "streamy.garage.fullname" .) -}}
{{- with include "streamy.storage.publicBaseURL" . -}}
{{- $hosts = append $hosts (urlParse .).hostname -}}
{{- end -}}
{{- $hosts = concat $hosts .Values.storage.publicHosts -}}
{{- without ($hosts | uniq) "" .Values.storage.publicBucket | join " " -}}
{{- end }}

{{- define "streamy.storage.secretName" -}}
{{- default (include "streamy.componentName" (dict "root" . "component" "storage")) .Values.storage.credentials.existingSecret -}}
{{- end }}

{{/* host:port the application reaches the store on. */}}
{{- define "streamy.storage.endpoint" -}}
{{- if .Values.storage.endpoint -}}
{{- .Values.storage.endpoint -}}
{{- else if .Values.garage.enabled -}}
{{- printf "%s:%d" (include "streamy.garage.fullname" .) (int .Values.garage.service.s3Port) -}}
{{- else if eq .Values.storage.backend "s3" -}}
{{- fail "storage.endpoint is required when garage.enabled is false" -}}
{{- end -}}
{{- end }}

{{/* host:port presigned URLs are issued for. */}}
{{- define "streamy.storage.publicEndpoint" -}}
{{- default (include "streamy.storage.endpoint" .) .Values.storage.publicEndpoint -}}
{{- end }}

{{/* ------------------------------------------------------------------ */}}
{{/* Valkey                                                              */}}
{{/* ------------------------------------------------------------------ */}}

{{- define "streamy.valkey.fullname" -}}
{{- include "streamy.componentName" (dict "root" . "component" "valkey") }}
{{- end }}

{{/* host:port the monolith reaches Valkey on; empty when there is none. */}}
{{- define "streamy.valkey.address" -}}
{{- if .Values.valkey.address -}}
{{- .Values.valkey.address -}}
{{- else if .Values.valkey.enabled -}}
{{- printf "%s:%d" (include "streamy.valkey.fullname" .) (int .Values.valkey.service.port) -}}
{{- end -}}
{{- end }}

{{/* ------------------------------------------------------------------ */}}
{{/* Telemetry                                                           */}}
{{/* ------------------------------------------------------------------ */}}

{{- define "streamy.otelCollector.fullname" -}}
{{- include "streamy.componentName" (dict "root" . "component" "otel-collector") }}
{{- end }}

{{- define "streamy.telemetry.endpoint" -}}
{{- if .Values.telemetry.otlpEndpoint -}}
{{- .Values.telemetry.otlpEndpoint -}}
{{- else if .Values.otelCollector.enabled -}}
{{- if eq .Values.telemetry.otlpProtocol "grpc" -}}
{{- printf "http://%s:4317" (include "streamy.otelCollector.fullname" .) -}}
{{- else -}}
{{- printf "http://%s:4318" (include "streamy.otelCollector.fullname" .) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
The OpenTelemetry environment shared by every Streamy process. Called with
(dict "root" $ "component" "<name>"). Expects POD_NAME to be defined first.
*/}}
{{- define "streamy.telemetry.env" -}}
{{- $root := .root -}}
{{- $endpoint := include "streamy.telemetry.endpoint" $root -}}
{{- if $endpoint }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ $endpoint | quote }}
- name: OTEL_EXPORTER_OTLP_PROTOCOL
  value: {{ $root.Values.telemetry.otlpProtocol | quote }}
- name: OTEL_LOGS_EXPORTER
  value: {{ default $root.Values.telemetry.logsExporter .logsExporter | quote }}
{{- end }}
- name: OTEL_METRIC_EXPORT_INTERVAL
  value: {{ $root.Values.telemetry.metricExportInterval | quote }}
{{- $attributes := dict
  "streamy.architecture" $root.Values.mode
  "deployment.environment" $root.Values.telemetry.environment
  "service.instance.id" "$(POD_NAME)"
  "k8s.pod.name" "$(POD_NAME)"
  "k8s.namespace.name" $root.Release.Namespace
-}}
{{- with $root.Values.telemetry.runId }}
{{- $_ := set $attributes "streamy.run_id" . }}
{{- end }}
{{- range $key, $value := $root.Values.telemetry.extraResourceAttributes }}
{{- $_ := set $attributes $key $value }}
{{- end }}
{{- $pairs := list }}
{{- range $key := keys $attributes | sortAlpha }}
{{- $pairs = append $pairs (printf "%s=%v" $key (get $attributes $key)) }}
{{- end }}
- name: OTEL_RESOURCE_ATTRIBUTES
  value: {{ join "," $pairs | quote }}
{{- end }}

{{/* ------------------------------------------------------------------ */}}
{{/* Monolith                                                            */}}
{{/* ------------------------------------------------------------------ */}}

{{- define "streamy.monolith.fullname" -}}
{{- include "streamy.componentName" (dict "root" . "component" "monolith") }}
{{- end }}

{{- define "streamy.monolith.serviceAccountName" -}}
{{- if .Values.monolith.serviceAccount.create -}}
{{- default (include "streamy.monolith.fullname" .) .Values.monolith.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.monolith.serviceAccount.name -}}
{{- end -}}
{{- end }}

{{- define "streamy.keys.claimName" -}}
{{- default (include "streamy.componentName" (dict "root" . "component" "auth-keys")) .Values.auth.keys.persistence.existingClaim -}}
{{- end }}

{{/*
GOMAXPROCS from the container's CPU request, rounded up (the downward API
rounds a request up to the divisor), when global.goMaxProcsFromRequests is
set. Called with the root context.
*/}}
{{- define "streamy.goMaxProcs.env" -}}
{{- if .Values.global.goMaxProcsFromRequests }}
- name: GOMAXPROCS
  valueFrom:
    resourceFieldRef:
      resource: requests.cpu
      divisor: "1"
{{- end }}
{{- end }}

{{/*
The monolith's configuration, as STREAMY_MONOLITH_* overrides of
config/monolith.yaml. Shared by the Deployment and the migration Job, so the
two can never disagree about which database they use.
*/}}
{{- define "streamy.monolith.env" -}}
- name: POD_NAME
  valueFrom:
    fieldRef:
      fieldPath: metadata.name
{{- with .Values.monolith.goMemLimit }}
- name: GOMEMLIMIT
  value: {{ . | quote }}
{{- end }}
{{- include "streamy.goMaxProcs.env" . }}
- name: STREAMY_MONOLITH_SERVER_PORT
  value: {{ .Values.monolith.port | quote }}
- name: STREAMY_MONOLITH_DATABASE_HOST
  value: {{ include "streamy.database.host" . | quote }}
- name: STREAMY_MONOLITH_DATABASE_PORT
  value: {{ include "streamy.database.port" . | quote }}
- name: STREAMY_MONOLITH_DATABASE_USER
  value: {{ .Values.database.user | quote }}
- name: STREAMY_MONOLITH_DATABASE_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ include "streamy.database.secretName" . }}
      key: {{ .Values.database.auth.passwordKey }}
- name: STREAMY_MONOLITH_DATABASE_NAME
  value: {{ .Values.database.name | quote }}
- name: STREAMY_MONOLITH_DATABASE_SSLMODE
  value: {{ .Values.database.sslmode | quote }}
- name: STREAMY_MONOLITH_DATABASE_MAXOPENCONNS
  value: {{ .Values.database.maxOpenConns | quote }}
- name: STREAMY_MONOLITH_DATABASE_MAXIDLECONNS
  value: {{ .Values.database.maxIdleConns | quote }}
- name: STREAMY_MONOLITH_BUS_WORKERS
  value: {{ .Values.monolith.bus.workers | quote }}
- name: STREAMY_MONOLITH_BUS_BUFFER
  value: {{ .Values.monolith.bus.buffer | quote }}
- name: STREAMY_MONOLITH_BUS_MAXATTEMPTS
  value: {{ .Values.monolith.bus.maxAttempts | quote }}
- name: STREAMY_MONOLITH_STORAGE_BACKEND
  value: {{ .Values.storage.backend | quote }}
{{- if eq .Values.storage.backend "s3" }}
- name: STREAMY_MONOLITH_STORAGE_S3_ENDPOINT
  value: {{ include "streamy.storage.endpoint" . | quote }}
- name: STREAMY_MONOLITH_STORAGE_S3_PUBLICENDPOINT
  value: {{ include "streamy.storage.publicEndpoint" . | quote }}
- name: STREAMY_MONOLITH_STORAGE_S3_ACCESSKEY
  valueFrom:
    secretKeyRef:
      name: {{ include "streamy.storage.secretName" . }}
      key: {{ .Values.storage.credentials.accessKeyKey }}
- name: STREAMY_MONOLITH_STORAGE_S3_SECRETKEY
  valueFrom:
    secretKeyRef:
      name: {{ include "streamy.storage.secretName" . }}
      key: {{ .Values.storage.credentials.secretKeyKey }}
- name: STREAMY_MONOLITH_STORAGE_S3_BUCKET
  value: {{ .Values.storage.bucket | quote }}
- name: STREAMY_MONOLITH_STORAGE_S3_REGION
  value: {{ .Values.storage.region | quote }}
- name: STREAMY_MONOLITH_STORAGE_S3_USESSL
  value: {{ .Values.storage.useSSL | quote }}
- name: STREAMY_MONOLITH_STORAGE_S3_PUBLICUSESSL
  value: {{ .Values.storage.publicUseSSL | quote }}
- name: STREAMY_MONOLITH_STORAGE_S3_PUBLICBUCKET
  value: {{ .Values.storage.publicBucket | quote }}
- name: STREAMY_MONOLITH_STORAGE_S3_PUBLICBASEURL
  value: {{ include "streamy.storage.publicBaseURL" . | quote }}
# The buckets are provisioned by the chart (garage.bootstrap), not at start-up.
- name: STREAMY_MONOLITH_STORAGE_S3_ENSUREBUCKET
  value: "false"
{{- else }}
- name: STREAMY_MONOLITH_STORAGE_LOCAL_DIRECTORY
  value: {{ .Values.storage.local.directory | quote }}
- name: STREAMY_MONOLITH_STORAGE_LOCAL_BASEURL
  value: {{ default (printf "http://%s:%v/blob" (include "streamy.monolith.fullname" .) .Values.monolith.service.port) .Values.storage.local.baseURL | quote }}
- name: STREAMY_MONOLITH_STORAGE_LOCAL_SECRET
  valueFrom:
    secretKeyRef:
      name: {{ include "streamy.storage.secretName" . }}
      key: localSecret
{{- end }}
{{- with include "streamy.valkey.address" . }}
- name: STREAMY_MONOLITH_VALKEY_ADDRESS
  value: {{ . | quote }}
- name: STREAMY_MONOLITH_VALKEY_DB
  value: {{ $.Values.valkey.db | quote }}
{{- with $.Values.valkey.auth.existingSecret }}
- name: STREAMY_MONOLITH_VALKEY_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ . }}
      key: {{ $.Values.valkey.auth.passwordKey }}
{{- end }}
# Live playback sessions are shared by every replica.
- name: STREAMY_PLAYBACK_SESSIONS_STORE
  value: valkey
{{- else }}
- name: STREAMY_PLAYBACK_SESSIONS_STORE
  value: memory
{{- end }}
- name: STREAMY_AUTH_JWT_SECRETS_DIRECTORY
  value: {{ .Values.auth.keys.mountPath | quote }}
{{ include "streamy.telemetry.env" (dict "root" . "component" "monolith") }}
{{- range $name, $value := .Values.monolith.env }}
- name: {{ $name }}
  value: {{ tpl (toString $value) $ | quote }}
{{- end }}
{{- with .Values.monolith.extraEnv }}
{{ tpl (toYaml .) $ }}
{{- end }}
{{- end }}

{{/*
An init container that blocks until PostgreSQL accepts connections, so that
pods do not crash-loop through a database start-up.
*/}}
{{- define "streamy.waitForDatabase" -}}
- name: wait-for-database
  image: {{ include "streamy.image" (dict "root" . "image" .Values.postgresql.image) }}
  imagePullPolicy: {{ .Values.postgresql.image.pullPolicy }}
  command:
    - sh
    - -c
    - |
      # The user is passed explicitly: this runs as a uid with no passwd
      # entry, and libpq cannot otherwise work out a default user name.
      until pg_isready --host="$DATABASE_HOST" --port="$DATABASE_PORT" --username="$DATABASE_USER"; do
        sleep 2
      done
  env:
    - name: DATABASE_HOST
      value: {{ include "streamy.database.host" . | quote }}
    - name: DATABASE_PORT
      value: {{ include "streamy.database.port" . | quote }}
    - name: DATABASE_USER
      value: {{ .Values.database.user | quote }}
  resources:
    requests:
      cpu: 10m
      memory: 16Mi
    limits:
      memory: 64Mi
  securityContext:
    allowPrivilegeEscalation: false
    readOnlyRootFilesystem: true
    runAsNonRoot: true
    runAsUser: 65532
    capabilities:
      drop: ["ALL"]
{{- end }}

{{/*
A Secret value that survives upgrades: the value supplied, else the one
already in the cluster, else a fresh random one.
Called with (dict "root" $ "name" <secret> "key" <key> "value" <supplied> "length" <n>).
"hex" true generates n hex digits instead, after an optional "prefix".
*/}}
{{- define "streamy.persistentSecretValue" -}}
{{- if .value -}}
{{- .value -}}
{{- else -}}
{{- $existing := lookup "v1" "Secret" .root.Release.Namespace .name -}}
{{- if and $existing (index ($existing.data | default dict) .key) -}}
{{- index $existing.data .key | b64dec -}}
{{- else if .hex -}}
{{- printf "%s%s" (.prefix | default "") (randAlphaNum 64 | sha256sum | trunc (int .length)) -}}
{{- else -}}
{{- randAlphaNum (int .length) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/* ------------------------------------------------------------------ */}}
{{/* Micro-services                                                      */}}
{{/* ------------------------------------------------------------------ */}}

{{/* The modules that serve no port, and so run no gRPC server. */}}
{{- define "streamy.service.portless" -}}
playback feed
{{- end }}

{{/* A module's resource name. Called with (dict "root" $ "module" <name>). */}}
{{- define "streamy.service.fullname" -}}
{{- include "streamy.componentName" (dict "root" .root "component" .module) }}
{{- end }}

{{/* The headless Service a module's port is called on, one address per pod. */}}
{{- define "streamy.service.grpcName" -}}
{{- include "streamy.componentName" (dict "root" .root "component" (printf "%s-grpc" .module)) }}
{{- end }}

{{/*
A module's settings: microservices.defaults with modules.<name> merged over
them, as YAML (use fromYaml). Called with (dict "root" $ "module" <name>).
*/}}
{{- define "streamy.service.settings" -}}
{{- $defaults := deepCopy .root.Values.microservices.defaults -}}
{{- $own := deepCopy (get .root.Values.microservices.modules .module | default dict) -}}
{{- $s := mustMergeOverwrite $defaults $own -}}
{{- if not $s.image.repository -}}
{{- $_ := set $s.image "repository" (printf "%s%s" $s.image.repositoryPrefix .module) -}}
{{- end -}}
{{- toYaml $s -}}
{{- end }}

{{- define "streamy.services.serviceAccountName" -}}
{{- $sa := .Values.microservices.serviceAccount -}}
{{- if $sa.create -}}
{{- default (include "streamy.componentName" (dict "root" . "component" "services")) $sa.name -}}
{{- else -}}
{{- default "default" $sa.name -}}
{{- end -}}
{{- end }}

{{- define "streamy.nats.fullname" -}}
{{- include "streamy.componentName" (dict "root" . "component" "nats") }}
{{- end }}

{{- define "streamy.nats.url" -}}
{{- if .Values.nats.url -}}
{{- .Values.nats.url -}}
{{- else if .Values.nats.enabled -}}
{{- printf "nats://%s:4222" (include "streamy.nats.fullname" .) -}}
{{- else -}}
{{- fail "mode: microservices needs a broker: enable nats or set nats.url" -}}
{{- end -}}
{{- end }}

{{- define "streamy.gateway.fullname" -}}
{{- include "streamy.componentName" (dict "root" . "component" "gateway") }}
{{- end }}

{{/*
A module's configuration, as STREAMY_SERVICE_* overrides of
config/service.yaml: what streamy.monolith.env is for the monolith. Shared by
the Deployment and the migration Job. Called with
(dict "root" $ "module" <name> "settings" <merged settings>).
*/}}
{{- define "streamy.service.env" -}}
{{- $root := .root -}}
{{- $s := .settings -}}
- name: POD_NAME
  valueFrom:
    fieldRef:
      fieldPath: metadata.name
{{- with $s.goMemLimit }}
- name: GOMEMLIMIT
  value: {{ . | quote }}
{{- end }}
{{- include "streamy.goMaxProcs.env" $root }}
- name: STREAMY_SERVICE_SERVER_PORT
  value: "8080"
- name: STREAMY_SERVICE_GRPC_PORT
  value: "9090"
- name: STREAMY_SERVICE_GRPC_MAXCONNECTIONAGE
  value: {{ $root.Values.microservices.grpc.maxConnectionAge | quote }}
- name: STREAMY_SERVICE_GRPC_MAXCONNECTIONAGEGRACE
  value: {{ $root.Values.microservices.grpc.maxConnectionAgeGrace | quote }}
- name: STREAMY_SERVICE_DATABASE_HOST
  value: {{ include "streamy.database.host" $root | quote }}
- name: STREAMY_SERVICE_DATABASE_PORT
  value: {{ include "streamy.database.port" $root | quote }}
- name: STREAMY_SERVICE_DATABASE_USER
  value: {{ $root.Values.database.user | quote }}
- name: STREAMY_SERVICE_DATABASE_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ include "streamy.database.secretName" $root }}
      key: {{ $root.Values.database.auth.passwordKey }}
- name: STREAMY_SERVICE_DATABASE_NAME
  value: {{ include "streamy.database.moduleName" . | quote }}
- name: STREAMY_SERVICE_DATABASE_SSLMODE
  value: {{ $root.Values.database.sslmode | quote }}
- name: STREAMY_SERVICE_DATABASE_MAXOPENCONNS
  value: {{ $s.database.maxOpenConns | quote }}
- name: STREAMY_SERVICE_DATABASE_MAXIDLECONNS
  value: {{ $s.database.maxIdleConns | quote }}
- name: STREAMY_SERVICE_NATS_URL
  value: {{ include "streamy.nats.url" $root | quote }}
- name: STREAMY_SERVICE_NATS_WORKERS
  value: {{ $root.Values.microservices.bus.workers | quote }}
- name: STREAMY_SERVICE_NATS_MAXATTEMPTS
  value: {{ $root.Values.microservices.bus.maxAttempts | quote }}
- name: STREAMY_SERVICE_NATS_MAXAGE
  value: {{ $root.Values.microservices.bus.maxAge | quote }}
- name: STREAMY_SERVICE_NATS_MAXBYTES
  value: {{ $root.Values.microservices.bus.maxBytes | int64 | quote }}
- name: STREAMY_SERVICE_NATS_ACKWAIT
  value: {{ $root.Values.microservices.bus.ackWait | quote }}
- name: STREAMY_SERVICE_STORAGE_BACKEND
  value: "s3"
- name: STREAMY_SERVICE_STORAGE_S3_ENDPOINT
  value: {{ include "streamy.storage.endpoint" $root | quote }}
- name: STREAMY_SERVICE_STORAGE_S3_PUBLICENDPOINT
  value: {{ include "streamy.storage.publicEndpoint" $root | quote }}
- name: STREAMY_SERVICE_STORAGE_S3_ACCESSKEY
  valueFrom:
    secretKeyRef:
      name: {{ include "streamy.storage.secretName" $root }}
      key: {{ $root.Values.storage.credentials.accessKeyKey }}
- name: STREAMY_SERVICE_STORAGE_S3_SECRETKEY
  valueFrom:
    secretKeyRef:
      name: {{ include "streamy.storage.secretName" $root }}
      key: {{ $root.Values.storage.credentials.secretKeyKey }}
- name: STREAMY_SERVICE_STORAGE_S3_BUCKET
  value: {{ $root.Values.storage.bucket | quote }}
- name: STREAMY_SERVICE_STORAGE_S3_REGION
  value: {{ $root.Values.storage.region | quote }}
- name: STREAMY_SERVICE_STORAGE_S3_USESSL
  value: {{ $root.Values.storage.useSSL | quote }}
- name: STREAMY_SERVICE_STORAGE_S3_PUBLICUSESSL
  value: {{ $root.Values.storage.publicUseSSL | quote }}
- name: STREAMY_SERVICE_STORAGE_S3_PUBLICBUCKET
  value: {{ $root.Values.storage.publicBucket | quote }}
- name: STREAMY_SERVICE_STORAGE_S3_PUBLICBASEURL
  value: {{ include "streamy.storage.publicBaseURL" $root | quote }}
# The buckets are provisioned by the chart (garage.bootstrap), not at start-up.
- name: STREAMY_SERVICE_STORAGE_S3_ENSUREBUCKET
  value: "false"
{{- /* Only playback uses Valkey. Configuring it elsewhere would put it in
every service's readiness, so a Valkey restart took the whole API down. */}}
{{- if eq .module "playback" }}
{{- with include "streamy.valkey.address" $root }}
- name: STREAMY_SERVICE_VALKEY_ADDRESS
  value: {{ . | quote }}
- name: STREAMY_SERVICE_VALKEY_DB
  value: {{ $root.Values.valkey.db | quote }}
{{- with $root.Values.valkey.auth.existingSecret }}
- name: STREAMY_SERVICE_VALKEY_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ . }}
      key: {{ $root.Values.valkey.auth.passwordKey }}
{{- end }}
{{- end }}
{{- end }}
{{- if eq .module "playback" }}
{{- if include "streamy.valkey.address" $root }}
# Live playback sessions are shared by every replica.
- name: STREAMY_PLAYBACK_SESSIONS_STORE
  value: valkey
{{- else }}
- name: STREAMY_PLAYBACK_SESSIONS_STORE
  value: memory
{{- end }}
{{- end }}
{{- if eq .module "auth" }}
- name: STREAMY_AUTH_JWT_SECRETS_DIRECTORY
  value: {{ $root.Values.auth.keys.mountPath | quote }}
{{- end }}
- name: STREAMY_SERVICE_AUTH_JWKSURL
  value: {{ printf "http://%s:8080/auth/.well-known/jwks.json" (include "streamy.service.fullname" (dict "root" $root "module" "auth")) | quote }}
{{- $portless := splitList " " (include "streamy.service.portless" $root) }}
{{- range $peer := keys $root.Values.microservices.modules | sortAlpha }}
{{- if not (has $peer $portless) }}
- name: STREAMY_SERVICE_PEERS_{{ upper $peer }}
  value: {{ printf "dns:///%s:9090" (include "streamy.service.grpcName" (dict "root" $root "module" $peer)) | quote }}
{{- end }}
{{- end }}
{{ include "streamy.telemetry.env" (dict "root" $root "component" .module) }}
{{- range $name, $value := $s.env }}
- name: {{ $name }}
  value: {{ tpl (toString $value) $root | quote }}
{{- end }}
{{- with $s.extraEnv }}
{{ tpl (toYaml .) $root }}
{{- end }}
{{- end }}
