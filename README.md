# Docker volume plugin for RBD

Docker Engine managed plugin to for RBD volumes.

This fork targets Ceph Tentacle. It uses exclusive krbd mappings, but is not yet
validated for production or automatic crash failover. Do not replace a running
plugin without testing recovery and fencing on an isolated cluster.

This plugins is managed using Docker Engine plugin system.
[https://docs.docker.com/engine/extend/](https://docs.docker.com/engine/extend/)

## Requirements

1. Docker >=1.13.1 (recommended)
2. Ceph cluster

## Why another docker rbd plugin?

1. Docker v2 plugin
2. No external service dependencies other than Ceph.

## Using this volume driver

### 1 - Driver config options

```conf
LOG_LEVEL=[0:ErrorLevel; 1:WarnLevel; 2:InfoLevel; 3:DebugLevel] defaults to 0

RBD_CONF_POOL="ssd"
RBD_CONF_CLUSTER=ceph
RBD_CONF_KEYRING_USER=client.admin
RBD_CONF_NAMESPACE=""

Mount options defaults to "--options=noatime" (extended syntax with no spaces)
MOUNT_OPTIONS="--options=noatime"

VOLUME_FSTYPE="ext4"
VOLUME_MKFS_OPTIONS="-O mmp"
VOLUME_SIZE="512"
VOLUME_ORDER="22"
```

The device returned by `rbd map` is used directly. The old
`RBD_CONF_DEVICE_MAP_ROOT` setting is retained for compatibility but is ignored.

### Exclusive mappings and recovery

Every image is mapped with `rbd map --exclusive`. This requires an image with
the `exclusive-lock` feature, a kernel supporting exclusive krbd mappings, and
Ceph credentials able to blocklist a stale client (normally `profile rbd`).
Mapping fails if exclusivity cannot be acquired. An exclusive mapping prevents
cooperative lock handover while its owner is alive; Ceph may blocklist an
unresponsive previous owner before breaking its lock. Fencing requires a
healthy Ceph quorum and correctly configured permissions. It does not fence
non-storage side effects of a host or application.

Do not mix legacy non-exclusive mappings with this driver. In particular, a
legacy owner may release its lock cooperatively while its filesystem remains
mounted. Before migration, stop the workloads and verify that no legacy
mappings remain on **any** host. Test the actual image features, Ceph identity,
kernel versions and crash recovery separately before scheduling production
workloads. Existing ext4 MMP settings are not changed by this driver.

Multiple Docker mount IDs on the same host are tracked until the last ID is
unmounted. The driver journals these references under
`/mnt/volumes/.docker-volume-rbd/` and reconciles them against visible mounts
and mappings at startup. Docker unmounts the propagated mount when a plugin is
stopped while containers keep using the filesystem; if a journaled volume is
still mapped by this host for the same image, the driver mounts the tracked
device again at startup. Unknown or inconsistent mounts require operator
reconciliation; do not force unmap, break locks, or clear a blocklist based
only on Swarm status. Timeouts terminate the command process group, but kernel
operations and their side effects must still be checked after failure.

Host mounts use `rslave` propagation. Docker starts volume plugins with a
shared root, so without it the paths masked by Docker inside the plugin (for
example under `/sys`) propagate back to the host and accumulate on each plugin
start until mounts are exhausted. Hosts that ran an older configuration keep
these leaked mounts until they are rebooted.

Failed image initialization leaves the image in Ceph for manual inspection
rather than deleting it automatically. `docker volume rm` removes the
underlying RBD image; it is refused when this host has a matching mount or
mapping, but callers must also ensure no other host or application needs it.
Keep and test backups.

### CI bundle

The Build plugin image workflow builds the runtime for `linux/amd64` and
uploads a bundle containing `config.json`, `rootfs/`, and
`source-commit.txt`, together with a SHA-256 checksum. Pull request artifacts
identify the checked-out merge commit. After tests pass on `master`, the
managed Docker plugin is published to `ghcr.io/serotonie/docker-volume-rbd`
with `latest` and `sha-<commit>` tags. A manually dispatched build can publish
a SHA-tagged plugin from another branch, but never changes `latest`. The CI
installs the SHA-tagged plugin disabled as a publication check; it never
enables it. GHCR may require authentication. Successful CI does not establish
production readiness.

### 2 - Install the plugin

Alter the config defaults by passing the "conf_var=value" in the `plugin install`:

```bash
docker plugin install wetopi/rbd \
  --alias=wetopi/rbd \
  LOG_LEVEL=1 \
  RBD_CONF_POOL="ssd" \
  RBD_CONF_CLUSTER=ceph \
  RBD_CONF_KEYRING_USER=client.admin
```



Important: Ensure the rbd kernel module is loaded at boot time

```bash
echo "rbd" >> /etc/modules
```



### 3 - Create and use a volume

#### Available volume driver options:

```conf
fstype: optional, defauls to conf VOLUME_FSTYPE 'ext4'
mkfsOptions: optional, defaults to conf VOLUME_MKFS_OPTIONS value '-O mmp' (Multiple Mount Protection); whitespace separates arguments, shell quoting is not supported
mountOptions: optional, defaults to conf MOUNT_OPTIONS value '--options=noatime'
size: optional, defaults to conf VOLUME_SIZE value 512 (512MB)
order: optional, defaults to conf VOLUME_ORDER value '22' (4KB Objects)
```

#### 3.A - Create a volume:

[https://docs.docker.com/engine/reference/commandline/volume_create/](https://docs.docker.com/engine/reference/commandline/volume_create/)

```sh
docker volume create -d wetopi/rbd -o size=206 my_rbd_volume

docker volume ls
DRIVER              VOLUME NAME
local               069d59c79366294d07b9102dde97807aeaae49dc26bb9b79dd5b983f7041d069
local               11db1fa5ba70752101be90a80ee48f0282a22a3c8020c1042219ed1ed5cb0557
local               2d1f2a8fac147b7e7a6b95ca227eba2ff859325210c7280ccb73fd5beda6e67a
wetopi/rbd          my_rbd_volume
```

#### 3.B - Run a container with a previously created volume:

```bash
docker run -it -v my_rbd_volume:/data --volume-driver=wetopi/rbd busybox sh
```

#### 3.C - Run a container with an anonymous volume:

```bash
docker run -it -v $(docker volume create -d wetopi/rbd -o size=206):/data --volume-driver=wetopi/rbd -o size=206 busybox sh
```
*NOTE: Docker 1.13.1 does not support volume opts on docker run or docker create*

#### 3.D - Create a service with a previously created volume:

```bash
 docker service create --replicas=1 \
   --mount type=volume,source=my_rbd_volume,destination=/var/lib/mysql,volume-driver=wetopi/rbd \
   mariadb:latest
```

#### 3.E - Create a service with an anonymous volume:

```bash
 docker service create --replicas=1 \
   -e MYSQL_ROOT_PASSWORD=my-secret-pw \
   --mount type=volume,destination=/var/lib/mysql,volume-driver=wetopi/rbd,volume-opt=size=512 \
   mariadb:latest
```


### 4 - Upgrading the plugin

#### 4.1 Upgrade without tag versioning:


```bash
docker plugin disable -f wetopi/rbd
docker plugin upgrade wetopi/rbd
```

Update setting [Optional]:
```bash
docker plugin set wetopi/rbd \
  LOG_LEVEL=2 \
  RBD_CONF_POOL="ssd" \
  RBD_CONF_KEYRING_USER=client.admin
```

Enable the plugin:
```bash
docker plugin enable wetopi/rbd
```



## Known problems:

1. **WHEN** docker plugin remove + install **THEN** containers running in plugins node lost their volumes
  **SOLUTION** restart node (swarm moves containers to another node + restart free up the Rbd mapped + mounted images)

2. **WHEN** using a client scoped to an rbd namespace, you are **THEN** unable to create volumes
  **SOLUTION** alter the cap of the client to allow it to read the rbd_info object in the pool default namespace
  ```bash
ceph auth caps client.docker-rbd mon 'allow profile rbd' osd 'allow r pool rbd object_prefix rbd_info, profile rbd  pool=rbd  namespace=testns'
```


## Troubleshooting

### Check your plugin is enabled:

```bash
docker plugin ls

ID                  NAME                DESCRIPTION               ENABLED
fff19fa9a622        wetopi/rbd:latest   RBD plugin for Docker     true
```

### Exec an interactive bash in plugins container:

Find the full id:

```bash
docker-runc list | grep fff19fa9a622
```

Exec an interactive shell:

```bash
docker-runc exec -t fff19fa9a622885f5bcc30c0199046761825b037b25523540647b12ccf84403be bash
```

### Log your driver:

If this container is not running or restarting, then check your docker engine log i.e.

`tail -f /var/log/upstart/docker`

or its equivalent

`journalctl -f -u docker.service`


### Use curl to debug plugin socket issues.

To verify if the plugin API socket that the docker daemon communicates with is responsive, use curl. In this example, we will make API calls from the docker host to volume and network plugins using curl to ensure that the plugin is listening on the said socket. For a well functioning plugin, these basic requests should work. Note that plugin sockets are available on the host under /var/run/docker/plugins/<pluginID>

```bash
curl -H "Content-Type: application/json" -XPOST -d '{}' --unix-socket /var/run/docker/plugins/546ac5b9043ce0f49552b14e9fb73dc78f1028d2da7e894ab599e6546566c0df/rbd.sock http:/VolumeDriver.List

{"Mountpoint":"","Err":"","Volumes":[{"Name":"rbd_test","Mountpoint":"","Status":null},{"Name":"demo_test","Mountpoint":"/mnt/volumes/demo_test","Status":null}],"Volume":null,"Capabilities":{"Scope":""}}
```

## Changelog

### v4.1.0
mod: Added rbd namespaces.
mod: Moved volume defaults to config.
mod: updated lib go-ceph to 0.26 (pacific, quincy, reef)
mod: updated libs to minor and patch

### v4.0.0
mod: upgrade to ceph pacific

### v3.0.1
mod: Added CAP_NET_ADMIN to capabilities to let the driver create volumes in Ubuntu 20.04.2 and new kernels.


### v3.0.0
new: Support for Ceph Nautilus

Ceph 14.x, Nautilus, has many new features but notably some differences in its configuration format due to the v2 Messenger interface. This adds support for Ceph Nautilus, mostly by updating Golang dependencies but also by ensuring more recent Ceph binaries are included in the container.
This also cleans up the Dockerfile(s) a bit to make this easier to update in the future.

### v2.0.1
fix: pass the cluster name to rbd invocations


### v2.0.0
new: mkfs now with options: mkfsOptions with default "-O mmp"
new: mount now with options: default mountOptions "--options=noatime"
mod: rbd watchers do not stop the image mount.

No more volume lock control neded:
With the introduction of ext4 "Multiple Mount Protection" we can deal with the multi mounts in a more rational way (https://ext4.wiki.kernel.org/index.php/Ext4_Disk_Layout#Multiple_Mount_Protection).
The usage of Watchers carries complex corner cases i.e. when after a crash ceph takes too much time blacklist osd nodes.

### v1.0.1


### v1.0.0
New:
- Removed Consul dependency: consul is no more needed. This new release gathers state asking rbd.
- RBD advisory locks thanks to rbd state watchers. A volume mount returns error if it has a watcher. Now it is not possible for a client to attach a volume that is already attached to another node.

Incompatible backwards changes:
- Rbd pool: is a plugin config param. (changed in order to avoid the need to persist state of volumes).
- Rbd pool: is no more an option during volume create.
- POST /VolumeDriver.Create gives err if volume exists.
- POST /VolumeDriver.Mount gives err if volume has watchers.

## Developing

Open this repository in the included devcontainer to obtain Go and the Ceph
Tentacle development libraries. The devcontainer does not mount host Ceph
configuration or devices. Run unit tests without a cluster:

```bash
go test ./...
```

The devcontainer sets the `tentacle` go-ceph build tag via `GOFLAGS`. When
building outside it, use `go test -tags tentacle ./...`. The runtime Dockerfile
also builds with that tag and uses Tentacle client libraries.

Build the runtime image without installing or enabling a plugin:

```bash
docker build -t docker-volume-rbd:tentacle .
```

The legacy `make all` and `make upgrade` targets create, remove, or upgrade
Docker plugins and are not safe to run on a production host.

### Vendor dependencies

Vendor dir is maintained using go mod

#### Update dependencies

Update All dependencies to latest Minor or Patch versions:

```bash
go get -u
```

#### Clean up dependencies

```bash
go mod tidy
```

## THANKS

https://github.com/docker/go-plugins-helpers

https://github.com/yp-engineering/rbd-docker-plugin

## LICENSE

MIT
