#!/usr/bin/env bash
# Back up every bound proxmox-csi volume on local-lvm from an LVM-thin snapshot.
# Installed by ansible/ on proxmox-mini-1 and run by pvc-backup.timer. See terraform/proxmox/README.md.
set -euo pipefail

source "${PVC_BACKUP_ENV:-/etc/pvc-backup/env}"
export RESTIC_REPOSITORY RESTIC_PASSWORD AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
export AWS_DEFAULT_REGION=garage
export RESTIC_CACHE_DIR=/var/cache/restic
# The lock on fd 9 is inherited by every LVM command, which warns about it each time.
export LVM_SUPPRESS_FD_WARNINGS=1

VG=pve
POOL=data
STORAGE=local-lvm
# Not vm-<id>-*, so Proxmox never lists a snapshot as a VM disk.
SNAP_PREFIX=pvcbk-
WORK=/run/pvc-backup
HOST=$(hostname)
EXCLUDE=${EXCLUDE:-'^(monitoring/(prometheus|alertmanager)-.*|buildkit/buildkit-cache)$'}
MAX_POOL_PERCENT=${MAX_POOL_PERCENT:-85}

exec 9>/run/pvc-backup.lock
flock -n 9 || { echo "another run holds the lock" >&2; exit 1; }

drop_snapshot() {
	local snap=$1
	[[ $snap == "$SNAP_PREFIX"* ]] || { echo "refusing to remove $snap" >&2; return 1; }
	umount "/dev/$VG/$snap" 2>/dev/null || true
	lvremove -qq -y "$VG/$snap"
}

backup_one() {
	local lv=$1 ns=$2 claim=$3 snap=$4 mnt=$5
	# An && chain, not set -e: errexit is off inside a function called from if.
	lvcreate -qq -s -n "$snap" "$VG/$lv" &&
		lvchange -qq -ay -K "$VG/$snap" &&
		mkdir -p "$mnt" &&
		# Read-write, so ext4 replays its journal onto the snapshot, not the volume.
		mount -o noatime "/dev/$VG/$snap" "$mnt" &&
		restic backup --quiet --host "$HOST" \
			--tag pvc --tag "ns=$ns" --tag "claim=$claim" --tag "lv=$lv" "$mnt"
}

# Leftovers from a run that died before cleaning up.
for snap in $(lvs --noheadings -o lv_name "$VG" | awk -v p="$SNAP_PREFIX" 'index($1, p) == 1'); do
	drop_snapshot "$snap"
done

pool_percent=$(lvs --noheadings -o data_percent "$VG/$POOL" | tr -d ' ' | cut -d. -f1)
if ((pool_percent >= MAX_POOL_PERCENT)); then
	echo "thin pool $VG/$POOL is ${pool_percent}% full; not adding snapshots" >&2
	exit 1
fi

volumes=$(curl -sSf --max-time 30 --cacert "$K8S_CA_FILE" \
	-H "Authorization: Bearer $(<"$K8S_TOKEN_FILE")" \
	"$K8S_API/api/v1/persistentvolumes" |
	jq -r --arg storage "$STORAGE" '
		.items[]
		| select(.spec.csi.driver == "csi.proxmox.sinextra.dev" and .spec.claimRef != null)
		| (.spec.csi.volumeHandle | split("/")) as $h
		| select($h[2] == $storage)
		| [$h[3], .spec.claimRef.namespace, .spec.claimRef.name] | @tsv')

restic cat config >/dev/null 2>&1 || restic init

failed=0
while IFS=$'\t' read -r lv ns claim; do
	[[ -n $lv ]] || continue
	if [[ $ns/$claim =~ $EXCLUDE ]]; then
		continue
	fi
	if ! lvs "$VG/$lv" >/dev/null 2>&1; then
		echo "$ns/$claim: no LV $VG/$lv" >&2
		failed=1
		continue
	fi

	snap=$SNAP_PREFIX${lv#vm-9999-}
	mnt=$WORK/$ns/$claim
	if backup_one "$lv" "$ns" "$claim" "$snap" "$mnt"; then
		echo "$ns/$claim: ok"
	else
		echo "$ns/$claim: FAILED" >&2
		failed=1
	fi
	drop_snapshot "$snap" || failed=1
	rmdir "$mnt" 2>/dev/null || true
done <<<"$volumes"

# Groups by host and path, so each claim keeps its own history; a deleted
# claim keeps its last snapshots until forgotten by hand.
prune=()
[[ $(date +%u) == 7 ]] && prune=(--prune)
restic forget --quiet --host "$HOST" --tag pvc --group-by host,paths \
	--keep-daily 7 --keep-weekly 4 --keep-monthly 6 "${prune[@]}" || failed=1

exit "$failed"
