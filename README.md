# Percona Server for MongoDB Provider

[![CI](https://github.com/openeverest/provider-percona-server-mongodb/actions/workflows/ci.yaml/badge.svg?branch=main)](https://github.com/openeverest/provider-percona-server-mongodb/actions/workflows/ci.yaml)
[![Release](https://img.shields.io/github/v/release/openeverest/provider-percona-server-mongodb)](https://github.com/openeverest/provider-percona-server-mongodb/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/openeverest/provider-percona-server-mongodb.svg)](https://pkg.go.dev/github.com/openeverest/provider-percona-server-mongodb)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue)](LICENSE)

Run **Percona Server for MongoDB** on Kubernetes through
[OpenEverest](https://github.com/openeverest/openeverest), backed by the
[Percona Operator for MongoDB](https://github.com/percona/percona-server-mongodb-operator).

## What this is

OpenEverest providers translate a single, technology-agnostic `Instance` custom resource into
the native custom resources of an upstream Kubernetes operator — for databases, but equally
for caches, message queues, object storage, or model-serving runtimes. This repository is the
provider for **Percona Server for MongoDB**: it owns the technology-specific knowledge —
topologies, versions, parameters, backup wiring — so that users, the API server, and the UI
stay technology-agnostic.

> [!IMPORTANT]
> **This provider is not standalone.** It requires an OpenEverest installation (core CRDs and
> controller) in the cluster. Installing this chart on its own does nothing.
> See [Install OpenEverest](https://openeverest.io/documentation/current/quick-install.html).

```mermaid
flowchart LR
    U([User / API / UI]) -->|creates| I["Instance<br/>core.openeverest.io"]
    I --> P["provider-percona-server-mongodb<br/>(this repository)"]
    P -->|reconciles into| O["PerconaServerMongoDB<br/>psmdb.percona.com/v1"]
    O --> W["Percona Operator for MongoDB"]
    W --> R[("Workloads, Services,<br/>Secrets, PVCs")]
    P -->|status, endpoints,<br/>credentials| I
```

The provider watches `Instance` resources whose `spec.providerRef.name` is
`percona-server-mongodb`, and reports workload health back onto `Instance.status`. It never
manages pods directly — all lifecycle work is delegated to the operator.

## Compatibility

| provider-percona-server-mongodb | OpenEverest | Percona Operator for MongoDB | Kubernetes |
|---|---|---|---|
| `0.8.x` | `2.0.0-rc.1` | `1.24.x` | `1.35+` |
| `0.7.x` | `2.0.0-alpha.2` | `1.24.x` | `1.35+` |
| `0.6.x` | `2.0.0-alpha.1` | `1.23.x` | `1.32` – `1.34` |
| `0.5.x` | `2.0.0-dev.4` | `1.23.x` | `1.30` – `1.34` |
| `0.4.x` | `2.0.0-dev.4` | `1.22.x` | `1.30` – `1.34` |
| `0.3.x` | `2.0.0-dev.3` | `1.22.x` | `1.30` – `1.34` |
| `0.2.x` | `2.0.0-dev.2` | `1.22.x` | `1.30` – `1.34` |
| `0.1.x` | `2.0.0-dev.1` | `1.22.x` | `1.30` – `1.34` |

Each chart also names the OpenEverest it is built for, in the `openeverest.io/contract-version`
annotation of its `Chart.yaml`, which `make generate` writes. Installing it on an OpenEverest
that does not serve that version fails; see [Installation](#installation).

## Capabilities

What you can do to a running instance through the `Instance` API. Upgrading the
provider itself is covered under [Installation](#installation).

| Capability | Status | Notes |
|---|---|---|
| Provisioning | ✅ | |
| Horizontal scaling | ✅ | `spec.components.<name>.replicas` |
| Vertical scaling (CPU / memory) | ✅ | `spec.components.<name>.resources` |
| Version upgrades | ✅ | of the deployed MongoDB version — change `spec.version`; see [Versions](#versions) |
| Custom configuration | ✅ | `mongod` / `mongos` config via the component's `configuration` parameter |
| Exposure | ✅ | `spec.components.<name>.service.type`: `ClusterIP` (default), `LoadBalancer` or `NodePort`. `replicaSet` topology: only `engine` is exposed (there is no proxy in front of it). `sharded` topology: only `proxy` (`mongos`) is exposed — shards and config servers are never reachable directly, clients always go through `mongos`. `service.annotations` and, for `LoadBalancer`, `service.loadBalancerSourceRanges` are also supported, and are exposed in the UI as well, under **Advanced configuration** (`replicaSet`) and **Routers** (`sharded`) |
| Monitoring | ✅ | PMM, metrics through mongodb_exporter, and native MongoDB server logs via `spec.monitoring.destinations` — see [Monitoring](#monitoring) |
| TLS | ✅ | on by default; generated, cert-manager or your own certificates — see [TLS](#tls) |
| Pod scheduling | ✅ | affinity and topology spread per component — see [Pod scheduling](#pod-scheduling) |
| Hidden members | ✅ | `replicaSet` topology: `spec.components.hidden` — see [Hidden members](#hidden-members) |

Stateful workloads additionally report:

| Capability | Status | Notes |
|---|---|---|
| Persistent storage | ✅ | `spec.components.engine.storage`; volumes can be kept on deletion — see [Data retention](#data-retention) |
| Storage expansion | ✅ | when the StorageClass allows volume expansion |
| Storage shrink | ✅ | opt in with `spec.parameters.storageScaling.enableVolumeShrink`; replaces and resynchronizes each PVC on a healthy cluster |
| Vertical pod autoscaling | ✅ | `spec.parameters.vpa` consumes recommendations from externally managed VPA objects; the provider and VPA controller must not both update pods |
| Backups (on demand) | ✅ | operator-native (`executionMode: ProviderManaged`) via Percona Backup for MongoDB |
| Backups (scheduled) | ✅ | per-storage schedules on `spec.backup.storages[].schedules[]` |
| Point-in-time recovery | ✅ | one storage may enable PITR. An in-place restore stops it until the next backup completes, so take one after restoring; meanwhile `status.backup.storages[].pitr` has the reason `BackupRequired` |
| Restore | ✅ | in place, and into a new Instance via `spec.dataSource` |

## Installation

The provider chart is published as an OCI artifact to GitHub Container Registry:

```bash
helm install provider-percona-server-mongodb \
  oci://ghcr.io/openeverest/charts/provider-percona-server-mongodb \
  --version 0.8.0 \
  --namespace everest-system
```

- The Percona Operator for MongoDB is bundled as a chart dependency and is installed
  automatically.
- The chart registers an admission webhook, so an invalid `Instance` is rejected when it is
  written, with every error and its field path. Its serving certificate is generated by the
  chart and kept across upgrades; set `admission.certManager.enabled=true` to have
  cert-manager issue it, or supply one through `admission.certs`. If the provider is down,
  writes are admitted and the `Instance` reports the errors in its `Ready` condition. A
  missing or incomplete object the `Instance` names, such as its user Secret, is never a
  reason to reject it: `kubectl` prints a warning, and the `Instance` reports it once
  created.
- The install fails, before anything is applied, when the OpenEverest in the cluster does not
  serve the OpenEverest the chart is built for, and the error names the OpenEverest it needs.
  To install anyway, set `compatibility.acknowledge.coreVersion` to the OpenEverest version the
  cluster runs, which the error also names. It holds on that release and on later ones that keep
  its contract, such as its patch releases, and expires with the first OpenEverest release that
  changes the contract, which is checked again.
- Argo CD renders the chart without reading the cluster, so that check passes there, and
  OpenEverest refuses the `Provider`, its `BackupClass` and the presets when they are applied.
  The chart sets no annotation for any tool itself: `openeverest.annotations` adds annotations
  to those objects. With `argocd.argoproj.io/sync-wave: "-1"`, for example, Argo CD applies them
  before the provider's `Deployment` and the bundled operator, so when OpenEverest refuses them
  the sync stops before anything runs.

Upgrade and uninstall:

```bash
helm upgrade provider-percona-server-mongodb \
  oci://ghcr.io/openeverest/charts/provider-percona-server-mongodb --version 0.8.0
helm uninstall provider-percona-server-mongodb --namespace everest-system
```

A pre-upgrade hook checks that every Instance can follow the new bundled operator, then
upgrades the operator's CRDs — Helm itself installs the CRDs of a chart dependency only once.
Uninstalling the chart does **not** delete running `Instance` resources or their data.

## Usage

Verify that the provider registered itself:

```bash
kubectl get providers.core.openeverest.io percona-server-mongodb
```

Create an instance:

```yaml
apiVersion: core.openeverest.io/v1
kind: Instance
metadata:
  name: my-instance
spec:
  providerRef:
    name: percona-server-mongodb
  components:
    engine:
      type: mongod
      replicas: 3
      resources:
        requests:
          cpu: 500m
          memory: 2G
      storage:
        size: 10Gi
```

Component names are defined by this provider — see [definition/provider.yaml](definition/provider.yaml).
`spec.version` and `spec.topology` are optional; the provider defaults apply.
More examples live in [examples/](examples/).

Watch it come up and read the connection details:

```bash
kubectl get instance my-instance -w
kubectl get instance my-instance -o jsonpath='{.status.connection}'
```

Credentials are in the secret named by `.status.connection.credentialsSecretRef`.

### Status

The provider reports what it observes, and OpenEverest derives the `Instance` conditions from
it the same way for every provider.

| Condition | What this provider reports |
|---|---|
| `Available` | `True` while every replica set, and the config servers of a sharded cluster, have a member in state `PRIMARY`, and a sharded cluster has a `mongos` ready. A shard that is still being added does not count. It is read from the member states the operator records in the `PerconaServerMongoDB` status, so a replica set stays available through a rolling restart. It is `Unknown` when the operator has not recorded them, and `False` while a restore runs or the cluster is paused. The reason and message name the replica set, for example `NoPrimary`: "Replica set rs1 has no primary". |
| `Ready` | `True` once the cluster runs what the `Instance` asks for: the operator reports it ready for the latest generation of the `PerconaServerMongoDB`, and every StatefulSet runs its latest pod template. Until then the message says what is being waited for. |
| `Restoring` | `True` while a `Restore` of the `Instance` runs, and while a new `Instance` is seeded from `spec.dataSource`. |
| `Upgrading` | `True` while a new engine image rolls out. |

The connection details Secret is written the first time the database is available, and kept
current while a change rolls out.

Each component reports `desiredReplicas`, the pods it will have once the cluster runs the `Instance`'s current spec, defaults included: `engine` counts the members of every shard, `hidden` (replica set topology only) counts members still held back while the volumes of earlier ones are deleted, `configServer` and `proxy` are reported only when sharded, and `backupAgent`, a sidecar, is not reported.

A problem makes the `Instance` not `Ready`, with a reason that says what is wrong:

| Reason | Cause |
|---|---|
| `PausedOutsideOpenEverest` | `spec.pause` is set on the `PerconaServerMongoDB`. Nothing but unsetting it there starts the database again. |
| `NoPrimary` | The operator could not find a primary in a replica set. |
| `AuthenticationFailed` | `mongod` rejects the operator's credentials, for example because the users Secret does not match the data. |
| `ConfigurationRejected` | The operator refuses the cluster's configuration. |
| `TLSCertificatesNotReady` | The operator cannot get the cluster's certificates. |
| `CrashLoopBackOff` | The operator found a pod in a crash loop. |
| `EngineError` | Any other error the operator reports; the message quotes it. |

Two operator errors are not problems, because the operator retries them on its next pass: a pod that takes longer than the operator's wait limit to restart, and a write that conflicted with another one. While either lasts, the `Instance` waits and says so.

## Topologies

<!-- BEGIN GENERATED: topologies -->
| Topology | Default | Description |
|---|---|---|
| `replicaSet` | ✅ | A single replica set (`engine`), 3 members by default |
| `sharded` | | Sharded cluster: `engine` shards, `configServer`, and `mongos` routers (`proxy`); shard count via the topology's `numShards` parameter |
<!-- END GENERATED: topologies -->

The `backupAgent` component is optional in both topologies, and the `hidden` component
(see [Hidden members](#hidden-members)) in `replicaSet`.

## Versions

<!-- BEGIN GENERATED: versions -->
| Version bundle | Default | mongod | backup |
|---|---|---|---|
| `8.0.32` | ✅ | `8.0.32-14` | `2.15.0` |
| `8.0.12` | | `8.0.12-4` | `2.12.0` |
| `8.0.8` | | `8.0.8-3` | `2.12.0` |
| `8.0.4` | | `8.0.4-1` | `2.12.0` |
| `7.0.43` | | `7.0.43-23` | `2.15.0` |
| `7.0.18` | | `7.0.18-11` | `2.12.0` |
| `6.0.29` | | `6.0.29-23` | `2.15.0` |
| `6.0.21` | | `6.0.21-18` | `2.12.0` |
| `6.0.19` | | `6.0.19-16` | `2.12.0` |
<!-- END GENERATED: versions -->

Source of truth: [definition/versions.yaml](definition/versions.yaml).

MongoDB only supports upgrading one major version at a time (6.0 → 7.0 → 8.0), and the
operator must already support the target version — upgrade the provider chart first.

## Configuration

- **Chart values:** [charts/provider-percona-server-mongodb/values.yaml](charts/provider-percona-server-mongodb/values.yaml)
- **Instance parameters:** per-component and per-topology `parameters` schemas, defined under
  [definition/](definition/) and published on the `Provider` resource
  (`kubectl get provider percona-server-mongodb -o yaml`). The provider rejects an Instance
  that does not match them, and the UI checks the form against them as you type.

The technology-specific knobs worth knowing about:

| Parameter | Applies to | Purpose |
|---|---|---|
| `configuration` | `engine`, `configServer`, `proxy` | Raw `mongod` / `mongos` configuration passed to the operator |
| `storageReclaimPolicy` | `engine` | `Delete` (default) or `Retain` the data volumes when the `Instance` is deleted — see [Data retention](#data-retention) |
| `numShards` | `sharded` topology | Number of shards to provision |

### Data retention

Deleting an `Instance` deletes its data volumes and the Secrets holding its users and
encryption key. To keep them, opt in:

```yaml
spec:
  components:
    engine:
      parameters:
        storageReclaimPolicy: Retain
```

The setting covers every replica set, config servers included, and can be changed at any
time before the `Instance` is deleted.

With `Retain`, creating an `Instance` with the same name in the same namespace starts it on
the old data. Keep in mind:

- Wait until the old `PerconaServerMongoDB` object and its pods are gone.
- Use the same topology and number of shards and members, storage at least as large, and a
  compatible MongoDB version.
- The retained `<name>-credentials` Secret is reused, so the old passwords apply even
  if the new `Instance` sets `userSecretRef`.
- Hidden members' volumes are not kept; they copy the data again.
- Volumes of members or shards removed by scaling down are not cleaned up.

To free the storage later, delete the PVCs labelled `app.kubernetes.io/instance=<name>` and
the Secrets `<name>-credentials`, `internal-<name>-users` and
`<name>-mongodb-encryption-key`.

### Credentials kept with backups

A backup holds the database users, so an `Instance` seeded from it with `spec.dataSource`
must start with the passwords the users had when the backup was taken. The provider keeps
them with each `Backup`, in the Secret `<backup>-credentials-snapshot` in the `Backup`'s
namespace, written before the backup is taken and never changed. The `Backup` owns the
Secret, so it is deleted with the `Backup`.

This lets a `Backup` kept with `deletionPolicy: Orphan` seed a new `Instance` after its own
`Instance`, and the users Secret deleted with it, are gone. It also gives the right
passwords for a backup taken before they were changed.

A `Backup` taken by an earlier release gets the Secret, with the users' current passwords,
the next time the provider syncs it while its `Instance` exists. One whose `Instance` was
already deleted has none: restoring it into a new `Instance` copies the source `Instance`'s
users Secret, and fails when that Secret is gone.

### Monitoring

Monitoring is configured through `MonitoringDestination`s: each entry of
`spec.monitoring.destinations` sends the instance's monitoring data to one destination.

```yaml
spec:
  monitoring:
    destinations:
      - name: pmm
        destinationRef:
          name: pmm-prod
        # Optional; merged over the PMM client resources sized from the engine. A request
        # left unset never exceeds the limit set here.
        parameters:
          resources:
            limits:
              memory: 256Mi
      - name: prometheus
        destinationRef:
          name: prometheus
```

The provider declares its monitoring contract in
[definition/monitoring.yaml](definition/monitoring.yaml): the `pmm` integration, and a
`mongodb_exporter` metrics endpoint plus native MongoDB log streams on every `mongod`
component. Audit is declared as a sensitive log type because audit records can contain
database identities, session details and operation parameters.

- **PMM** (the `pmm` class, installed by the `monitoring-pmm` extension) is rendered by the
  provider into the operator's `spec.pmm`: the server from the destination's `parameters.url`, the
  token from the `token` key of its `ServiceAccountToken` credentials Secret, the PMM client
  image from the class. The instance's metrics in PMM carry `namespace` and
  `core_openeverest_io_instance` labels, plus `core_openeverest_io_component=proxy` on mongos.
  The operator runs the PMM client without verifying the server certificate, whatever the
  destination's `spec.tls` says, so the binding reports `Configured` with reason
  `AgentTLSNotVerified`.
- **Metrics backends** (for example the `prometheus` and `victoriametrics` classes) run a
  `mongodb_exporter` sidecar next to every mongod and mongos while one of the instance's
  destinations requires metrics. The sidecar serves on the `metrics` port (9216) and logs in
  as the operator's cluster monitor user; its image is pinned by the `mongodbExporter`
  component type in [definition/versions.yaml](definition/versions.yaml). The provider
  publishes each component's endpoint in `status.monitoring.sources` once it has a ready
  pod, and the class's extension creates the scrape resources. Adding or removing the
  sidecar restarts the pods one at a time.
- **Logs backends** can consume the JSON stdout and stderr of the `mongod` and `mongos`
  containers without a sidecar. The provider publishes one `mongodb/server` stream per
  serving `engine`, `configServer`, `proxy`, or `hidden` component. To expose Percona
  Server for MongoDB audit events through the same stream, set
  `auditLog.destination: console` in that component's `configuration`:

  ```yaml
  spec:
    components:
      engine:
        parameters:
          configuration: |
            auditLog:
              destination: console
              filter: '{ "atype": { "$in": ["authCheck", "authenticate"] } }'
  ```

  The provider then labels the component's mixed JSON stream with both
  `mongodb/server` and `audit`. Because audit records can contain identities, session
  details and operation parameters, monitoring destinations must explicitly accept the
  sensitive `audit` type (`acceptSensitiveLogTypes: [audit]`) to receive the stream.
  File, syslog, and malformed audit configurations are not advertised as container
  audit streams. Similarly, `systemLog.destination: file` removes the server type from
  the container stream; console audit output can then be published on its own.

`kubectl get monitoringbindings` lists one binding per destination entry, and the
instance's `MonitoringConfigured` condition reports whether every entry is configured.

### TLS

TLS is on by default. Configure it with the instance-wide `tls` parameter:

```yaml
spec:
  parameters:
    tls:
      mode: requireTLS                 # preferTLS (default) | requireTLS | disabled
      # Pick one certificate source, or neither to have certificates issued:
      certificateSecretName: my-tls    # tls.crt, tls.key and ca.crt
      internalCertificateSecretName: my-tls-internal  # optional; members only
      issuer:                          # cert-manager
        name: corp-ca
        kind: ClusterIssuer            # Issuer (default) | ClusterIssuer | an external issuer's kind
        group: cert-manager.io         # default; an external issuer's group, e.g. awspca.cert-manager.io
      # additionalNames: [mongo.example.com]  # not supported yet, see below
```

- **`preferTLS`** encrypts traffic between members and lets clients choose; **`requireTLS`**
  rejects clients without TLS. The two can be switched on a running instance (a rolling
  restart). **`disabled`** turns TLS off and can only be chosen at creation: turning TLS on
  or off changes how members authenticate each other.
- **Certificates** are, in order of precedence:
  1. your secrets: `certificateSecretName` (and optionally `internalCertificateSecretName`).
     Their subject alternative names must cover `localhost` and the instance's service and
     pod names (`<instance>-rs0`, `*.<instance>-rs0.<namespace>.svc.cluster.local`, plus the
     `-cfg` and `-mongos` names when sharded). A cert-manager `Certificate` writing such a
     secret works, and renewals roll out automatically; the operator never replaces the
     secrets with its own;
  2. a cert-manager `issuer` — a `ClusterIssuer` requires cert-manager in the
     `cert-manager` namespace. An external issuer (AWS Private CA, Google CAS, …) takes its
     own `kind` and `group`, e.g. `AWSPCAClusterIssuer` of `awspca.cert-manager.io`; with a
     group other than `cert-manager.io` the kind can't be `Issuer` or `ClusterIssuer`. The
     issuer must write its CA certificate to `ca.crt`;
  3. otherwise the operator issues them: through cert-manager with a CA of its own when
     cert-manager is installed (renewed automatically), or else from a CA it generates once,
     valid without expiry. Such an instance keeps its certificates if cert-manager is
     installed later: the operator's migration to cert-manager does not complete.

  The certificate source can't be changed after creation.
- **`additionalNames`** (DNS names clients connect to, such as `mongo.example.com`) are
  rejected for now: the operator can't add names to the certificates it requests
  ([K8SPSMDB-1228](https://perconadev.atlassian.net/browse/K8SPSMDB-1228)). Until it can,
  issue a certificate carrying them and set `certificateSecretName`.
- **Clients** authenticate with their password and need only the CA to verify the instance:
  the connection secret (`<instance>-conn`) carries it as `ca.crt`, and its `uri` sets `tls`
  to match the mode. TLS clients don't need a client certificate; on instances created
  before this was supported, accepting them waits for the
  `tls-clients-without-certificates` maintenance approval (a rolling restart).

#### Bring your own CA

To have your company CA sign the certificates, give cert-manager the CA as a
`ClusterIssuer` and point the instance at it:

```sh
kubectl -n cert-manager create secret tls company-ca --cert=ca.crt --key=ca.key
```

```yaml
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: company-ca
spec:
  ca:
    secretName: company-ca
---
apiVersion: core.openeverest.io/v1
kind: Instance
metadata:
  name: my-mongodb
spec:
  providerRef:
    name: percona-server-mongodb
  parameters:
    tls:
      mode: requireTLS
      issuer:
        name: company-ca
        kind: ClusterIssuer
  # components: ...
```

Clients that trust the company CA verify the instance without extra configuration; the
connection secret's `ca.crt` is the company CA as well. To connect with an external name
such as `mongo.company.com`, issue a certificate with a cert-manager `Certificate` that lists
it next to the in-cluster names above, and set `certificateSecretName` to its secret.

### Vertical pod autoscaling

The provider can consume recommendations from externally managed
`VerticalPodAutoscaler` objects:

```yaml
spec:
  parameters:
    vpa:
      enabled: true
      updateMode: Auto
      controlledValues: RequestsOnly
      stabilizationWindow: 5m
      minAllowed:
        cpu: 250m
        memory: 512Mi
      maxAllowed:
        cpu: "4"
        memory: 4Gi
```

Install the VPA CRD and recommender separately and leave every VPA object's own
`updatePolicy.updateMode` at `Off`; the PSMDB operator is the single writer of pod
resources. The operator uses standard object names such as
`<instance>-rs0-vpa`, `<instance>-cfg-vpa`, and `<instance>-mongos-vpa`.
`Off` only records recommendations in PSMDB status. `Auto` applies them through
SmartUpdate, optionally resizing running containers in place when
`inPlaceResize` is enabled and the cluster supports it.

### Pod scheduling

Each component's `schedulingPolicy` accepts `affinity` and `topologySpreadConstraints`;
the UI edits affinity under **Advanced configuration → Pod scheduling policy**, one tab per
component:

```yaml
spec:
  components:
    engine:
      schedulingPolicy:
        affinity:
          nodeAffinity:
            requiredDuringSchedulingIgnoredDuringExecution:
              nodeSelectorTerms:
                - matchExpressions:
                    - {key: node-pool, operator: In, values: [databases]}
          podAntiAffinity:
            requiredDuringSchedulingIgnoredDuringExecution:
              - topologyKey: kubernetes.io/hostname
                labelSelector:
                  matchLabels:
                    core.openeverest.io/instance: my-mongodb
                    core.openeverest.io/component: engine
                matchLabelKeys: [app.kubernetes.io/replset]
```

- **By default** the members of every replica set — each shard and the config servers — are
  required to run on separate nodes, and so are hidden members among themselves; `mongos`
  routers hold no data and are not constrained.
- **An `affinity` replaces that default** for its component, so add a pod anti-affinity like
  the one above to keep members apart. Pods carry the `core.openeverest.io/instance` and
  `core.openeverest.io/component` labels. All shards share one `engine` affinity;
  `matchLabelKeys` narrows the selector to the pod's own replica set (Kubernetes 1.31+;
  without it, members of all shards are kept apart). An empty affinity (`{}`) sets no
  constraints.
- **`topologySpreadConstraints`** without a `labelSelector` count the component's own pods.
- `nodeSelector`, `tolerations` and `schedulerName` are not supported yet.

### Hidden members

Hidden members hold a full copy of the data and vote in elections, but applications never
reach them and they never become primary. Use them to run backups, analytics or reporting
without loading the members that serve the application. Available in the `replicaSet`
topology; the UI has a **Hidden nodes** switch under **Resources**.

```yaml
spec:
  components:
    engine:
      replicas: 3
      # ...
    hidden:
      replicas: 2
      resources:          # optional, defaults to the engine's
        limits: {cpu: "2", memory: 8Gi}
      storage:            # optional, defaults to the engine's
        size: 100Gi
        storageClass: standard
      schedulingPolicy:   # optional, e.g. place them on an analytics node pool
        affinity: {}
```

- **Voting:** hidden members vote, so `replicas` must be even (the engine's is odd) and the
  engine and hidden replicas together at most 7, MongoDB's limit on voting members.
- **Turning them off:** remove the component (core keeps its `replicas` from being removed
  once set). The provider deletes the hidden members' volumes once their pods are gone — also
  those left by scaling down — so hidden members added later start from a fresh copy. Hidden
  members turned on again before that start once the old volumes are deleted.
- **Storage class:** can't change while hidden members run (their StatefulSet's volumes are
  immutable); the provider keeps the current class. Turn them off and on again to change it.
- **Configuration:** they run the engine's image and `mongod` configuration. Resources fall
  back to the engine's field by field. Leave `storage` out to match the engine's; a `storage`
  that is set needs a `size`, can't be removed afterwards, and takes the engine's
  `storageClass` when it sets none.
- **Monitoring:** they carry the same metrics exporter and native log stream, published
  as their own `hidden` monitoring endpoints.
- **Clients:** the connection details list only the data-bearing members.
- **Backups:** Percona Backup for MongoDB takes backups from a hidden member when one is
  available (they get backup priority 2.0; the others the default 1.0, the primary included).

## Development

Requires Go (see [go.mod](go.mod)), Docker, Helm, kubectl, and a Kubernetes cluster you can
reach. [dev/README.md](dev/README.md) covers the environment end to end: the recommended
local k3d setup, running against a cluster you already have, and every `dev/.env` setting.

```bash
make dev-up             # local cluster + Tilt dev environment (see dev/README.md)
make generate           # RBAC, provider spec, Helm chart sync, OpenEverest stamp
make run                # run the provider locally against the cluster
make test-unit
make test-integration   # chainsaw suites under test/integration/
make dev-down
```

`make help` lists every target. `make verify` fails when generated files are stale or the
chart is not stamped with the OpenEverest the provider is built against — run `make generate`
and commit the result.

The provider contract (`Validate` / `Sync` / `Status` / `Cleanup`), RBAC markers, watches,
code generation, and the backup/restore interfaces are documented once for all providers in
[PROVIDER_DEVELOPMENT.md](https://github.com/openeverest/provider-sdk/blob/main/PROVIDER_DEVELOPMENT.md).

### Layout

| Path | Purpose |
|---|---|
| `cmd/provider/` | Entry point |
| `internal/provider/` | `ProviderInterface` implementation, backup interfaces, RBAC markers |
| `internal/common/` | Component name constants |
| `definition/` | Provider identity, component types, versions, topologies, backup classes |
| `charts/provider-percona-server-mongodb/` | Helm chart (`generated/`, the `Chart.yaml` stamp, `templates/_openeverest_contract.tpl` and `templates/openeverest-compat-check.yaml` are produced by `make generate`) |
| `config/rbac/role.yaml` | Generated `ClusterRole` — do not edit |
| `test/integration/` | Chainsaw suites: `core`, `backup`, `monitoring` |
| `test/e2e/` | Playwright end-to-end tests against the Everest UI |
| `test/vars.sh` | Pinned operator and workload versions used by tests |
| `examples/` | Example `Instance` resources |
| `dev/` | Tilt dev environment, `.env` configuration, k3d cluster config |
| `.github/workflows/` | CI: lint, build, unit and integration tests, release |

### Testing

- **Unit tests** — `make test-unit`.
- **Integration tests** — chainsaw suites under [test/integration/](test/integration/).
  Individual suites are also exposed as make targets (`make test-integration-core`,
  `make test-integration-backup`, `make test-integration-monitoring-bindings`, …).
- **End-to-end tests** — `make test-e2e` drives the Everest UI with Playwright.
- **CI** — [.github/workflows/ci.yaml](.github/workflows/ci.yaml) runs lint, build, unit
  tests, generated-file verification, Helm lint, and each integration suite on every pull
  request.

### Releasing

The release version is committed before tagging, not set at release time:

1. `make bump VERSION=X.Y.Z` sets `version` and `appVersion` in `Chart.yaml` and regenerates,
   which stamps the release into the Provider spec and the BackupClasses the image embeds.
   Make sure the [Compatibility](#compatibility) table has a row for the `X.Y.x` series.
2. Commit the result through a pull request and merge it.
3. Tag that commit `vX.Y.Z` and push the tag. A pre-release (`vX.Y.Z-rc.1`) needs its own
   `make bump` commit too.

The image build and the release workflow both run
`go tool provider-sdk verify --release --version X.Y.Z` and fail on a tag whose commit is not
stamped with that release.

## Troubleshooting

```bash
kubectl logs -n everest-system deploy/provider-percona-server-mongodb -f
```

| Symptom | Where to look |
|---|---|
| `Instance` stuck in `Creating` | `kubectl describe instance <name>` conditions, then the provider logs |
| No `Provider` resource in the cluster | Is the chart installed? Check the provider deployment logs |
| `Instance` ignored entirely | `spec.providerRef.name` must be `percona-server-mongodb` |
| `PerconaServerMongoDB` created but no pods | Inspect the `PerconaServerMongoDB` status — the failure is upstream in the operator |
| Backups never complete | Check the `Backup` resource status and the `percona-backup-mongodb` agent container logs |

Replica-set members below 3, and `mongos` below 3, are provisioned with the operator's
"unsafe" flags for size only — they are fine for development but not for production.

## Contributing

Issues and pull requests are welcome. See
[PROVIDER_DEVELOPMENT.md](https://github.com/openeverest/provider-sdk/blob/main/PROVIDER_DEVELOPMENT.md)
and the [OpenEverest Code of Conduct](https://github.com/openeverest/openeverest/blob/main/CODE_OF_CONDUCT.md).

## Security

Report vulnerabilities per the
[OpenEverest security policy](https://github.com/openeverest/openeverest/blob/main/SECURITY.md).
Please do not open public issues for security reports.

## License

Apache License 2.0 — see [LICENSE](LICENSE) for details.
