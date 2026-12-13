package roboranch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// MARK: - A fake host

// fakeProc is one entry of the fake process table.
type fakeProc struct {
	ppid    int
	command string
	name    string
	bytes   int64
}

// fakeHost answers ps, footprint and the commands recycle issues, over a process
// table the test can change mid-run. It records every command so a test can say
// what was never touched.
type fakeHost struct {
	t      *testing.T
	procs  map[int]*fakeProc
	calls  []string
	onCall func(name string, args []string)
}

// newFakeHost is a macOS host: simulators and the footprint tool exist there. It
// measures as macOS whatever the test runs on.
func newFakeHost(t *testing.T) *fakeHost {
	previous := measurementOS
	measurementOS = "darwin"
	t.Cleanup(func() { measurementOS = previous })
	return &fakeHost{t: t, procs: map[int]*fakeProc{}}
}

func (h *fakeHost) Run(_ context.Context, name string, args ...string) (string, error) {
	h.calls = append(h.calls, name+" "+strings.Join(args, " "))
	if h.onCall != nil {
		h.onCall(name, args)
	}
	switch {
	case name == "ps":
		return h.psOutput(), nil
	case name == "footprint":
		return "", h.writeFootprint(args)
	case strings.HasSuffix(name, "adb"):
		if strings.Contains(strings.Join(args, " "), "get-state") {
			return "device\n", nil
		}
		if strings.Contains(strings.Join(args, " "), "sys.boot_completed") {
			return "1\n", nil
		}
		return "", nil
	}
	return "", nil
}

func (h *fakeHost) psOutput() string {
	pids := make([]int, 0, len(h.procs))
	for pid := range h.procs {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	var out strings.Builder
	for _, pid := range pids {
		proc := h.procs[pid]
		out.WriteString("  " + strconv.Itoa(pid) + "     " + strconv.Itoa(proc.ppid) + " " + proc.command + "\n")
	}
	return out.String()
}

func (h *fakeHost) writeFootprint(args []string) error {
	var output string
	var pids []int
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-j":
			output = args[i+1]
		case "-p":
			pid, err := strconv.Atoi(args[i+1])
			if err != nil {
				h.t.Fatalf("footprint pid %q", args[i+1])
			}
			pids = append(pids, pid)
		}
	}
	type entry struct {
		Name      string `json:"name"`
		PID       int    `json:"pid"`
		Footprint int64  `json:"footprint"`
	}
	report := struct {
		BytesPerUnit   int64   `json:"bytes per unit"`
		Processes      []entry `json:"processes"`
		TotalFootprint int64   `json:"total footprint"`
	}{BytesPerUnit: 1}
	for _, pid := range pids {
		// A pid that exited since the process listing is a warning to footprint.
		if proc, ok := h.procs[pid]; ok {
			report.Processes = append(report.Processes, entry{proc.name, pid, proc.bytes})
			report.TotalFootprint += proc.bytes
		}
	}
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return os.WriteFile(output, data, 0o644)
}

func (h *fakeHost) called(fragment string) bool {
	for _, call := range h.calls {
		if strings.Contains(call, fragment) {
			return true
		}
	}
	return false
}

func (h *fakeHost) mentions(fragments ...string) []string {
	var matched []string
	for _, call := range h.calls {
		for _, fragment := range fragments {
			if strings.Contains(call, fragment) {
				matched = append(matched, call)
			}
		}
	}
	return matched
}

const mb = bytesPerMB

// addSimulator boots a fake simulator: a launchd_sim for udid, SpringBoard at 200 MB,
// chronod at chronodMB, and enough 50 MB daemons to reach totalMB. It returns the
// launchd_sim pid. Healthy simulators measured on iOS 27.2 hold 9 to 13 GB across
// 200 to 280 processes, the largest of which is SpringBoard at about 200 MB.
func (h *fakeHost) addSimulator(udid string, launchdPID int, totalMB, chronodMB int64) int {
	h.procs[launchdPID] = &fakeProc{ppid: 1, name: "launchd_sim", bytes: 30 * mb,
		command: "launchd_sim /Users/ci/Library/Developer/CoreSimulator/Devices/" + udid + "/data/var/run/launchd_bootstrap.plist"}
	h.procs[launchdPID+1] = &fakeProc{ppid: launchdPID, name: "SpringBoard", bytes: 200 * mb,
		command: "/Library/Developer/CoreSimulator/Profiles/Runtimes/iOS 27.2.simruntime/Contents/Resources/RuntimeRoot/System/Library/CoreServices/SpringBoard.app/SpringBoard"}
	h.procs[launchdPID+2] = &fakeProc{ppid: launchdPID, name: "chronod", bytes: chronodMB * mb,
		command: "/Library/Developer/CoreSimulator/Profiles/Runtimes/iOS 27.2.simruntime/Contents/Resources/RuntimeRoot/usr/libexec/chronod"}
	remaining := totalMB - 30 - 200 - chronodMB
	for i := int64(0); i*50 < remaining; i++ {
		pid := launchdPID + 10 + int(i)
		// Every other daemon is a grandchild: apps and XPC services hang off
		// other processes, not only off launchd_sim.
		parent := launchdPID
		if i%2 == 1 {
			parent = launchdPID + 1
		}
		h.procs[pid] = &fakeProc{ppid: parent, name: "daemon" + strconv.Itoa(int(i)), bytes: 50 * mb,
			command: "/usr/libexec/daemon" + strconv.Itoa(int(i))}
	}
	return launchdPID
}

// removeSimulator drops launchd_sim and everything below it, as a shutdown does.
func (h *fakeHost) removeSimulator(launchdPID int) {
	doomed := map[int]bool{launchdPID: true}
	for changed := true; changed; {
		changed = false
		for pid, proc := range h.procs {
			if !doomed[pid] && doomed[proc.ppid] {
				doomed[pid] = true
				changed = true
			}
		}
	}
	for pid := range doomed {
		delete(h.procs, pid)
	}
}

func (h *fakeHost) addEmulator(pid int, port int, avd string, bytes int64) {
	h.procs[pid] = &fakeProc{ppid: 1, name: "qemu-system-x86_64-headless", bytes: bytes,
		command: "/Users/ci/Library/Android/sdk/emulator/qemu/darwin-x86_64/qemu-system-x86_64-headless -port " +
			strconv.Itoa(port) + " -avd " + avd + " -no-window -gpu host -noaudio -snapshot ci-clean -no-snapshot-save -read-only"}
	// The emulator's helpers carry the same -port and -avd on some builds; they
	// are not the emulator process and must not be measured as one.
	h.procs[pid+1] = &fakeProc{ppid: 1, name: "crashpad_handler", bytes: 4 * mb,
		command: "/Users/ci/Library/Android/sdk/emulator/crashpad_handler --database=/tmp/android/emu-crash.db --annotation=port=" + strconv.Itoa(port)}
}

// MARK: - Finding and measuring a device

func TestSimulatorMemoryIsTheWholeSimulatorProcessTree(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator("AAAAAAAA-0000-0000-0000-000000000001", 1000, 9000, 86)
	host.addSimulator("BBBBBBBB-0000-0000-0000-000000000002", 5000, 13000, 466)
	backend := iosBackend{runner: host}

	usage, err := backend.memory(context.Background(), DeviceConfig{
		ID: "sim-b", Platform: PlatformIOS, Type: DeviceTypeSimulator,
		// simctl prints UDIDs in upper case; a pool file may not.
		Serial: "bbbbbbbb-0000-0000-0000-000000000002",
	})
	if err != nil {
		t.Fatal(err)
	}

	if usage.RootPID != 5000 {
		t.Fatalf("measured launchd_sim %d, want 5000", usage.RootPID)
	}
	// 13000 MB, not 22000: the other simulator's processes are not ours.
	if got := usage.Bytes / mb; got < 12950 || got > 13100 {
		t.Fatalf("footprint = %d MB, want about 13000", got)
	}
	if usage.Largest.Name != "chronod" || usage.Largest.Bytes != 466*mb {
		t.Fatalf("largest process = %+v, want chronod at 466 MB", usage.Largest)
	}
	// Grandchildren count: half the daemons hang off SpringBoard.
	if usage.Processes < 200 {
		t.Fatalf("only %d processes measured; the tree was not walked", usage.Processes)
	}
}

func TestSimulatorMemoryAsksFootprintForEveryProcessAtOnce(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator("AAAAAAAA-0000-0000-0000-000000000001", 1000, 1000, 86)
	backend := iosBackend{runner: host}

	if _, err := backend.memory(context.Background(), DeviceConfig{
		ID: "sim", Platform: PlatformIOS, Type: DeviceTypeSimulator, Serial: "AAAAAAAA-0000-0000-0000-000000000001",
	}); err != nil {
		t.Fatal(err)
	}

	// One call: footprint counts pages the processes share only once when it
	// sees them together, and a call per process would cost 250 of them.
	if got := len(host.mentions("footprint ")); got != 1 {
		t.Fatalf("footprint ran %d times, want 1:\n%s", got, strings.Join(host.calls, "\n"))
	}
	if !host.called("-f bytes") {
		t.Fatal("footprint must report bytes, not a formatted string")
	}
}

func TestShutdownSimulatorIsNotRunning(t *testing.T) {
	host := newFakeHost(t)
	host.addSimulator("AAAAAAAA-0000-0000-0000-000000000001", 1000, 1000, 86)
	backend := iosBackend{runner: host}

	_, err := backend.memory(context.Background(), DeviceConfig{
		ID: "sim", Platform: PlatformIOS, Type: DeviceTypeSimulator, Serial: "CCCCCCCC-0000-0000-0000-000000000003",
	})

	if !errors.Is(err, errNotRunning) {
		t.Fatalf("a simulator with no launchd_sim has nothing to measure, got %v", err)
	}
	if host.called("footprint") {
		t.Fatal("footprint must not run for a device with no processes")
	}
}

func TestEmulatorMemoryIsItsQemuProcessFoundByPort(t *testing.T) {
	host := newFakeHost(t)
	host.addEmulator(100, 5556, "ci-pool-2", 2733*mb)
	host.addEmulator(200, 55560, "ci-pool-9", 7000*mb) // -port 5556 must not match -port 55560
	host.addEmulator(300, 5554, "ci-pool-1", 2694*mb)
	backend := androidBackend{adb: newADB("adb", host)}

	usage, err := backend.memory(context.Background(), DeviceConfig{
		ID: "ci-pool-2", Type: DeviceTypeEmulator, Serial: "emulator-5556",
	})
	if err != nil {
		t.Fatal(err)
	}

	if usage.RootPID != 100 || usage.Bytes != 2733*mb {
		t.Fatalf("usage = %+v, want qemu pid 100 at 2733 MB", usage)
	}
}

func TestEmulatorMemoryFallsBackToTheAVDName(t *testing.T) {
	host := newFakeHost(t)
	host.addEmulator(100, 5556, "ci-pool-2", 2733*mb)
	host.addEmulator(300, 5554, "ci-pool-1", 2694*mb)
	backend := androidBackend{adb: newADB("adb", host)}

	usage, err := backend.memory(context.Background(), DeviceConfig{
		ID: "pool-2", Type: DeviceTypeEmulator, Serial: "192.168.1.5:5555", AVD: "ci-pool-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if usage.RootPID != 100 {
		t.Fatalf("matched pid %d by AVD, want 100", usage.RootPID)
	}
}

func TestEmulatorThatIsNotRunningHasNothingToMeasure(t *testing.T) {
	host := newFakeHost(t)
	host.addEmulator(300, 5554, "ci-pool-1", 2694*mb)
	backend := androidBackend{adb: newADB("adb", host)}

	_, err := backend.memory(context.Background(), DeviceConfig{
		ID: "ci-pool-2", Type: DeviceTypeEmulator, Serial: "emulator-5556",
	})

	if !errors.Is(err, errNotRunning) {
		t.Fatalf("got %v, want errNotRunning", err)
	}
}

func TestPhysicalDevicesAreNeverMeasured(t *testing.T) {
	host := newFakeHost(t)
	android := androidBackend{adb: newADB("adb", host)}
	ios := iosBackend{runner: host}

	if _, err := android.memory(context.Background(), DeviceConfig{ID: "pixel", Type: DeviceTypePhysical, Serial: "ABC"}); err == nil {
		t.Fatal("a physical Android device has no host processes to measure")
	}
	if _, err := ios.memory(context.Background(), DeviceConfig{ID: "iphone", Platform: PlatformIOS, Type: DeviceTypePhysical, Serial: "ABC"}); err == nil {
		t.Fatal("a physical iPhone has no host processes to measure")
	}
	if len(host.calls) != 0 {
		t.Fatalf("physical devices must not be probed: %v", host.calls)
	}
}

func TestParseFootprintCountsSharedPagesOnce(t *testing.T) {
	// total is below the sum: 10 MB are shared between the two processes.
	report := `{"bytes per unit":1,"processes":[
		{"name":"a","pid":1,"footprint":104857600},{"name":"b","pid":2,"footprint":209715200}],
		"total footprint":304087040}`

	usage, err := parseFootprint([]byte(report))
	if err != nil {
		t.Fatal(err)
	}

	if usage.Bytes != 304087040 {
		t.Fatalf("total = %d, want the report's own total, not the sum", usage.Bytes)
	}
	if usage.Largest.Name != "b" || usage.Processes != 2 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestParseFootprintHonoursTheUnit(t *testing.T) {
	usage, err := parseFootprint([]byte(`{"bytes per unit":16384,"processes":[{"name":"a","pid":1,"footprint":10}],"total footprint":10}`))
	if err != nil {
		t.Fatal(err)
	}
	if usage.Bytes != 163840 || usage.Largest.Bytes != 163840 {
		t.Fatalf("usage = %+v, want 10 pages of 16384 bytes", usage)
	}
}

func TestParseFootprintWithoutProcessesIsNotRunning(t *testing.T) {
	// Every pid exited between ps and footprint.
	if _, err := parseFootprint([]byte(`{"processes":[],"warnings":[]}`)); !errors.Is(err, errNotRunning) {
		t.Fatalf("got %v", err)
	}
}

func TestFootprintFailureIsReported(t *testing.T) {
	host := newFakeHost(t)
	host.addEmulator(100, 5556, "ci-pool-2", 2733*mb)
	probe := newMemoryProbe(runnerFunc(func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "footprint" {
			return "", errors.New("footprint: Operation not permitted")
		}
		return host.Run(ctx, name, args...)
	}))
	probe.goos = "darwin"

	_, err := probe.emulator(context.Background(), DeviceConfig{ID: "e", Type: DeviceTypeEmulator, Serial: "emulator-5556"})

	if err == nil || !strings.Contains(err.Error(), "Operation not permitted") {
		t.Fatalf("got %v", err)
	}
}

func TestLinuxMemoryIsResidentPlusSwapFromProc(t *testing.T) {
	host := newFakeHost(t)
	host.addEmulator(100, 5556, "ci-pool-2", 0)
	probe := newMemoryProbe(host)
	probe.goos = "linux"
	probe.readFile = func(path string) ([]byte, error) {
		if path != "/proc/100/status" {
			return nil, os.ErrNotExist
		}
		return []byte("Name:\tqemu-system-x86\nVmRSS:\t  800000 kB\nVmSwap:\t 1900000 kB\nThreads:\t12\n"), nil
	}

	usage, err := probe.emulator(context.Background(), DeviceConfig{ID: "e", Type: DeviceTypeEmulator, Serial: "emulator-5556"})
	if err != nil {
		t.Fatal(err)
	}

	if want := int64(2700000) * 1024; usage.Bytes != want {
		t.Fatalf("footprint = %d, want resident plus swapped = %d", usage.Bytes, want)
	}
	if host.called("footprint") {
		t.Fatal("footprint is a macOS tool")
	}
}

func TestProcessTableParsing(t *testing.T) {
	table := parseProcessTable("    1     0 /sbin/launchd\n 4006 28642 /a path/with spaces/x --flag\n\n garbage\n")

	if len(table) != 2 {
		t.Fatalf("parsed %d entries: %+v", len(table), table)
	}
	if table[1].pid != 4006 || table[1].ppid != 28642 || table[1].command != "/a path/with spaces/x --flag" {
		t.Fatalf("entry = %+v", table[1])
	}
}

// MARK: - Limits

func TestMemoryLimitDecisions(t *testing.T) {
	limit := MemoryLimit{MaxMB: 20480, MaxProcessMB: 400}
	tests := []struct {
		name  string
		usage MemoryUsage
		limit MemoryLimit
		over  bool
		why   string
	}{
		{"healthy", MemoryUsage{Bytes: 13000 * mb, Largest: ProcessMemory{Name: "SpringBoard", Bytes: 205 * mb}}, limit, false, ""},
		{"total over", MemoryUsage{Bytes: 21000 * mb, Largest: ProcessMemory{Name: "SpringBoard", Bytes: 205 * mb}}, limit, true, "footprint 21000 MB exceeds 20480 MB"},
		{"exactly at the limit is not over", MemoryUsage{Bytes: 20480 * mb}, limit, false, ""},
		// The 4.5 day pool-1 case: a 466 MB chronod in a ~9 GB simulator.
		{"one leaking daemon", MemoryUsage{Bytes: 9300 * mb, Largest: ProcessMemory{Name: "chronod", PID: 77, Bytes: 466 * mb}}, limit, true, "chronod (pid 77) holds 466 MB"},
		{"no limit", MemoryUsage{Bytes: 99999 * mb, Largest: ProcessMemory{Bytes: 9999 * mb}}, MemoryLimit{}, false, ""},
		{"total only", MemoryUsage{Bytes: 9000 * mb, Largest: ProcessMemory{Bytes: 9000 * mb}}, MemoryLimit{MaxMB: 10000}, false, ""},
		{"process only", MemoryUsage{Bytes: 99999 * mb, Largest: ProcessMemory{Bytes: 100 * mb}}, MemoryLimit{MaxProcessMB: 400}, false, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			over, why := test.limit.exceeded(test.usage)
			if over != test.over {
				t.Fatalf("over = %v (%q), want %v", over, why, test.over)
			}
			if !strings.Contains(why, test.why) {
				t.Fatalf("reason %q does not contain %q", why, test.why)
			}
		})
	}
}

func TestMemoryLimitsResolvePerTypeAndPerDevice(t *testing.T) {
	cfg := Config{Limits: LimitsConfig{Memory: MemoryLimits{
		Simulator: MemoryLimit{MaxMB: 20480, MaxProcessMB: 400},
		Emulator:  MemoryLimit{MaxMB: 4096},
	}}}
	sim := DeviceConfig{ID: "sim", Type: DeviceTypeSimulator}
	emu := DeviceConfig{ID: "emu", Type: DeviceTypeEmulator}

	if got := cfg.memoryLimitFor(sim); got != (MemoryLimit{MaxMB: 20480, MaxProcessMB: 400}) {
		t.Fatalf("simulator default = %+v", got)
	}
	if got := cfg.memoryLimitFor(emu); got != (MemoryLimit{MaxMB: 4096}) {
		t.Fatalf("emulator default = %+v", got)
	}

	sim.Cleanup = &CleanupConfig{RecycleAboveMB: intPtr(8192)}
	if got := cfg.memoryLimitFor(sim); got != (MemoryLimit{MaxMB: 8192, MaxProcessMB: 400}) {
		t.Fatalf("a device total overrides the total and inherits the process limit: %+v", got)
	}

	sim.Cleanup = &CleanupConfig{RecycleAboveMB: intPtr(0), RecycleAboveProcessMB: intPtr(0)}
	if cfg.memoryLimitFor(sim).enabled() {
		t.Fatal("0 on a device turns its limits off, whatever the type's default")
	}

	// Cleanup settings that say nothing about memory must not clear the default.
	emu.Cleanup = &CleanupConfig{Mode: string(CleanupReset)}
	if got := cfg.memoryLimitFor(emu); got.MaxMB != 4096 {
		t.Fatalf("an unrelated cleanup block cleared the limit: %+v", got)
	}
}

func TestNothingIsLimitedUnlessConfigured(t *testing.T) {
	cfg := Config{}
	for _, deviceType := range []DeviceType{DeviceTypeSimulator, DeviceTypeEmulator, DeviceTypePhysical} {
		if cfg.memoryLimitFor(DeviceConfig{ID: "d", Type: deviceType}).enabled() {
			t.Fatalf("%s has a memory limit with nothing configured", deviceType)
		}
	}
}

func TestPhysicalDevicesHaveNoLimitEvenWhenTheTypeDoes(t *testing.T) {
	cfg := Config{Limits: LimitsConfig{Memory: MemoryLimits{
		Simulator: MemoryLimit{MaxMB: 1}, Emulator: MemoryLimit{MaxMB: 1},
	}}}
	if cfg.memoryLimitFor(DeviceConfig{ID: "phone", Type: DeviceTypePhysical}).enabled() {
		t.Fatal("a physical device must never be recycled for memory")
	}
}

func TestConfigRejectsBadMemoryLimits(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"negative type limit", func(c *Config) { c.Limits.Memory.Simulator.MaxMB = -1 }, "must not be negative"},
		{"emulator process limit", func(c *Config) { c.Limits.Memory.Emulator.MaxProcessMB = 100 }, "one process"},
		{"negative device limit", func(c *Config) { c.Devices[0].Cleanup = &CleanupConfig{RecycleAboveMB: intPtr(-5)} }, "must not be negative"},
		{"physical device limit", func(c *Config) {
			c.Devices = append(c.Devices, DeviceConfig{ID: "pixel", Type: DeviceTypePhysical, Serial: "ABC",
				Cleanup: &CleanupConfig{RecycleAboveMB: intPtr(4096)}})
		}, "physical devices are never rebooted"},
		{"emulator device process limit", func(c *Config) {
			c.Devices[0].Cleanup = &CleanupConfig{RecycleAboveProcessMB: intPtr(400)}
		}, "one process"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{Devices: []DeviceConfig{{ID: "emu", Type: DeviceTypeEmulator, Serial: "emulator-5554"}}}
			test.mutate(&cfg)
			err := cfg.applyDefaultsAndValidate()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want an error containing %q", err, test.want)
			}
		})
	}
}

func TestConfigAcceptsMemoryLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	if err := os.WriteFile(path, []byte(`{
		"version": 1,
		"stateDir": "`+t.TempDir()+`",
		"limits": {"memory": {"simulator": {"maxMB": 20480, "maxProcessMB": 400}, "emulator": {"maxMB": 4096}}},
		"devices": [
			{"id": "sim", "platform": "ios", "type": "simulator", "serial": "SIM-1",
			 "cleanup": {"mode": "none", "recycleAboveMB": 12000}},
			{"id": "emu", "type": "emulator", "serial": "emulator-5554", "launchdLabel": "x",
			 "cleanup": {"recycleAboveMB": 0}}
		]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, _, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}

	if got := cfg.memoryLimitFor(cfg.Devices[0]); got != (MemoryLimit{MaxMB: 12000, MaxProcessMB: 400}) {
		t.Fatalf("sim limit = %+v", got)
	}
	if cfg.memoryLimitFor(cfg.Devices[1]).enabled() {
		t.Fatal("recycleAboveMB 0 must switch the emulator's limit off")
	}
}
