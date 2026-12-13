package roboranch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	udidA = "AAAAAAAA-0000-0000-0000-00000000000A"
	udidB = "BBBBBBBB-0000-0000-0000-00000000000B"
	udidC = "CCCCCCCC-0000-0000-0000-00000000000C"
)

type recycleFixture struct {
	t      *testing.T
	host   *fakeHost
	app    *App
	stdout *bytes.Buffer
	stderr *bytes.Buffer
	store  *LeaseStore
	cfg    Config
}

func newRecycleFixture(t *testing.T, cfg Config, host *fakeHost) *recycleFixture {
	t.Helper()
	path := writeRecycleConfig(t, cfg)
	loaded, _, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := newLeaseStore(loaded.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &recycleFixture{t: t, host: host, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, store: store, cfg: loaded}
	fixture.app = &App{stdout: fixture.stdout, stderr: fixture.stderr, runner: host, config: path}
	return fixture
}

func (f *recycleFixture) run(args ...string) error {
	f.t.Helper()
	return f.app.cmdRecycle(args)
}

func exitCode(err error) int {
	var cmdErr commandError
	if errors.As(err, &cmdErr) {
		return cmdErr.code
	}
	if err == nil {
		return exitOK
	}
	return -1
}

func simDevice(id, udid string) DeviceConfig {
	return DeviceConfig{ID: id, Platform: PlatformIOS, Type: DeviceTypeSimulator, Serial: udid,
		Cleanup: &CleanupConfig{Mode: string(CleanupNone)}}
}

func emulatorDevice(id string, port int) DeviceConfig {
	return DeviceConfig{ID: id, Type: DeviceTypeEmulator, Serial: "emulator-" + strconv.Itoa(port),
		LaunchdLabel: "com.example." + id, SystemdUnit: id + ".service"}
}

func memoryConfig(devices ...DeviceConfig) Config {
	return Config{
		Limits: LimitsConfig{Memory: MemoryLimits{
			Simulator: MemoryLimit{MaxMB: 8000},
			Emulator:  MemoryLimit{MaxMB: 4096},
		}},
		Devices: devices,
	}
}

// rebootsSimulator makes `simctl shutdown` remove the simulator's processes and
// `simctl bootstatus` bring up a fresh, small one, the way a real reboot does.
func rebootsSimulator(host *fakeHost, udid string, launchdPID int, freshMB int64) {
	previous := host.onCall
	host.onCall = func(name string, args []string) {
		if previous != nil {
			previous(name, args)
		}
		joined := strings.Join(args, " ")
		switch joined {
		case "simctl shutdown " + udid:
			host.removeSimulator(launchdPID)
		case "simctl bootstatus " + udid + " -b":
			host.addSimulator(udid, launchdPID+100, freshMB, 2)
		}
	}
}

func shutdownsOf(host *fakeHost) []string { return host.mentions("simctl shutdown") }

// MARK: - Which devices are recycled

func TestOverMemoryRecyclesOnlyTheSimulatorThatIsOverItsLimit(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 9300, 466) // over 8000 MB
	host.addSimulator(udidB, 5000, 5000, 86)  // within
	rebootsSimulator(host, udidA, 1000, 1500)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA), simDevice("sim-b", udidB)), host)

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	shutdowns := shutdownsOf(host)
	if len(shutdowns) != 1 || !strings.Contains(shutdowns[0], udidA) {
		t.Fatalf("only sim-a is over its limit; shutdowns: %v", shutdowns)
	}
	if host.called("erase") {
		t.Fatal("a memory recycle must never erase a simulator")
	}
	log := fixture.stderr.String()
	for _, want := range []string{
		"sim-a over limit: footprint 9", "sim-a footprint 9", "-> 1", "sim-b within limit", "recycled=1", "within-limit=1",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("report is missing %q:\n%s", want, log)
		}
	}
}

// The case that started this: a chronod at 466 MB inside a simulator whose total
// is the same as its neighbours'. No total limit sees it.
func TestOverMemoryCatchesOneLeakingDaemonThatTheTotalHides(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 9300, 466)
	host.addSimulator(udidB, 5000, 9300, 86)
	rebootsSimulator(host, udidA, 1000, 1500)
	cfg := memoryConfig(simDevice("sim-a", udidA), simDevice("sim-b", udidB))
	cfg.Limits.Memory.Simulator = MemoryLimit{MaxMB: 20480, MaxProcessMB: 400}
	fixture := newRecycleFixture(t, cfg, host)

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	shutdowns := shutdownsOf(host)
	if len(shutdowns) != 1 || !strings.Contains(shutdowns[0], udidA) {
		t.Fatalf("only the simulator with the 466 MB chronod should reboot: %v\n%s", shutdowns, fixture.stderr)
	}
	if !strings.Contains(fixture.stderr.String(), "chronod") {
		t.Fatalf("the report should name the process:\n%s", fixture.stderr)
	}
}

func TestOverMemoryNeverTouchesALeasedDevice(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)
	if _, ok, err := fixture.store.acquire(fixture.cfg.Devices[0], os.Getpid(), time.Hour); err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if len(host.calls) != 0 {
		t.Fatalf("a leased simulator must not even be measured, ran:\n%s", strings.Join(host.calls, "\n"))
	}
	if !strings.Contains(fixture.stderr.String(), "sim-a skipped; active lease") {
		t.Fatalf("missing skip report:\n%s", fixture.stderr)
	}
}

func TestOverMemoryLeavesAStaleLeaseToGC(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)
	if _, ok, err := fixture.store.acquire(fixture.cfg.Devices[0], 0, -time.Minute); err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if len(host.calls) != 0 {
		t.Fatalf("an unattended job must leave even an expired lease to gc, ran:\n%s", strings.Join(host.calls, "\n"))
	}
}

func TestOverMemorySkipsADeviceAnotherOperationHolds(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)
	// A checkout, a release or a repair is working on the device right now.
	unlock, claimed, err := fixture.store.claimLifecycle("sim-a")
	if err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	defer unlock()

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if len(host.calls) != 0 {
		t.Fatalf("a device under another operation must be left alone, ran:\n%s", strings.Join(host.calls, "\n"))
	}
	if !strings.Contains(fixture.stderr.String(), "another operation is in progress") {
		t.Fatalf("missing skip report:\n%s", fixture.stderr)
	}
}

// A checkout that lands while the simulator is down sees "simulator is shutdown",
// leases it and boots it itself. Holding the lifecycle lock is what stops that.
func TestOverMemoryHoldsTheDeviceLockFromMeasurementToBoot(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	rebootsSimulator(host, udidA, 1000, 1500)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)
	var checkedDuring []string
	previous := host.onCall
	host.onCall = func(name string, args []string) {
		previous(name, args)
		step := name + " " + strings.Join(args, " ")
		if name == "footprint" || strings.Contains(step, "simctl shutdown") || strings.Contains(step, "simctl bootstatus") {
			unlock, claimed, err := fixture.store.claimLifecycle("sim-a")
			if err != nil {
				t.Error(err)
			}
			if claimed {
				unlock()
				checkedDuring = append(checkedDuring, "UNLOCKED during "+step)
			}
		}
	}

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if len(shutdownsOf(host)) != 1 {
		t.Fatalf("the simulator was not recycled:\n%s", fixture.stderr)
	}
	if len(checkedDuring) != 0 {
		t.Fatalf("a checkout could claim the device:\n%s", strings.Join(checkedDuring, "\n"))
	}
	// And it is released afterwards, or the device would be lost to the pool.
	unlock, claimed, err := fixture.store.claimLifecycle("sim-a")
	if err != nil || !claimed {
		t.Fatalf("the lock was not released: %v %v", claimed, err)
	}
	unlock()
}

func TestOverMemoryDryRunMeasuresAndRebootsNothing(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	host.addSimulator(udidB, 5000, 5000, 86)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA), simDevice("sim-b", udidB)), host)

	if err := fixture.run("--over-memory", "--dry-run"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if !host.called("footprint") {
		t.Fatal("a dry run measures; that is the point of it")
	}
	if host.called("simctl") || host.called("launchctl") || host.called("systemctl") {
		t.Fatalf("a dry run must not change anything, ran:\n%s", strings.Join(host.calls, "\n"))
	}
	log := fixture.stderr.String()
	for _, want := range []string{"sim-a would recycle", "sim-b within limit", "would-recycle=1", "recycled=0"} {
		if !strings.Contains(log, want) {
			t.Errorf("report is missing %q:\n%s", want, log)
		}
	}
	// Nothing was rebooted, so the cycle count is not reset either.
	if got := fixture.store.recordCycle("sim-a"); got != 1 {
		t.Fatalf("a dry run touched the cycle count: %d", got)
	}
}

func TestPerDeviceLimitsOverrideTheTypeDefault(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 9300, 86) // over the type's 8000 MB, under its own 12000
	host.addSimulator(udidB, 5000, 9300, 86) // never recycled: 0 turns its limit off
	host.addSimulator(udidC, 9000, 9300, 86) // inherits the type's 8000 MB
	a, b, c := simDevice("sim-a", udidA), simDevice("sim-b", udidB), simDevice("sim-c", udidC)
	a.Cleanup.RecycleAboveMB = intPtr(12000)
	b.Cleanup.RecycleAboveMB = intPtr(0)
	rebootsSimulator(host, udidC, 9000, 1500)
	fixture := newRecycleFixture(t, memoryConfig(a, b, c), host)

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	shutdowns := shutdownsOf(host)
	if len(shutdowns) != 1 || !strings.Contains(shutdowns[0], udidC) {
		t.Fatalf("only sim-c should reboot: %v\n%s", shutdowns, fixture.stderr)
	}
	if !strings.Contains(fixture.stderr.String(), "sim-b skipped; no memory limit configured") {
		t.Fatalf("sim-b's switched-off limit should be reported:\n%s", fixture.stderr)
	}
}

func TestOverMemoryWithoutAnyLimitIsAUsageError(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	cfg := Config{Devices: []DeviceConfig{simDevice("sim-a", udidA)}}
	fixture := newRecycleFixture(t, cfg, host)

	err := fixture.run("--over-memory")

	if exitCode(err) != exitUsage || !strings.Contains(err.Error(), "no memory limit is configured") {
		t.Fatalf("a scheduled job that can never do anything must fail loudly, got %v", err)
	}
	if len(host.calls) != 0 {
		t.Fatalf("ran %v", host.calls)
	}
}

func TestOverMemoryDoesNotMeasureAShutdownSimulator(t *testing.T) {
	host := newFakeHost(t) // no simulator is running
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if host.called("footprint") || host.called("simctl") {
		t.Fatalf("a simulator that is not running has nothing to reclaim:\n%s", strings.Join(host.calls, "\n"))
	}
	if !strings.Contains(fixture.stderr.String(), "sim-a skipped; not running") {
		t.Fatalf("missing skip report:\n%s", fixture.stderr)
	}
}

func TestOverMemoryNeverTouchesPhysicalDevices(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	rebootsSimulator(host, udidA, 1000, 1500)
	iphone := DeviceConfig{ID: "iphone", Platform: PlatformIOS, Type: DeviceTypePhysical, Serial: "00008110-0001"}
	pixel := DeviceConfig{ID: "pixel", Type: DeviceTypePhysical, Serial: "PIXEL9SERIAL"}
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA), iphone, pixel), host)

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}
	if got := host.mentions("00008110", "PIXEL9SERIAL"); len(got) != 0 {
		t.Fatalf("a physical device was touched: %v", got)
	}

	for _, id := range []string{"iphone", "pixel"} {
		err := fixture.run("--over-memory", "--id", id)
		if exitCode(err) != exitUsage || !strings.Contains(err.Error(), "physical device") {
			t.Fatalf("--id %s: got %v, want a refusal", id, err)
		}
	}
	if got := host.mentions("00008110", "PIXEL9SERIAL"); len(got) != 0 {
		t.Fatalf("a physical device was touched: %v", got)
	}
}

func TestOverMemoryWithAnIDOnlyLooksAtThatDevice(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	host.addSimulator(udidB, 5000, 12000, 466)
	rebootsSimulator(host, udidB, 5000, 1500)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA), simDevice("sim-b", udidB)), host)

	if err := fixture.run("--over-memory", "--id", "sim-b"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	shutdowns := shutdownsOf(host)
	if len(shutdowns) != 1 || !strings.Contains(shutdowns[0], udidB) {
		t.Fatalf("shutdowns: %v", shutdowns)
	}
}

func TestOverMemoryRejectsBeingCombinedWithAll(t *testing.T) {
	host := newFakeHost(t)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)

	err := fixture.run("--all", "--over-memory")

	if exitCode(err) != exitUsage {
		t.Fatalf("--all recycles regardless of memory; combining them is ambiguous: %v", err)
	}
}

func TestAFailedRecycleIsReportedAndTheRunContinues(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	host.addSimulator(udidB, 5000, 12000, 466)
	rebootsSimulator(host, udidB, 5000, 1500)
	failing := runnerFunc(func(ctx context.Context, name string, args ...string) (string, error) {
		if strings.Join(args, " ") == "simctl bootstatus "+udidA+" -b" {
			return "", errors.New("boot failed")
		}
		return host.Run(ctx, name, args...)
	})
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA), simDevice("sim-b", udidB)), host)
	fixture.app.runner = failing

	err := fixture.run("--over-memory")

	if exitCode(err) != exitUnhealthy {
		t.Fatalf("got %v, want exit %d", err, exitUnhealthy)
	}
	log := fixture.stderr.String()
	if !strings.Contains(log, "sim-a failed") || !strings.Contains(log, "failed=1") {
		t.Fatalf("failure not reported:\n%s", log)
	}
	if len(shutdownsOf(host)) != 2 {
		t.Fatalf("sim-b must still be recycled after sim-a failed:\n%s", log)
	}
}

// MARK: - Fixed pools

func TestOverMemoryWaitsInsteadOfFailingWhileAnotherSimulatorIsLeased(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 12000, 466)
	a, b := simDevice("sim-a", udidA), simDevice("sim-b", udidB)
	cfg := memoryConfig(a, b)
	// A fixed pool reboots only in a window when no simulator has a lease.
	cfg.Limits.IOSSimulators.PrebootedOnly = true
	fixture := newRecycleFixture(t, cfg, host)
	if _, ok, err := fixture.store.acquire(b, os.Getpid(), time.Hour); err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}

	err := fixture.run("--over-memory")

	if err != nil {
		t.Fatalf("waiting for a quiet window is not a failure: %v\n%s", err, fixture.stderr)
	}
	if len(shutdownsOf(host)) != 0 {
		t.Fatalf("rebooted a simulator while another had a lease:\n%s", fixture.stderr)
	}
	if !strings.Contains(fixture.stderr.String(), "maintenance must wait") {
		t.Fatalf("the reason should be reported:\n%s", fixture.stderr)
	}
}

// MARK: - What plain recycle still does

func TestPlainRecycleStillRebootsWithoutMeasuring(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 1000, 86) // far under any limit
	rebootsSimulator(host, udidA, 1000, 900)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)

	if err := fixture.run("--id", "sim-a"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if len(shutdownsOf(host)) != 1 || host.called("footprint") {
		t.Fatalf("`recycle --id` reboots on request and has no use for a measurement:\n%s", strings.Join(host.calls, "\n"))
	}
	if !strings.Contains(fixture.stderr.String(), "recycled=1 skipped=0 failed=0") {
		t.Fatalf("summary line changed:\n%s", fixture.stderr)
	}
}

func TestPlainRecycleStillRefusesAnEmulator(t *testing.T) {
	host := newFakeHost(t)
	fixture := newRecycleFixture(t, memoryConfig(emulatorDevice("emu", 5554)), host)

	for _, args := range [][]string{{"--id", "emu"}, {"--all"}} {
		err := fixture.run(args...)
		if args[0] == "--id" && (exitCode(err) != exitUsage || !strings.Contains(err.Error(), "not a simulator")) {
			t.Fatalf("recycle --id on an emulator: %v", err)
		}
		if args[0] == "--all" && err != nil {
			t.Fatalf("recycle --all skips emulators quietly: %v", err)
		}
	}
	if len(host.calls) != 0 {
		t.Fatalf("ran %v", host.calls)
	}
}

func TestPlainRecycleStillGoesThroughAStaleLease(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 1000, 86)
	rebootsSimulator(host, udidA, 1000, 900)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)
	if _, ok, err := fixture.store.acquire(fixture.cfg.Devices[0], 0, -time.Minute); err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}

	if err := fixture.run("--id", "sim-a"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if len(shutdownsOf(host)) != 1 {
		t.Fatalf("recycle has always been allowed through a stale lease:\n%s", fixture.stderr)
	}
}

func TestPlainRecycleSkipsAnActiveLeaseAndAHeldLock(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 1000, 86)
	host.addSimulator(udidB, 5000, 1000, 86)
	a, b := simDevice("sim-a", udidA), simDevice("sim-b", udidB)
	fixture := newRecycleFixture(t, memoryConfig(a, b), host)
	if _, ok, err := fixture.store.acquire(a, os.Getpid(), time.Hour); err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}
	unlock, claimed, err := fixture.store.claimLifecycle("sim-b")
	if err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	defer unlock()

	if err := fixture.run("--all"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if len(host.calls) != 0 {
		t.Fatalf("ran %v", host.calls)
	}
	if !strings.Contains(fixture.stderr.String(), "recycled=0 skipped=2 failed=0") {
		t.Fatalf("summary:\n%s", fixture.stderr)
	}
}

func TestPlainDryRunReportsWithoutRebooting(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 1000, 86)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)

	if err := fixture.run("--all", "--dry-run"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if host.called("simctl") {
		t.Fatalf("dry run rebooted:\n%s", strings.Join(host.calls, "\n"))
	}
	if !strings.Contains(fixture.stderr.String(), "sim-a would recycle") {
		t.Fatalf("report:\n%s", fixture.stderr)
	}
}

// MARK: - Emulators

// restartsEmulator makes the service restart replace the emulator's qemu process
// the way launchd does: after `kickstart -k` the old pid is gone and a new,
// smaller one runs. `stillOld` polls answer with the old process first, as adb
// does for the instant before the kill lands.
func restartsEmulator(host *fakeHost, oldPID, newPID, port int, avd string, freshBytes int64, stillOld int) {
	previous := host.onCall
	var restarted bool
	host.onCall = func(name string, args []string) {
		if previous != nil {
			previous(name, args)
		}
		joined := name + " " + strings.Join(args, " ")
		if strings.Contains(joined, "kickstart") || strings.Contains(joined, "systemctl --user restart") {
			restarted = true
			return
		}
		if restarted && name == "ps" {
			if stillOld > 0 {
				stillOld--
				return
			}
			delete(host.procs, oldPID)
			delete(host.procs, oldPID+1)
			if _, ok := host.procs[newPID]; !ok {
				host.addEmulator(newPID, port, avd, freshBytes)
			}
		}
	}
}

func TestOverMemoryRestartsAnEmulatorFromItsServiceAndWaitsForTheNewProcess(t *testing.T) {
	restartPollInterval = time.Millisecond
	t.Cleanup(func() { restartPollInterval = 3 * time.Second })
	host := newFakeHost(t)
	host.addEmulator(100, 5556, "ci-pool-2", 7756*mb) // billing-1 on the Mac Pro held 7.7 GB
	// The first two polls after the restart still show the old process.
	restartsEmulator(host, 100, 400, 5556, "ci-pool-2", 1800*mb, 2)
	fixture := newRecycleFixture(t, memoryConfig(emulatorDevice("ci-pool-2", 5556)), host)

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if !host.called("kickstart -k") && !host.called("systemctl --user restart ci-pool-2.service") {
		t.Fatalf("the emulator was not restarted through its service:\n%s", strings.Join(host.calls, "\n"))
	}
	log := fixture.stderr.String()
	if !strings.Contains(log, "ci-pool-2 footprint 7756 MB -> 1800 MB") {
		t.Fatalf("before and after are missing; the new process was not what got measured:\n%s", log)
	}
	// Restart from the snapshot only: nothing is wiped, installed or reset.
	for _, forbidden := range []string{"wipe", "uninstall", "erase", "-wipe-data", "emu avd"} {
		if host.called(forbidden) {
			t.Fatalf("a memory recycle ran %q:\n%s", forbidden, strings.Join(host.calls, "\n"))
		}
	}
}

func TestOverMemoryLeavesAnEmulatorWithinItsLimit(t *testing.T) {
	host := newFakeHost(t)
	host.addEmulator(100, 5556, "ci-pool-2", 2733*mb) // the healthy pool emulators hold 2.7 GB
	fixture := newRecycleFixture(t, memoryConfig(emulatorDevice("ci-pool-2", 5556)), host)

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if host.called("kickstart") || host.called("systemctl") {
		t.Fatalf("a healthy emulator was restarted:\n%s", strings.Join(host.calls, "\n"))
	}
}

func TestOverMemorySkipsALeasedEmulator(t *testing.T) {
	host := newFakeHost(t)
	host.addEmulator(100, 5556, "ci-pool-2", 7756*mb)
	emulator := emulatorDevice("ci-pool-2", 5556)
	fixture := newRecycleFixture(t, memoryConfig(emulator), host)
	if _, ok, err := fixture.store.acquire(emulator, 0, time.Hour); err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if len(host.calls) != 0 {
		t.Fatalf("a leased emulator was touched:\n%s", strings.Join(host.calls, "\n"))
	}
}

func TestOverMemoryCannotRestartAnEmulatorWithoutAService(t *testing.T) {
	host := newFakeHost(t)
	host.addEmulator(100, 5556, "ci-pool-2", 7756*mb)
	emulator := emulatorDevice("ci-pool-2", 5556)
	emulator.LaunchdLabel, emulator.SystemdUnit = "", ""
	fixture := newRecycleFixture(t, memoryConfig(emulator), host)

	if err := fixture.run("--over-memory"); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stderr)
	}

	if host.called("kickstart") || host.called("systemctl") || host.called("footprint") {
		t.Fatalf("an emulator with no service cannot be restarted, so it is not worth measuring either:\n%s", strings.Join(host.calls, "\n"))
	}
	if !strings.Contains(fixture.stderr.String(), "no launchdLabel or systemdUnit") {
		t.Fatalf("the reason should be reported:\n%s", fixture.stderr)
	}
}

func TestAFailedEmulatorRestartIsReported(t *testing.T) {
	host := newFakeHost(t)
	host.addEmulator(100, 5556, "ci-pool-2", 7756*mb)
	fixture := newRecycleFixture(t, memoryConfig(emulatorDevice("ci-pool-2", 5556)), host)
	fixture.app.runner = runnerFunc(func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "launchctl" || name == "systemctl" {
			return "", errors.New("service not found")
		}
		return host.Run(ctx, name, args...)
	})

	err := fixture.run("--over-memory")

	if exitCode(err) != exitUnhealthy {
		t.Fatalf("got %v, want exit %d\n%s", err, exitUnhealthy, fixture.stderr)
	}
	if !strings.Contains(fixture.stderr.String(), "ci-pool-2 failed") {
		t.Fatalf("failure not reported:\n%s", fixture.stderr)
	}
}

// MARK: - roboranch memory

func TestMemoryCommandReportsEveryVirtualDevice(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 9300, 466)
	host.addEmulator(100, 5556, "ci-pool-2", 2733*mb)
	iphone := DeviceConfig{ID: "iphone", Platform: PlatformIOS, Type: DeviceTypePhysical, Serial: "00008110-0001"}
	cfg := memoryConfig(simDevice("sim-a", udidA), simDevice("sim-off", udidB), emulatorDevice("ci-pool-2", 5556), iphone)
	cfg.Limits.Memory.Simulator.MaxProcessMB = 400
	fixture := newRecycleFixture(t, cfg, host)

	if err := fixture.app.cmdMemory([]string{"--json"}); err != nil {
		t.Fatal(err)
	}

	var report struct {
		Devices []MemoryStatus `json:"devices"`
	}
	if err := json.Unmarshal(fixture.stdout.Bytes(), &report); err != nil {
		t.Fatalf("%v\n%s", err, fixture.stdout)
	}
	byID := map[string]MemoryStatus{}
	for _, status := range report.Devices {
		byID[status.ID] = status
	}
	if len(byID) != 3 {
		t.Fatalf("simulators and emulators only, got %v", report.Devices)
	}
	sim := byID["sim-a"]
	if !sim.Running || sim.FootprintBytes/mb < 9000 || sim.LargestProcess == nil || sim.LargestProcess.Name != "chronod" {
		t.Fatalf("sim-a = %+v", sim)
	}
	if !sim.Over || sim.LimitMB != 8000 || sim.LimitProcessMB != 400 {
		t.Fatalf("sim-a is over its limits: %+v", sim)
	}
	if off := byID["sim-off"]; off.Running || off.Error != "" {
		t.Fatalf("a shut-down simulator is simply not running: %+v", off)
	}
	if emu := byID["ci-pool-2"]; !emu.Running || emu.Over || emu.FootprintBytes != 2733*mb {
		t.Fatalf("emulator = %+v", emu)
	}
	if host.called("00008110") {
		t.Fatal("a physical device was touched")
	}
}

func TestMemoryCommandMeasuresALeasedDeviceWithoutLockingIt(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator(udidA, 1000, 9300, 86)
	fixture := newRecycleFixture(t, memoryConfig(simDevice("sim-a", udidA)), host)
	if _, ok, err := fixture.store.acquire(fixture.cfg.Devices[0], os.Getpid(), time.Hour); err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}

	if err := fixture.app.cmdMemory(nil); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(fixture.stdout.String(), "sim-a") || !strings.Contains(fixture.stdout.String(), "MB") {
		t.Fatalf("table:\n%s", fixture.stdout)
	}
	if !fixture.store.locked("sim-a") {
		t.Fatal("reading memory released the lease")
	}
}

func TestMemoryCommandRefusesAPhysicalDevice(t *testing.T) {
	host := newFakeHost(t)
	pixel := DeviceConfig{ID: "pixel", Type: DeviceTypePhysical, Serial: "PIXEL9SERIAL"}
	fixture := newRecycleFixture(t, memoryConfig(pixel), host)

	err := fixture.app.cmdMemory([]string{"--id", "pixel"})

	if exitCode(err) != exitUsage {
		t.Fatalf("got %v", err)
	}
}
