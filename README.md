# CNPG pg_dump Backup Plugin

CNPG-I plugin for CloudNativePG v1.26+ (tested with v1.30.x) that performs logical PostgreSQL backups with `pg_dump -Fc` and uploads one dump per database to S3.

The backups run in a sidecar (`plugin-pgdump`) that the plugin injects in the PostgreSQL pods of the Clusters using it. CNPG asks the instance manager of the instance chosen for the backup (`spec.backup.target`) to run it, and the instance manager calls the sidecar backup service in the background over a unix socket, so a backup can take as long as needed (`PGDUMP_TIMEOUT`). Enabling the plugin on a Cluster restarts its pods to add the sidecar.

The plugin itself (Deployment in `cnpg-system`) validates the `Backup` in `ReconcilerHooks.Pre` and grants the service account of the Cluster pods read access to the secrets the backup uses (Role and RoleBinding `<cluster>-pgdump-backup`), then lets CNPG continue.

## Supported PostgreSQL Versions

The image bundles `pg_dump` from these PostgreSQL major versions:

| Version | pg_dump binary |
|---------|----------------|
| 14      | `pg_dump-14`   |
| 15      | `pg_dump-15`   |
| 16      | `pg_dump-16`   |
| 17      | `pg_dump-17`   |
| 18      | `pg_dump-18`   |

At backup time the plugin reads `SHOW server_version_num` and selects the matching `pg_dump` binary — guaranteeing same-major restore compatibility. Unsupported versions fail with a clear error.

## Quickstart

Prerequisites:

- CloudNativePG v1.26+ is installed (E2E tested with v1.30.2).
- Kubernetes v1.29+ (the backup sidecar is a native sidecar init container).
- `kubectl` is available locally.
- cert-manager is installed, or `openssl` is available for the manual fallback below.
- An S3-compatible bucket exists.

Configure the CNPG operator to discover this plugin:

```sh
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: cnpg-controller-manager-config
  namespace: cnpg-system
data:
  INCLUDE_PLUGINS: pgdump-backup.cloudnative-pg.io
EOF
kubectl -n cnpg-system rollout restart deployment/cnpg-controller-manager
kubectl -n cnpg-system rollout status deployment/cnpg-controller-manager
```

Create the CNPG-I mTLS Secrets referenced by `kubernetes/deployment.yaml`.

Recommended cert-manager setup:

```sh
kubectl apply -f - <<'EOF'
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: cnpg-plugin-pgdump-selfsigned
  namespace: cnpg-system
spec:
  selfSigned: {}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: cnpg-plugin-pgdump-ca
  namespace: cnpg-system
spec:
  secretName: cnpg-plugin-pgdump-ca
  isCA: true
  commonName: cnpg-plugin-pgdump-ca
  duration: 8760h
  renewBefore: 720h
  issuerRef:
    name: cnpg-plugin-pgdump-selfsigned
---
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: cnpg-plugin-pgdump-ca
  namespace: cnpg-system
spec:
  ca:
    secretName: cnpg-plugin-pgdump-ca
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: cnpg-plugin-pgdump-server-tls
  namespace: cnpg-system
spec:
  secretName: cnpg-plugin-pgdump-server-tls
  duration: 2160h
  renewBefore: 360h
  issuerRef:
    name: cnpg-plugin-pgdump-ca
  commonName: cnpg-plugin-pgdump.cnpg-system.svc
  dnsNames:
    - cnpg-plugin-pgdump
    - cnpg-plugin-pgdump.cnpg-system
    - cnpg-plugin-pgdump.cnpg-system.svc
    - cnpg-plugin-pgdump.cnpg-system.svc.cluster.local
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: cnpg-plugin-pgdump-client-tls
  namespace: cnpg-system
spec:
  secretName: cnpg-plugin-pgdump-client-tls
  duration: 2160h
  renewBefore: 360h
  issuerRef:
    name: cnpg-plugin-pgdump-ca
  commonName: cnpg-plugin-pgdump-client
EOF
```

Manual OpenSSL fallback:

```sh
tmpdir="$(mktemp -d)"
openssl req -x509 -newkey rsa:2048 -nodes \
  -keyout "${tmpdir}/ca.key" \
  -out "${tmpdir}/ca.crt" \
  -subj "/CN=cnpg-plugin-pgdump-ca" \
  -days 365
openssl req -newkey rsa:2048 -nodes \
  -keyout "${tmpdir}/server.key" \
  -out "${tmpdir}/server.csr" \
  -subj "/CN=cnpg-plugin-pgdump.cnpg-system.svc"
printf "subjectAltName=DNS:cnpg-plugin-pgdump,DNS:cnpg-plugin-pgdump.cnpg-system,DNS:cnpg-plugin-pgdump.cnpg-system.svc,DNS:cnpg-plugin-pgdump.cnpg-system.svc.cluster.local" > "${tmpdir}/server.ext"
openssl x509 -req \
  -in "${tmpdir}/server.csr" \
  -CA "${tmpdir}/ca.crt" \
  -CAkey "${tmpdir}/ca.key" \
  -CAcreateserial \
  -out "${tmpdir}/server.crt" \
  -days 365 \
  -extfile "${tmpdir}/server.ext"
openssl req -newkey rsa:2048 -nodes \
  -keyout "${tmpdir}/client.key" \
  -out "${tmpdir}/client.csr" \
  -subj "/CN=cnpg-plugin-pgdump-client"
openssl x509 -req \
  -in "${tmpdir}/client.csr" \
  -CA "${tmpdir}/ca.crt" \
  -CAkey "${tmpdir}/ca.key" \
  -CAcreateserial \
  -out "${tmpdir}/client.crt" \
  -days 365
kubectl -n cnpg-system create secret generic cnpg-plugin-pgdump-server-tls \
  --type=kubernetes.io/tls \
  --from-file=tls.crt="${tmpdir}/server.crt" \
  --from-file=tls.key="${tmpdir}/server.key" \
  --from-file=ca.crt="${tmpdir}/ca.crt" \
  --dry-run=client -o yaml |
  kubectl apply -f -
kubectl -n cnpg-system create secret generic cnpg-plugin-pgdump-client-tls \
  --type=kubernetes.io/tls \
  --from-file=tls.crt="${tmpdir}/client.crt" \
  --from-file=tls.key="${tmpdir}/client.key" \
  --from-file=ca.crt="${tmpdir}/ca.crt" \
  --dry-run=client -o yaml |
  kubectl apply -f -
rm -rf "${tmpdir}"
```

Deploy the plugin from GHCR:

```sh
kubectl apply -f https://raw.githubusercontent.com/odit-services/cnpg-plugin-pgdump/main/kubernetes/deployment.yaml
kubectl -n cnpg-system set image deployment/cnpg-plugin-pgdump plugin=ghcr.io/odit-services/cnpg-plugin-pgdump:main
kubectl -n cnpg-system set env deployment/cnpg-plugin-pgdump SIDECAR_IMAGE=ghcr.io/odit-services/cnpg-plugin-pgdump:main
```

`SIDECAR_IMAGE` is the image of the backup sidecar: use the same image as the plugin.

Upgrade from a pre-sidecar release: update RBAC (`roles`/`rolebindings` get/create/update/delete),
restart the plugin Deployment, then restart CNPG (plugin capabilities change from
backup service to lifecycle service is picked up on operator start; CNPG >=1.28.4/>=1.29.2
reloads plugins without restart) and roll the Clusters once so pods get the sidecar.
Without `SIDECAR_IMAGE` Pod creation fails closed with a clear error instead of
scheduling an `ImagePullBackOff` init container.

Use a SemVer tag instead of `main` for production, for example `ghcr.io/odit-services/cnpg-plugin-pgdump:1.2.3`. The GitHub Actions workflow publishes branch, SemVer, and SHA tags to GHCR.

Release pages also attach a rendered `cnpg-plugin-pgdump-deployment.yaml` and `cnpg-plugin-pgdump-quickstart.tar.gz`. The quickstart archive contains Kustomize, Flux, and Argo CD examples pinned to the release tag.

Enable the plugin on a CNPG cluster:

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: my-app-db
spec:
  instances: 3
  plugins:
    - name: pgdump-backup.cloudnative-pg.io
      enabled: true
  storage:
    size: 10Gi
```

Create S3 credentials and schedule a logical backup:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: logical-backup-s3
type: Opaque
stringData:
  endpoint: https://minio.platform.svc:9000
  access-key-id: minio
  secret-access-key: minio123
  region: us-east-1
---
apiVersion: postgresql.cnpg.io/v1
kind: ScheduledBackup
metadata:
  name: logical-daily-backup
spec:
  schedule: "0 0 2 * * *"
  method: plugin
  pluginConfiguration:
    name: pgdump-backup.cloudnative-pg.io
    parameters:
      target_type: s3
      backup_user: app
      skip_inaccessible_databases: "false"
      bucket: team-backups
      path: logical
      retention_days: "30"
      endpoint_url_secret_name: logical-backup-s3
      region_secret_name: logical-backup-s3
      access_key_id_secret_name: logical-backup-s3
      secret_access_key_secret_name: logical-backup-s3
  cluster:
    name: my-app-db
```

Check status:

```sh
kubectl get scheduledbackup logical-daily-backup
kubectl get backup -l cnpg.io/scheduled-backup=logical-daily-backup
kubectl -n cnpg-system logs deployment/cnpg-plugin-pgdump
```

## Build

Using `make`:

```sh
make build
make test
make docker-build IMAGE=platform/cnpg-plugin-pgdump:latest
```

Using `task`:

```sh
task build
task test
task docker-build IMAGE=platform/cnpg-plugin-pgdump:latest
```

## E2E Tests

The Cucumber/Godog E2E suite creates a Kind cluster, installs CloudNativePG, runs RustFS as the S3 target, deploys the plugin image, and triggers a CNPG `ScheduledBackup` for each configured PostgreSQL major version.

Required local CLIs:

- `docker` or `podman`
- `kind`
- `kubectl`

The suite uses the Kind local-registry pattern on `localhost:5001` to make the locally built plugin image available to the cluster.

Run for one version:

```sh
make e2e POSTGRES_VERSIONS=16
```

Equivalent Taskfile command:

```sh
task e2e POSTGRES_VERSIONS=16
```

Run for multiple versions:

```sh
make e2e POSTGRES_VERSIONS=14,15,16,17,18
```

Run multiple versions concurrently:

```sh
make e2e POSTGRES_VERSIONS=14,15,16 E2E_PARALLELISM=3
```

Equivalent direct command:

```sh
go test -tags=e2e ./test/e2e -count=1 -timeout=45m -postgres-versions="14,15,16,17,18" -parallelism=2
```

## Runtime

See [Supported PostgreSQL Versions](#supported-postgresql-versions) for the bundled `pg_dump` binaries.

Configuration can be set with flags or environment variables:

- `--listen-address`, e.g. `:50051` for TCP or `unix:///plugins` for same-pod socket setups
- `PGDUMP_TIMEOUT`, default `12h`
- `PGDUMP_WORKDIR`, default OS temp dir (`/work`, an `emptyDir`, in the sidecar)
- `SIDECAR_IMAGE`, image of the backup sidecar injected in the PostgreSQL pods (no sidecar without it)
- `SIDECAR_CPU_REQUEST`, `SIDECAR_MEMORY_REQUEST`, `SIDECAR_EPHEMERAL_REQUEST`, `SIDECAR_CPU_LIMIT`, `SIDECAR_MEMORY_LIMIT`, `SIDECAR_EPHEMERAL_LIMIT`, default requests and limits of the sidecar (none by default)

A Cluster can override the sidecar requests and limits with the plugin parameters `sidecar_cpu_request`, `sidecar_memory_request`, `sidecar_ephemeral_request`, `sidecar_cpu_limit`, `sidecar_memory_limit` and `sidecar_ephemeral_limit`, for example to keep the Guaranteed QoS class (requests equal to limits in every container):

```yaml
spec:
  plugins:
    - name: pgdump-backup.cloudnative-pg.io
      parameters:
        sidecar_cpu_request: "1"
        sidecar_cpu_limit: "1"
        sidecar_memory_request: 256Mi
        sidecar_memory_limit: 256Mi
```

Dumps are staged on the node-local `emptyDir` (`/work`) before upload, so a node needs roughly the
largest database size as free local disk during the backup. Set `sidecar_ephemeral_request`/`limit`
(or the `SIDECAR_EPHEMERAL_*` defaults) so scheduling accounts for it; without a limit a very large
dump can fill the node disk and get the instance Pod evicted.

S3 configuration belongs to the `ScheduledBackup`. The plugin does not read S3 settings from Deployment environment variables.

## Backup (On-Demand)

A one-time ad-hoc backup uses the standard CNPG `Backup` resource with `method: plugin`:

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata:
  name: logical-manual-backup
spec:
  method: plugin
  pluginConfiguration:
    name: pgdump-backup.cloudnative-pg.io
    parameters:
      target_type: s3
      backup_user: app
      skip_inaccessible_databases: "false"
      bucket: team-backups
      path: logical
      retention_days: "30"
      endpoint_url_secret_name: logical-backup-s3
      region_secret_name: logical-backup-s3
      access_key_id_secret_name: logical-backup-s3
      secret_access_key_secret_name: logical-backup-s3
  cluster:
    name: my-app-db
```

The S3 secret and cluster plugin config from the quickstart apply here as well.

## ScheduledBackup

For recurring backups use the standard CNPG `ScheduledBackup` with `method: plugin`:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: logical-backup-s3
type: Opaque
stringData:
  endpoint: https://minio.platform.svc:9000
  access-key-id: minio
  secret-access-key: minio123
  region: us-east-1
---
apiVersion: postgresql.cnpg.io/v1
kind: ScheduledBackup
metadata:
  name: logical-daily-backup
spec:
  schedule: "0 0 2 * * *"
  method: plugin
  pluginConfiguration:
    name: pgdump-backup.cloudnative-pg.io
    parameters:
      target_type: s3
      backup_user: app
      skip_inaccessible_databases: "false"
      bucket: team-backups
      path: logical
      object_key_template: "{namespace}/{cluster}/{database}/{backup_id}.dump"
      retention_days: "30"
      endpoint_url_secret_name: logical-backup-s3
      endpoint_url_secret_key: endpoint
      region_secret_name: logical-backup-s3
      region_secret_key: region
      access_key_id_secret_name: logical-backup-s3
      access_key_id_secret_key: access-key-id
      secret_access_key_secret_name: logical-backup-s3
      secret_access_key_secret_key: secret-access-key
  cluster:
    name: my-app-db
```

Secret ref parameter defaults:

- `endpoint_url_secret_key`: `endpoint`
- `region_secret_key`: `region`
- `access_key_id_secret_key`: `access-key-id`
- `secret_access_key_secret_key`: `secret-access-key`

The bucket can be set directly via `bucket` or read from a Kubernetes Secret via `bucket_secret_name` / `bucket_secret_key` (default key: `bucket`). This is useful for tools like [s3ops](https://github.com/odit-services/s3ops) that manage per-service S3 configuration. When both are specified, the secret value takes precedence.

`backup_user` controls which PostgreSQL role runs database discovery and `pg_dump`. It defaults to `app`. The plugin reads credentials from CNPG-style Kubernetes Secrets: `app` uses `<cluster>-app`, `postgres` uses `<cluster>-superuser` and requires `spec.enableSuperuserAccess: true`, and any other value uses `<cluster>-<backup_user>`.

`skip_inaccessible_databases` controls database discovery when the backup user cannot connect to every database. It defaults to `false`, so the plugin attempts every non-template database that allows connections and fails clearly if `pg_dump` lacks permission. Set it to `"true"` to skip databases where the backup user lacks `CONNECT` privilege.

`path` and `object_key_template` are configured per `ScheduledBackup`, so each CNPG cluster can use its own bucket or object layout. `path` is an optional prefix. `object_key_template` defaults to `{namespace}/{cluster}/{database}/{backup_id}.dump` and supports these placeholders:

- `{namespace}`
- `{cluster}`
- `{database}`
- `{backup_id}`
- `{timestamp}`

The template must include `{database}` and `{backup_id}` to avoid overwriting dumps. For a bucket dedicated to one CNPG cluster, a compact layout can be:

```yaml
parameters:
  bucket: my-app-db-backups
  path: logical
  object_key_template: "{database}/{timestamp}/{backup_id}.dump"
```

Object keys are written as:

```text
<path>/<rendered-object-key-template>
```

## Integrity

Every dump is checksummed on upload:

- SHA-256 of the dump is computed locally, stored as S3 object metadata
  (`x-amz-meta-sha256`) and as a `<key>.sha256` sidecar in `sha256sum`
  format, so a restore can verify with `sha256sum -c` or via `HeadObject`.
- Uploads send a full-object `CRC64NVME` checksum (`ChecksumType:
  FULL_OBJECT`), so S3 rejects a corrupted transfer. Large dumps use
  multipart upload, where `CRC64NVME` stays a full-object checksum.
  Dumps larger than the 5 GB single-PUT limit are split into parts
  automatically (fixes #20).
- After upload the plugin runs `HeadObject` with `ChecksumMode: ENABLED`
  and fails the backup when size, `sha256` metadata, sidecar, or CRC do not
  match. Corrupt uploads are deleted.
- Retention deletes expired dumps together with their `.sha256` sidecars.

Verify manually:

```sh
aws s3 cp s3://team-backups/logical/ns/cluster/app/backup.dump /tmp/backup.dump
aws s3 cp s3://team-backups/logical/ns/cluster/app/backup.dump.sha256 /tmp/
cd /tmp && sha256sum -c backup.dump.sha256
aws s3api head-object --bucket team-backups --key logical/ns/cluster/app/backup.dump --checksum-mode ENABLED
```

### S3 compatibility (IONOS, RustFS, MinIO, Wasabi)

- Recent backends with `CRC64NVME`: AWS S3, MinIO >= Jan 2025, current
  RustFS, Wasabi API, Ceph Tentacle >= 20.2. Uploads use `CRC64NVME`
  + `FULL_OBJECT`, verified via `HeadObject`.
- Older backends without `CRC64NVME` (older Ceph/IONOS, old MinIO):
  the first upload attempt fails with `InvalidRequest`/`NotImplemented`/
  `XAmzContentSHA256Mismatch` mentioning checksums. The plugin then falls
  back automatically: SDK auto-checksums disabled
  (`RequestChecksumCalculationWhenRequired`), upload with SHA-256 metadata
  + sidecar only, verified via `HeadObject` size/metadata plus a streaming
  `GetObject` SHA-256 re-check. No config needed; restores still verify via
  sidecar/`Download`.
- Real corruption (`BadDigest`, `ChecksumMismatch`) never falls back —
  the backup fails as intended.

Known quirks: RustFS #2282 returns differing `CRC64NVME` for single- vs
multipart uploads of identical bytes; the plugin compares S3-to-S3
(`UploadOutput` vs `HeadObject`), so backups still succeed, with SHA-256
as end-to-end guarantee.

### Verify the dump content (`table_hashes`)

The checksums above prove that the stored file is the file `pg_dump` wrote,
not that the file holds the data of the database (a memory error during the
dump is checksummed as is). With `table_hashes: "true"`, `pg_dump` runs in
the snapshot of a `REPEATABLE READ` transaction that meanwhile computes, for
every table, the row count and an order-independent hash of the rows, stored
next to the dump as `<key>.tables.json`.

The `verify` command checks that a dump restores: it creates a 1-instance
Cluster with the image of the source Cluster (same extensions), restores the
dump into it and deletes it. When the backup has `<key>.tables.json`, it also
compares every table with these hashes. Run it as a
Job: the temporary Cluster is owned by the Job, so `ttlSecondsAfterFinished`
also removes it (and its PVC) if the Job could not clean up.

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: pgdump-verify
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: pgdump-verify
rules:
  - {apiGroups: [postgresql.cnpg.io], resources: [clusters], verbs: [get, create, delete]}
  - {apiGroups: [""], resources: [secrets], verbs: [get]} # superuser secret of the temporary Cluster
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: pgdump-verify
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: pgdump-verify}
subjects: [{kind: ServiceAccount, name: pgdump-verify}]
---
apiVersion: batch/v1
kind: Job
metadata:
  name: verify-logical-backup
spec:
  backoffLimit: 0
  ttlSecondsAfterFinished: 3600
  template:
    spec:
      restartPolicy: Never
      serviceAccountName: pgdump-verify
      containers:
        - name: verify
          image: ghcr.io/odit-services/cnpg-plugin-pgdump:<tag>
          args: [verify, --endpoint=$(S3_ENDPOINT), --bucket=team-backups, --source-cluster=my-app-db,
                 --storage-size=10Gi, --workdir=/work, --key=logical/ns/my-app-db/app/backup.dump]
          env:
            - {name: POD_NAMESPACE, valueFrom: {fieldRef: {fieldPath: metadata.namespace}}}
            - {name: JOB_NAME, valueFrom: {fieldRef: {fieldPath: "metadata.labels['batch.kubernetes.io/job-name']"}}}
            - {name: JOB_UID, valueFrom: {fieldRef: {fieldPath: "metadata.labels['batch.kubernetes.io/controller-uid']"}}}
            - {name: S3_ENDPOINT, valueFrom: {secretKeyRef: {name: logical-backup-s3, key: endpoint}}}
            - {name: AWS_ACCESS_KEY_ID, valueFrom: {secretKeyRef: {name: logical-backup-s3, key: access-key-id}}}
            - {name: AWS_SECRET_ACCESS_KEY, valueFrom: {secretKeyRef: {name: logical-backup-s3, key: secret-access-key}}}
          volumeMounts: [{name: work, mountPath: /work}]
      volumes: [{name: work, emptyDir: {}}] # holds the downloaded dump
```

The Job fails when the restore fails, or lists the differing tables when the
restored data differs from the hashes.

## Notes

- The sidecar connects to the PostgreSQL instance of its pod: `localhost`, port from `postgresql.parameters.port` or `5432`.
- Credentials are read from the secret selected by `backup_user`; by default this is the CNPG application secret: `<cluster>-app`.
- Databases are discovered with `SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate` by default. With `skip_inaccessible_databases: "true"`, discovery adds `has_database_privilege(datname, 'CONNECT')` so databases the configured role cannot connect to are skipped.
- Retention deletes objects whose backup timestamp in the filename is older than `retention_days`.
- Trust boundary: `Pre` grants the Cluster Pod service account `get` on the secrets named in the Backup parameters. Anyone who can create `Backup`/`ScheduledBackup` objects for this plugin can therefore expose the named secrets to the Cluster pods — restrict Backup creation RBAC accordingly. Grants accumulate per Cluster and are removed when the plugin is deregistered.
