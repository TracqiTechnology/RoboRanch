package roboranch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const bytesPerMB = 1 << 20

// errNotRunning means the device has no processes to measure: a shut-down
// simulator or an emulator that is not up. There is nothing to reclaim.
var errNotRunning = errors.New("not running")

// MemoryUsage is the physical memory a virtual device holds on its host.
//
// It is the footprint, not the resident set. A long-lived simulator daemon ends
// up mostly in the compressor: the in-simulator chronod of a pool simulator that
// had been booted for 4.5 days held a 466 MB footprint while `ps` showed 9 MB
// resident. RSS cannot see that growth. Footprint counts dirty, compressed and
// swapped pages, which is what the host actually pays for.
type MemoryUsage struct {
	// Bytes is the footprint of every process the device runs, with pages
	// shared between them counted once.
	Bytes     int64
	Processes int
	// Largest is the single biggest process. A leak in one daemon barely moves
	// the total of a simulator that runs 200 to 280 of them, so it is reported
	// and limited separately.
	Largest ProcessMemory
	// RootPID is the launchd_sim of a simulator, or the qemu process of an
	// emulator.
	RootPID int
}

type ProcessMemory struct {
	PID   int    `json:"pid"`
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// memoryProbe measures a device's host-side processes. It needs no device
// access: it reads the process table and asks the OS what those processes hold.
type memoryProbe struct {
	runner   CommandRunner
	goos     string
	readFile func(string) ([]byte, error)
}

// measurementOS is the host the probe measures for. Tests change it so the
// macOS path runs on a Linux CI runner.
var measurementOS = runtime.GOOS

func newMemoryProbe(runner CommandRunner) memoryProbe {
	if runner == nil {
		runner = execCommandRunner{}
	}
	return memoryProbe{runner: runner, goos: measurementOS, readFile: os.ReadFile}
}

type processEntry struct {
	pid     int
	ppid    int
	command string
}

func (p memoryProbe) processTable(ctx context.Context) ([]processEntry, error) {
	// -A and -ww behave the same on macOS and procps: every process, with the
	// full command line even when stdout is not a terminal.
	out, err := p.runner.Run(ctx, "ps", "-A", "-ww", "-o", "pid=,ppid=,command=")
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	return parseProcessTable(out), nil
}

func parseProcessTable(out string) []processEntry {
	var table []processEntry
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		pidField, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		ppidField, command, _ := strings.Cut(strings.TrimSpace(rest), " ")
		pid, pidErr := strconv.Atoi(pidField)
		ppid, ppidErr := strconv.Atoi(ppidField)
		if pidErr != nil || ppidErr != nil {
			continue
		}
		table = append(table, processEntry{pid: pid, ppid: ppid, command: strings.TrimSpace(command)})
	}
	return table
}

// simulator measures launchd_sim for the device and everything under it: the
// in-simulator launchd, SpringBoard, every daemon and every app and test host.
// The simulator's processes hang off its own launchd_sim, not off CoreSimulator.
func (p memoryProbe) simulator(ctx context.Context, device DeviceConfig) (MemoryUsage, error) {
	table, err := p.processTable(ctx)
	if err != nil {
		return MemoryUsage{}, err
	}
	roots := simulatorLaunchdPIDs(table, device.Serial)
	if len(roots) == 0 {
		return MemoryUsage{}, errNotRunning
	}
	var pids []int
	for _, root := range roots {
		pids = append(pids, descendantPIDs(table, root)...)
	}
	return p.measure(ctx, pids, roots[0])
}

func simulatorLaunchdPIDs(table []processEntry, udid string) []int {
	marker := "/DEVICES/" + strings.ToUpper(udid) + "/"
	var roots []int
	for _, entry := range table {
		executable, _, _ := strings.Cut(entry.command, " ")
		if path.Base(executable) != "launchd_sim" {
			continue
		}
		if strings.Contains(strings.ToUpper(entry.command), marker) {
			roots = append(roots, entry.pid)
		}
	}
	return roots
}

// descendantPIDs is root and every process below it.
func descendantPIDs(table []processEntry, root int) []int {
	children := make(map[int][]int, len(table))
	for _, entry := range table {
		children[entry.ppid] = append(children[entry.ppid], entry.pid)
	}
	pids := []int{root}
	for i := 0; i < len(pids); i++ {
		pids = append(pids, children[pids[i]]...)
	}
	return pids
}

// emulatorPID finds the qemu process the emulator runs as, by its console port
// or, when the serial does not carry one, by its AVD name.
func (p memoryProbe) emulatorPID(ctx context.Context, device DeviceConfig) (int, error) {
	table, err := p.processTable(ctx)
	if err != nil {
		return 0, err
	}
	var pattern *regexp.Regexp
	if port := emulatorPort(device); port != "" {
		pattern = regexp.MustCompile(`(^|\s)-port\s+` + regexp.QuoteMeta(port) + `(\s|$)`)
	} else if device.AVD != "" {
		pattern = regexp.MustCompile(`(^|\s)-avd\s+` + regexp.QuoteMeta(device.AVD) + `(\s|$)`)
	} else {
		return 0, fmt.Errorf("%s: cannot tell which qemu process is this emulator; set port or avd", device.ID)
	}
	for _, entry := range table {
		executable, _, _ := strings.Cut(entry.command, " ")
		if !strings.HasPrefix(path.Base(executable), "qemu-system-") {
			continue
		}
		if pattern.MatchString(entry.command) {
			return entry.pid, nil
		}
	}
	return 0, errNotRunning
}

func emulatorPort(device DeviceConfig) string {
	if device.Port != 0 {
		return strconv.Itoa(device.Port)
	}
	if port, ok := strings.CutPrefix(device.Serial, "emulator-"); ok {
		if _, err := strconv.Atoi(port); err == nil {
			return port
		}
	}
	return ""
}

// emulator measures the emulator's qemu process. Guest RAM, the GPU and the
// compressor all land in that one process, so it is the whole bill.
func (p memoryProbe) emulator(ctx context.Context, device DeviceConfig) (MemoryUsage, error) {
	pid, err := p.emulatorPID(ctx, device)
	if err != nil {
		return MemoryUsage{}, err
	}
	return p.measure(ctx, []int{pid}, pid)
}

func (p memoryProbe) measure(ctx context.Context, pids []int, root int) (MemoryUsage, error) {
	var usage MemoryUsage
	var err error
	switch p.goos {
	case "darwin":
		usage, err = p.footprint(ctx, pids)
	case "linux":
		usage, err = p.procStatus(pids)
	default:
		err = fmt.Errorf("memory measurement is not supported on %s", p.goos)
	}
	usage.RootPID = root
	return usage, err
}

// footprint asks the footprint tool that ships with macOS. Processes that exit
// between the process listing and this call are reported as warnings, not
// failures, so a simulator that is busy launching and quitting apps still
// measures. The total counts pages shared between the processes once.
func (p memoryProbe) footprint(ctx context.Context, pids []int) (MemoryUsage, error) {
	dir, err := os.MkdirTemp("", "roboranch-footprint-*")
	if err != nil {
		return MemoryUsage{}, err
	}
	defer os.RemoveAll(dir)
	output := filepath.Join(dir, "footprint.json")
	args := []string{"-f", "bytes", "-j", output}
	for _, pid := range pids {
		args = append(args, "-p", strconv.Itoa(pid))
	}
	if _, err := p.runner.Run(ctx, "footprint", args...); err != nil {
		return MemoryUsage{}, fmt.Errorf("footprint: %w", err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		return MemoryUsage{}, fmt.Errorf("footprint wrote no report: %w", err)
	}
	return parseFootprint(data)
}

func parseFootprint(data []byte) (MemoryUsage, error) {
	var report struct {
		BytesPerUnit int64 `json:"bytes per unit"`
		Processes    []struct {
			Name      string `json:"name"`
			PID       int    `json:"pid"`
			Footprint int64  `json:"footprint"`
		} `json:"processes"`
		TotalFootprint int64 `json:"total footprint"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		return MemoryUsage{}, fmt.Errorf("invalid footprint JSON: %w", err)
	}
	if len(report.Processes) == 0 {
		return MemoryUsage{}, errNotRunning
	}
	unit := report.BytesPerUnit
	if unit <= 0 {
		unit = 1
	}
	usage := MemoryUsage{Processes: len(report.Processes)}
	var sum int64
	for _, process := range report.Processes {
		bytes := process.Footprint * unit
		sum += bytes
		if bytes > usage.Largest.Bytes {
			usage.Largest = ProcessMemory{PID: process.PID, Name: process.Name, Bytes: bytes}
		}
	}
	usage.Bytes = report.TotalFootprint * unit
	if usage.Bytes <= 0 {
		usage.Bytes = sum
	}
	return usage, nil
}

// procStatus is the Linux counterpart: resident plus swapped pages from
// /proc, which is what footprint reports on macOS. Only emulators run on Linux
// hosts, and an emulator is one process.
func (p memoryProbe) procStatus(pids []int) (MemoryUsage, error) {
	var usage MemoryUsage
	for _, pid := range pids {
		data, err := p.readFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			continue
		}
		process, ok := parseProcStatus(string(data))
		if !ok {
			continue
		}
		process.PID = pid
		usage.Processes++
		usage.Bytes += process.Bytes
		if process.Bytes > usage.Largest.Bytes {
			usage.Largest = process
		}
	}
	if usage.Processes == 0 {
		return MemoryUsage{}, errNotRunning
	}
	return usage, nil
}

func parseProcStatus(status string) (ProcessMemory, bool) {
	var process ProcessMemory
	var found bool
	for _, line := range strings.Split(status, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "Name":
			process.Name = value
		case "VmRSS", "VmSwap":
			kilobytes, err := strconv.ParseInt(strings.TrimSuffix(value, " kB"), 10, 64)
			if err != nil {
				continue
			}
			process.Bytes += kilobytes * 1024
			found = true
		}
	}
	return process, found
}

// MemoryLimit is when a device has grown too large to keep running. Zero turns
// a limit off.
type MemoryLimit struct {
	// MaxMB bounds the footprint of everything the device runs.
	MaxMB int `json:"maxMB,omitempty"`
	// MaxProcessMB bounds the largest single process. It catches one leaking
	// daemon that the total of a 250-process simulator would hide.
	MaxProcessMB int `json:"maxProcessMB,omitempty"`
}

func (l MemoryLimit) enabled() bool {
	return l.MaxMB > 0 || l.MaxProcessMB > 0
}

// exceeded reports whether usage is over either limit, and says which.
func (l MemoryLimit) exceeded(usage MemoryUsage) (bool, string) {
	if l.MaxMB > 0 && usage.Bytes > int64(l.MaxMB)*bytesPerMB {
		return true, fmt.Sprintf("footprint %d MB exceeds %d MB", usage.Bytes/bytesPerMB, l.MaxMB)
	}
	if l.MaxProcessMB > 0 && usage.Largest.Bytes > int64(l.MaxProcessMB)*bytesPerMB {
		return true, fmt.Sprintf("%s (pid %d) holds %d MB, over the %d MB per-process limit",
			usage.Largest.Name, usage.Largest.PID, usage.Largest.Bytes/bytesPerMB, l.MaxProcessMB)
	}
	return false, ""
}

// memoryLimitFor resolves a device's limit: the default for its type from
// limits.memory, then the device's own cleanup.recycleAbove* keys over it. A
// device value of 0 turns that limit off for the device. Physical devices have
// no limit; they are never rebooted from here.
func (c Config) memoryLimitFor(device DeviceConfig) MemoryLimit {
	var limit MemoryLimit
	switch device.Type {
	case DeviceTypeSimulator:
		limit = c.Limits.Memory.Simulator
	case DeviceTypeEmulator:
		limit = c.Limits.Memory.Emulator
	default:
		return MemoryLimit{}
	}
	if device.Cleanup != nil {
		if device.Cleanup.RecycleAboveMB != nil {
			limit.MaxMB = *device.Cleanup.RecycleAboveMB
		}
		if device.Cleanup.RecycleAboveProcessMB != nil {
			limit.MaxProcessMB = *device.Cleanup.RecycleAboveProcessMB
		}
	}
	return limit
}

func (c Config) validateMemoryLimits() error {
	limits := []struct {
		name  string
		limit MemoryLimit
		proc  bool
	}{
		{"limits.memory.simulator", c.Limits.Memory.Simulator, true},
		{"limits.memory.emulator", c.Limits.Memory.Emulator, false},
	}
	for _, entry := range limits {
		if entry.limit.MaxMB < 0 || entry.limit.MaxProcessMB < 0 {
			return fmt.Errorf("%s limits must not be negative", entry.name)
		}
		if !entry.proc && entry.limit.MaxProcessMB != 0 {
			return fmt.Errorf("%s.maxProcessMB does not apply: an emulator is one process, use maxMB", entry.name)
		}
	}
	return nil
}

func (d DeviceConfig) validateMemoryLimits() error {
	if d.Cleanup == nil {
		return nil
	}
	total, process := d.Cleanup.RecycleAboveMB, d.Cleanup.RecycleAboveProcessMB
	if total == nil && process == nil {
		return nil
	}
	if (total != nil && *total < 0) || (process != nil && *process < 0) {
		return fmt.Errorf("device %q cleanup.recycleAboveMB and recycleAboveProcessMB must not be negative", d.ID)
	}
	if d.Type != DeviceTypeSimulator && d.Type != DeviceTypeEmulator {
		return fmt.Errorf("device %q cannot recycle above a memory limit: physical devices are never rebooted", d.ID)
	}
	if process != nil && d.Type == DeviceTypeEmulator {
		return fmt.Errorf("device %q cleanup.recycleAboveProcessMB does not apply: an emulator is one process, use recycleAboveMB", d.ID)
	}
	return nil
}
