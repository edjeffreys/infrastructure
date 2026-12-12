#!/usr/bin/env bash
# Back up TrueNAS datasets to S3 with restic, from a ZFS snapshot. Installed by ansible/; see truenas/README.md.
set -euo pipefail

ENV_FILE=${1:?usage: offsite-backup.sh <env-file>}
source "$ENV_FILE"
export RESTIC_REPOSITORY RESTIC_PASSWORD AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY RESTIC_CACHE_DIR

SNAP=offsite-backup
HOST=truenas
STATE_FILE=$(dirname "$ENV_FILE")/last-success
STARTED=$(date +%s)
read -ra datasets <<<"$DATASETS"

exec 9>/run/offsite-backup.lock
flock -n 9 || { echo "another run holds the lock" >&2; exit 1; }

drop_snapshots() {
	for ds in "${datasets[@]}"; do
		zfs list -H -t snapshot "$ds@$SNAP" >/dev/null 2>&1 || continue
		zfs destroy -r "$ds@$SNAP"
	done
}

# Sent on every exit, failures included; the BackupOverdue alert covers a run that never gets here.
report() {
	local rc=$1 now last=0
	now=$(date +%s)
	if ((rc == 0)); then echo "$now" >"$STATE_FILE"; fi
	[[ -s $STATE_FILE ]] && last=$(<"$STATE_FILE")
	printf '{"backup":"offsite","success":%d,"last_run_timestamp_seconds":%d,"last_success_timestamp_seconds":%d,"duration_seconds":%d}\n' \
		"$((rc == 0))" "$now" "$last" "$((now - STARTED))" |
		python3 "$MQTT_PUBLISH" "$MQTT_USER" "$MQTT_PASSWORD_FILE" "$HOST/backup" ||
		echo "could not publish the backup status" >&2
}

on_exit() {
	local rc=$?
	drop_snapshots || rc=1
	report "$rc"
	exit "$rc"
}
trap on_exit EXIT

drop_snapshots

paths=()
for ds in "${datasets[@]}"; do
	zfs snapshot -r "$ds@$SNAP"
	# A parent's .zfs/snapshot holds only its own files, so each child dataset is listed separately.
	while IFS=$'\t' read -r mountpoint mounted; do
		[[ $mounted == yes && $mountpoint == /* ]] || continue
		paths+=("$mountpoint/.zfs/snapshot/$SNAP")
	done < <(zfs list -H -r -t filesystem -o mountpoint,mounted "$ds")
done
((${#paths[@]})) || { echo "no mounted datasets in: $DATASETS" >&2; exit 1; }

restic cat config >/dev/null 2>&1 || restic init --quiet

failed=0
restic backup --quiet --host "$HOST" --tag offsite "${paths[@]}" || failed=1

prune=
[[ $(date +%u) == 7 ]] && prune=--prune
# Not the default host,paths: changing DATASETS would strand the old snapshots in a group kept forever.
restic forget --quiet --host "$HOST" --tag offsite --group-by host,tags \
	--keep-daily 30 --keep-monthly 12 ${prune:+"$prune"} >/dev/null || failed=1

if [[ $(date +%u) == 7 ]] && ! out=$(restic check --read-data-subset=10% 2>&1); then
	echo "$out" >&2
	failed=1
fi

exit "$failed"
