# union-csi-driver

[![Helm](https://img.shields.io/badge/dynamic/yaml?url=https%3A%2F%2Fruakij.github.io%2Funion-csi-driver%2Findex.yaml&query=%24.entries%5B%27union-csi-driver%27%5D%5B0%5D.version&label=Helm&logo=helm&color=0F1689&prefix=v)](#install)
[![Kubernetes](https://img.shields.io/badge/Kubernetes-1.25%2B-326CE5?logo=kubernetes&logoColor=white)](#requirements)
[![Backends](https://img.shields.io/badge/Backends-overlayfs%20%7C%20mergerfs-orange)](#backend-differences)

**An overlayfs and mergerfs CSI driver for Kubernetes.**

It unions several sibling volumes already declared on a pod into a single merged mount
point, using either the kernel's `overlay` filesystem (overlayfs) or `mergerfs` (FUSE)
as the merge backend. The backend is picked per DaemonSet, so a cluster can run either
or both.

It does not proxy or re-implement other CSI drivers. It waits for kubelet to publish the
sibling volumes a pod already declares, then unions their node-local publish paths at its
own target path.

Without it, merging volumes in Kubernetes means a privileged sidecar running `mount` into
a shared `emptyDir` with `Bidirectional` propagation, or an init container copying data
around. A union volume replaces both with an ordinary pod volume.

## Features

On top of what overlayfs and mergerfs do themselves:

- **Mounts survive driver restarts, upgrades and evictions**, including the FUSE-based
  mergerfs ones, which need host systemd for it. See
  [Surviving restarts](#surviving-restarts).
- **Most volume types as sources.** PVCs (bound to CSI, `local`, `hostPath`, `nfs`,
  `iscsi` or `fc` PVs), generic ephemeral volumes, inline CSI volumes, `emptyDir`,
  `configMap`, `secret`, `downwardAPI`, `projected`, `hostPath`, `nfs`, `iscsi` and
  `fc`, mixed freely in one merge.
- **Sources by pod volume name.** No node paths, PV names or PVC names in the manifest,
  and no ambiguity when two volumes point at the same claim.
- **Kubernetes-native waiting.** Sibling volumes are waited for before merging. If they
  are not ready in time, the mount fails with a message naming the pending volumes and
  kubelet's own retry and backoff take over. Errors are ordinary `FailedMount` events in
  `kubectl describe pod`.
- **Per-branch write modes** in each backend's own vocabulary (`RW`, `RO`, `NC`), plus a
  whole-volume `readOnly` switch.
- **Admin-controlled option policy.** Pods may tune backend options, but only within a
  per-backend schema and an admin allowlist, denylist, defaults and forced set.
- **Sandboxed mergerfs.** Each mergerfs daemon runs in an empty root that holds
  only its branches and its mount, via
  [fuse-sandbox](https://github.com/Ruakij/fuse-sandbox). A symlink it follows or a
  branch added at runtime finds nothing else on the node.
- **Safe by construction.** Pods never choose the backend and never pass paths or
  process-shaping options. Everything that ends up on a mount command line or in a
  syscall is computed on the node. CI fuzzes the attribute parser and option policy.
- **One binary, one image, one chart.** Both backends ship in the same image. Pick one
  per Helm release, or install twice to offer both.
- **Node-only.** No controller, provisioner or attacher, just a DaemonSet with
  `node-driver-registrar` and `livenessprobe`.

## Requirements

- Kubernetes 1.25 or newer. Mounting unmounted source volumes automatically
  (`autoMountSources`) needs `admissionregistration.k8s.io/v1` MutatingAdmissionPolicy,
  served from Kubernetes 1.37.
- Linux 5.12 or newer for mergerfs with its sandbox, the default. The driver refuses to
  start on an older kernel unless `mergerfs.sandbox` is `false`. overlay has no such
  minimum.
- The `fuse` kernel module on the nodes for mergerfs.
- Host systemd on the nodes for mergerfs mounts to survive driver restarts. Optional,
  see [Surviving restarts](#surviving-restarts).
- On k3s, RKE2 or MicroK8s, `kubeletRootDir` set to the node's real kubelet directory.
- A namespace that admits privileged pods, with host PID when mergerfs uses host
  systemd.

## Install

One release runs one backend. Installing both means installing the chart twice, with
different release names.

From the Helm repository:

```sh
helm repo add union-csi https://ruakij.github.io/union-csi-driver
helm repo update
helm install mergerfs-csi union-csi/union-csi-driver --set backend=mergerfs
helm install overlay-csi  union-csi/union-csi-driver --set backend=overlay
```

Or straight from the OCI registry, which is also where prereleases go:

```sh
helm install mergerfs-csi oci://ghcr.io/ruakij/charts/union-csi-driver --set backend=mergerfs
```

Or from a checkout, to run an unreleased revision:

```sh
helm install mergerfs-csi charts/union-csi-driver --set backend=mergerfs
```

The driver name defaults to `<backend>.csi.ruekov.eu`, and that is what pods put in
`volumes[].csi.driver`.

## Use

```yaml
containers:
  - name: app
    image: alpine
    volumeMounts:
      - {name: merged, mountPath: /merged}
volumes:
  - name: data
    persistentVolumeClaim: {claimName: data}
  - name: archive
    persistentVolumeClaim: {claimName: archive}
  - name: merged
    csi:
      driver: mergerfs.csi.ruekov.eu
      volumeAttributes:
        sourceVolumes: "data=RW,archive=RO"
```

Source volumes may be mounted into containers or left out:

- **Mounted** by any container: used as they are.
- **Not mounted**: a read-only mount at `/.union-csi/sources/<volume>` is added at pod
  creation to the first container mounting a union built from it,
  since kubelet only sets up volumes some container mounts.
  One such mount is enough: kubelet sets up all of a pod's volumes before any
  of its containers start.

The automatic mount comes from a MutatingAdmissionPolicy the chart installs on clusters
serving it as `admissionregistration.k8s.io/v1`. `autoMountSources: false` turns it
off. Without it, every source must be mounted by some container, and a pod where one is
not fails to mount with an error naming that source.

`sourceVolumes` names volumes of the same pod. Leftmost wins on lookup, and the mode
suffix says whether writes may land there: `RW`, `RO`, or (mergerfs only) `NC`. A bare
name is `RW`. Setting `readOnly: true` on the CSI volume makes the whole merge
read-only regardless.

### Backend differences

- **mergerfs** resolves every lookup across branches at request time, so branches may be
  edited out-of-band while mounted. Any number of branches may be `RW`. It has no
  copy-on-write: it cannot express read-only lowers plus one writable top layer. The
  runtime interface is read-only by default: `getfattr` on `.mergerfs` works,
  `setfattr` fails with `EROFS`.
- **overlay** is kernel-side, with no daemon. It accepts at most one `RW` entry and it
  must be listed first, since the kernel always stacks the single upperdir on top. A
  bare name means `RW`, so mark every other entry `=RO`. The RW entry's merged content
  lives in `<volume>/.union-csi/upper`, so data already at the root of the RW volume is
  not part of the merge. That directory is the root of the union, and on creation it
  takes owner and mode from the root of the RW volume. The RW volume must be on a local filesystem: NFS, CephFS,
  SMB, FUSE and overlay are refused as a writable layer. Editing a lower layer while
  mounted is undefined behaviour per the kernel docs.

## Configuration

### Volume attributes

Set by pods in `volumes[].csi`:

| Field                            | Default  | Description                                                                                                 |
| -------------------------------- | -------- | ----------------------------------------------------------------------------------------------------------- |
| `volumeAttributes.sourceVolumes` | required | Comma-separated pod volume names, highest priority first, each with an optional `=RW`, `=RO` or `=NC` mode. |
| `volumeAttributes.options`       | `""`     | Comma-separated `key=value` backend options, see [Backend options](#backend-options).                       |
| `readOnly`                       | `false`  | Mounts the whole merge read-only, whatever the per-source modes say.                                        |

Any other `volumeAttributes` key is rejected.

### Backend options

Pods pass these through `options`, subject to the admin policy below. "Default" is the
value applied when neither the pod nor the admin sets the option; a dash means the
backend's own default applies.

#### mergerfs:

| Option                 | Values                                                                            | Default  | Description                                                                          |
| ---------------------- | --------------------------------------------------------------------------------- | -------- | ------------------------------------------------------------------------------------ |
| `cache.entry`          | seconds                                                                           | `1`      | How long the kernel caches name lookups.                                             |
| `cache.attr`           | seconds                                                                           | `1`      | How long the kernel caches file attributes.                                          |
| `cache.negative_entry` | seconds                                                                           | `0`      | How long the kernel caches failed lookups. Keep at 0 if branches change out-of-band. |
| `cache.readdir`        | `true`, `false`                                                                   | -        | Cache directory listings in the kernel.                                              |
| `cache.files`          | `off`, `partial`, `full`, `auto-full`, `libfuse`                                  | -        | Page cache mode for file contents.                                                   |
| `func.getattr`         | `ff`, `newest`                                                                    | `newest` | Which branch's attributes are reported when a file exists in several.                |
| `category.search`      | `ff`, `all`, `newest`                                                             | -        | Policy for finding a file across branches.                                           |
| `category.create`      | `ff`, `mfs`, `lfs`, `lus`, `pfrd`, `rand`, `newest`, `all`, `msp*`, `ep*` forms   | -        | Which `RW` branch a new file lands on.                                               |
| `dropcacheonclose`     | `true`, `false`                                                                   | -        | Drop a file's page cache when it is closed.                                          |
| `inodecalc`            | `passthrough`, `path-hash`, `devino-hash`, `hybrid-hash`, and their `32` variants | -        | How inode numbers of merged files are computed.                                      |
| `threads`              | -16 to 1024                                                                       | -        | Worker threads: 0 for one per CPU, negative to divide the CPU count.                 |
| `minfreespace`         | size, e.g. `4G`                                                                   | -        | Minimum free space for a branch to receive new files.                                |
| `link-exdev`           | `passthrough`, `rel-symlink`                                                      | -        | On a cross-branch hard link, create a relative symlink instead of failing.           |
| `follow-symlinks`      | `never`, `directory`, `regular`, `all`                                            | -        | Serve what symlinks point at instead of the links. Only with `mergerfs.sandbox`.     |

`follow-symlinks` resolves links inside the sandbox, so it reaches only the volume's own
branches; links pointing anywhere else are served as links. Without the sandbox it would
reach the whole node, so the option is refused there. `symlinkify` and the absolute forms
of `link-exdev` and `rename-exdev` are left out, as the links they create point at paths
only the daemon sees. `rename-exdev=rel-symlink` fails with `ENOENT` in mergerfs itself.

With `follow-symlinks` set, a symlink on a branch that points at the union's own
mountpoint wedges the daemon for good: resolving it re-enters the mount the daemon
is serving, and the request waits on itself. Every later access to the union hangs,
and killing the reader does not recover it; only a remount does. Any writer to an
`RW` branch can plant such a link, so the option suits branches whose contents are
trusted. `never`, the default, has no such path.

#### overlay:

| Option                | Values                      | Default    | Description                                                                        |
| --------------------- | --------------------------- | ---------- | ---------------------------------------------------------------------------------- |
| `default_permissions` | flag                        | -          | Check permissions against the merged inode only.                                   |
| `redirect_dir`        | `nofollow`, `off`, `follow` | `nofollow` | Handling of renamed directories.                                                   |
| `index`               | `off`                       | `off`      | Inode index; only `off` is accepted.                                               |
| `xino`                | `off`, `auto`, `on`         | `off`      | Encode the layer in inode numbers for unique inodes across layers.                 |
| `uuid`                | `auto`, `null`, `off`, `on` | -          | How the filesystem UUID is used for file handles.                                  |
| `verity`              | `off`, `on`, `require`      | -          | fs-verity digest checks for metacopy files. `on` and `require` turn on `metacopy`. |
| `metacopy`            | `on`, `off`                 | `off`      | Copy up metadata only. Denied by default.                                          |
| `userxattr`           | flag                        | -          | Store overlay metadata in `user.` instead of `trusted.` xattrs. Denied by default. |
| `nfs_export`          | `off`                       | -          | NFS export. Only `off` is accepted, from admins too. Denied by default.            |

The overlay defaults are the only combination under which the kernel docs sanction
editing lower layers at all. `metacopy` together with `userxattr` would let an
unprivileged writer forge overlay redirects on a lower layer, hence the denylist.

A pod's `verity=on` or `verity=require` counts as setting `metacopy`, and `metacopy=on`
as setting `redirect_dir`, because the kernel turns those on. Either is refused where
the option it turns on is denied or not allowlisted. `metacopy=on` and `verity` only
mount if `options.defaults` sets neither `redirect_dir` nor `metacopy=off`.

Some options cannot be set at all, by pods or admins: branch lists, `lowerdir`,
`upperdir`, `workdir`, `allow_other` and anything else that carries a path or shapes the
process. These are always computed on the node.

### Chart values

| Value                         | Default                                                         | Description                                                                                          |
| ----------------------------- | --------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------- |
| `backend`                     | `mergerfs`                                                      | Merge backend of this release: `mergerfs` or `overlay`.                                              |
| `driverName`                  | `<backend>.csi.ruekov.eu`                                       | CSI driver name pods put in `volumes[].csi.driver`.                                                  |
| `nameOverride`                | `""`                                                            | Overrides the chart name in resource names.                                                          |
| `image.repository`            | `ghcr.io/ruakij/union-csi-driver`                               | Driver image.                                                                                        |
| `image.tag`                   | chart `appVersion`                                              | Driver image tag.                                                                                    |
| `image.pullPolicy`            | `IfNotPresent`                                                  | Driver image pull policy.                                                                            |
| `registrar.image.*`           | `registry.k8s.io/sig-storage/csi-node-driver-registrar`         | `node-driver-registrar` image, same fields as `image`.                                               |
| `registrar.resources`         | requests `5m` CPU, `16Mi` memory                                | `node-driver-registrar` container resources.                                                         |
| `livenessProbe.image.*`       | `registry.k8s.io/sig-storage/livenessprobe`                     | `livenessprobe` sidecar image, same fields as `image`.                                               |
| `livenessProbe.resources`     | requests `5m` CPU, `16Mi` memory                                | `livenessprobe` sidecar resources.                                                                   |
| `kubeletRootDir`              | `/var/lib/kubelet`                                              | The node's kubelet directory. MicroK8s uses `/var/snap/microk8s/common/var/lib/kubelet`.             |
| `hostPaths.allowed`           | `[]`                                                            | Host directories hostPath sources may come from; empty disables them, `[/]` allows the whole host.   |
| `hostPaths.denied`            | system and runtime directories                                  | Host directories refused below the allowed ones. `kubeletRootDir` is always added.                   |
| `hostPaths.mountDir`          | `/host`                                                         | Where the allowed directories are mounted inside the driver container.                               |
| `publishTimeout`              | `30s`                                                           | How long a mount waits for its source volumes before failing and letting kubelet retry.              |
| `maxSourceVolumes`            | `32`                                                            | Maximum `sourceVolumes` entries per union volume.                                                    |
| `reuseMounts`                 | `true`                                                          | Mount a union declared several times in one pod once, and bind it for the other volumes.             |
| `options.allowlist`           | `""`                                                            | Backend options pods may set. Empty allows every schema option that is not denied.                   |
| `options.denylist`            | `""` (backend default)                                          | Backend options pods may not set. Empty uses the backend's default denylist.                         |
| `options.denylistMode`        | `refuse`                                                        | What happens to a denied pod option: `refuse` fails the mount, `strip` drops the option and logs it. |
| `options.defaults`            | `""` (backend default)                                          | `key=value` options applied unless the pod sets them. Empty uses the backend defaults.               |
| `options.forced`              | `""`                                                            | `key=value` options applied last, overriding the pod.                                                |
| `mergerfs.daemonLifetime`     | `auto`                                                          | `auto` uses host systemd where present, `systemd` requires it, `in-container` never uses it.         |
| `mergerfs.sandbox`            | `true`                                                          | Run each mergerfs daemon in a root holding only its branches and target. Needs Linux 5.12+.          |
| `mergerfs.sealControlFile`    | `true`                                                          | Make each union's `.mergerfs` control file read-only, so consumers cannot reconfigure the union.     |
| `autoMountSources`            | `true`                                                          | Mount unmounted source volumes into the first container mounting their union at admission (MutatingAdmissionPolicy). |
| `logLevel`                    | `2`                                                             | klog verbosity of both containers.                                                                   |
| `rbac.create`                 | `true`                                                          | Create the ClusterRole and binding.                                                                  |
| `serviceAccount.create`       | `true`                                                          | Create the ServiceAccount.                                                                           |
| `serviceAccount.name`         | `""`                                                            | ServiceAccount to use; defaults to the release's full name.                                          |
| `priorityClassName`           | `system-node-critical`                                          | Priority class of the DaemonSet pods.                                                                |
| `tolerations`                 | tolerate everything                                             | DaemonSet tolerations.                                                                               |
| `nodeSelector`, `affinity`    | `{}`                                                            | DaemonSet scheduling constraints.                                                                    |
| `podSecurityContext`          | `RuntimeDefault` seccomp                                        | Pod-level security context of the DaemonSet pods.                                                    |
| `securityContext`             | privileged, read-only root                                      | Security context of the driver container.                                                            |
| `registrar.securityContext`, `livenessProbe.securityContext` | all restrictions but non-root                                   | Security context of the sidecars.                                                                    |
| `automountServiceAccountToken` | `true`                                                          | The driver reads pods, PVCs and PVs through the API.                                                 |
| `resources`                   | requests `10m` CPU, `32Mi` memory                               | Driver container resources. No limits by default: throttling the driver stalls every mount.          |
| `podAnnotations`, `podLabels` | `{}`                                                            | Extra metadata on the DaemonSet pods.                                                                |
| `updateStrategy`              | `RollingUpdate`                                                 | DaemonSet update strategy.                                                                           |

Admin `defaults` and `forced` values bypass the allowlist and denylist but are checked
against the backend's option schema at startup, so a typo stops the DaemonSet instead of
failing every mount.

## How it works

Only CSI ephemeral inline volumes are supported. For each union volume, kubelet calls
`NodePublishVolume`, which:

1. Parses `volumeAttributes` against a fixed grammar and rejects unknown keys.
2. Resolves backend options through the admin policy: defaults, then pod options, then
   forced options.
3. Reads the pod from the API server, checks its UID against the one kubelet injected,
   and maps each named volume to its kubelet publish path under
   `<kubeletRoot>/pods/<podUID>/volumes/`. PVCs are followed to their PV name, since
   kubelet names their directories that way. Generic ephemeral volumes are followed
   through their `<pod>-<volume>` claim, which must be owned by the pod. hostPath
   volumes and PVs must lie in one of the `hostPaths.allowed` directories and outside
   `hostPaths.denied`, checked again after resolving symlinks; they are looked up
   where the chart mounts those directories, under `/host`. Every resolved path must
   stay inside its root.
4. Waits up to `publishTimeout` for each source: a real mountpoint for CSI, `local`,
   network, `secret`, `downwardAPI`, `projected` and memory or hugepage `emptyDir`
   volumes, an existing directory for the rest. On timeout it returns a
   retryable error and kubelet tries again later.
5. Mounts the union at the target path:
   - **overlay**: a kernel overlay mount through the `fsopen`/`fsconfig` API where
     available (one argument per layer, no option-length limit), otherwise classic
     `mount(2)`. A single source becomes a bind mount. Every layer is opened
     without following symlinks and handed to the kernel by file descriptor, so
     what gets mounted is the directory that was checked.
   - **mergerfs**: starts the `mergerfs` daemon without a shell, in a sandbox
     (`mergerfs.sandbox`): new namespaces whose read-only tmpfs root holds only the
     branches at `/branch/<n>`, the target at `/union`, `/dev/fuse`, `/dev/null`,
     the binary and `/proc/self/fd`, with no network and only the capabilities for
     mounting and handling files. `RO` branches, and all of them for a `readOnly`
     volume, are bound read-only. Only the mount on `/union` propagates out to the
     target. Once the target is a live FUSE mount, the driver bind-mounts its
     `.mergerfs` control file read-only over itself (`mergerfs.sealControlFile`).
     mergerfs otherwise lets anyone who can write that file reconfigure the running
     union through xattrs, reordering or dropping branches or changing policies, and
     root in every consumer container can.

A pod may declare the same union more than once, for example to mount it into
containers under different volume names. With `reuseMounts` (the default),
the first such volume in the pod spec that a container mounts sets up the union, and
the others wait for it and bind its mount, so they share one overlay mount or one
mergerfs daemon. Volumes are the same union when their `sourceVolumes`, `options` and
`readOnly` match exactly. Overlay needs this for a union with an `RW` branch: two
overlay mounts would share its upper and work directories. The kernel does not allow
that, and either fails the second mount with `EBUSY` or leaves file access through
both undefined. For mergerfs, a shared view is bound again once a crashed daemon is
remounted. Unions of different pods are never shared.

A target that is already mounted counts as published, so kubelet's repeated calls,
including those after a driver restart, are no-ops. `NodeUnpublishVolume` unmounts the
union, cleans up, and succeeds if the volume is already gone.

### Surviving restarts

Many FUSE-based CSI drivers run their FUSE daemons inside the driver pod. Restarting,
upgrading or evicting that pod kills every daemon on the node, and every workload using
those mounts is left with `Transport endpoint is not connected` until it is recreated.
The usual workaround is a separate service installed on the host, such as
[blob-csi-driver's blobfuse-proxy](https://github.com/kubernetes-sigs/blob-csi-driver/tree/master/deploy/blobfuse-proxy).

Here, nothing has to be installed on the node. Union volumes stay up across a driver
restart, upgrade or eviction, except mergerfs ones on nodes without host systemd:

| Backend                   | Driver pod restarts                                                     | Daemon crash or OOM kill                                                |
| ------------------------- | ----------------------------------------------------------------------- | ----------------------------------------------------------------------- |
| overlay                   | Unaffected: a kernel mount with no process behind it.                   | No daemon.                                                              |
| mergerfs, host systemd    | Unaffected: the daemon belongs to host systemd, not the driver pod.     | Remounted on the node within a second; running containers lose the union. |
| mergerfs, no host systemd | Remounted on the node once it is back; running containers lose it.      | Remounted on the node within a second; running containers lose the union. |

**A remount does not reach running containers.** Each container holds its own copy of
the mount it started with, so after its daemon died every access to the union in it,
new opens included, fails with `ENOTCONN` until the container restarts. Without host
systemd, every driver restart or upgrade does this to each mergerfs union on the node.
[csi-mount-healer](https://github.com/Ruakij/csi-mount-healer) finds such containers
and swaps the remounted union into them, or restarts them.

- **overlay** mounts are created in the host's mount namespace through the
  `Bidirectional` kubelet pods mount, so they live on regardless of the driver pod.
- **mergerfs with host systemd** (the default wherever `/run/systemd` exists): each
  daemon runs from the driver image in its own session and is then adopted into a
  transient host systemd scope, `union-csi-<volumeID>.scope`, the same mechanism as
  `systemd-run --scope` and kubelet's own mount helpers. From then on the daemon belongs
  to host systemd, not the driver pod's cgroup. The scope name is derived from the
  volume ID, so a restarted driver still finds and stops it on unmount.
- **mergerfs without systemd** (Talos, other non-systemd nodes, or
  `mergerfs.daemonLifetime=in-container`): daemons die with the driver pod and are
  remounted as below. Both the driver log and the chart's install notes warn about this
  mode.

Each mergerfs daemon's target and exact argv are recorded in
`<kubeletRoot>/plugins/<driverName>/state/<volumeID>.json` before it starts. On startup
and as soon as a daemon exits, the driver remounts every mount whose daemon died, and
drops records of targets kubelet has removed. It learns of exits from its own child
processes and, with host systemd, from the daemon's scope stopping, which also covers
daemons started by an earlier driver pod. A pass every 30s catches anything missed, and
tries a failed remount again until the node reboots, pausing up to 5 minutes between
attempts that keep failing. The mount comes back at the same path on the node, for
containers started from then on. The output of each daemon goes to
`<volumeID>.log` next to its state file, and the end of it is logged when a daemon fails
to start.

A daemon that still serves is never stopped or replaced: the containers using the union
hold copies of its mount, and a new daemon would leave them dead. Inside the daemon's
sandbox every branch is a point-in-time copy of the mount of its source volume, so a
source volume that is remounted on the host leaves the daemon holding the old,
disconnected mount. mergerfs then serves the union without that branch's files and
without an error. Each pass compares every branch as the daemon sees it with the host.
A branch that is dead for the daemon, or no mount of its own there any more (what a
failed replacement leaves behind), while it serves on the host, for 3 passes in a row,
is cloned again at the same path inside the running daemon; the union and the copies of
it in the containers stay as they are. A branch that is broken on the host too is only
logged. A union that does not answer within 5s, because a branch or the daemon is
stuck, is left alone as well: the daemon is alive and may recover, and a remount would
cut off its consumers for good. Only a mount whose daemon is gone is remounted.

Surviving daemons are never restarted for an upgrade, since that would break the
containers using them: they keep the previous mergerfs version until their pod is
recreated.

With `mergerfs.daemonLifetime=systemd`, the driver pod does not start at all on nodes
without systemd, instead of silently falling back.

While no driver pod is running, for example mid-rollout, new pods with a union volume
wait in `ContainerCreating` with a `FailedMount` event and start once it is back.
Running pods are unaffected.

## Build

```sh
go build ./cmd/union-csi-driver
docker build -t union-csi-driver .
helm template test charts/union-csi-driver
```

Mount code is Linux-only; on a non-Linux machine, build and vet with `GOOS=linux`.

`make test-mount` runs the mount-level tests in a privileged container. `make e2e`
installs the chart for both backends into a [kind](https://kind.sigs.k8s.io) cluster
and checks merged views, writes, restarts and cleanup from real pods; `E2E_KEEP=1`
leaves the cluster running.

`git config core.hooksPath .githooks` enables the pre-commit hook, which runs gofmt,
vet, tests and golangci-lint on the staged packages, and `helm lint` when the chart
changed.
