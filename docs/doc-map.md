# Doc map

These are the authoritative sources for this repository. The canonical agent skills read
this file before they plan, implement or review.

| Topic | Path or command | Notes |
|---|---|---|
| Architecture overview | [README.md](../README.md#deployment-topologies), [leases.md](leases.md) | No separate architecture doc. `cmd/roboranch/main.go` calls `roboranch.Execute` in `internal/roboranch/cli.go`; everything else is the one package `internal/roboranch` (config, lease store, per-platform backends, recycling, memory probes) |
| Boundary and layering rules | none | One Go package and no stated layering rules. The concurrency rules (per-device locks, lease ownership) are in [leases.md](leases.md) |
| ADRs | none | |
| Contracts (API, events, DB schema, shared types) | [README.md](../README.md#configuration-reference), [README.md](../README.md#what-a-lease-gives-your-command), [README.md](../README.md#command-reference), [../examples/pool.example.json](../examples/pool.example.json) | The `pool.json` schema, the `ROBORANCH_*` variables a lease exports, the CLI flags and the `--json` output of `checkout`, `status` and `list`; Go types in `internal/roboranch/types.go`. No server, no database: lease state is files under `stateDir` |
| Domain knowledge | [leases.md](leases.md), [memory-recycling.md](memory-recycling.md), [README.md](../README.md#cleanup-policy), [README.md](../README.md#device-metadata), [migration-notes.md](migration-notes.md) | Lease ownership, locking and failure evidence; memory-based recycling and its measurements; per-device cleanup; per-device metadata; what was kept and changed when the pool left its Bash predecessor |
| Design system: overview | none | CLI with no UI |
| Design system: tokens | none | |
| Design system: components | none | |
| Design system: usage notes | none | |
| Design handoffs and parity references | none | |
| Testing guide | none | No testing guide. Tests sit beside the code in `internal/roboranch/*_test.go` and drive a `fakeRunner` (`lease_test.go`) in place of `adb`, `xcrun` and `ps`, so no device is touched |
| Fast loop (build or typecheck, targeted tests, lint) | `go vet ./... && go test ./...` | About 6 s; passes on `main`. One test: `go test ./internal/roboranch -run <TestName>`. No linter beyond `go vet` is configured |
| Full gate | `go test ./... && go vet ./... && GOOS=linux GOARCH=arm64 go build -o /dev/null ./cmd/roboranch` | [ci.yml](../.github/workflows/ci.yml) runs, on ubuntu and macOS, the tests a change needs ([Skyhook](https://github.com/TracqiTechnology/Skyhook) `skyhook affected`, which also runs locally); on a pull request it also runs `go vet ./...` and cross-builds `darwin` and `linux` for `amd64` and `arm64`. All four builds pass locally |
| Architecture and fitness checks | none | |
| Mutation tool | none | |
| Bug-fix revert check | Revert the production change in a throwaway worktree | The new test must fail: `go test ./internal/roboranch -run <TestName>` |
| Device and simulator rules | `~/.claude/rules/simulators.md` | RoboRanch is the pool that rule describes. `TestIOSSimulatorLeaseCleanupIntegration` (`ios_integration_test.go`) is skipped unless `ROBORANCH_IOS_INTEGRATION=1`; it runs `simctl create`, so never set it on the Mac Studio |
| Repo tools (Skyhook, Cairn, ...) | `scripts/build-release-artifacts.sh <tag> <out-dir>`, `scripts/render-homebrew-formula.sh <tag> <checksums-file>` | Used by [release.yml](../.github/workflows/release.yml) to build the archives and render the Homebrew formula |
| Consumers and producers in other repos | `TracqiTechnology/tracqi-platform` `emulator-pool/roboranch-pool.json` and `runbooks/device-pools.md`; `TracqiTechnology/tracqi-ios` `.github/scripts/sim-pool-run`; `TracqiTechnology/OBD2` `tools/connected-tests.sh`; `TracqiTechnology/homebrew-tap` `Formula/roboranch.rb` | The host pool config and runbook, the iOS and Android CI wrappers that lease from it, and the Homebrew formula the release workflow updates. A change to the `pool.json` schema, the exported variables or `--json` output reaches all of them |
| Recipes (add a feature, endpoint, entity, ...) | none | |
