<div style="page-break-after: always;"></div>

# Lightbits ICM as the Management Endpoint

Lightbits ICM (Intelligent Cluster Management) manages several Lightbits clusters through one management endpoint. A StorageClass can name ICM instead of a single cluster. One StorageClass then serves volumes on every cluster attached to that ICM.

## How It Works

- ICM chooses the cluster for each new volume. The plugin does not choose it, and the StorageClass cannot name it.
- ICM reports on every volume the cluster that holds it. When a volume is staged on a node, the plugin asks ICM for the subsystem NQN and the discovery endpoints of that cluster, and the node connects to that cluster directly. Data never passes through ICM.
- A volume created from a snapshot, or cloned from another volume, is created on the cluster of its source.
- A pod can use volumes from several clusters behind one ICM, and volumes of StorageClasses that name a cluster directly, at the same time.

Nothing changes for a StorageClass that names a cluster.

## Configuration

Use the ICM address in `mgmt-endpoint`, and a JWT issued by ICM in the Secret that the StorageClass refers to:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lb-icm-sc
provisioner: csi.lightbitslabs.com
allowVolumeExpansion: true
parameters:
  mgmt-endpoint: <icm-address>:443
  mgmt-scheme: grpcs
  project-name: default
  replica-count: "3"
  compression: disabled
  csi.storage.k8s.io/controller-publish-secret-name: icm-secret
  csi.storage.k8s.io/controller-publish-secret-namespace: default
  csi.storage.k8s.io/controller-expand-secret-name: icm-secret
  csi.storage.k8s.io/controller-expand-secret-namespace: default
  csi.storage.k8s.io/node-publish-secret-name: icm-secret
  csi.storage.k8s.io/node-publish-secret-namespace: default
  csi.storage.k8s.io/node-stage-secret-name: icm-secret
  csi.storage.k8s.io/node-stage-secret-namespace: default
  csi.storage.k8s.io/provisioner-secret-name: icm-secret
  csi.storage.k8s.io/provisioner-secret-namespace: default
```

The other StorageClass parameters, `ip-acl` included, work as they do against a cluster.

Every Kubernetes node must reach the data network of every cluster attached to ICM, because a volume can be placed on any of them.

## Limitations

- **No capacity reporting.** ICM does not serve the cluster call behind `GetCapacity`, so the call fails. Do not enable storage capacity tracking for a StorageClass that names ICM.
- **No NVMe in-band authentication.** ICM does not serve the trusted host calls that the plugin needs to register a node. Staging a volume of a cluster that has in-band authentication enabled fails.
- **One project.** ICM serves a single project.
- **The volume handle names ICM.** The `mgmt` part of a volume handle is the address in `mgmt-endpoint`. A PersistentVolume created through ICM is managed through ICM for its lifetime, and a PersistentVolume created against a cluster directly keeps being managed against that cluster.
- **A deleted volume's name stays taken for about 30 seconds.** ICM refuses to create a volume with the name of a volume deleted moments ago. Dynamic provisioning is not affected, because every PersistentVolume gets a new name. A tool that deletes a volume and at once creates one with the same name, as the CSI sanity suite does, must wait or retry.
