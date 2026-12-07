# Configuration

[Quickstart](../README.md) | [Architecture](architecture.md) | [Operations](operations.md)

## Create a configuration

Run from the repository root:

```sh
make build
az login
bin/substrate-aks init
```

`init [NAME]` saves an installation named `substrate-dev` (or `NAME`) without
creating Azure resources. It never overwrites an existing installation. You can
also create one through [guided setup](operations.md#guided-installation).

Names are 3-40 lowercase letters, digits or hyphens, starting with a letter and
ending with a letter or digit. The name is used for both the resource group and
the cluster, and AKS names its node resource group
`MC_<resourceGroup>_<clusterName>_<location>`, which Azure limits to 80
characters. Long names can therefore exceed the limit in some regions; this is
checked once the region is known, before anything is created.

| Setting | Default |
| --- | --- |
| Subscription | Active Azure CLI subscription |
| Upload identity | Signed-in identity |
| Kubernetes operator | Signed-in identity, with managed Entra and Azure RBAC |
| Resource group / cluster | `substrate-dev` (`init` and `setup --yes`; interactive setup asks) |
| Region | `eastus2` |
| AKS | Kubernetes 1.37; one system node and one microVM worker |
| Node size | `Standard_D4s_v6` for the system node and the microVM worker (count 1); see [microVM worker pool](#microvm-worker-pool) |
| AKS API access | Your detected public IPv4 address, restricted to `/32` |
| Snapshot inspection | Disabled unless requested |

Each installation is saved as `installations/NAME/installation.json` in the
installer's home directory, a per-user state directory:

| Platform | Location |
| --- | --- |
| Linux | `$XDG_STATE_HOME/substrate-aks`, default `~/.local/state/substrate-aks` |
| macOS | `~/Library/Application Support/substrate-aks` |
| Override | `SUBSTRATE_AKS_HOME` |

It is not a cache directory because it holds credentials and the only local
record of billable resources.
Lifecycle commands select it by `NAME`; `bin/substrate-aks list` shows saved
installations. Unknown JSON fields and extra JSON documents are rejected.

### Example structure

`init` fills in the installation ID, account, and network values. `images` fills
in the image and runtime settings. This example shows the structure; the
placeholders are not valid deployment values.

<details>
<summary><b>Example <code>installation.json</code></b></summary>

```json
{
  "installation": {
    "id": "GENERATED_INSTALLATION_UUID",
    "name": "substrate-dev",
    "ownership": {
      "resourceGroup": "created",
      "cluster": "created"
    }
  },
  "azure": {
    "subscriptionId": "YOUR_SUBSCRIPTION_UUID",
    "location": "eastus2",
    "resourceGroup": "substrate-dev",
    "assetPublisherObjectId": "YOUR_ENTRA_OBJECT_UUID",
    "assetPublisherPrincipalType": "User"
  },
  "aks": {
    "clusterName": "substrate-dev",
    "kubernetesVersion": "1.37",
    "apiAuthorizedCidrs": ["YOUR_PUBLIC_IPV4/32"],
    "operator": {
      "objectId": "YOUR_OPERATOR_ENTRA_OBJECT_UUID",
      "principalType": "User"
    },
    "systemPool": {
      "vmSize": "Standard_D4s_v6",
      "count": 1
    },
    "workerPool": {
      "vmSize": "Standard_D4s_v6",
      "count": 1,
      "osDiskType": "Managed",
      "osDiskSizeGB": 128
    }
  },
  "substrate": {
    "source": {
      "repository": "https://github.com/agent-substrate/substrate.git",
      "tag": "v1.0.0",
      "commit": "b34fbee742906494b5eb4f1f36987176bf8770a4"
    },
    "pluginSource": {
      "repository": "https://github.com/agent-substrate-plugins/objectstore-azure-blob.git",
      "commit": "5639af04ad429cf51d2dbf452c80709d3b68e48b"
    },
    "imageSource": "release",
    "images": {
      "repository": "",
      "tag": "",
      "plugin": ""
    },
    "runtime": {
      "assetsDir": ""
    }
  }
}
```

</details>

### Saved settings are authoritative

Setup uses saved settings, not newly discovered defaults or configuration flags.
Changing your active Azure account does not retarget an existing installation.

**Keep the installation ID, name, subscription, resource group, cluster name, and
location unchanged for retries and teardown.** Run setup with a new name for
another installation. `ownership` records that the installer created the
resource group and cluster; only `created` is supported today.

Provisioning stops if another resource group has the same installation tag.
The cluster's own AKS-managed node group is allowed while the tagged main group
exists. If only a node group remains, wait for teardown to finish or investigate
the incomplete deletion before retrying.

If the resource group is deleted outside the installer, reset references to
deleted images before reusing the installation. See [retry and teardown](operations.md#retry-and-teardown).

## Node pools

Set the system pool in `installation.json` before running `plan` and `provision`.
It must have enough capacity for the control plane's resource requests, including
API server and router replicas.

| Field | Default | Limits |
| --- | --- | --- |
| `aks.systemPool.vmSize` | `Standard_D4s_v6` | An explicit Linux/amd64 (x86-64) `Standard_*` Azure VM size available in the region with at least 4 vCPUs and 4 GB of memory, other than B-series, which AKS does not support for system pools; regional availability alone does not establish compatibility |
| `aks.systemPool.count` | `1` | 1-154 nodes |

`plan` and `provision` refuse to change the system pool's VM size on an existing
installation; destroy it and create a new one instead. The count can change in
place. Direct Bicep deployments can set `systemVmSize` and `systemCount`.
Reducing the count drains removed nodes and can briefly restart single-replica
control-plane pods, interrupting service.

### MicroVM worker pool

Sandboxes run on a dedicated, tainted `microvm` node pool. Set the worker pool in
`installation.json` before running `plan` and `provision`:

| Field | Default | Limits |
| --- | --- | --- |
| `aks.workerPool.vmSize` | `Standard_D4s_v6` | An explicit `Standard_*` Azure VM size that supports nested virtualization; use an x86 D, E, or F series `_v6` or `_v7` size (see [quota and CPU compatibility](#quota-and-cpu-compatibility)) |
| `aks.workerPool.count` | `1` | 1-100 nodes |
| `aks.workerPool.allowMixedCpuGenerations` | `false` | Set to `true` to accept the snapshot restore risk of a multi-node pool on a non-stable-baseline size; preflight and `provision` warn instead of refusing |
| `aks.workerPool.osDiskType` | `Managed` | `Managed`, or `Ephemeral` to place the OS disk on the VM's local storage |
| `aks.workerPool.osDiskSizeGB` | `128` | 30-2048 GB; an `Ephemeral` disk must fit the VM's local storage, up to 2,040 GB |
| `aks.workerPool.maxPods` | AKS default | 10-250 pods per node, and at least 30 across the pool (`maxPods` × `count`); omit to keep the AKS default |

AKS fixes `osDiskType`, `osDiskSizeGB` and `maxPods` when it creates the pool.
`plan` and `provision` refuse to change them on an existing installation;
destroy it and create a new one instead.

The installer and direct `main.bicep` deployments limit the system pool to
154 nodes and the worker pool to 100. Their sum is therefore at most 254.
The overlay pod address range (`10.244.0.0/16`, one `/24` per node) fits
256 nodes total, leaving one upgrade surge node for each pool. Upgrades,
including the automatic node-image upgrades, add one surge node per pool, so
they replace one node at a time and take longer on large pools; this keeps
upgrades within the pod address range that the count limits assume. The
template sets `maxSurge: '1'` on both pools for new installations, re-provisioned
installations and direct `main.bicep` deployments. Re-provisioning reapplies it,
replacing surge settings changed outside the installer; until then, reserve
enough additional addresses for such changes. AKS itself allows up to 1,000
nodes per pool.

### Snapshot disk performance

Every actor suspend writes its memory snapshot to the worker's disk under
`/var/lib/ate`, which is on the OS disk, so OS disk throughput bounds how fast a
node can suspend and resume actors.

| Choice | Snapshot disk | Trade-offs |
| --- | --- | --- |
| `Managed`, 128 GB (default) | Premium SSD P10, about 500 IOPS and 100 MB/s | Saturates with a few active actors per node |
| `Managed`, larger `osDiskSizeGB` | Scales with the disk tier, for example 1,024 GB is P30, about 5,000 IOPS and 200 MB/s | Also capped per VM (`Standard_D8s_v7`: 16,000 IOPS and 460 MB/s for uncached Premium SSD) |
| `Ephemeral` on a size with local NVMe, such as `Standard_D8ds_v7` | Local NVMe, about 560 MB/s on `Standard_D8ds_v7` | Also lost when the VM moves hosts; shared with container images and OS I/O |

Both OS disk types survive a reboot. A reimage or node image upgrade resets the
OS disk either way, along with any snapshots not yet uploaded to Blob storage, so
drain a node before maintenance; workers get time to suspend and upload their
actors.

With `Ephemeral`, AKS places the OS disk on the local NVMe of v6 and v7 "d"
sizes, and `/var/lib/ate` with it:

- `osDiskSizeGB` sets the space `/var/lib/ate` gets, not the NVMe's full size.
  Snapshots and the image cache share it, so raise it toward the NVMe size
  (440 GB on `Standard_D8ds_v7`) for dense nodes. Preflight checks it fits, and
  Azure caps ephemeral OS disks at 2,040 GB.
- Sizes without local storage, such as `Standard_D8s_v7`, cannot use
  `Ephemeral`; preflight rejects them.

A dedicated NVMe snapshot disk, separate from the OS disk, is tracked in
[#18](https://github.com/Azure/substrate-aks/issues/18).

### Pods per node

AKS reserves node memory for each pod a node may run: about 20 MiB per pod plus
50 MiB. At the AKS default of 250 that is about 5 GiB, which actors cannot use;
a `Standard_D8ds_v7` node has 31.3 GiB but 26.3 GiB allocatable. One ateworker
pod hosts many actors, and worker nodes run only a few other pods (networking,
storage drivers, atelet), so about 30 is enough for dedicated worker nodes.
The system pool keeps the AKS default.

### Quota and CPU compatibility

Preflight checks that the size is offered in the region and that regional and
VM-family vCPU quota covers both pools. Upgrades need quota for one extra node
of each pool's size, so preflight also counts one surge node per pool; request
more quota before provisioning a large pool.

AKS requires system pool nodes with at least 4 vCPUs and 4 GB of memory.
Preflight refuses a smaller `aks.systemPool.vmSize`, and refuses it when the
catalog entry lists no memory.

Both pools need x64 sizes. Preflight refuses a size whose regional SKU catalog
entry lists another CPU architecture, and refuses it when the entry lists no
architecture. Arm64 nodes are not supported. Regional availability and an x64
architecture alone do not establish compatibility. For more than one worker,
preflight and `provision` refuse sizes outside the x86 D, E or F `_v6`/`_v7`
stable baseline unless `aks.workerPool.allowMixedCpuGenerations` is `true`;
`plan` only warns. Azure's size-series pages list the processor for each
series; for example,
[Dsv6](https://learn.microsoft.com/azure/virtual-machines/sizes/general-purpose/dsv6-series)
runs on Intel Xeon Platinum 8573C (Emerald Rapids). The opt-in warns rather
than preventing TSC-related snapshot restore failures. One node can also be
affected if replacement brings a different CPU generation; see
[memory restore needs matching CPUs](operations.md#memory-restore-needs-matching-cpus).
This guard is for Substrate's own microVM runtime; AKS's managed Kata VM
isolation v2 runtime for pod sandboxing, which substrate-aks doesn't use,
[supports a narrower list of `_v6` families](https://learn.microsoft.com/azure/aks/agent-sandbox-cluster-extension?pivots=sandbox-kata).

The availability, quota, system pool minimum and architecture checks run only
when a pool grows: on a new installation, or when a pool's count increases or
its size changes. A retry or `doctor NAME --azure` run that adds no nodes skips
them.

## Azure identity and permissions

The operator needs permission to list resource groups, create subscription-scope
deployments, provision the resources, and assign roles. Use **Owner**, or
**Contributor** plus **User Access Administrator** or **Role Based Access
Control Administrator**, on the subscription. A Role Based Access Control
Administrator assignment must not carry a condition that excludes the roles
setup assigns (`AcrPush`, `AcrPull`, `Container Registry Data Importer and Data
Reader`, `Storage Blob Data Contributor`, `Storage Blob Data Reader`, and
`Azure Kubernetes Service RBAC Cluster Admin`), the principal types it assigns
them to, or those principals. Setup assigns roles to the managed identities it
creates, as service principals, and to the operator, upload, and optional
snapshot reader identities, each as its own principal type. A condition that
only allows specific named principals fails on a new installation, because
setup creates the managed identities and their object IDs are not known in
advance. Contributor alone cannot assign roles.

Select your subscription before creating a config:

```sh
az account set --subscription SUBSCRIPTION_UUID
```

| Override | Purpose |
| --- | --- |
| `--subscription UUID` | Subscription for a new config |
| `--identity-object-id UUID` | Identity that uploads images and runtime assets |
| `--identity-principal-type User\|ServicePrincipal\|Group` | Type of an overridden upload identity |
| `--operator-object-id UUID` | Identity granted cluster-scoped AKS RBAC Cluster Admin |
| `--operator-principal-type User\|ServicePrincipal\|Group` | Type of an overridden operator; defaults to User |
| `--snapshot-reader-object-id UUID` | Separate identity for read-only snapshot inspection |
| `--snapshot-reader-principal-type User\|ServicePrincipal\|Group` | Type of a separate snapshot reader |

Use Entra **object IDs**, not application (client) IDs. Setup discovers the
signed-in user or service principal. If directory lookup is unavailable, supply
the overrides; `init` and `setup --yes` require them. For another tenant, sign in
to that tenant and select its subscription first.

Whoever runs image and asset uploads needs the publisher grant, directly or
through group membership. The older `--asset-publisher-object-id` flag still
works as an alias for `--identity-object-id`; either one is saved as
`azure.assetPublisherObjectId`.

Principal types are saved as `azure.assetPublisherPrincipalType` and
`azure.snapshotReaderPrincipalType`. Discovered identities record their type,
and an identity that matches another configured one reuses its type. Otherwise
Azure infers the type from the directory. Set types explicitly for unrelated
identities and for automation without directory access.

### Kubernetes operator authentication

New configs enable managed Entra and Azure RBAC, disable local AKS accounts,
and grant the operator **Azure Kubernetes Service RBAC Cluster Admin** on the
cluster. Installation needs cluster-wide access to create CRDs and RBAC.

The operator defaults to the signed-in Azure CLI identity, even when you
override the upload identity, and `kubelogin --login azurecli` reuses that login.
Overriding the operator grants access to another identity; it does not sign you
in as it. Before billing, setup warns if the signed-in identity is not the
operator or cannot be verified. For a group operator, it reminds you to check
membership instead. Any other valid cluster grant also works.

Older configs without `aks.operator` keep their legacy authentication and are
labeled as legacy; running clusters are not migrated. Adding, removing, or
changing `aks.operator` on an existing cluster is refused, so restore the
original values to retry. Use a new installation for the new defaults.

### Snapshot inspection

Set `azure.snapshotReaderObjectId` or use `--snapshot-reader-object-id`.
Guided setup can grant access to the upload identity instead.

> [!WARNING]
> Snapshots may contain actor memory, files, and secrets. Inspection grants
> read-only access to the snapshots container, not the assets container.

Removing or changing the field does not revoke an existing grant. Remove the
old assignment in Azure IAM, or tear down the installation. Runtime storage
access uses separate identities and does not depend on this optional grant.

## Region and API access

Region names are checked against the subscription's region list. Before
provisioning the registry, setup also checks the AKS version, VM size
availability, regional and VM-family CPU quota, and the deployment and
role-assignment permissions it can discover. On retries, quota is checked only
when a pool grows; it then counts the additional CPU plus one surge node for every
pool, including unchanged ones. Run `doctor NAME --azure` for the same read-only
checks.

These checks are a snapshot, not a reservation or a complete authorization proof.
Capacity, conditional roles, deny policies, provider validation, and KVM
compatibility can still block later steps. Zone-only restrictions do not
disqualify a pool without zones.

By default, setup gets your public IPv4 address from `api.ipify.org` over HTTPS
and restricts API access to that address. No Azure credentials are sent.
Interactive setup shows the detected address and asks whether to keep that
restriction (the default) or allow anyone on the internet.

| Option | Behavior |
| --- | --- |
| `--api-cidr YOUR_PUBLIC_IPV4/32` | Set an IPv4 CIDR without public-IP lookup |
| Lookup failure | Interactive setup asks for a CIDR; noninteractive commands require an override |
| `--allow-unrestricted-api` | Allow internet-wide API access; Kubernetes authentication still applies |

Unrestricted access cannot be combined with `--api-cidr`. In JSON, set both
`aks.allowUnrestrictedApi: true` and `aks.apiAuthorizedCidrs: []`; an empty
allowlist alone is rejected.

Your saved IP is not refreshed on retries. If it changes, kubectl loses access
to the cluster: put the new address in `aks.apiAuthorizedCidrs` in the
installation's `installation.json`, then run `substrate-aks plan NAME` and
`substrate-aks provision NAME`.

### Network and authorization boundaries

| Surface | Access |
| --- | --- |
| AKS API | Public, IP-restricted by default, with managed Entra and Azure RBAC for new configs |
| Substrate services | No public ingress or load balancer |
| ACR | Public endpoint; authentication required; admin and anonymous access disabled |
| Blob | Public endpoints; authentication required; public Blob access and shared keys disabled |
| Runtime storage | Separate node/control identities with container-scoped grants |
| Actor authorization | Trusted single tenant; no per-actor Blob or per-tenant image isolation |

These are not private-endpoint or multi-tenant deployments. Cluster Entra access
also does not provide personal actor authorization; see
[client authentication](operations.md#client-and-counter-demo).

## Source and image settings

The installer is reviewed against two pins:

| Pin | Default |
| --- | --- |
| Substrate | [`v1.0.0`](https://github.com/agent-substrate/substrate/releases/tag/v1.0.0) (`b34fbee742906494b5eb4f1f36987176bf8770a4`) |
| Azure Blob object-store plugin | [`agent-substrate-plugins/objectstore-azure-blob`](https://github.com/agent-substrate-plugins/objectstore-azure-blob) at `5639af04ad429cf51d2dbf452c80709d3b68e48b` on its `main` branch |

Both are exact commits. A configured `tag` must name the configured commit;
the installer checks this on every fetch and never follows a moved tag.

### Image source

`substrate.imageSource` selects how `images` fills `substrate.images`:

| Value | Behavior |
| --- | --- |
| `release` (default) | Imports the release images upstream publishes for `substrate.source.tag` from `ghcr.io/agent-substrate/substrate` into the installation's ACR, by digest, after checking that each image is labelled as built from `substrate.source.commit` (`org.opencontainers.image.revision`). Needs no Docker or Podman. |
| `source` | Builds the release images from `substrate.source.commit` with the pinned `ate-setup publish release-images`, which needs Docker with buildx or Podman. Tags are `<tag>-azure.<commit prefix>.<UTC timestamp>`, using the first 12 characters of the commit and `v0.0.0` when no tag is set, so rebuilds never overwrite earlier images. |

Both build the counter demo image, which releases do not publish, and the Azure
Blob plugin image from `substrate.pluginSource` with ko into the same ACR.
New guided installations default to `release`. To build from source, run
`init NAME`, set `"imageSource": "source"` in that installation's configuration,
then run `setup NAME`, or run the
[registry and image bootstrap](operations.md#registry-and-image-bootstrap)
steps yourself.

To install images you published yourself, set `substrate.images` directly and
skip `images`:

| Field | Value |
| --- | --- |
| `substrate.source.repository` | HTTPS Git URL |
| `substrate.source.tag` | Optional release tag naming the commit; required by `release` |
| `substrate.source.commit` | Exact 40-character commit SHA |
| `substrate.pluginSource.repository`, `.commit` | The Azure Blob plugin revision whose kustomize components configure the storage sidecars |
| `substrate.images.repository` | Repository holding every release image and `counter` under one tag |
| `substrate.images.tag` | Matching tag that will not be overwritten |
| `substrate.images.plugin` | Azure plugin reference with `@sha256:...` |
| `substrate.runtime.assetsDir` | Directory containing `cloud-hypervisor`, `virtiofsd`, `vmlinux`, and `rootfs.img` |

Only amd64 runtime assets are configured. Their checksums must match the selected
source revision. A source change may also require
[adapter changes](architecture.md#current-deployment-flow); it is not an upgrade
mechanism. Choosing from a catalog of supported releases is tracked in [#17](https://github.com/Azure/substrate-aks/issues/17).

`setup` and `install` check that saved images are still available. You can check
separately with `images --check`. After teardown, use
[`images --reset-config`](operations.md#retry-and-teardown) to clear references
to the deleted registry.

## Local workspace

Each installation's directory holds its saved settings, source caches, runtime
assets, kubeconfig, registry credentials, logs, deployment records, and
generated infrastructure files.

**Keep it private and retain it while the installation exists.** It is not all
rebuildable cache. Deleting it does not delete Azure resources; remove those
with `az group delete --name RESOURCE_GROUP`. A successful `destroy` removes the
directory; the shared Go-installed client stays in place.
