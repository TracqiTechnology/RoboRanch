<h1 align="center">
  <img src="assets/roboranch-banner.svg" alt="RoboRanch: lease pools of Android and iOS test devices for CI runners and coding agents" width="100%">
</h1>

<p align="center">
  <a href="https://github.com/TracqiTechnology/RoboRanch/actions/workflows/ci.yml"><img src="https://github.com/TracqiTechnology/RoboRanch/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/TracqiTechnology/RoboRanch/releases"><img src="https://img.shields.io/github/v/release/TracqiTechnology/RoboRanch?color=45E38F" alt="Latest release"></a>
  <img src="https://img.shields.io/badge/hosts-macOS%20%7C%20Linux-7A2B78" alt="Runs on macOS and Linux">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-FFA94D" alt="MIT license"></a>
</p>

RoboRanch turns the Android emulators, iOS simulators, and phones on your own machines into a shared pool. CI jobs, coding agents, and terminals all lease from it at the same time, and no two of them ever get the same device. When a job finishes, its device is cleaned and goes back in the pool.

```sh
roboranch with-lease --type emulator --label api36 --wait 20m -- ./gradlew connectedDebugAndroidTest
```

## The problem

Coding agents open pull requests faster than people do, and every one of those PRs needs instrumented and UI tests to catch what the agent broke before it merges. That adds up to a lot of device time.

Hosted runners are the expensive place to spend it. iOS tests need macOS, and a hosted macOS minute costs about 10× a Linux minute. Android jobs cold-boot a fresh emulator on every run. The cheaper option is hardware you already own (a Mac mini, a Linux box, a drawer of test phones) running self-hosted runners.

That works until two jobs land on the same host at once. Both see `emulator-5554`. One installs its APK over the other's, one erases a simulator in the middle of another job's test, one reboots a phone someone else is using. The failures look like flaky tests, but your code isn't what broke.

RoboRanch makes a shared host safe:

- **Exclusive leases.** A job asks for a target by platform, type, and label, and gets one that nobody else holds. When every match is busy, `--wait` queues the job instead of failing it.
- **Clean handoff.** When the command exits or is killed, RoboRanch runs the target's cleanup policy and releases it. Emulators lose third-party apps, simulators are erased or shut down, and physical devices stay untouched unless you opt in.
- **Phones first.** When a checkout accepts more than one type (`--type any`), a free physical device is leased before an emulator or simulator: a phone brings its own CPU, while every emulator shares the host's. Within each kind, the least recently used target goes first.
- **Health checks.** Checkout health-checks each candidate. An unhealthy target is restarted first if RoboRanch can restart it (simulators, and emulators run under launchd or systemd); otherwise it's skipped.
- **No server.** One JSON file describes the pool, and file locks in a shared state directory handle coordination. Every process on the host that runs `roboranch` uses the same pool.

## Quick start

> **Using Claude Code or Codex?** Skip to [Agent setup](#agent-setup) and paste one prompt into a session on the host.

You need macOS or Linux, Android platform tools (`adb`) for Android targets, and Xcode for iOS targets (macOS only).

### 1. Install

```sh
brew install TracqiTechnology/tap/roboranch
```

<details>
<summary>Other ways to install</summary>

Download a release binary from [GitHub Releases](https://github.com/TracqiTechnology/RoboRanch/releases):

```sh
curl -L -o roboranch.tar.gz https://github.com/TracqiTechnology/RoboRanch/releases/download/v0.2.0/roboranch_v0.2.0_darwin_arm64.tar.gz
tar -xzf roboranch.tar.gz
sudo mv roboranch /usr/local/bin/
```

Builds exist for `darwin_arm64`, `darwin_amd64`, `linux_arm64`, and `linux_amd64`.

Install from source:

```sh
go install github.com/TracqiTechnology/RoboRanch/cmd/roboranch@latest
```

</details>

### 2. Describe your pool

Find out what the host already has:

```sh
adb devices                          # running Android emulators and USB devices
xcrun simctl list devices available  # iOS simulators (macOS)
xcrun devicectl list devices         # paired iPhones (macOS)
```

Write a starter config. `init` prints the path it wrote: `~/Library/Application Support/roboranch/pool.json` on macOS, or `~/.config/roboranch/pool.json` on Linux.

```sh
roboranch init
```

Replace its contents with your real targets, one entry per target, filling in the serials and UDIDs from the commands above. Leave out the types you don't have:

```json
{
  "version": 1,
  "stateDir": "~/.local/share/roboranch",
  "devices": [
    {"id": "emu-1", "type": "emulator", "serial": "emulator-5554", "labels": ["api36"]},
    {"id": "emu-2", "type": "emulator", "serial": "emulator-5556", "labels": ["api36"]},
    {"id": "pixel-1", "type": "device", "serial": "<adb serial>", "labels": ["physical"]},
    {"id": "sim-1", "platform": "ios", "type": "simulator",
     "serial": "<UDID>", "labels": ["ios26"]},
    {"id": "iphone-1", "platform": "ios", "type": "device",
     "serial": "<UDID>", "labels": ["physical"]}
  ]
}
```

Labels are free-form, and jobs select on them. Name them after whatever your tests care about, such as an API level, OS version, or form factor.

### 3. Check it

```sh
roboranch doctor   # config path, state dir, adb and Xcode tooling
roboranch list     # every target, its health, and whether it's leased
```

### 4. Run tests on a lease

```sh
# Android: Gradle and adb pick up ANDROID_SERIAL automatically
roboranch with-lease --type emulator --label api36 --wait 20m -- ./gradlew connectedDebugAndroidTest

# iOS simulator: the sh -c wrapper lets xcodebuild see the leased destination
roboranch with-lease --platform ios --type simulator --label ios26 --wait 20m -- \
  sh -c 'xcodebuild test -scheme MyApp -destination "$ROBORANCH_XCODE_DESTINATION"'
```

Run the Android command in two terminals at once and each run gets its own emulator.

### 5. Point CI at it

Install a [GitHub Actions self-hosted runner](https://docs.github.com/en/actions/hosting-your-own-runners) on the same host and give it a label such as `android` or `ios`. Then route device jobs to it:

```yaml
jobs:
  android-tests:
    runs-on: [self-hosted, android]
    steps:
      - uses: actions/checkout@v5
      - run: |
          roboranch with-lease --type emulator --label api36 --wait 20m -- \
            ./gradlew connectedDebugAndroidTest

  ios-tests:
    runs-on: [self-hosted, ios]
    steps:
      - uses: actions/checkout@v5
      - run: |
          roboranch with-lease --platform ios --type simulator --label ios26 --wait 20m -- \
            sh -c 'xcodebuild test -scheme MyApp -destination "$ROBORANCH_XCODE_DESTINATION"'
```

Two details matter here:

- **Concurrency comes from runner count.** A runner takes one job at a time, so register several runner instances on the host, each from its own directory. Size them to the pool: four emulators, four runners. If more jobs arrive than there are targets, `--wait` holds them in line.
- **Every process has to see the same pool.** A runner service under your user account finds the default config. If it runs as a different user, set `ROBORANCH_CONFIG` in the runner's `.env` file and point `stateDir` at a directory both users can write.

The rest of this README covers growing the pool, keeping emulators warm, and reference material.

## Agent setup

RoboRanch setup is mostly inventory and config, which suits a coding agent well. Paste this prompt into Claude Code or Codex running on the host that will serve targets, then review what it reports back:

```text
Set up RoboRanch on this machine so CI jobs and coding agents can lease
Android emulators and devices (and iOS simulators and iPhones if this is a
Mac with Xcode) without colliding.

Done means `roboranch with-lease --type emulator --label <api-label> --wait 20m -- <cmd>`
works from a fresh shell, and two concurrent leases receive two different targets.

Work from the README at https://github.com/TracqiTechnology/RoboRanch and `roboranch --help`:

1. Install roboranch (Homebrew tap TracqiTechnology/tap, or go install).
2. Inventory the host's real targets: `adb devices`, `emulator -list-avds`,
   and on macOS `xcrun simctl list devices available` and
   `xcrun devicectl list devices`. Never invent serials or UDIDs; the pool
   describes what exists on the host.
3. Run `roboranch init` and replace the file it wrote (it prints the path)
   with a pool for those targets. Use labels that match API level or OS
   version (api36, ios26). Physical devices keep cleanup disabled.
4. If this host should keep emulators warm between jobs, install the launchd
   (macOS) or systemd (Linux) unit from the README's warm-pool section.
5. If GitHub Actions self-hosted runners run here, confirm the runner
   service resolves the same config: same user, or ROBORANCH_CONFIG in the
   runner's .env file.
6. Verify with observable state: `roboranch doctor` passes, `roboranch list`
   shows the pool, two concurrent with-lease runs export different
   ROBORANCH_DEVICE_ID values, and the target is healthy again after release.

Constraints: do not modify AVDs or simulators beyond what roboranch's own
cleanup policy does. Never mutate a physical device. Ask before installing
system daemons or runner services. Finish with a short summary of what was
installed, the pool you wrote, and the verification output.
```

If the host uses unusual tooling paths, give the agent the failing command output and let it adjust the pool config instead of editing by hand.

## What a lease gives your command

While the command runs, `with-lease` exports:

| Variable | Set for | Value |
| --- | --- | --- |
| `ROBORANCH_DEVICE_ID` | all | Pool id of the leased target, such as `emu-1` |
| `ROBORANCH_LEASE_ID` | all | Lease token |
| `ROBORANCH_PLATFORM` | all | `android` or `ios` |
| `ROBORANCH_DEVICE_TYPE` | all | `emulator`, `simulator`, or `device` |
| `ROBORANCH_TARGET_ID` | all | ADB serial or iOS UDID |
| `ANDROID_SERIAL` | Android | ADB serial, which Gradle and `adb` respect |
| `ROBORANCH_IOS_UDID` | iOS | Simulator or iPhone UDID |
| `ROBORANCH_XCODE_DESTINATION` | iOS | A complete `xcodebuild -destination` value |
| `ROBORANCH_META_<KEY>` | targets with [`metadata`](#device-metadata) | One variable per metadata key |

When the command exits, RoboRanch applies cleanup and releases the lease, and `with-lease` returns your command's exit code. If `with-lease` itself is interrupted, it stops the command, still releases the lease, and exits with `128 + signal`.

## Device metadata

A target can carry a `metadata` object of string pairs, and whoever leases the target reads them back. Use it to bind something to one target, such as the QA test accounts a suite signs in with: the suite that holds the lease is the only one using that target's accounts.

```json
{
  "id": "pixel-1",
  "type": "device",
  "serial": "<adb serial>",
  "metadata": {
    "qa.billfold.member": "qa+member@example.com",
    "qa.billfold.firmOwner": "qa+owner@example.com"
  }
}
```

The lease holder gets the pairs three ways:

- `with-lease` exports each one as `ROBORANCH_META_<KEY>`, with the key upper-cased and every character that is not a letter or digit turned into `_`. The example above exports `ROBORANCH_META_QA_BILLFOLD_MEMBER` and `ROBORANCH_META_QA_BILLFOLD_FIRMOWNER`. Any `ROBORANCH_META_*` variable inherited from an enclosing lease is dropped first.
- `checkout --json` adds a `metadata` object. Every other field is unchanged.
- `status --id ID --json` (with or without `--lease-only`) and `list --json` include it too.

A target without metadata has no `metadata` field and exports no `ROBORANCH_META_*` variables, so its JSON is the same as before.

`roboranch doctor` and every other command reject a config that breaks these rules:

- A key matches `^[A-Za-z][A-Za-z0-9_.-]{0,63}$`.
- A value is 1 to 512 characters, with no newline, carriage return, or NUL.
- Two keys on one target do not export the same variable name (`qa.member` and `qa-member` both become `ROBORANCH_META_QA_MEMBER`).
- The same value does not appear under the same key on two targets of one config. Binding one account to two targets would let two suites run as it at once, so the error names both target ids. The same value under different keys is fine, and comparison is exact, so `A@x.com` and `a@x.com` count as different.

Uniqueness across hosts is your job. Each host has its own pool, and RoboRanch only checks the pool it loads. If two hosts both list `qa+member@example.com` under `qa.billfold.member`, nothing stops two suites from using it at once.

Metadata is printed by `list` and `status`, passed to the leased command's environment, and written to `pool.json` in plain text. Keep identifiers in it, not passwords or tokens.

## Supported targets

| Platform | Config `type` | Host tooling | Health and release behavior |
| --- | --- | --- | --- |
| Android emulator | `emulator` | `adb`, Android Emulator | Restarts unhealthy AVDs and removes third-party apps on release by default |
| Android device | `device` | `adb` | Health-checks attached hardware; cleanup is opt-in |
| iOS simulator | `simulator` | macOS, Xcode, `simctl` | Boots shutdown simulators; release can reset, shut down, or preserve them |
| Physical iPhone | `device` | macOS, Xcode, `devicectl` | Requires a paired, connected, unlocked Developer Mode device; never mutates it |

iOS support is macOS-only. A device with no `platform` field is Android, and checkout defaults to `--platform android`, so existing Android-only configs and scripts keep working.

RoboRanch finds the Android SDK from `androidSdk` in the config, then `ANDROID_HOME`, then `ANDROID_SDK_ROOT`, then common defaults (`~/Library/Android/sdk` on macOS, `~/Android/Sdk` on Linux).

## Configuration reference

The config path is resolved in this order: `--config PATH`, then `ROBORANCH_CONFIG`, then the platform default (`~/Library/Application Support/roboranch/pool.json` on macOS, `~/.config/roboranch/pool.json` on Linux). A complete example is in [examples/pool.example.json](examples/pool.example.json).

Top-level fields:

| Field | Default | Meaning |
| --- | --- | --- |
| `stateDir` | user cache dir | Shared lock, lease, and log directory for this host. Every process that shares the pool must use the same one. `ROBORANCH_STATE_DIR` sets the default. |
| `androidSdk` | discovered | Android SDK path. Leave empty to discover it. |
| `defaultTTL` | `30m` | Lease lifetime. Expired leases are reaped by `gc` and before checkout. |
| `repairTimeout` | `2m` | How long repair and cleanup wait for a virtual target to boot. |
| `limits.iosSimulators.maxBooted` | unlimited | Host-wide cap on booted iOS simulators, including ones started outside RoboRanch. Checkout waits rather than shutting down someone else's session. |
| `limits.iosSimulators.prebootedOnly` | false | Lease healthy, already-booted simulators from a fixed pool. Busy jobs wait. Release leaves each simulator running. |
| `limits.memory.simulator` | off | `maxMB` and `maxProcessMB`: reboot an idle simulator whose footprint, or whose largest process, is over the limit. See [Recycling by memory](#recycling-by-memory). |
| `limits.memory.emulator` | off | `maxMB`: restart an idle emulator whose footprint is over the limit. |

Per-device fields:

| Field | Meaning |
| --- | --- |
| `id` | Stable pool id used in leases and `--id` flags. |
| `platform` | `android` or `ios`. Omitted means `android`. |
| `type` | `emulator` or `device` for Android; `simulator` or `device` for iOS. |
| `serial` | ADB serial for Android, UDID for iOS. |
| `labels` | Selectors jobs use with `--label`, such as `api36`, `pixel`, or `physical`. |
| `cleanup.mode` | `reset`, `shutdown`, `trim`, or `none`. See [Cleanup policy](#cleanup-policy). The older `cleanup.enabled` boolean still works and maps to `reset` or `none`. |
| `cleanup.recycleAfter` | iOS simulators: leases served between reboots (default `50`, `0` disables). |
| `cleanup.warmBundleId` | iOS simulators: app to launch and quit after a recycle so the next job skips first-launch cost. |
| `cleanup.recycleAboveMB` | Simulators and emulators: overrides `limits.memory` `maxMB` for this device. `0` turns the limit off for it. |
| `cleanup.recycleAboveProcessMB` | Simulators: overrides `maxProcessMB` for this device. `0` turns it off. |
| `launchdLabel` | macOS: launchd service that runs this emulator, used for repair. |
| `systemdUnit` | Linux: systemd user service that runs this emulator, used for repair. |
| `bootTimeout` | Per-device boot deadline; overrides `repairTimeout`. |
| `notes` | Free text for humans. |

Validation rules worth knowing: on-demand pools with a boot limit use `cleanup.mode: "shutdown"` on every iOS simulator. Fixed pools use `cleanup.mode: "none"` or `"trim"`, `shutdown` and `trim` apply only to iOS simulators, and physical iPhones support only `none`.

## Keeping emulators warm

Booting an emulator per job is slow. For a pool that's always ready, run each emulator as a service from a clean snapshot and let RoboRanch lease it. The recommended shape is one AVD per slot, a fixed port per AVD, a clean snapshot named `ci-clean`, and one service per AVD with a matching entry in the pool:

```text
pool-1 -> emulator-5554
pool-2 -> emulator-5556
pool-3 -> emulator-5558
pool-4 -> emulator-5560
```

The service templates start the emulator headless from `ci-clean` with `-read-only`, so nothing a job does persists past a restart. With a service configured, checkout can restart a wedged emulator instead of skipping it.

<details>
<summary><b>macOS: launchd</b></summary>

Copy [templates/launchd/com.roboranch.pool-N.plist.tmpl](templates/launchd/com.roboranch.pool-N.plist.tmpl) and replace `{{N}}`, `{{ANDROID_SDK}}`, `{{PORT}}`, `{{AVD_NAME}}`, `{{STATE_DIR}}`, and `{{HOME}}`. Install and start it:

```sh
mkdir -p "$HOME/Library/LaunchAgents"
cp com.roboranch.pool-1.plist "$HOME/Library/LaunchAgents/"
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.roboranch.pool-1.plist"
launchctl kickstart -k "gui/$(id -u)/com.roboranch.pool-1"
```

Point the pool entry at the service:

```json
{
  "id": "pool-1",
  "type": "emulator",
  "serial": "emulator-5554",
  "launchdLabel": "com.roboranch.pool-1",
  "labels": ["api36"]
}
```

</details>

<details>
<summary><b>Linux: systemd</b></summary>

Copy [templates/systemd/roboranch-pool-N.service.tmpl](templates/systemd/roboranch-pool-N.service.tmpl) and replace `{{N}}`, `{{ANDROID_SDK}}`, `{{PORT}}`, `{{AVD_NAME}}`, and `{{STATE_DIR}}`. Install and start it:

```sh
mkdir -p "$HOME/.config/systemd/user"
cp roboranch-pool-1.service "$HOME/.config/systemd/user/"
systemctl --user daemon-reload
systemctl --user enable --now roboranch-pool-1.service
```

Point the pool entry at the service:

```json
{
  "id": "pool-1",
  "type": "emulator",
  "serial": "emulator-5554",
  "systemdUnit": "roboranch-pool-1.service",
  "labels": ["api36"]
}
```

</details>

Step-by-step guides: [macOS Android](docs/quickstart-macos.md), [Linux Android](docs/quickstart-linux.md), and [iOS simulators and iPhones](docs/quickstart-ios.md).

## Cleanup policy

**Android emulators** are cleaned on release by default: RoboRanch force-stops and uninstalls third-party packages, runs `sync`, resets animation scales to `0.0`, and resyncs the guest clock to the host. Logcat is preserved. Cleanup is bounded by `repairTimeout`, and a failed uninstall keeps the lease for a retry instead of handing a dirty emulator to the next job. RoboRanch never calls `pm trim-caches`, which broke follow-on instrumentation installs in the original pool.

**Android devices** are not cleaned unless you set `"cleanup": {"enabled": true}` on that device.

**iOS simulators** follow `cleanup.mode`:

- `reset` (default) shuts down, erases, boots, and waits for boot completion.
- `shutdown` powers the simulator off and keeps its contents. Use it for on-demand pools with a boot limit.
- `none` leaves the simulator booted with its apps installed, for prepare-once pools.
- `trim` is `none` plus disk cleanup, for simulators that are never erased. A release deletes the simulator's symbol cache (`com.apple.coresymbolicationd`) once it holds 4 GB. `recycle`, `repair` and `prepare-pool` delete its lock-screen poster store, which gains about 160 MB at every boot, while the simulator is shut down. iOS rebuilds both.

CoreSimulator wears out after a few hundred launch cycles on one boot, so simulators reboot without erasing every `recycleAfter` leases (default 50). Run `roboranch recycle --all` between long test batteries to do it by hand; leased simulators are skipped. Memory growth has its own trigger: see [Recycling by memory](#recycling-by-memory). Failed cleanup keeps the lease for `release` or `gc` to retry.

With `prebootedOnly`, checkout verifies that SpringBoard is running. Release and stale-lease cleanup keep the simulator booted, and automatic recycling is disabled. At host startup or during maintenance, `roboranch prepare-pool --label sim-pool --wait 2h` pauses new iOS simulator leases while existing holders finish, then prepares the designated members together. Healthy members keep running. For one device, use `roboranch repair --id ID` to bring an offline member back. Repair and recycle respect the boot cap and require active simulator leases to finish.

**Physical iPhones** are never cleaned. Config validation rejects cleanup on an iOS `device`.

## Recycling by memory

A simulator or emulator that stays booted for days grows, and most of what it grows by is compressed, so `ps` does not show it. One pool simulator's in-simulator `chronod` reached a 466 MB footprint after 4.5 days against a 9 MB resident size. `recycle --over-memory` reboots the idle devices whose footprint is over a limit you set, and does nothing for a device that is leased, locked by another command, or physical.

```sh
roboranch memory                          # footprint of every simulator and emulator
roboranch recycle --over-memory --dry-run # measure, and say what would be rebooted
roboranch recycle --over-memory           # reboot the idle ones over their limit
```

Limits are off until configured. Set a default per device type, and override it per device next to `cleanup.recycleAfter`:

```json
{
  "limits": {
    "memory": {
      "simulator": {"maxMB": 20480, "maxProcessMB": 400},
      "emulator": {"maxMB": 4096}
    }
  },
  "devices": [
    {"id": "ci-pool-2", "type": "emulator", "serial": "emulator-5556", "launchdLabel": "...",
     "cleanup": {"recycleAboveMB": 6144}}
  ]
}
```

A simulator is shut down and booted again with its apps intact. An emulator is restarted through its `launchdLabel` or `systemdUnit`, from the same snapshot a repair uses. Run it every 15 minutes from [launchd](templates/launchd/com.roboranch.recycle-memory.plist.tmpl) or a [systemd timer](templates/systemd/roboranch-recycle-memory.timer.tmpl). How footprint is measured, what real hosts hold, and where the suggested limits come from are in [docs/memory-recycling.md](docs/memory-recycling.md).

## Deployment topologies

<p align="center">
  <img src="assets/roboranch-topologies.svg" alt="Three RoboRanch deployment topologies: runner and ranch on one build machine, a dedicated ranch machine serving device jobs and dev sessions, and everything on a single powerful machine" width="680">
</p>

The same binary supports three shapes:

- **The runner is the ranch.** A build machine runs the GitHub runner agent, `roboranch`, and the warm pool together. Jobs land via `runs-on` labels and lease locally. This is the simplest setup, and the quick start uses it.
- **A dedicated ranch machine.** One machine holds the pool and also runs a runner agent. Device jobs route to it with `runs-on: [self-hosted, android]` while other build machines take non-device jobs, and dev machines reach the same pool over ssh. RoboRanch has no network server; co-locating a runner agent on the ranch is what makes remote jobs work.
- **Everything on one powerful machine.** Dev terminals, coding agents, the runner agent, and the pool share one host. Concurrent leases stay safe because every process shares the same config and `stateDir`.

RoboRanch can also wrap a single emulator on an ephemeral GitHub-hosted runner for consistent lease and cleanup behavior, though there's no warm pool to reuse. See [docs/github-actions.md](docs/github-actions.md).

## Leases and ownership

- `with-lease` holds the lease for the life of its command and releases it on exit or signal. Prefer it over manual `checkout` and `release`.
- TTL is a hard limit with no automatic renewal. Set `--ttl` above the whole run plus cleanup.
- `release --id ID --lease LEASE` releases your own lease. `release --id ID` alone frees a target whose holder died, and refuses while the holder is still running. `--force` takes a live lease and is almost never what you want, because a full pool means `--wait`.
- Every acquisition, cleanup, and release is recorded in `stateDir/logs/leases.jsonl`. Keep it with test reports when you investigate a shared-device failure.

Ownership rules, locking, lease-only status for monitors, and manual checkout scripts are in [docs/leases.md](docs/leases.md).

## Command reference

```text
roboranch init [--force]
roboranch doctor
roboranch list [--json]
roboranch status --id ID [--json] [--lease-only]
roboranch checkout [--platform android|ios|any] [--type emulator|simulator|device|any] [--label LABEL] [--serial SERIAL_OR_UDID] [--ttl DURATION] [--wait DURATION] [--json]
roboranch release --id ID [--lease LEASE] [--force]
roboranch with-lease [checkout selectors] -- CMD [ARGS...]
roboranch recycle --id ID|--all
roboranch recycle --over-memory [--id ID] [--dry-run]
roboranch memory [--id ID] [--json]
roboranch repair --id ID|--all
roboranch gc [--verbose]
```

`--label` can be repeated; a target must carry every label given. Durations accept `30m`, `45s`, or plain seconds.

| Exit code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Matching targets exist but none is free |
| `2` | Bad arguments, or no target matches the selectors |
| `3` | Matching targets are unhealthy |

## Development

```sh
git clone https://github.com/TracqiTechnology/RoboRanch.git
cd RoboRanch
go test ./...
go vet ./...
go build -o bin/roboranch ./cmd/roboranch
```

Cross-compile release targets:

```sh
GOOS=darwin GOARCH=arm64 go build -o dist/roboranch-darwin-arm64 ./cmd/roboranch
GOOS=linux GOARCH=amd64 go build -o dist/roboranch-linux-amd64 ./cmd/roboranch
```

## License

[MIT](LICENSE) © TracQi Technology
