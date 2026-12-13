package roboranch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// deferredError is maintenance that has to wait for a quieter pool. It is a
// reason to skip a device, not a reason to fail the run.
type deferredError struct{ reason string }

func (e deferredError) Error() string { return e.reason }

type recycleOptions struct {
	overMemory bool
	dryRun     bool
}

type recycleOutcome int

const (
	recycleRecycled recycleOutcome = iota
	recycleWouldRecycle
	recycleWithinLimit
	recycleSkipped
	recycleFailed
)

// recyclable reports whether recycle may reboot the device. Simulators always;
// emulators only for --over-memory, because an emulator's normal lifecycle is
// its snapshot and restarting one is not something `recycle --all` ever did.
// A physical device is never rebooted.
func recyclable(device DeviceConfig, overMemory bool) bool {
	return device.Type == DeviceTypeSimulator || (overMemory && device.Type == DeviceTypeEmulator)
}

// cmdRecycle reboots pool simulators without erasing them — the hygiene a
// prepare-once pool cannot get from cleanup, for running between long batteries
// by hand (tracqi-ios#1154).
//
// With --over-memory it reboots only the idle simulators and emulators whose
// memory footprint is over its limit, which is what a scheduled job wants: a
// simulator booted for days grows without bound (one in-simulator chronod held
// 466 MB, nearly all of it compressed) and a reboot is the only thing that
// returns it.
func (a *App) cmdRecycle(args []string) error {
	fs := newFlagSet("recycle", a.stderr)
	id := fs.String("id", "", "device id")
	all := fs.Bool("all", false, "recycle every idle simulator")
	overMemory := fs.Bool("over-memory", false, "recycle idle simulators and emulators whose memory footprint is over its limit")
	dryRun := fs.Bool("dry-run", false, "report what would be recycled without rebooting anything")
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	if *id == "" && !*all && !*overMemory {
		return commandError{code: exitUsage, err: fmt.Errorf("recycle requires --id, --all, or --over-memory")}
	}
	if *all && *overMemory {
		return commandError{code: exitUsage, err: fmt.Errorf("--all recycles every idle simulator whatever its memory; use --over-memory alone to recycle only the large ones")}
	}
	rt, err := a.load()
	if err != nil {
		return err
	}
	if *id != "" {
		device, ok := findDevice(rt.config.Devices, *id)
		if !ok {
			return commandError{code: exitUsage, err: fmt.Errorf("unknown device id %q", *id)}
		}
		if !recyclable(device, *overMemory) {
			if *overMemory {
				return commandError{code: exitUsage, err: fmt.Errorf("%s is a physical device; it is never rebooted", device.ID)}
			}
			return commandError{code: exitUsage, err: fmt.Errorf("%s is not a simulator", device.ID)}
		}
	}
	options := recycleOptions{overMemory: *overMemory, dryRun: *dryRun}
	var scope []DeviceConfig
	for _, device := range rt.config.Devices {
		if recyclable(device, options.overMemory) && (*id == "" || device.ID == *id) {
			scope = append(scope, device)
		}
	}
	// A scheduled job that silently does nothing is how the memory comes back.
	if options.overMemory {
		limited := false
		for _, device := range scope {
			limited = limited || rt.config.memoryLimitFor(device).enabled()
		}
		if !limited {
			return commandError{code: exitUsage, err: fmt.Errorf(
				"no memory limit is configured; set limits.memory.simulator or limits.memory.emulator, or cleanup.recycleAboveMB on a device")}
		}
	}

	counts := map[recycleOutcome]int{}
	for _, device := range scope {
		counts[a.recycleDevice(context.Background(), rt, device, options)]++
	}
	summary := fmt.Sprintf("recycled=%d skipped=%d failed=%d", counts[recycleRecycled], counts[recycleSkipped], counts[recycleFailed])
	if options.overMemory {
		summary += fmt.Sprintf(" within-limit=%d", counts[recycleWithinLimit])
	}
	if options.dryRun {
		summary += fmt.Sprintf(" would-recycle=%d (dry run)", counts[recycleWouldRecycle])
	}
	fmt.Fprintf(a.stderr, "roboranch: recycle done: %s\n", summary)
	if failed := counts[recycleFailed]; failed > 0 {
		return commandError{code: exitUnhealthy, err: fmt.Errorf("recycle failed for %d device(s)", failed)}
	}
	return nil
}

// recycleDevice measures and reboots one device under its lifecycle lock.
//
// The lock is what checkout, release, repair and gc take before they change a
// device, and it is held from the lease check to the end of the boot. Without
// it a checkout landing mid-reboot saw a shut-down simulator, leased it, and
// ran its own boot against ours. It is claimed without waiting: a device some
// other operation is working on is skipped, and the next run picks it up.
func (a *App) recycleDevice(ctx context.Context, rt *runtimeState, device DeviceConfig, options recycleOptions) recycleOutcome {
	skip := func(format string, values ...any) recycleOutcome {
		fmt.Fprintf(a.stderr, "roboranch: recycle: %s skipped; %s\n", device.ID, fmt.Sprintf(format, values...))
		return recycleSkipped
	}
	fail := func(format string, values ...any) recycleOutcome {
		fmt.Fprintf(a.stderr, "roboranch: recycle: %s failed: %s\n", device.ID, fmt.Sprintf(format, values...))
		return recycleFailed
	}

	unlock, claimed, err := rt.store.claimLifecycle(device.ID)
	if err != nil {
		return fail("%s", err)
	}
	if !claimed {
		return skip("another operation is in progress")
	}
	defer unlock()

	// A leased device is mid-test; rebooting it is the failure this command
	// exists to prevent, not the fix. A stale lease is only GC's to clear, but
	// plain recycle has always been allowed through one, so only --over-memory,
	// which a schedule runs unattended, treats every lock as a reason to wait.
	if rt.store.locked(device.ID) {
		stale, _ := rt.store.stale(device.ID, time.Now())
		if !stale {
			return skip("active lease")
		}
		if options.overMemory {
			return skip("stale lease; gc reaps it first")
		}
	}

	backend := rt.backends.forDevice(device)
	var before MemoryUsage
	if options.overMemory {
		limit := rt.config.memoryLimitFor(device)
		if !limit.enabled() {
			return skip("no memory limit configured")
		}
		if device.Type == DeviceTypeEmulator && device.LaunchdLabel == "" && device.SystemdUnit == "" {
			return skip("no launchdLabel or systemdUnit to restart it with")
		}
		usage, err := backend.memory(ctx, device)
		if errors.Is(err, errNotRunning) {
			return skip("not running")
		}
		if err != nil {
			return fail("measure memory: %s", err)
		}
		over, why := limit.exceeded(usage)
		if !over {
			fmt.Fprintf(a.stderr, "roboranch: recycle: %s within limit (%s)\n", device.ID, describeMemory(usage))
			return recycleWithinLimit
		}
		fmt.Fprintf(a.stderr, "roboranch: recycle: %s over limit: %s\n", device.ID, why)
		before = usage
	}
	if options.dryRun {
		fmt.Fprintf(a.stderr, "roboranch: recycle: %s would recycle (dry run)\n", device.ID)
		return recycleWouldRecycle
	}

	err = rt.simulatorMaintenance(device, func() error {
		return backend.recycle(ctx, rt.config, device, a.stderr)
	})
	var deferred deferredError
	if errors.As(err, &deferred) {
		return skip("%s", deferred.reason)
	}
	if err != nil {
		return fail("%s", err)
	}
	rt.store.resetCycles(device.ID)
	if options.overMemory {
		// Best effort: the device is rebooted whether or not we can see what it
		// weighs now.
		if after, err := backend.memory(ctx, device); err == nil {
			fmt.Fprintf(a.stderr, "roboranch: recycle: %s footprint %d MB -> %d MB (%s)\n",
				device.ID, before.Bytes/bytesPerMB, after.Bytes/bytesPerMB, describeMemory(after))
		} else {
			fmt.Fprintf(a.stderr, "roboranch: recycle: %s was %d MB; footprint after is unavailable: %s\n",
				device.ID, before.Bytes/bytesPerMB, err)
		}
	}
	return recycleRecycled
}

func describeMemory(usage MemoryUsage) string {
	if usage.Largest.Name == "" {
		return fmt.Sprintf("footprint %d MB", usage.Bytes/bytesPerMB)
	}
	return fmt.Sprintf("footprint %d MB, largest %s %d MB", usage.Bytes/bytesPerMB, usage.Largest.Name, usage.Largest.Bytes/bytesPerMB)
}

// MemoryStatus is one device's row in `roboranch memory`.
type MemoryStatus struct {
	ID             string         `json:"id"`
	Platform       Platform       `json:"platform"`
	Type           DeviceType     `json:"type"`
	Serial         string         `json:"serial"`
	Locked         bool           `json:"locked"`
	Running        bool           `json:"running"`
	FootprintBytes int64          `json:"footprintBytes,omitempty"`
	Processes      int            `json:"processes,omitempty"`
	LargestProcess *ProcessMemory `json:"largestProcess,omitempty"`
	LimitMB        int            `json:"limitMB,omitempty"`
	LimitProcessMB int            `json:"limitProcessMB,omitempty"`
	Over           bool           `json:"over"`
	Reason         string         `json:"reason,omitempty"`
	Error          string         `json:"error,omitempty"`
}

// cmdMemory reports what each virtual device holds on its host. It reads the
// process table and asks the OS; it takes no lock, touches no device, and
// measures a leased device as readily as an idle one.
func (a *App) cmdMemory(args []string) error {
	fs := newFlagSet("memory", a.stderr)
	id := fs.String("id", "", "device id (default: every simulator and emulator)")
	jsonMode := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	rt, err := a.load()
	if err != nil {
		return err
	}
	var scope []DeviceConfig
	if *id != "" {
		device, ok := findDevice(rt.config.Devices, *id)
		if !ok {
			return commandError{code: exitUsage, err: fmt.Errorf("unknown device id %q", *id)}
		}
		if !recyclable(device, true) {
			return commandError{code: exitUsage, err: fmt.Errorf("%s is a physical device; there are no host processes to measure", device.ID)}
		}
		scope = []DeviceConfig{device}
	} else {
		for _, device := range rt.config.Devices {
			if recyclable(device, true) {
				scope = append(scope, device)
			}
		}
	}
	sort.SliceStable(scope, func(i, j int) bool { return scope[i].ID < scope[j].ID })

	statuses := make([]MemoryStatus, 0, len(scope))
	for _, device := range scope {
		statuses = append(statuses, a.memoryStatus(context.Background(), rt, device))
	}
	if *jsonMode {
		return json.NewEncoder(a.stdout).Encode(map[string]any{"devices": statuses})
	}
	fmt.Fprintf(a.stdout, "%-16s %-9s %-7s %-14s %-6s %-30s %-16s %s\n", "ID", "TYPE", "LEASED", "FOOTPRINT", "PROCS", "LARGEST", "LIMIT", "OVER")
	for _, status := range statuses {
		footprint, procs, largest, over := "-", "-", "-", "-"
		switch {
		case status.Error != "":
			footprint = "error: " + status.Error
		case !status.Running:
			footprint = "not running"
		default:
			footprint = fmt.Sprintf("%d MB", status.FootprintBytes/bytesPerMB)
			procs = fmt.Sprintf("%d", status.Processes)
			if status.LargestProcess != nil && status.Processes > 1 {
				largest = fmt.Sprintf("%s %d MB", status.LargestProcess.Name, status.LargestProcess.Bytes/bytesPerMB)
			}
			if status.LimitMB > 0 || status.LimitProcessMB > 0 {
				over = yesNo(status.Over)
			}
		}
		limit := "-"
		switch {
		case status.LimitMB > 0 && status.LimitProcessMB > 0:
			limit = fmt.Sprintf("%d / %d", status.LimitMB, status.LimitProcessMB)
		case status.LimitMB > 0:
			limit = fmt.Sprintf("%d", status.LimitMB)
		case status.LimitProcessMB > 0:
			limit = fmt.Sprintf("- / %d", status.LimitProcessMB)
		}
		fmt.Fprintf(a.stdout, "%-16s %-9s %-7s %-14s %-6s %-30s %-16s %s\n",
			status.ID, status.Type, yesNo(status.Locked), footprint, procs, largest, limit, over)
	}
	return nil
}

func (a *App) memoryStatus(ctx context.Context, rt *runtimeState, device DeviceConfig) MemoryStatus {
	limit := rt.config.memoryLimitFor(device)
	status := MemoryStatus{
		ID: device.ID, Platform: device.Platform, Type: device.Type, Serial: device.Serial,
		Locked:  rt.store.locked(device.ID),
		LimitMB: limit.MaxMB, LimitProcessMB: limit.MaxProcessMB,
	}
	usage, err := rt.backends.forDevice(device).memory(ctx, device)
	if errors.Is(err, errNotRunning) {
		return status
	}
	if err != nil {
		status.Error = err.Error()
		return status
	}
	status.Running = true
	status.FootprintBytes = usage.Bytes
	status.Processes = usage.Processes
	largest := usage.Largest
	status.LargestProcess = &largest
	status.Over, status.Reason = limit.exceeded(usage)
	return status
}
