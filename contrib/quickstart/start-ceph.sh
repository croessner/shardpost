#!/bin/sh
# A throwaway Ceph cluster for the ShardPost quickstart: one monitor, one
# OSD that keeps its objects in memory, no authentication. Everything is
# gone when the container is removed. Never use it for real mail.
set -eu

D=/tmp/quickstart-ceph
rm -rf "$D"
mkdir -p "$D/mon" "$D/osd0" "$D/run"

fsid=$(cat /proc/sys/kernel/random/uuid)

cat >"$D/ceph.conf" <<CONF
[global]
fsid = $fsid
mon_host = v2:127.0.0.1:3300
auth_cluster_required = none
auth_service_required = none
auth_client_required = none
osd_pool_default_size = 1
osd_pool_default_min_size = 1
mon_allow_pool_size_one = true
mon_warn_on_pool_no_redundancy = false
osd_crush_chooseleaf_type = 0
osd_objectstore = memstore
memstore_device_bytes = 1073741824
osd_class_dir = /usr/lib64/rados-classes
run_dir = $D/run
log_file = $D/\$name.log
pid_file = $D/run/\$name.pid
admin_socket = $D/run/\$name.asok
mon_data = $D/mon
osd_data = $D/osd0
keyring = /dev/null
CONF

export CEPH_CONF="$D/ceph.conf"

monmaptool --create --addv a '[v2:127.0.0.1:3300]' --fsid "$fsid" "$D/monmap" >/dev/null
ceph-mon --mkfs -i a --monmap "$D/monmap"
ceph-mon -i a

id=$(ceph --connect-timeout 60 osd create)
ceph-osd -i "$id" --mkfs

# The pools are created once the OSD below is up.
(
	until ceph osd stat | grep -q "1 up"; do sleep 1; done

	for pool in shardpost-index shardpost-data; do
		ceph osd pool create "$pool" 8
		ceph osd pool set "$pool" size 1 --yes-i-really-mean-it
	done

	until echo ready | rados -p shardpost-data put quickstart-probe - &&
		echo ready | rados -p shardpost-index put quickstart-probe -; do sleep 1; done

	rados -p shardpost-data rm quickstart-probe
	rados -p shardpost-index rm quickstart-probe
	touch "$D/ready"
) &

exec ceph-osd -f -i "$id"
