# GitHub Actions

RoboRanch is most useful on self-hosted runners, where Android emulators and iOS simulators stay warm across jobs and device time doesn't bill as hosted minutes.

## Runner setup

On the host that holds the pool:

1. Install Android SDK platform tools, the emulator, and system images, and/or Xcode for iOS.
2. Create the targets: AVDs with clean snapshots (see the [macOS](quickstart-macos.md) and [Linux](quickstart-linux.md) quickstarts) and/or a fixed simulator pool (see the [iOS quickstart](quickstart-ios.md)).
3. Install `roboranch` and write the pool config with `roboranch init`.
4. Install the [self-hosted runner](https://docs.github.com/en/actions/hosting-your-own-runners) and add labels that describe what the host serves, such as `android` and `ios`.
5. Make sure the runner service resolves the same config and `stateDir` as everything else on the host. A service running as your user finds the default config. Otherwise set `ROBORANCH_CONFIG` in the runner's `.env` file.

### Running jobs concurrently

A runner process takes one job at a time. To run several device jobs at once on one host, register several runner instances, each from its own directory, with the same labels. They all lease from the same pool, so they never collide.

Size the runner count to the pool. Four emulators can keep four runners busy. Extra runners don't hurt, because their jobs wait in `--wait` until a target frees up, but they add nothing either.

## Self-hosted Android runner

```yaml
name: Android Instrumented Tests

on: [pull_request]

jobs:
  connected-tests:
    runs-on: [self-hosted, android]
    steps:
      - uses: actions/checkout@v4
      - name: Check RoboRanch
        run: roboranch list
      - name: Run connected tests
        run: roboranch with-lease --type emulator --label api36 --wait 20m -- ./gradlew connectedDebugAndroidTest
```

Add OS labels (`macOS`, `Linux`) to `runs-on` if your fleet mixes host types.

## Self-hosted iOS runner

iOS requires a macOS runner with Xcode and fixed simulator UDIDs configured on that host:

```yaml
name: iOS Tests

on: [pull_request]

jobs:
  ios-tests:
    runs-on: [self-hosted, macOS, ios]
    steps:
      - uses: actions/checkout@v4
      - name: Check RoboRanch
        run: roboranch doctor
      - name: Run tests
        run: |
          roboranch with-lease --platform ios --type simulator --label ios26 --wait 20m -- \
            sh -c 'xcodebuild test -scheme MyApp -destination "$ROBORANCH_XCODE_DESTINATION"'
```

Physical iPhones can use `--platform ios --type device`, but the runner must keep each phone paired, connected to developer services, unlocked, and in Developer Mode.

## GitHub-hosted Android runner

Hosted runners are ephemeral, so there is no warm pool to reuse. RoboRanch still gives a job that boots its own emulator the same lease and cleanup behavior. Write a job-local config:

```yaml
- name: Write RoboRanch config
  run: |
    mkdir -p "$RUNNER_TEMP/roboranch"
    cat > "$RUNNER_TEMP/roboranch/pool.json" <<JSON
    {
      "version": 1,
      "stateDir": "$RUNNER_TEMP/roboranch/state",
      "defaultTTL": "30m",
      "devices": [
        {
          "id": "hosted-emulator",
          "type": "emulator",
          "serial": "emulator-5554",
          "labels": ["emulator", "hosted"]
        }
      ]
    }
    JSON
    echo "ROBORANCH_CONFIG=$RUNNER_TEMP/roboranch/pool.json" >> "$GITHUB_ENV"
```

After your workflow boots the emulator:

```yaml
- name: Run connected tests
  run: roboranch with-lease --type emulator --wait 5m -- ./gradlew connectedDebugAndroidTest
```

If your emulator serial differs, generate the config after `adb devices` reports the emulator.
