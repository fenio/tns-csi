# TrueNAS Scale CSI Driver Helm Chart

A Container Storage Interface (CSI) driver for TrueNAS Scale 25.10+ that enables dynamic provisioning of storage volumes in Kubernetes clusters.

## Features

- **Dynamic Volume Provisioning**: Automatically create and delete storage volumes
- **Multiple Protocols**: Support for NFS, NVMe-oF, iSCSI, and SMB
- **Volume Snapshots**: Create, delete, and restore from snapshots (all protocols)
- **Detached Snapshots**: Independent snapshot copies that survive source volume deletion
- **Volume Cloning**: Create new volumes from existing snapshots
- **Volume Expansion**: Resize volumes without pod recreation
- **Volume Retention**: Optional `deleteStrategy: retain` to keep volumes on PVC deletion
- **Volume Adoption**: Migrate volumes between clusters with `markAdoptable` / `adoptExisting`
- **Volume Name Templating**: Customize volume names with Go templates or prefix/suffix
- **ZFS Native Encryption**: Per-volume encryption with passphrase, hex key, or auto-generated keys
- **Configurable Mount Options**: Customize mount options via StorageClass `mountOptions`
- **SELinux Mount Labeling**: Optional kubelet-managed per-pod SELinux mount contexts
- **Configurable ZFS Properties**: Set compression, dedup, recordsize, etc. via StorageClass parameters
- **WebSocket API**: Real-time communication with TrueNAS using WebSockets with automatic reconnection
- **Production Ready**: Connection resilience, proper cleanup, comprehensive error handling

## Prerequisites

- Kubernetes 1.20+
- Helm 3.0+
- **TrueNAS Scale 25.10 or later** (required for full feature support including NVMe-oF)
- TrueNAS API key with appropriate permissions (create in TrueNAS UI: Settings > API Keys)
- For NFS: NFS client utilities on all nodes (`nfs-common` on Debian/Ubuntu)
- For NVMe-oF: Linux kernel with nvme-tcp module support, NVMe-oF port configured in TrueNAS (Shares > NVMe-oF Targets > Ports)
- For iSCSI: `open-iscsi` on all nodes, iSCSI portal configured in TrueNAS (Shares > iSCSI)
- For Snapshots: VolumeSnapshot CRDs installed in the cluster (see [Snapshot Configuration](#snapshot-configuration))

## Installation

The chart installs all namespaced resources into the Helm release namespace. The recommended namespace for new installations is `tns-csi`; every install command should pass `--namespace tns-csi --create-namespace`. The former `namespace` value has been removed and is no longer honored.

When upgrading, always use the namespace that already contains the Helm release. Existing installations usually use `kube-system`; changing the release namespace during an upgrade creates a separate release instead of moving the existing one.

### Quick Start - NFS (Using OCI Registry)

```bash
helm install tns-csi oci://registry-1.docker.io/bfenski/tns-csi-driver \
  --namespace tns-csi \
  --create-namespace \
  --set truenas.url="wss://YOUR-TRUENAS-IP:443/api/current" \
  --set truenas.apiKey="YOUR-API-KEY" \
  --set storageClasses[0].pool="YOUR-POOL-NAME" \
  --set storageClasses[0].server="YOUR-TRUENAS-IP"
```

Replace:
- `YOUR-TRUENAS-IP` - TrueNAS server IP address
- `YOUR-API-KEY` - API key from TrueNAS (Settings > API Keys)
- `YOUR-POOL-NAME` - ZFS pool name (e.g., `tank`, `storage`)

### Installation from Local Chart

If you've cloned the repository, you can install from the local chart:

```bash
helm install tns-csi ./charts/tns-csi-driver -n tns-csi \
  --create-namespace \
  --set truenas.url="wss://YOUR-TRUENAS-IP:443/api/current" \
  --set truenas.apiKey="YOUR-API-KEY" \
  --set storageClasses[0].pool="YOUR-POOL-NAME" \
  --set storageClasses[0].server="YOUR-TRUENAS-IP"
```

### Installation with Values File

Create a `my-values.yaml` file:

```yaml
truenas:
  # WebSocket URL format: wss://<host>:<port>/api/current
  url: "wss://YOUR-TRUENAS-IP:443/api/current"
  # API key from TrueNAS UI
  apiKey: "1-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"

storageClasses:
  - name: truenas-nfs
    enabled: true
    protocol: nfs
    pool: "tank"
    server: "YOUR-TRUENAS-IP"
    # Optional: specify parent dataset (must exist on TrueNAS)
    # parentDataset: "k8s-volumes"
    mountOptions:
      - hard
      - nfsvers=4.1
      - noatime
```

Install with:
```bash
helm install tns-csi oci://registry-1.docker.io/bfenski/tns-csi-driver \
  --namespace tns-csi \
  --create-namespace \
  --values my-values.yaml
```

Or from local chart:
```bash
helm install tns-csi ./charts/tns-csi-driver \
  --namespace tns-csi \
  --create-namespace \
  --values my-values.yaml
```

### Example Configurations

#### NFS Only (Recommended for most use cases)

```bash
helm install tns-csi oci://registry-1.docker.io/bfenski/tns-csi-driver \
  --namespace tns-csi \
  --create-namespace \
  --set truenas.url="wss://YOUR-TRUENAS-IP:443/api/current" \
  --set truenas.apiKey="your-api-key" \
  --set storageClasses[0].pool="YOUR-POOL-NAME" \
  --set storageClasses[0].server="YOUR-TRUENAS-IP"
```

#### NVMe-oF (Block storage, requires kernel modules)

```bash
helm install tns-csi oci://registry-1.docker.io/bfenski/tns-csi-driver \
  --namespace tns-csi \
  --create-namespace \
  --set truenas.url="wss://YOUR-TRUENAS-IP:443/api/current" \
  --set truenas.apiKey="your-api-key" \
  --set storageClasses[1].enabled=true \
  --set storageClasses[1].pool="YOUR-POOL-NAME" \
  --set storageClasses[1].server="YOUR-TRUENAS-IP"
```

The driver automatically creates a dedicated NVMe-oF subsystem for each volume. No pre-configured subsystem is needed — only a port must be configured in TrueNAS (Shares > NVMe-oF Targets > Ports).

#### iSCSI (Block storage, broad compatibility)

```bash
helm install tns-csi oci://registry-1.docker.io/bfenski/tns-csi-driver \
  --namespace tns-csi \
  --create-namespace \
  --set truenas.url="wss://YOUR-TRUENAS-IP:443/api/current" \
  --set truenas.apiKey="your-api-key" \
  --set storageClasses[2].enabled=true \
  --set storageClasses[2].pool="YOUR-POOL-NAME" \
  --set storageClasses[2].server="YOUR-TRUENAS-IP"
```

The driver automatically creates a dedicated iSCSI target for each volume. Only an iSCSI portal must be configured in TrueNAS (Shares > iSCSI).

### Using Kustomize

Each GitHub release includes a pre-rendered manifest (`tns-csi-driver-<version>.yaml`) with all protocols enabled and placeholder values. Create the `tns-csi` namespace before applying it, then use Kustomize patches to replace `TRUENAS_IP` and `REPLACE_WITH_API_KEY`, and remove storage classes you don't need.

```bash
kubectl create namespace tns-csi
```

## Configuration

### TrueNAS Connection Settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `truenas.url` | WebSocket URL (wss://host:port/api/current) | `""` (required) |
| `truenas.apiKey` | TrueNAS API key | `""` (required) |
| `truenas.username` | TrueNAS user that owns the API key. When set, the driver logs in with `auth.login_ex`; when empty it uses `auth.login_with_api_key`, which TrueNAS 27 deprecates | `""` |
| `truenas.existingSecret` | Name of existing Secret with `url` and `api-key` keys, and optionally `username`. The pods read it only at start, so restart them (`kubectl rollout restart`) after changing it; a chart-managed Secret restarts them automatically | `""` |
| `truenas.skipTLSVerify` | Skip TLS certificate verification | `false` |
| `truenas.maxResponseSizeMB` | Maximum size (MiB) of a single TrueNAS API response; raise if calls fail with `websocket: message too big` | `10` |

### CSI Driver Settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `csiDriverName` | Registered CSI driver name | `tns.csi.io` |
| `csiDriver.attachRequired` | Route volumes through the attach/detach controller so ReadWriteOnce is enforced across nodes. Immutable on an existing CSIDriver; see [the upgrade notes](../../docs/DEPLOYMENT.md#csidriver-attachrequired-change-v0210) | `true` |
| `fencing.enabled` | Restrict each iSCSI target to the nodes its volume is published to, so a detached node can't keep writing. Requires `csiDriver.attachRequired: true`; see [FENCING.md](../../docs/FENCING.md) | `false` |
| `csiDriver.seLinuxMount` | Advertise support for kubelet-managed SELinux context mounts (Kubernetes 1.25+) | `false` |

#### SELinux Mount Labeling

The driver passes StorageClass mount options through to the node mount command. A fixed SELinux label can therefore be configured without enabling automatic labeling:

```yaml
storageClasses:
  - name: truenas-iscsi
    # Other StorageClass settings omitted.
    mountOptions:
      - 'context=system_u:object_r:ephemeral_t:s0'
```

Use a label allowed by the SELinux policy installed on your nodes. For labels with MCS categories, preserve the inner quotes so the comma remains part of the `context` option:

```yaml
mountOptions:
  - 'context="system_u:object_r:container_file_t:s0:c123,c456"'
```

Kubernetes 1.25 and newer can derive the mount label from a pod's explicitly configured or admission-injected `seLinuxOptions`. A label assigned only by the container runtime is not sufficient. Enable this only after validating the labels generated by your Kubernetes distribution:

```yaml
csiDriver:
  seLinuxMount: true
```

This renders `CSIDriver.spec.seLinuxMount: true`. Kubernetes 1.25 through 1.27 require the alpha `SELinuxMountReadWriteOncePod` feature gate. Kubernetes 1.28 through 1.36 enable or graduate that behavior for volumes whose sole access mode is `ReadWriteOncePod`; consult the Kubernetes feature-gate documentation before using other access modes. The driver automatically adds `nosharecache` to NFS mounts that receive a `context=` option; SMB mounts already use `nosharesock`.

Keep this setting disabled on platforms whose SELinux policy does not support kubelet-derived labels. For example, Talos uses its own policy and fixed `ephemeral_t` mount options may be more appropriate. Test enforcing-mode behavior before enabling it in production.

### Storage Class Configuration

`storageClasses` is a list. Each entry creates a Kubernetes StorageClass. You can have multiple entries with the same protocol (e.g., two NFS classes with different reclaim policies). The default values file includes three entries (NFS enabled, NVMe-oF and iSCSI disabled). Add more entries to the list as needed.

**Common Fields (all protocols):**

| Field | Description | Default |
|-------|-------------|---------|
| `name` | StorageClass name (required) | — |
| `protocol` | Protocol: `nfs`, `nvmeof`, or `iscsi` (required) | — |
| `enabled` | Create this StorageClass | `true` |
| `pool` | ZFS pool name on TrueNAS (required) | `"storage"` |
| `server` | TrueNAS server IP/hostname (required) | `""` |
| `parentDataset` | Pool-relative parent dataset (pool-qualified also accepted; must exist) | `""` |
| `isDefault` | Set as default storage class | `false` |
| `reclaimPolicy` | Reclaim policy (Delete/Retain) | `Delete` |
| `volumeBindingMode` | Binding mode | `Immediate` |
| `allowVolumeExpansion` | Enable volume expansion | `true` |
| `mountOptions` | Mount options (merged with driver defaults) | `[]` |
| `deleteStrategy` | Volume deletion behavior: `delete` or `retain` | `""` |
| `nameTemplate` | Go template for volume names | `""` |
| `namePrefix` | Prefix to prepend to volume name | `""` |
| `nameSuffix` | Suffix to append to volume name | `""` |
| `commentTemplate` | Go template for dataset comment visible in TrueNAS UI | `""` |
| `markAdoptable` | Mark new volumes as adoptable for cluster migration | `""` |
| `adoptExisting` | Adopt existing TrueNAS volumes matching PVC name | `""` |
| `encryption` | Enable ZFS native encryption | `""` |
| `encryptionAlgorithm` | Encryption algorithm | `""` |
| `encryptionGenerateKey` | Auto-generate encryption key | `""` |
| `parameters` | Additional StorageClass parameters (ZFS properties, etc.) | `{}` |

**NVMe-oF-specific Fields:**

| Field | Description | Default |
|-------|-------------|---------|
| `transport` | Transport protocol (tcp/rdma) | `tcp` |
| `port` | NVMe-oF port | `4420` |
| `fsType` | Filesystem type (ext4/xfs) | `ext4` |

**iSCSI-specific Fields:**

| Field | Description | Default |
|-------|-------------|---------|
| `port` | iSCSI port | `3260` |
| `fsType` | Filesystem type (ext4/xfs) | `ext4` |

For iSCSI, `server` must identify one advertised TrueNAS portal address. If a hostname resolves to several advertised interfaces, configure a specific IP instead; the node refuses an ambiguous portal rather than creating multiple sessions. Existing sessions on other interfaces are not removed automatically.

**Additional Parameters (via `parameters` map):**

| Parameter | Description | Protocols |
|-----------|-------------|-----------|
| `zfs.compression` | ZFS compression algorithm (e.g., `lz4`, `zstd`, `off`) | all |
| `zfs.dedup` | ZFS deduplication | all |
| `zfs.atime` | Access time updates | nfs |
| `zfs.sync` | Sync writes | all |
| `zfs.recordsize` | ZFS record size | nfs |
| `zfs.volblocksize` | ZVOL block size (e.g., `16K`, `64K`) | nvmeof, iscsi |
| `portID` | TrueNAS NVMe-oF port ID (auto-detected if not set) | nvmeof |
| `filesystemCheckMode` | Pre-mount filesystem check: `none` or `preen` | nvmeof, iscsi |
| `mkfsOptions` | Extra `mkfs` options for newly formatted volumes (e.g. `-O mmp`) | nvmeof, iscsi |
| `nfsHosts` | Comma-separated client hostnames/IPs allowed to mount new NFS shares | nfs |
| `nfsNetworks` | Comma-separated client CIDR networks allowed to mount new NFS shares | nfs |

See [FEATURES.md](../../docs/FEATURES.md) for complete ZFS property documentation.

**Restricting NFS clients:** Add either or both optional parameters to the NFS StorageClass. The Helm chart passes entries from `parameters` to the driver:

```yaml
storageClasses:
  - name: tns-csi-nfs
    enabled: true
    protocol: nfs
    pool: tank
    server: 10.0.0.1
    parameters:
      nfsNetworks: "10.10.20.0/24,10.10.21.0/24"
      nfsHosts: "node1.example.com,192.0.2.6"
```

Use the node addresses as seen by TrueNAS (which may differ from pod addresses behind NAT). Blank parameters preserve the existing unrestricted default. Invalid or empty list entries fail provisioning. The restrictions apply to newly created shares, including snapshot clones and shares created during adoption; an existing share is never modified automatically. If it does not already match an explicit allowlist, provisioning fails until you update that share in TrueNAS. Changing a StorageClass does not retroactively restrict existing NFS shares.

**Important Note on `parentDataset`:**
- If `parentDataset` is specified, it must already exist on TrueNAS
- Pool-relative paths are recommended (e.g., `k8s-volumes` with `pool: tank` resolves to `tank/k8s-volumes`)
- Pool-qualified paths remain supported (e.g., `tank/k8s-volumes`)
- If empty or omitted, volumes will be created directly in the pool

**Optional ext3/ext4 filesystem checks:**

Set `filesystemCheckMode: preen` in the StorageClass `parameters` map to run `e2fsck -p` before mounting an existing ext3/ext4 NVMe-oF or iSCSI filesystem:

```yaml
storageClasses:
  - name: tns-csi-nvmeof
    protocol: nvmeof
    pool: "tank"
    server: "10.0.0.1"
    fsType: ext4
    parameters:
      filesystemCheckMode: preen
```

The default is `none`. Preen mode repairs only problems that `e2fsck` considers safe to fix without interaction. If manual repair is required, staging fails instead of mounting the filesystem. Checks are skipped for newly formatted filesystems and idempotent retries whose staging target is already mounted. If the source device is mounted anywhere else, staging fails rather than checking a live filesystem. Raw Block, XFS, NFS, and SMB volumes are not supported.

For a static PV, set `filesystemCheckMode: preen` in `spec.csi.volumeAttributes`; static volumes do not use StorageClass parameters during `CreateVolume`.

**Extra format options:**

Set `mkfsOptions` to pass extra options to `mkfs` when the node formats a new NVMe-oF or iSCSI volume. For example, ext4 multi-mount protection makes the kernel refuse a second read-write mount of the same volume from another node:

```yaml
storageClasses:
  - name: tns-csi-iscsi
    protocol: iscsi
    pool: "tank"
    server: "10.0.0.1"
    fsType: ext4
    parameters:
      mkfsOptions: "-O mmp -E mmp_update_interval=5"
```

- Separate options and their values with spaces (`-O mmp`, not `-Ommp`). Values cannot contain spaces. The driver still adds its own `-F` (ext3/ext4) or `-f` and `-s size=` (XFS).
- Only options that cannot point `mkfs` at another device or a file on the node are accepted. For ext3/ext4: `-b -C -D -E -e -G -g -I -i -J -j -L -M -m -N -O -q -r -T -v` (not `-J device=`). For XFS: `-b -d -i -K -L -l -m -n -q -r` (not the `name`, `file`, `logdev` or `rtdev` sub-options). Anything else fails provisioning.
- The options apply only when a volume is formatted for the first time. Existing volumes, clones and restored snapshots keep their filesystem.
- StorageClass parameters cannot be changed, so to add the option to an existing class, delete and recreate the StorageClass. Only PVCs created afterwards are affected.
- With MMP, mounting a volume that was not cleanly unmounted (for example after a node crash) waits about twice the update interval to check that no other node is still using it. If another node is, the mount fails with `Device is already active on another node` and the kubelet retries staging. To enable MMP on an existing ext4 volume, scale its workload to zero and run `tune2fs -O mmp` on the unmounted device.

#### Multiple Storage Classes per Protocol

To create multiple classes of the same protocol (e.g., Delete + Retain NFS classes), add more entries to the list:

```yaml
storageClasses:
  - name: tns-csi-nfs
    protocol: nfs
    pool: "tank"
    server: "10.0.0.1"
    reclaimPolicy: Delete

  - name: tns-csi-nfs-retain
    protocol: nfs
    pool: "tank"
    server: "10.0.0.1"
    reclaimPolicy: Retain
    deleteStrategy: retain
```

### Snapshot Configuration

| Parameter | Description | Default |
|-----------|-------------|---------|
| `snapshots.enabled` | Enable snapshot support (adds csi-snapshotter sidecar) | `false` |
| `snapshots.volumeSnapshotClass.create` | Create VolumeSnapshotClass resources | `true` |
| `snapshots.volumeSnapshotClass.deletionPolicy` | Deletion policy (Delete/Retain) | `Delete` |
| `snapshots.detached.enabled` | Enable detached snapshot classes | `false` |
| `snapshots.detached.parentDataset` | Parent dataset for detached snapshots | `{pool}/csi-detached-snapshots` |
| `snapshots.detached.deletionPolicy` | Deletion policy for detached snapshots | `Delete` |

**Prerequisites:** VolumeSnapshot CRDs must be installed before enabling snapshots:
```bash
kubectl apply -f https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/release-8.2/client/config/crd/snapshot.storage.k8s.io_volumesnapshotclasses.yaml
kubectl apply -f https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/release-8.2/client/config/crd/snapshot.storage.k8s.io_volumesnapshotcontents.yaml
kubectl apply -f https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/release-8.2/client/config/crd/snapshot.storage.k8s.io_volumesnapshots.yaml
```

Detached snapshots use `zfs send/receive` to create independent dataset copies that survive deletion of the source volume, useful for backup and disaster recovery.

### Controller Settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `controller.replicas` | Number of controller replicas | `1` |
| `controller.logLevel` | Log verbosity (0-5) | `2` |
| `controller.debug` | Enable debug mode | `false` |
| `controller.metrics.enabled` | Enable Prometheus metrics | `true` |
| `controller.metrics.port` | Metrics port | `8080` |
| `controller.resources.limits.cpu` | CPU limit | `200m` |
| `controller.resources.limits.memory` | Memory limit | `200Mi` |
| `controller.resources.requests.cpu` | CPU request | `10m` |
| `controller.resources.requests.memory` | Memory request | `20Mi` |
| `controller.livenessProbe` | Liveness probe timing for the controller plugin container | `initialDelaySeconds: 10`, `timeoutSeconds: 3`, `periodSeconds: 10`, `failureThreshold: 5` |
| `controller.podSecurityContext` | Controller pod securityContext. With `openshift.enabled`, `runAsUser`, `runAsGroup` and `fsGroup` are dropped so the SCC assigns them. `null` renders none | `runAsNonRoot: true`, `runAsUser`/`runAsGroup`/`fsGroup: 65532`, `seccompProfile.type: RuntimeDefault` |
| `controller.securityContext` | securityContext for every container in the controller pod (plugin and sidecars). `null` renders none | `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `capabilities.drop: [ALL]` |

### Node Settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `node.kubeletPath` | Kubelet data directory | `/var/lib/kubelet` |
| `node.logLevel` | Log verbosity (0-5) | `2` |
| `node.debug` | Enable debug mode | `false` |
| `node.maxConcurrentNVMeConnects` | Max concurrent NVMe-oF connect operations per node | `5` |
| `node.iscsiReplacementTimeout` | Seconds an iSCSI session keeps reconnecting before queued I/O fails (`0` = host iscsiadm default, 120 s) | `0` |
| `node.nvmeCtrlLossTimeout` | Seconds an NVMe-oF controller keeps reconnecting before I/O fails (`-1` = forever) | `60` |
| `node.resources.limits.cpu` | CPU limit | `200m` |
| `node.resources.limits.memory` | Memory limit | `200Mi` |
| `node.resources.requests.cpu` | CPU request | `10m` |
| `node.resources.requests.memory` | Memory request | `20Mi` |
| `node.healthPort` | Host port of the node plugin's `/healthz` endpoint (change it for a second release on the same nodes) | `9808` |
| `node.sidecarSecurityContext` | securityContext for the `csi-node-driver-registrar` and `liveness-probe` sidecars. The node plugin gives its CSI socket to `runAsGroup`. `null` runs both as root | `runAsNonRoot: true`, `runAsUser`/`runAsGroup: 65532`, `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `capabilities.drop: [ALL]`, `seccompProfile.type: RuntimeDefault` |
| `node.livenessProbe` | Liveness probe timing for the node plugin container | `initialDelaySeconds: 10`, `timeoutSeconds: 3`, `periodSeconds: 10`, `failureThreshold: 5` |

### Sidecar Settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `sidecars.provisioner.timeout` | Timeout for one CreateVolume/DeleteVolume call. Raise it on slow TrueNAS systems where iSCSI provisioning needs several retries before the PVC binds | `120s` |
| `sidecars.attacher.timeout` | Timeout for ControllerPublish/Unpublish calls (empty = sidecar default, 15s) | `""` |
| `sidecars.resizer.timeout` | Timeout for one ControllerExpandVolume call | `120s` |
| `sidecars.snapshotter.timeout` | Timeout for one CreateSnapshot/DeleteSnapshot call | `120s` |
| `sidecars.leaderElection.leaseDuration` | Leader-election lease duration for the controller sidecars | `30s` |
| `sidecars.leaderElection.renewDeadline` | Leader-election renew deadline (must be less than `leaseDuration`) | `20s` |
| `sidecars.leaderElection.retryPeriod` | Leader-election retry period (must be less than `renewDeadline`) | `5s` |
| `sidecars.<name>.extraArgs` | Extra command-line flags appended to a sidecar (`provisioner`, `attacher`, `resizer`, `snapshotter`, `nodeDriverRegistrar`, `livenessprobe`) | `[]` |

An empty `timeout` omits the flag, so the sidecar falls back to its own default.

### Dashboard Settings

The controller can serve an in-cluster web dashboard showing volume health, Kubernetes binding, and metrics.

| Parameter | Description | Default |
|-----------|-------------|---------|
| `controller.dashboard.enabled` | Enable the in-cluster web dashboard | `false` |
| `controller.dashboard.port` | Dashboard listen port | `9090` |
| `controller.dashboard.service.enabled` | Create a Service for the dashboard | `true` |
| `controller.dashboard.service.type` | Service type | `ClusterIP` |
| `controller.dashboard.service.port` | Service port | `9090` |
| `controller.dashboard.service.annotations` | Service annotations | `{}` |
| `controller.dashboard.ingress.enabled` | Enable Ingress for external access | `false` |
| `controller.dashboard.ingress.className` | Ingress class name | `""` |
| `controller.dashboard.ingress.annotations` | Ingress annotations | `{}` |
| `controller.dashboard.ingress.hosts` | Ingress hostnames | `[]` |
| `controller.dashboard.ingress.tls` | Ingress TLS configuration | `[]` |

Access via port-forward: `kubectl port-forward -n tns-csi svc/tns-csi-driver-dashboard 9090:9090`, then open `http://localhost:9090/dashboard/`.

### Grafana Dashboard Settings

A pre-built Grafana dashboard is included for Prometheus metrics visualization.

| Parameter | Description | Default |
|-----------|-------------|---------|
| `grafana.dashboards.enabled` | Create Grafana dashboard ConfigMap | `false` |
| `grafana.dashboards.labels` | Labels for Grafana sidecar discovery | `{grafana_dashboard: "1"}` |
| `grafana.dashboards.annotations` | ConfigMap annotations | `{}` |

When enabled, a ConfigMap with the `grafana_dashboard: "1"` label is created. Grafana sidecars (standard with kube-prometheus-stack) auto-discover and load the dashboard.

### Image Settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `image.repository` | CSI driver image repository | `docker.io/bfenski/tns-csi` |
| `image.tag` | Image tag (defaults to chart appVersion) | `""` |
| `image.pullPolicy` | Image pull policy | `IfNotPresent` |

## Usage

### Creating a PersistentVolumeClaim

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-pvc
spec:
  accessModes:
    - ReadWriteMany  # NFS supports RWX
  resources:
    requests:
      storage: 10Gi
  storageClassName: tns-csi-nfs
```

### Using in a Pod

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: my-pod
spec:
  containers:
  - name: app
    image: nginx
    volumeMounts:
    - name: data
      mountPath: /data
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: my-pvc
```

### Volume Expansion

To resize a volume, edit the PVC:

```bash
kubectl patch pvc my-pvc -p '{"spec":{"resources":{"requests":{"storage":"20Gi"}}}}'
```

The volume will be automatically resized on TrueNAS (if `allowVolumeExpansion: true`).

### Encryption

To use ZFS native encryption, set the encryption parameters in your StorageClass:

```yaml
storageClasses:
  - name: tns-csi-nfs
    protocol: nfs
    pool: "tank"
    server: "10.0.0.1"
    encryption: "true"
    encryptionGenerateKey: "true"  # TrueNAS manages the key
```

For passphrase-based encryption, create a Secret and reference it:

```yaml
storageClasses:
  - name: tns-csi-nfs
    protocol: nfs
    pool: "tank"
    server: "10.0.0.1"
    encryption: "true"
    parameters:
      csi.storage.k8s.io/provisioner-secret-name: my-encryption-secret
      csi.storage.k8s.io/provisioner-secret-namespace: tns-csi
```

The Secret should contain either `encryptionPassphrase` (min 8 chars) or `encryptionKey` (64-char hex for 256-bit).

## Upgrading

```bash
helm upgrade tns-csi oci://registry-1.docker.io/bfenski/tns-csi-driver \
  --namespace tns-csi \
  --reuse-values
```

Or with new values:

```bash
helm upgrade tns-csi oci://registry-1.docker.io/bfenski/tns-csi-driver \
  --namespace tns-csi \
  --values my-values.yaml
```

### Migrating to v0.10.0 (from v0.9.x)

v0.10.0 changes `storageClasses` from a **map** (keyed by protocol) to a **list**. This enables multiple StorageClasses per protocol but requires updating your values file before upgrading.

**This change does not affect existing volumes, snapshots, or data.** Only the Helm values format changed — the CSI driver code is unchanged. As long as your StorageClass names stay the same, all existing PVCs and PVs continue working.

#### Step 1: Update your values file

Convert each map entry to a list item by adding `- ` prefix and an explicit `protocol` field:

**Before (v0.9.x):**

```yaml
storageClasses:
  nfs:
    enabled: true
    name: tns-csi-nfs
    pool: "tank"
    server: "10.0.0.1"
    reclaimPolicy: Delete
  nvmeof:
    enabled: false
  iscsi:
    enabled: false
```

**After (v0.10.0):**

```yaml
storageClasses:
  - name: tns-csi-nfs
    enabled: true
    protocol: nfs
    pool: "tank"
    server: "10.0.0.1"
    reclaimPolicy: Delete
```

Key differences:
- Each entry is a list item (starts with `- `)
- `protocol` is now an explicit field (was the map key before)
- Disabled protocols can simply be omitted instead of set to `enabled: false`
- All other fields (`pool`, `server`, `reclaimPolicy`, `mountOptions`, `parameters`, etc.) stay exactly the same

#### Step 2: Update `--set` flags (if used instead of a values file)

If you use `--set` flags instead of a values file, update them to use array indexing:

| Before | After |
|--------|-------|
| `--set storageClasses.nfs.enabled=true` | `--set storageClasses[0].enabled=true` |
| `--set storageClasses.nfs.pool=tank` | `--set storageClasses[0].pool=tank` |
| `--set storageClasses.nfs.server=10.0.0.1` | `--set storageClasses[0].server=10.0.0.1` |
| | `--set storageClasses[0].protocol=nfs` (new, required) |
| | `--set storageClasses[0].name=tns-csi-nfs` (new, required) |

#### Step 3: Upgrade

```bash
helm upgrade tns-csi oci://registry-1.docker.io/bfenski/tns-csi-driver \
  --namespace tns-csi \
  --values my-values.yaml
```

**Important:** Do not use `--reuse-values` for this upgrade — the old map-format values are incompatible with the new chart and will cause template errors. Pass your updated values file explicitly.

## Uninstalling

To uninstall/delete the `tns-csi` deployment:

```bash
helm uninstall tns-csi --namespace tns-csi
```

**Note**: This will not delete existing PersistentVolumes. Delete PVCs first if you want to clean up volumes.

## Troubleshooting

### Check Driver Status

```bash
# Check controller pod
kubectl get pods -n tns-csi -l app.kubernetes.io/component=controller

# Check node pods
kubectl get pods -n tns-csi -l app.kubernetes.io/component=node

# Verify CSI driver registration
kubectl get csidrivers

# Check storage classes
kubectl get storageclass
```

### View Logs

```bash
# Controller logs
kubectl logs -n tns-csi -l app.kubernetes.io/component=controller -c tns-csi-driver

# Node logs
kubectl logs -n tns-csi -l app.kubernetes.io/component=node -c tns-csi-driver

# CSI provisioner logs
kubectl logs -n tns-csi -l app.kubernetes.io/component=controller -c csi-provisioner
```

### Common Issues

#### Connection Failed
- Verify TrueNAS host and port are correct in `truenas.url`
- Check API key has proper permissions (create in TrueNAS UI: Settings > API Keys)
- Verify network connectivity from cluster to TrueNAS
- Check TrueNAS API service is running
- For self-signed certificates, set `truenas.skipTLSVerify: true`

#### Volume Creation Failed: "zpool (parentDataset) does not exist"
- The `parentDataset` value must point to an existing dataset on TrueNAS
- Either create the dataset on TrueNAS first, or remove the `parentDataset` parameter
- Example: If using `parentDataset: kubevols` and `pool: tank`, create `tank/kubevols` first
- A pool-qualified value such as `parentDataset: tank/kubevols` is also accepted

#### Volume Mount Failed (NFS)
- Verify NFS service is enabled on TrueNAS
- Check firewall rules allow NFS traffic (ports 111, 2049)
- Verify nfs-common package is installed on nodes: `dpkg -l | grep nfs-common`
- Check mount options are compatible with your NFS version

#### NVMe-oF Connection Failed
- Verify nvme-tcp kernel module is loaded: `lsmod | grep nvme_tcp`
- Load module if needed: `sudo modprobe nvme-tcp`
- Check that an NVMe-oF port is configured in TrueNAS (Shares > NVMe-oF Targets > Ports)
- Verify firewall allows port 4420

#### iSCSI Connection Failed
- Verify open-iscsi is installed on nodes: `dpkg -l | grep open-iscsi`
- Check that an iSCSI portal is configured in TrueNAS (Shares > iSCSI)
- Verify firewall allows port 3260

### Enable Debug Logging

The CSI driver uses log levels to control verbosity:

| Level | Description |
|-------|-------------|
| 0 | Errors only |
| 2 | Normal operation (default) - volume created/deleted messages |
| 4 | Detailed operations - API calls, staging details |
| 5 | Debug - request/response bodies, context dumps |

```bash
helm upgrade tns-csi ./charts/tns-csi-driver \
  --namespace tns-csi \
  --reuse-values \
  --set controller.debug=true \
  --set node.debug=true
```

## Support

- **Issues**: https://github.com/fenio/tns-csi/issues
- **Discussions**: https://github.com/fenio/tns-csi/discussions
- **Documentation**: https://github.com/fenio/tns-csi

## License

GPL-3.0 - See [LICENSE](../../LICENSE) for details
