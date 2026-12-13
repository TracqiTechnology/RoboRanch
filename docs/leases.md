# Leases, Ownership, and Failure Evidence

How RoboRanch decides who owns a target, when a lease ends, and what it records
so you can investigate a shared-device failure after the fact.

## Lease ownership

Standalone `checkout` returns a lease and exits. Its default `holderPid` is `0`
(untracked): the lease remains owned until exact-token release or TTL expiry.
`with-lease` tracks its own long-lived process. An explicit `--holder-pid` must
identify the actual supervisor on the pool host; do not use a client-machine PID
or PID 1 as a substitute for ownership. Untracked status omits `holderAlive`.

TTL remains a hard limit, including for `with-lease`; there is no automatic
renewal. Set it above the complete execution and cleanup budget. Cancellation
should stop the invocation's processes, then release its exact device ID and
token. A missing lease is a failure to verify ownership, not successful release.

## Locking

Acquisition, preparation, repair, recycling, release, and GC serialize per device. GC
rechecks staleness after acquiring that lock so an old scan cannot clean a new
owner's device. `recycle` holds the lock from its lease check until the device has
booted, so a checkout cannot lease a device that is mid-reboot; it skips a device
whose lock is taken and the next run retries. Keep the hidden `.lifecycle` files in the state directory: their
kernel locks release when the process exits, and the stable files prevent lock
replacement races. Upgrade every client binary that writes the same state
directory; older binaries do not participate in these locks.

## Releasing

`release --id ID --lease LEASE` releases your own lease.

`release --id ID` without `--lease` is the repair form: it exists to free a device whose
holder died and left the lock behind. It refuses when the holder is still running on this
host, because the pool is shared — CI jobs and agent sessions queue on the same devices
through the same checkout — and releasing a live lease takes the device out from under
whatever is using it. Pass `--force` only when you genuinely mean to take someone else's.

If `checkout` reports the pool is full, wait for it: `--wait` blocks, and that is the
queue working. Force-releasing is not the way through.

## Failure evidence

`stateDir/logs/leases.jsonl` records acquisition, cleanup start/failure, and
release with UTC timestamps, actor host/PID, target, expiry, and a SHA-256 lease
fingerprint. The fingerprint correlates events without exposing a usable release
token. Preserve this file with test reports when investigating shared-device
failures; automatic GC is recorded even without `--verbose`.

Android cleanup is bounded by `repairTimeout`. An uninstall failure retains the
lease for an exact-token retry instead of handing a dirty device to another job.
Cleanup preserves logcat; capture it continuously during tests because its ring
buffer can still wrap. Unreadable lease metadata is retained for investigation.

## Monitoring a lease without touching the device

For ownership monitoring, use `roboranch status --id ID --lease-only --json`.
This reads broker metadata without invoking ADB, `simctl`, or device-health
checks. Its JSON contains the device identity, any configured `metadata`, lock,
lease, and optional holder status; it omits `healthy` and `healthReason` because
health was not measured.
Normal `status` and `list` continue to include device health.

Lease-only status is a snapshot, not a renewal or a reservation. Compare the exact
lease token and expiry, and correlate the lease fingerprint with the lifecycle
journal when auditing an execution. A missing or unreadable lease is not proof of
ownership. Clients must still bound the status process and fail closed if the
metadata cannot be verified.

## Manual checkout and release

`with-lease` is the normal path because it releases on exit and on signals. For
scripts that need to hold a target across several steps, check out and release by
hand. `checkout` prints the lease token, serial (or UDID), and device ID,
tab-separated:

```sh
lease_info=$(roboranch checkout --type emulator --label api36 --wait 10m)
lease=$(printf '%s' "$lease_info" | awk '{print $1}')
serial=$(printf '%s' "$lease_info" | awk '{print $2}')
id=$(printf '%s' "$lease_info" | awk '{print $3}')

ANDROID_SERIAL="$serial" ./gradlew connectedDebugAndroidTest
roboranch release --id "$id" --lease "$lease"
```

Pass `--json` to `checkout` for structured output.
