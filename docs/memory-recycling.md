# Recycling Devices by Memory

A simulator or emulator that stays booted for days grows. One pool simulator that had been up for 4.5 days held a 466 MB in-simulator `chronod` (the WidgetKit daemon), against about 90 MB in a simulator booted that morning. `ps` showed 9 MB resident for it, because almost all of it had been pushed into the compressor. Rebooting the simulator brought it back to 2 MB.

`roboranch recycle --over-memory` finds those devices and reboots them. It only ever acts on a device nobody holds, and it does nothing at all until you configure a limit.

## Commands

```text
roboranch memory [--id ID] [--json]
roboranch recycle --over-memory [--id ID] [--dry-run]
```

`memory` reads the process table and asks the OS what each device's processes hold. It takes no lock, touches no device, and measures a leased device as readily as an idle one. Physical devices are skipped: they have no host processes.

```text
ID               TYPE      LEASED  FOOTPRINT      PROCS  LARGEST                        LIMIT            OVER
ios-pool-1       simulator no      9287 MB        202    SpringBoard 196 MB             20480 / 400      no
ci-pool-2        emulator  no      2607 MB        1      -                              4096             no
```

`recycle --over-memory` measures every idle simulator and emulator that has a limit, reboots the ones over it, and reports the footprint before and after (illustrative output):

```text
roboranch: recycle: ios-pool-1 over limit: chronod (pid 4052) holds 466 MB, over the 400 MB per-process limit
roboranch: recycling ios-pool-1 (D16294FB-...) — reboot, no erase
roboranch: recycle: ios-pool-1 footprint 9300 MB -> 3100 MB (footprint 3100 MB, largest SpringBoard 150 MB)
roboranch: recycle done: recycled=1 skipped=0 failed=0 within-limit=2
```

`--dry-run` does the measuring and says what it would do, and changes nothing. `--id` limits the run to one device. `--over-memory` cannot be combined with `--all`, which reboots every idle simulator whatever its memory.

A run with nothing to do exits 0. A run that cannot do anything because no limit is configured exits 2, so a schedule that was never set up does not pass in silence. A device that fails to come back exits 3.

## What it measures

Footprint, not resident size. macOS reports a process's footprint as its dirty, compressed and swapped pages: what the process costs the host. A daemon that leaks slowly ends up mostly compressed, and RSS cannot see it.

- **Simulator:** the `launchd_sim` for the device's UDID and every process below it, measured together so that pages they share count once. A booted iOS 27.2 simulator runs 200 to 280 processes. RoboRanch also records the largest single process.
- **Emulator:** the `qemu-system-*` process, found by its `-port` (from the serial, or `port`) or, failing that, its `-avd`. Guest RAM, the GPU and the compressor all land in that one process.
- **Linux hosts:** resident plus swapped pages from `/proc/PID/status`.

The guest's own `MemAvailable` is not used. All four pool emulators on the Mac Pro, after 23 to 35 days, reported 36 to 38% of the guest's 2 GiB available with 58 to 60% of its swap used, while the host footprint of one of them was nearly three times the others'. The leak is on the host side of the emulator, where the guest cannot see it.

## Limits

Nothing is limited until you say so. Set a default per device type, and override it per device. `MB` is 1,048,576 bytes, the unit `footprint` and Activity Monitor use.

```json
{
  "limits": {
    "memory": {
      "simulator": {"maxMB": 20480, "maxProcessMB": 400},
      "emulator": {"maxMB": 4096}
    }
  },
  "devices": [
    {"id": "ios-pool-1", "platform": "ios", "type": "simulator", "serial": "<UDID>",
     "cleanup": {"mode": "none", "recycleAboveMB": 12288}},
    {"id": "ci-billing-1", "type": "emulator", "serial": "emulator-5562", "launchdLabel": "...",
     "cleanup": {"recycleAboveMB": 10240}},
    {"id": "ios-scratch", "platform": "ios", "type": "simulator", "serial": "<UDID>",
     "cleanup": {"recycleAboveMB": 0}}
  ]
}
```

| Key | Applies to | Meaning |
| --- | --- | --- |
| `limits.memory.simulator.maxMB` | simulators | Footprint of everything the simulator runs. |
| `limits.memory.simulator.maxProcessMB` | simulators | Footprint of the largest single process. |
| `limits.memory.emulator.maxMB` | emulators | Footprint of the qemu process. |
| `cleanup.recycleAboveMB` | one simulator or emulator | Overrides `maxMB` for the device. `0` turns it off for the device. |
| `cleanup.recycleAboveProcessMB` | one simulator | Overrides `maxProcessMB`. `0` turns it off for the device. |

A device with no limit is skipped. Exceeding either limit triggers a recycle. Config validation rejects a negative value, a limit on a physical device, and a per-process limit on an emulator (it is one process).

### Why two simulator limits

A simulator's total is dominated by how many daemons happen to be running: 9 to 13 GB across the pool hosts, from 195 to 283 processes. The 4.5-day `chronod` added about 380 MB to a total that varies by 4 GB between healthy simulators, so no total limit that spares healthy simulators would have caught it. The largest healthy process was SpringBoard at 190 to 205 MB, so a per-process limit of 400 MB separates them cleanly. The total limit still catches broad growth.

An app left running in an idle simulator counts toward the per-process limit. A UI-test host holding 1.2 GB after its lease ended is a reason to reboot, not a false alarm.

## Measurements

Taken read-only on 2026-12-12 with `footprint`. Sizes are MB. RSS is the sum of `ps` resident sizes over the same processes, for contrast.

| Type | Host | Uptime | Processes | Footprint | RSS | Largest process | `chronod` |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Simulator | Mac Studio | 1h18m | 245 to 252 | 10,609 to 10,869 | 9,306 to 9,449 | SpringBoard 195 | 82 |
| Simulator | Mac Studio | 3h27m | 202 to 206 | 9,287 to 9,441 | 4,774 to 4,913 | SpringBoard 196 | 82 |
| Simulator | Mac mini (8 GiB) | 9h09m | 195 | 8,519 | 3,874 | SpringBoard 191 | 80 |
| Simulator | Mac mini 2 | 12h20m to 13h17m | 262 to 283 | 11,996 to 12,607 | 17,954 to 20,530 | SpringBoard 190 to 195 | 85 to 98 |
| Simulator | after a reboot (reported) | minutes | | | | | 2 |
| Simulator | long-running (reported) | 4.5 days | | | | | 466 |
| Emulator | Mac Pro, `ci-pool-1` | 23d | 1 | 2,570 | 870 | | |
| Emulator | Mac Pro, `ci-pool-2` and `-3` | 35d | 1 | 2,607 and 2,644 | 744 and 881 | | |
| Emulator | Mac Pro, `ci-billing-1` | 35d | 1 | 7,397 | 22,528 | | |

What the table does and does not show:

- The simulators were 1 to 13 hours old. None was measured freshly booted or days old: the measurements were read-only, which rules out booting or leaving one. The multi-day figure is the reported incident, and its total was not recorded.
- The emulators were all 23 to 35 days old and none was freshly restarted. The three pool emulators (2 GiB guests, `-gpu host`) sit at 2.6 GB with no visible drift between 23 and 35 days. `ci-billing-1` runs `-gpu swiftshader_indirect` and holds 7.4 GB; whether that is its baseline or a host-side leak is not known from one sample.
- Footprint is the steady measure where RSS is not. Against footprint, RSS is 45% to 165% across the simulators, 29% for `ci-pool-2`, and 305% for `ci-billing-1`.

### Suggested limits

| Limit | Value | Reasoning |
| --- | --- | --- |
| `simulator.maxMB` | 20480 | 1.6 times the largest healthy simulator (12.6 GB). |
| `simulator.maxProcessMB` | 400 | Twice SpringBoard, the largest healthy process, and below the 466 MB `chronod`. |
| `emulator.maxMB` | 4096 | 1.5 times the pool emulators' steady 2.6 GB. |

Tune per host. A Mac mini with 8 GiB of RAM runs its simulator in swap at 8.5 GB; give it a lower `recycleAboveMB` (12288) than a 96 GiB Studio. An emulator with a different GPU mode, like `ci-billing-1`, needs its own `recycleAboveMB` once you know its baseline: at the default 4096 it is restarted at the first idle moment, which is right if its 7.4 GB is a leak and a restart every 15 minutes if it is not. Run `roboranch memory` for a few days and set the limits from what you see.

## What it never does

- **A leased device.** A device with an active lease is skipped before it is measured. A lease whose holder died or expired is also skipped by `--over-memory`; `gc` reaps it first and the next run picks the device up.
- **A device another command is working on.** `recycle` takes the device's lifecycle lock, the one checkout, release, repair and `gc` take, and holds it from the lease check until the device has booted. A checkout cannot lease a device that is half-rebooted: it finds the lock taken and moves to the next device or keeps waiting. `recycle` does not wait for the lock; a busy device is skipped and the next run tries it again.
- **A fixed pool in use.** With `prebootedOnly`, simulators only reboot when no simulator has a lease, because a boot can interrupt XCTest on another device. A busy pool reports `maintenance must wait` and exits 0. The next run retries.
- **A physical device.** Never measured, never rebooted.
- **Erase or wipe.** A simulator is shut down and booted again with its apps installed. An emulator is restarted through its `launchdLabel` or `systemdUnit`, from the snapshot its service command line names, exactly as `repair` restarts one; nothing is wiped, reinstalled or reset. An emulator with neither is skipped.

## Scheduling

Run it every 15 minutes. A pass over idle devices costs a few seconds of CPU per simulator (a 200-process simulator measures in 3 to 4 seconds), and a leased device is not measured at all.

**macOS.** Copy [templates/launchd/com.roboranch.recycle-memory.plist.tmpl](../templates/launchd/com.roboranch.recycle-memory.plist.tmpl), replace `{{ROBORANCH}}` (for example `/Users/you/go/bin/roboranch`), `{{STATE_DIR}}` and `{{HOME}}`, and load it as a LaunchAgent in the account that owns the pool:

```sh
cp com.roboranch.recycle-memory.plist "$HOME/Library/LaunchAgents/"
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.roboranch.recycle-memory.plist"
```

The job runs `roboranch recycle --over-memory` every 900 seconds. launchd does not start a second copy while one is still running.

**Linux.** Copy the [service](../templates/systemd/roboranch-recycle-memory.service.tmpl) and [timer](../templates/systemd/roboranch-recycle-memory.timer.tmpl) templates, replace `{{ROBORANCH}}`, and enable the timer:

```sh
systemctl --user daemon-reload
systemctl --user enable --now roboranch-recycle-memory.timer
```

Before enabling either, check the limits against the host with `roboranch memory` and `roboranch recycle --over-memory --dry-run`. A dry run holds each idle device's lock while it measures, which can make a concurrent checkout pass over that device for a few seconds.
