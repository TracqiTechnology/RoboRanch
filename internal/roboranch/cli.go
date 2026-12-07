package roboranch

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// How long a signalled child gets to exit on its own before the process group
// is SIGKILLed. Long enough for xcodebuild to tear down a test run, short
// enough that a lease is not pinned by a wedged child.
const childGracePeriod = 10 * time.Second

type App struct {
	runner CommandRunner
	stdout io.Writer
	stderr io.Writer
	config string
}

type runtimeState struct {
	config   Config
	path     string
	store    *LeaseStore
	backends backendRegistry
}

type checkoutOptions struct {
	platform   Platform
	deviceType DeviceType
	serial     string
	labels     []string
	ttl        time.Duration
	wait       time.Duration
	holderPID  int
	json       bool
}

type commandError struct {
	code int
	err  error
}

func (e commandError) Error() string {
	return e.err.Error()
}

func Execute(args []string, stdout, stderr io.Writer) int {
	app := &App{
		runner: execCommandRunner{},
		stdout: stdout,
		stderr: stderr,
	}
	return app.execute(args)
}

func (a *App) execute(args []string) int {
	remaining, code := a.parseGlobal(args)
	if code != exitOK {
		return code
	}
	if len(remaining) == 0 {
		a.usage()
		return exitUsage
	}
	command := remaining[0]
	commandArgs := remaining[1:]
	var err error
	switch command {
	case "help", "-h", "--help":
		a.usage()
		return exitOK
	case "init":
		err = a.cmdInit(commandArgs)
	case "doctor":
		err = a.cmdDoctor(commandArgs)
	case "list":
		err = a.cmdList(commandArgs)
	case "status":
		err = a.cmdStatus(commandArgs)
	case "checkout":
		err = a.cmdCheckout(commandArgs)
	case "release":
		err = a.cmdRelease(commandArgs)
	case "with-lease":
		err = a.cmdWithLease(commandArgs)
	case "recycle":
		err = a.cmdRecycle(commandArgs)
	case "prepare-pool":
		err = a.cmdPreparePool(commandArgs)
	case "repair":
		err = a.cmdRepair(commandArgs)
	case "gc":
		err = a.cmdGC(commandArgs)
	default:
		fmt.Fprintf(a.stderr, "roboranch: unknown command %q\n", command)
		a.usage()
		return exitUsage
	}
	if err == nil {
		return exitOK
	}
	var cmdErr commandError
	if errors.As(err, &cmdErr) {
		fmt.Fprintf(a.stderr, "roboranch: %s\n", cmdErr.err)
		return cmdErr.code
	}
	fmt.Fprintf(a.stderr, "roboranch: %s\n", err)
	return exitUsage
}

func (a *App) parseGlobal(args []string) ([]string, int) {
	remaining := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--config":
			if i+1 >= len(args) {
				fmt.Fprintln(a.stderr, "roboranch: --config requires a path")
				return nil, exitUsage
			}
			a.config = args[i+1]
			i++
		default:
			remaining = append(remaining, args[i:]...)
			return remaining, exitOK
		}
	}
	return remaining, exitOK
}

func (a *App) usage() {
	fmt.Fprintln(a.stderr, `Usage: roboranch [--config PATH] <command> [args...]

Commands:
  init [--force]                         Write an example config
  doctor                                 Check config, state, and platform tools
  list [--json]                          List configured devices
  status --id ID [--json] [--lease-only] Show device health or only lease metadata
  checkout [selectors] [--json]          Lease a device
  release --id ID [--lease LEASE]        Cleanup and release a device
  with-lease [selectors] -- CMD [ARGS...] Run a command with a leased device
  recycle --id ID|--all                  Reboot idle simulators, preserving installed apps
  prepare-pool --label LABEL [--wait 2h] Drain simulator leases and prepare fixed pool members
  repair --id ID|--all                   Restart unhealthy virtual devices
  gc [--verbose]                         Reap stale or expired leases

Selectors:
  --platform android|ios|any             Defaults to android
  --type emulator|simulator|device|any
  --serial SERIAL_OR_UDID
  --label LABEL                          May be repeated
  --ttl DURATION                         30m, 1800, 45s
  --wait DURATION                        Wait for a free device before failing

Exit codes: 0 success, 1 unavailable, 2 bad args/no matches, 3 unhealthy.`)
}

func (a *App) load() (*runtimeState, error) {
	cfg, path, err := LoadConfig(a.config)
	if err != nil {
		return nil, err
	}
	store, err := newLeaseStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	return &runtimeState{
		config:   cfg,
		path:     path,
		store:    store,
		backends: newBackendRegistry(cfg, a.runner),
	}, nil
}

func (a *App) cmdInit(args []string) error {
	fs := newFlagSet("init", a.stderr)
	force := fs.Bool("force", false, "overwrite existing config")
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	path := defaultConfigPath()
	if a.config != "" {
		path = expandPath(a.config)
	}
	if _, err := os.Stat(path); err == nil && !*force {
		return commandError{code: exitUsage, err: fmt.Errorf("%s already exists; pass --force to overwrite", path)}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(exampleConfig()), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "wrote %s\n", path)
	return nil
}

func (a *App) cmdDoctor(args []string) error {
	fs := newFlagSet("doctor", a.stderr)
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	cfg, path, err := LoadConfig(a.config)
	if err != nil {
		fmt.Fprintf(a.stdout, "config: missing or invalid (%s)\n", path)
		fmt.Fprintf(a.stdout, "error: %s\n", err)
		return commandError{code: exitUnavailable, err: fmt.Errorf("doctor failed")}
	}
	fmt.Fprintf(a.stdout, "config: %s\n", path)
	fmt.Fprintf(a.stdout, "stateDir: %s\n", cfg.StateDir)
	fmt.Fprintf(a.stdout, "devices: %d\n", len(cfg.Devices))
	failed := false
	if cfg.hasPlatform(PlatformAndroid) {
		adbPath := cfg.adbPath()
		if _, err := os.Stat(adbPath); err != nil {
			if _, lookErr := exec.LookPath(adbPath); lookErr != nil {
				fmt.Fprintf(a.stdout, "adb: missing (%s)\n", adbPath)
				failed = true
			}
		}
		if !failed {
			if out, err := a.runner.Run(context.Background(), adbPath, "version"); err == nil {
				firstLine := strings.Split(strings.TrimSpace(out), "\n")[0]
				fmt.Fprintf(a.stdout, "adb: %s\n", firstLine)
			} else {
				fmt.Fprintf(a.stdout, "adb: found at %s, but version check failed: %s\n", adbPath, err)
				failed = true
			}
		}
	}
	if cfg.hasPlatform(PlatformIOS) {
		if runtime.GOOS != "darwin" {
			fmt.Fprintln(a.stdout, "ios: unavailable (iOS targets require macOS)")
			failed = true
		} else {
			if out, err := a.runner.Run(context.Background(), "xcrun", "--find", "simctl"); err == nil {
				fmt.Fprintf(a.stdout, "simctl: %s\n", strings.TrimSpace(out))
				if maxBooted := cfg.iosSimulatorMaxBooted(); maxBooted > 0 {
					backend := iosBackend{runner: a.runner}
					if booted, listErr := backend.bootedSimulators(context.Background()); listErr == nil {
						fmt.Fprintf(a.stdout, "ios simulator capacity: %d booted / %d max\n", len(booted), maxBooted)
						for _, device := range booted {
							fmt.Fprintf(a.stdout, "  booted: %s (%s)\n", device.Name, device.UDID)
						}
					} else {
						fmt.Fprintf(a.stdout, "ios simulator capacity: unavailable (%s)\n", listErr)
						failed = true
					}
				}
			} else {
				fmt.Fprintf(a.stdout, "simctl: missing (%s)\n", err)
				failed = true
			}
			if cfg.hasDevice(PlatformIOS, DeviceTypePhysical) {
				if out, err := a.runner.Run(context.Background(), "xcrun", "--find", "devicectl"); err == nil {
					fmt.Fprintf(a.stdout, "devicectl: %s\n", strings.TrimSpace(out))
				} else {
					fmt.Fprintf(a.stdout, "devicectl: missing (%s)\n", err)
					failed = true
				}
			}
		}
	}
	if failed {
		return commandError{code: exitUnavailable, err: fmt.Errorf("doctor failed")}
	}
	fmt.Fprintln(a.stdout, "doctor: ok")
	return nil
}

func (a *App) cmdList(args []string) error {
	fs := newFlagSet("list", a.stderr)
	jsonMode := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	rt, err := a.load()
	if err != nil {
		return err
	}
	statuses := a.statuses(context.Background(), rt)
	if *jsonMode {
		return json.NewEncoder(a.stdout).Encode(map[string]any{"devices": statuses})
	}
	fmt.Fprintf(a.stdout, "%-16s %-8s %-9s %-36s %-8s %-8s %-24s %s\n", "ID", "PLATFORM", "TYPE", "SERIAL/UDID", "LOCKED", "HEALTHY", "HOLDER", "REASON")
	for _, status := range statuses {
		holder := ""
		if status.Lease != nil {
			holder = fmt.Sprintf("%s:pid=%d", status.Lease.Hostname, status.Lease.HolderPID)
		}
		fmt.Fprintf(a.stdout, "%-16s %-8s %-9s %-36s %-8s %-8s %-24s %s\n",
			status.ID, status.Platform, status.Type, status.Serial, yesNo(status.Locked), yesNo(status.Healthy), holder, status.HealthReason)
	}
	return nil
}

func (a *App) cmdStatus(args []string) error {
	fs := newFlagSet("status", a.stderr)
	id := fs.String("id", "", "device id")
	jsonMode := fs.Bool("json", false, "print JSON")
	leaseOnly := fs.Bool("lease-only", false, "read lease metadata without probing device health")
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	if *id == "" {
		return commandError{code: exitUsage, err: fmt.Errorf("status requires --id")}
	}
	rt, err := a.load()
	if err != nil {
		return err
	}
	device, ok := findDevice(rt.config.Devices, *id)
	if !ok {
		return commandError{code: exitUsage, err: fmt.Errorf("unknown device id %q", *id)}
	}
	var status DeviceStatus
	if *leaseOnly {
		status.LeaseStatus = a.leaseStatus(rt, device)
	} else {
		status = a.status(context.Background(), rt, device)
	}
	if *jsonMode {
		if *leaseOnly {
			return json.NewEncoder(a.stdout).Encode(status.LeaseStatus)
		}
		return json.NewEncoder(a.stdout).Encode(status)
	}
	fmt.Fprintf(a.stdout, "id=%s\n", status.ID)
	fmt.Fprintf(a.stdout, "platform=%s\n", status.Platform)
	fmt.Fprintf(a.stdout, "type=%s\n", status.Type)
	fmt.Fprintf(a.stdout, "serial=%s\n", status.Serial)
	fmt.Fprintf(a.stdout, "locked=%s\n", yesNo(status.Locked))
	if status.Lease != nil {
		fmt.Fprintf(a.stdout, "lease=%s\n", status.Lease.LeaseID)
		fmt.Fprintf(a.stdout, "holder_pid=%d\n", status.Lease.HolderPID)
		fmt.Fprintf(a.stdout, "hostname=%s\n", status.Lease.Hostname)
		fmt.Fprintf(a.stdout, "acquired_at=%s\n", status.Lease.AcquiredAt.Format(time.RFC3339))
		fmt.Fprintf(a.stdout, "expires_at=%s\n", status.Lease.ExpiresAt.Format(time.RFC3339))
	}
	if status.HolderAlive != nil {
		fmt.Fprintf(a.stdout, "holder_alive=%s\n", yesNo(*status.HolderAlive))
	}
	if !*leaseOnly {
		fmt.Fprintf(a.stdout, "healthy=%s\n", yesNo(status.Healthy))
		if status.HealthReason != "" {
			fmt.Fprintf(a.stdout, "health_reason=%s\n", status.HealthReason)
		}
	}
	return nil
}

func (a *App) cmdCheckout(args []string) error {
	rt, err := a.load()
	if err != nil {
		return err
	}
	options, err := parseCheckoutOptions(args, rt.config.defaultTTLDuration(), false, a.stderr)
	if err != nil {
		return commandError{code: exitUsage, err: err}
	}
	result, code, err := a.checkout(context.Background(), rt, options)
	if err != nil {
		return commandError{code: code, err: err}
	}
	if options.json {
		return json.NewEncoder(a.stdout).Encode(result)
	}
	fmt.Fprintf(a.stdout, "%s\t%s\t%s\n", result.Lease, result.Serial, result.ID)
	return nil
}

func (a *App) cmdRelease(args []string) error {
	fs := newFlagSet("release", a.stderr)
	id := fs.String("id", "", "device id")
	lease := fs.String("lease", "", "expected lease id")
	force := fs.Bool("force", false, "release even when the holder is still running")
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	if *id == "" {
		return commandError{code: exitUsage, err: fmt.Errorf("release requires --id")}
	}
	rt, err := a.load()
	if err != nil {
		return err
	}
	device, ok := findDevice(rt.config.Devices, *id)
	if !ok {
		return commandError{code: exitUsage, err: fmt.Errorf("unknown device id %q", *id)}
	}
	if *force {
		return a.forceReleaseDevice(context.Background(), rt, device)
	}
	if err := a.releaseDevice(context.Background(), rt, device, *lease); err != nil {
		return err
	}
	return nil
}

// The unqualified `release --id X` exists to repair a lease whose holder died: that
// leaves the device locked with nothing to unlock it. A holder that is still running is
// the opposite case — the device is in use, and releasing it takes the simulator out
// from under whatever is running there.
//
// The pool is shared by design: CI jobs and agent sessions queue on the same devices
// through the same checkout. So this command is also the one reached for when checkout
// reports the pool full, and used that way it kills the job holding the device. The
// damage surfaces somewhere else entirely, as a flaky test.
//
// Refuse, and let --force be the thing you have to type when you mean it. Only a holder
// on this host can be checked; a lease held elsewhere is left alone as before.
func (a *App) refuseIfHolderIsAlive(rt *runtimeState, device DeviceConfig) error {
	lease, err := rt.store.readLease(device.ID)
	if err != nil || lease == nil {
		return nil
	}
	if lease.Hostname != rt.store.hostname || lease.HolderPID <= 0 {
		return nil
	}
	if lease.HolderPID == os.Getpid() || !processAlive(lease.HolderPID) {
		return nil
	}
	return commandError{code: exitUsage, err: fmt.Errorf(
		"%s is held by a running process (pid=%d); pass --lease %s to release it as its holder, "+
			"or --force to take it anyway",
		device.ID, lease.HolderPID, lease.LeaseID,
	)}
}

// Releases regardless of who holds the device. Separate from releaseDevice so the guard
// cannot be reached past by accident: taking a live lease is a deliberate act.
func (a *App) forceReleaseDevice(ctx context.Context, rt *runtimeState, device DeviceConfig) error {
	return a.release(ctx, rt, device, "", true)
}

func (a *App) cmdWithLease(args []string) error {
	selectorArgs, commandArgs, ok := splitCommand(args)
	if !ok || len(commandArgs) == 0 {
		return commandError{code: exitUsage, err: fmt.Errorf("with-lease requires -- CMD [ARGS...]")}
	}
	rt, err := a.load()
	if err != nil {
		return err
	}
	options, err := parseCheckoutOptions(selectorArgs, rt.config.defaultTTLDuration(), true, a.stderr)
	if err != nil {
		return commandError{code: exitUsage, err: err}
	}
	options.holderPID = os.Getpid()
	result, code, err := a.checkout(context.Background(), rt, options)
	if err != nil {
		return commandError{code: code, err: err}
	}
	device, _ := findDevice(rt.config.Devices, result.ID)
	cmd := exec.Command(commandArgs[0], commandArgs[1:]...)
	cmd.Stdout = a.stdout
	cmd.Stderr = a.stderr
	cmd.Stdin = os.Stdin
	// Metadata names vary per device, so inherited ROBORANCH_META_* variables
	// (from an enclosing lease) are dropped by prefix: another device's
	// accounts must not reach this holder.
	cmd.Env = append(environmentWithoutPrefix(environmentWithout(os.Environ(),
		"ANDROID_SERIAL",
		"ROBORANCH_DEVICE_ID",
		"ROBORANCH_LEASE_ID",
		"ROBORANCH_PLATFORM",
		"ROBORANCH_DEVICE_TYPE",
		"ROBORANCH_TARGET_ID",
		"ROBORANCH_IOS_UDID",
		"ROBORANCH_XCODE_DESTINATION",
	), metadataEnvironmentPrefix),
		"ROBORANCH_DEVICE_ID="+result.ID,
		"ROBORANCH_LEASE_ID="+result.Lease,
		"ROBORANCH_PLATFORM="+string(result.Platform),
		"ROBORANCH_DEVICE_TYPE="+string(result.Type),
		"ROBORANCH_TARGET_ID="+result.Serial,
	)
	cmd.Env = append(cmd.Env, metadataEnvironment(device)...)
	cmd.Env = append(cmd.Env, rt.backends.forDevice(device).environment(device)...)

	// Own process group, so a signal can be forwarded to the child AND anything
	// it spawned. Without this, `kill -TERM <roboranch>` killed only roboranch:
	// the child survived orphaned and the lease was never released. Worse, the
	// dead holder PID then made the lease look stale, so the next checkout's GC
	// handed the device to someone else while the orphan was still driving it —
	// exactly the double-booking the pool exists to prevent.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// Release exactly once, on every exit path including a panic.
	var releaseOnce sync.Once
	release := func() error {
		var err error
		releaseOnce.Do(func() {
			err = a.releaseDevice(context.Background(), rt, device, result.Lease)
		})
		return err
	}
	defer func() { _ = release() }()

	if err := cmd.Start(); err != nil {
		return commandError{code: exitUnavailable, err: err}
	}

	// Setpgid detaches the child from the terminal's process group, so it no
	// longer receives ^C on its own — forwarding is now mandatory, not optional.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var childErr error
	var signalled syscall.Signal

	select {
	case childErr = <-done:
	case sig := <-sigCh:
		signalled, _ = sig.(syscall.Signal)
		signalProcessGroup(cmd.Process.Pid, signalled)
		select {
		case childErr = <-done:
		case <-time.After(childGracePeriod):
			signalProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
			childErr = <-done
		}
	}

	releaseErr := release()
	if releaseErr != nil {
		fmt.Fprintf(a.stderr, "roboranch: release failed; lease retained: %s\n", releaseErr)
	}

	if signalled != 0 {
		// Report the conventional 128+signum so a caller can tell "interrupted"
		// from "the command genuinely failed".
		return commandError{
			code: 128 + int(signalled),
			err:  fmt.Errorf("interrupted by %s; child terminated and lease released", signalled),
		}
	}
	if childErr != nil {
		var exitErr *exec.ExitError
		if errors.As(childErr, &exitErr) {
			return commandError{code: exitErr.ExitCode(), err: fmt.Errorf("command exited with %d", exitErr.ExitCode())}
		}
		return commandError{code: exitUnavailable, err: childErr}
	}
	if releaseErr != nil {
		return releaseErr
	}
	return nil
}

// signalProcessGroup sends sig to the child's whole process group, falling back
// to the single process if the group cannot be resolved (it already exited).
func signalProcessGroup(pid int, sig syscall.Signal) {
	if sig == 0 {
		return
	}
	if pgid, err := syscall.Getpgid(pid); err == nil {
		if err := syscall.Kill(-pgid, sig); err == nil {
			return
		}
	}
	_ = syscall.Kill(pid, sig)
}

// cmdRecycle reboots pool simulators without erasing them — the hygiene a
// prepare-once pool cannot get from cleanup, for running between long batteries
// by hand (tracqi-ios#1154).
func (a *App) cmdRecycle(args []string) error {
	fs := newFlagSet("recycle", a.stderr)
	id := fs.String("id", "", "device id")
	all := fs.Bool("all", false, "recycle every idle simulator")
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	if *id == "" && !*all {
		return commandError{code: exitUsage, err: fmt.Errorf("recycle requires --id or --all")}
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
		if device.Type != DeviceTypeSimulator {
			return commandError{code: exitUsage, err: fmt.Errorf("%s is not a simulator", device.ID)}
		}
	}
	recycled, skipped, failed := 0, 0, 0
	for _, device := range rt.config.Devices {
		if device.Type != DeviceTypeSimulator {
			continue
		}
		if *id != "" && device.ID != *id {
			continue
		}
		// A leased simulator is mid-test; rebooting it is the failure this
		// command exists to prevent, not the fix.
		if rt.store.locked(device.ID) {
			if stale, _ := rt.store.stale(device.ID, time.Now()); !stale {
				skipped++
				fmt.Fprintf(a.stderr, "roboranch: recycle: %s skipped; active lease\n", device.ID)
				continue
			}
		}
		if err := rt.simulatorMaintenance(device, func() error {
			return rt.backends.forDevice(device).recycle(context.Background(), rt.config, device, a.stderr)
		}); err != nil {
			failed++
			fmt.Fprintf(a.stderr, "roboranch: recycle: %s failed: %s\n", device.ID, err)
			continue
		}
		rt.store.resetCycles(device.ID)
		recycled++
	}
	fmt.Fprintf(a.stderr, "roboranch: recycle done: recycled=%d skipped=%d failed=%d\n", recycled, skipped, failed)
	if failed > 0 {
		return commandError{code: exitUnhealthy, err: fmt.Errorf("recycle failed for %d simulator(s)", failed)}
	}
	return nil
}

// A simulator boot can interrupt XCTest on another device on this host.
// Explicit maintenance of the fixed pool needs a quiet window. Checkout
// takes the same capacity lock, so no new simulator lease can race the check.
func (rt *runtimeState) simulatorMaintenance(device DeviceConfig, action func() error) error {
	if !rt.config.Limits.IOSSimulators.PrebootedOnly || device.Type != DeviceTypeSimulator {
		return action()
	}
	const lock = "ios-simulator-capacity"
	claimed, err := rt.store.claimOperation(lock, os.Getpid())
	if err != nil {
		return err
	}
	if !claimed {
		return fmt.Errorf("iOS pool operation in progress")
	}
	defer rt.store.clearOperation(lock)
	if member := rt.leasedSimulator(); member != "" {
		return fmt.Errorf("iOS simulator %s has a lease; maintenance must wait", member)
	}
	return rt.maintainIdleSimulator(context.Background(), device, action)
}

func (rt *runtimeState) leasedSimulator() string {
	for _, member := range rt.config.Devices {
		if member.Type == DeviceTypeSimulator && rt.store.locked(member.ID) {
			return member.ID
		}
	}
	return ""
}

// Caller holds the host capacity lock and has drained all simulator leases.
func (rt *runtimeState) maintainIdleSimulator(ctx context.Context, device DeviceConfig, action func() error) error {
	if limit := rt.config.iosSimulatorMaxBooted(); limit > 0 {
		booted, err := rt.backends.ios.bootedSimulators(ctx)
		if err != nil {
			return err
		}
		if len(booted) >= limit && !slices.ContainsFunc(booted, func(sim simctlDevice) bool { return sim.UDID == device.Serial }) {
			return fmt.Errorf("iOS simulator boot capacity is occupied")
		}
	}
	if err := action(); err != nil {
		return err
	}
	if health := rt.backends.ios.health(ctx, device); !health.healthy {
		return fmt.Errorf("simulator %s after maintenance: %s", device.ID, health.reason)
	}
	return nil
}

func (a *App) cmdRepair(args []string) error {
	fs := newFlagSet("repair", a.stderr)
	id := fs.String("id", "", "device id")
	all := fs.Bool("all", false, "repair all virtual devices")
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	if *id == "" && !*all {
		return commandError{code: exitUsage, err: fmt.Errorf("repair requires --id or --all")}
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
		if !rt.backends.forDevice(device).repairable(device) {
			return commandError{code: exitUsage, err: fmt.Errorf("%s is not repairable", device.ID)}
		}
	}
	healthy, repaired, failed, skipped := 0, 0, 0, 0
	for _, device := range rt.config.Devices {
		backend := rt.backends.forDevice(device)
		if !backend.repairable(device) {
			continue
		}
		if *id != "" && device.ID != *id {
			continue
		}
		func() {
			unlock, ok, err := rt.store.claimLifecycle(device.ID)
			if err != nil {
				failed++
				return
			}
			if !ok {
				skipped++
				return
			}
			defer unlock()
			if rt.store.locked(device.ID) {
				if stale, _ := rt.store.stale(device.ID, time.Now()); !stale {
					skipped++
					fmt.Fprintf(a.stderr, "roboranch: repair: %s skipped; active lease\n", device.ID)
					return
				}
			}
			if backend.health(context.Background(), device).healthy {
				healthy++
				fmt.Fprintf(a.stderr, "roboranch: repair: %s healthy\n", device.ID)
				return
			}
			fmt.Fprintf(a.stderr, "roboranch: repair: restarting %s\n", device.ID)
			if err := rt.simulatorMaintenance(device, func() error {
				return backend.repair(context.Background(), rt.config, device)
			}); err != nil {
				failed++
				fmt.Fprintf(a.stderr, "roboranch: repair: %s failed: %s\n", device.ID, err)
				return
			}
			repaired++
		}()
	}
	fmt.Fprintf(a.stderr, "roboranch: repair done (healthy=%d repaired=%d failed=%d skipped=%d)\n", healthy, repaired, failed, skipped)
	if failed > 0 || (*id != "" && skipped > 0) {
		return commandError{code: exitUnhealthy, err: fmt.Errorf("repair failed or was refused for %d target(s)", failed+skipped)}
	}
	return nil
}

func (a *App) cmdGC(args []string) error {
	fs := newFlagSet("gc", a.stderr)
	verbose := fs.Bool("verbose", false, "print reaped leases")
	verboseShort := fs.Bool("v", false, "print reaped leases")
	if err := fs.Parse(args); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	rt, err := a.load()
	if err != nil {
		return err
	}
	var logger func(string, ...any)
	if *verbose || *verboseShort {
		logger = func(format string, values ...any) {
			fmt.Fprintf(a.stderr, "roboranch: "+format+"\n", values...)
		}
	}
	reaped, retained := a.gc(context.Background(), rt, logger)
	if logger != nil {
		fmt.Fprintf(a.stderr, "roboranch: gc done: reaped=%d retained=%d\n", reaped, retained)
	}
	if retained > 0 {
		return commandError{code: exitUnhealthy, err: fmt.Errorf("cleanup failed for %d stale lease(s)", retained)}
	}
	return nil
}

func (a *App) releaseDevice(
	ctx context.Context, rt *runtimeState, device DeviceConfig, expectedLease string,
) error {
	return a.release(ctx, rt, device, expectedLease, false)
}

func (a *App) release(
	ctx context.Context, rt *runtimeState, device DeviceConfig, expectedLease string, force bool,
) error {
	unlock, ok, err := rt.store.claimLifecycle(device.ID)
	if err != nil {
		return err
	}
	if !ok {
		return commandError{code: exitUnavailable, err: fmt.Errorf("device operation already in progress for %s", device.ID)}
	}
	defer unlock()
	if err := rt.store.validateRelease(device.ID, expectedLease); err != nil {
		return commandError{code: exitUsage, err: err}
	}
	if expectedLease == "" && !force {
		if err := a.refuseIfHolderIsAlive(rt, device); err != nil {
			return err
		}
	}
	claimed, err := rt.store.claimCleanup(device.ID, os.Getpid())
	if err != nil {
		return commandError{code: exitUnavailable, err: err}
	}
	if !claimed {
		return commandError{code: exitUnavailable, err: fmt.Errorf("cleanup already in progress for %s", device.ID)}
	}
	defer rt.store.clearCleanup(device.ID)
	lease, err := rt.store.readLease(device.ID)
	if err != nil {
		return err
	}
	if err := rt.store.audit(lease, "cleanup_started", "release"); err != nil {
		return err
	}
	if err := rt.backends.forDevice(device).cleanup(ctx, rt.config, device, a.stderr); err != nil {
		_ = rt.store.audit(lease, "cleanup_failed", "release: "+err.Error())
		return commandError{code: exitUnhealthy, err: fmt.Errorf("cleanup failed; lease retained for %s: %w", device.ID, err)}
	}
	a.maintainAfterRelease(ctx, rt, device)
	if err := rt.store.forceRelease(device.ID); err != nil {
		return commandError{code: exitUnavailable, err: err}
	}
	return rt.store.audit(lease, "released", "release")
}

// maintainAfterRelease keeps a simulator from wearing out across a long battery
// (tracqi-ios#1154).
//
// Any cleanup mode other than `none` already refreshes the device — a reset
// erases and boots it, a shutdown leaves the next checkout to boot it — so
// those only forget their count. `none` is the prepare-once pools, where a
// reset would wipe the installed app and nothing refreshes anything; they are
// rebooted every `cleanup.recycleAfter` leases instead. A failed recycle is
// reported and not fatal: the lease still releases, and the next release tries
// again.
func (a *App) maintainAfterRelease(ctx context.Context, rt *runtimeState, device DeviceConfig) {
	if device.cleanupMode() != CleanupNone || (rt.config.Limits.IOSSimulators.PrebootedOnly && device.Type == DeviceTypeSimulator) {
		rt.store.resetCycles(device.ID)
		return
	}
	cycles := rt.store.recordCycle(device.ID)
	if !device.recycleDue(cycles) {
		return
	}
	if err := rt.backends.forDevice(device).recycle(ctx, rt.config, device, a.stderr); err != nil {
		fmt.Fprintf(a.stderr, "roboranch: recycle: %s failed after %d cycles: %s\n", device.ID, cycles, err)
		return
	}
	rt.store.resetCycles(device.ID)
}

func (a *App) gc(ctx context.Context, rt *runtimeState, verbose func(string, ...any)) (int, int) {
	reaped, retained := 0, 0
	for _, stale := range rt.store.staleLeases(time.Now()) {
		r, k := a.reapStaleDevice(ctx, rt, stale.ID, verbose)
		reaped += r
		retained += k
	}
	return reaped, retained
}

func (a *App) reapStaleDevice(ctx context.Context, rt *runtimeState, id string, verbose func(string, ...any)) (int, int) {
	unlock, ok, err := rt.store.claimLifecycle(id)
	if err != nil {
		return 0, 1
	}
	if !ok {
		return 0, 0
	}
	defer unlock()
	// The scan is only a hint. The original lease may have been released and
	// replaced while GC was waiting; decide again under the device lock.
	if !rt.store.locked(id) {
		return 0, 0
	}
	isStale, reason := rt.store.stale(id, time.Now())
	if !isStale {
		return 0, 0
	}
	stale := staleLease{ID: id, Reason: reason}
	lease, err := rt.store.readLease(id)
	if err != nil {
		// Missing or corrupt metadata cannot establish cleanup ownership.
		if verbose != nil {
			verbose("retained %s (unreadable lease metadata)", id)
		}
		return 0, 1
	}
	device, configured := findDevice(rt.config.Devices, id)
	if !configured {
		if verbose != nil {
			verbose("skipped %s (not in this pool configuration)", id)
		}
		return 0, 0
	}
	claimed, err := rt.store.claimCleanup(stale.ID, os.Getpid())
	if err != nil {
		if verbose != nil {
			verbose("retained %s (%s; cleanup claim failed: %s)", stale.ID, stale.Reason, err)
		}
		return 0, 1
	}
	if !claimed {
		if verbose != nil {
			verbose("skipped %s (%s; cleanup already in progress)", stale.ID, stale.Reason)
		}
		return 0, 0
	}
	defer rt.store.clearCleanup(stale.ID)
	if err := rt.store.audit(lease, "cleanup_started", "gc: "+reason); err != nil {
		return 0, 1
	}
	if device.cleanupEnabled() {
		if err := rt.backends.forDevice(device).cleanup(ctx, rt.config, device, a.stderr); err != nil {
			_ = rt.store.audit(lease, "cleanup_failed", "gc: "+err.Error())
			if verbose != nil {
				verbose("retained %s (%s; cleanup failed: %s)", stale.ID, stale.Reason, err)
			}
			return 0, 1
		}
	}
	if err := rt.store.forceRelease(stale.ID); err != nil {
		if verbose != nil {
			verbose("retained %s (%s; unlock failed: %s)", stale.ID, stale.Reason, err)
		}
		return 0, 1
	}
	if err := rt.store.audit(lease, "released", "gc: "+reason); err != nil {
		return 1, 1
	}
	if verbose != nil {
		verbose("reaped %s (%s)", stale.ID, stale.Reason)
	}
	return 1, 0
}

func (a *App) checkout(ctx context.Context, rt *runtimeState, options checkoutOptions) (CheckoutResult, int, error) {
	deadline := time.Now().Add(options.wait)
	for {
		_, _ = a.gc(ctx, rt, nil)
		result, code, err := a.tryCheckout(ctx, rt, options)
		if err == nil {
			return result, exitOK, nil
		}
		if options.wait <= 0 || time.Now().After(deadline) {
			return CheckoutResult{}, code, err
		}
		select {
		case <-ctx.Done():
			return CheckoutResult{}, exitUnavailable, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (a *App) tryCheckout(ctx context.Context, rt *runtimeState, options checkoutOptions) (CheckoutResult, int, error) {
	candidates := filterDevices(rt.config.Devices, options.platform, options.deviceType, options.serial, options.labels)
	if len(candidates) == 0 {
		return CheckoutResult{}, exitUsage, fmt.Errorf("no device matches selectors")
	}
	rt.store.orderByLastUsed(candidates)
	preferPhysical(candidates)
	capacityLocked := false
	capacityBlocked := false
	maxBooted := rt.config.iosSimulatorMaxBooted()
	fixedPool := rt.config.Limits.IOSSimulators.PrebootedOnly
	if (fixedPool || maxBooted > 0) && hasIOSSimulator(candidates) {
		claimed, err := rt.store.claimOperation("ios-simulator-capacity", os.Getpid())
		if err != nil {
			return CheckoutResult{}, exitUnavailable, err
		}
		if !claimed {
			capacityBlocked = true
			candidates = withoutIOSSimulators(candidates)
		} else {
			capacityLocked = true
			defer rt.store.clearOperation("ios-simulator-capacity")
			booted, err := rt.backends.ios.bootedSimulators(ctx)
			if err != nil {
				return CheckoutResult{}, exitUnhealthy, err
			}
			if maxBooted > 0 && len(booted) >= maxBooted {
				// A booted simulator can accept a lease at the ceiling. A cold
				// simulator would take another host slot.
				reusable := onlyBootedIOSSimulators(candidates, booted)
				if hasUnleasedIOSSimulator(rt, reusable) {
					candidates = reusable
					fmt.Fprintf(a.stderr, "roboranch: at capacity (%d booted / %d max); reusing an already-booted idle device\n",
						len(booted), maxBooted)
				} else {
					capacityBlocked = true
					candidates = withoutIOSSimulators(candidates)
					fmt.Fprintf(a.stderr, "roboranch: iOS simulator capacity reached: %d booted / %d max (%s)\n",
						len(booted), maxBooted, formatSimulators(booted))
				}
			}
		}
	}
	if len(candidates) == 0 && capacityBlocked {
		if capacityLocked {
			return CheckoutResult{}, exitUnavailable, fmt.Errorf("iOS simulator boot capacity is occupied")
		}
		return CheckoutResult{}, exitUnavailable, fmt.Errorf("iOS simulator capacity check is already in progress")
	}
	hadHealthy := false
	hadLocked := false
	for _, device := range candidates {
		unlock, claimed, err := rt.store.claimLifecycle(device.ID)
		if err != nil {
			return CheckoutResult{}, exitUnavailable, err
		}
		if !claimed {
			hadLocked = true
			continue
		}
		result, code, err := func() (CheckoutResult, int, error) {
			defer unlock()
			backend := rt.backends.forDevice(device)
			if rt.store.locked(device.ID) {
				hadLocked = true
				fmt.Fprintf(a.stderr, "roboranch: skip: %s already locked\n", device.ID)
				return CheckoutResult{}, 0, nil
			}
			health := backend.health(ctx, device)
			if !health.healthy {
				if backend.repairable(device) && !(fixedPool && device.Type == DeviceTypeSimulator) {
					lease, ok, err := rt.store.acquireLocked(device, options.holderPID, options.ttl)
					if err != nil {
						return CheckoutResult{}, exitUnavailable, err
					}
					if !ok {
						hadLocked = true
						fmt.Fprintf(a.stderr, "roboranch: skip: %s already locked\n", device.ID)
						return CheckoutResult{}, 0, nil
					}
					fmt.Fprintf(a.stderr, "roboranch: repair: %s unhealthy; attempting restart\n", device.ID)
					if err := backend.repair(ctx, rt.config, device); err != nil {
						if device.Platform == PlatformIOS && device.Type == DeviceTypeSimulator {
							if shutdownErr := rt.backends.ios.shutdownSimulator(ctx, device); shutdownErr != nil {
								return CheckoutResult{}, exitUnhealthy, fmt.Errorf(
									"repair failed for %s (%v), then shutdown failed; lease retained: %w",
									device.ID, err, shutdownErr)
							}
						}
						if releaseErr := rt.store.forceRelease(device.ID); releaseErr != nil {
							return CheckoutResult{}, exitUnavailable, fmt.Errorf("repair failed for %s and lease rollback failed: %w", device.ID, releaseErr)
						}
						if auditErr := rt.store.audit(lease, "released", "repair failed: "+err.Error()); auditErr != nil {
							return CheckoutResult{}, exitUnavailable, auditErr
						}
						fmt.Fprintf(a.stderr, "roboranch: skip: %s unhealthy: %s\n", device.ID, err)
						return CheckoutResult{}, 0, nil
					}
					hadHealthy = true
					return checkoutResult(lease, device), exitOK, nil
				} else {
					fmt.Fprintf(a.stderr, "roboranch: skip: %s unhealthy: %s\n", device.ID, health.reason)
					return CheckoutResult{}, 0, nil
				}
			}
			hadHealthy = true
			lease, ok, err := rt.store.acquireLocked(device, options.holderPID, options.ttl)
			if err != nil {
				return CheckoutResult{}, exitUnavailable, err
			}
			if !ok {
				hadLocked = true
				fmt.Fprintf(a.stderr, "roboranch: skip: %s already locked\n", device.ID)
				return CheckoutResult{}, 0, nil
			}
			return checkoutResult(lease, device), exitOK, nil
		}()
		if err != nil || result.ID != "" {
			return result, code, err
		}

	}
	if fixedPool && hadLocked && hasIOSSimulator(candidates) {
		return CheckoutResult{}, exitUnavailable, fmt.Errorf("matching prebooted simulators are busy")
	}
	if !hadHealthy {
		return CheckoutResult{}, exitUnhealthy, fmt.Errorf("no healthy device available")
	}
	if hadLocked {
		return CheckoutResult{}, exitUnavailable, fmt.Errorf("no device available; all matching healthy devices are locked")
	}
	return CheckoutResult{}, exitUnavailable, fmt.Errorf("no device available")
}

func checkoutResult(lease *Lease, device DeviceConfig) CheckoutResult {
	return CheckoutResult{
		Lease:     lease.LeaseID,
		ID:        lease.ID,
		Platform:  lease.Platform,
		Serial:    lease.Serial,
		Type:      lease.Type,
		ExpiresAt: lease.ExpiresAt,
		Metadata:  cloneMetadata(device.Metadata),
	}
}

func hasIOSSimulator(devices []DeviceConfig) bool {
	for _, device := range devices {
		if device.Platform == PlatformIOS && device.Type == DeviceTypeSimulator {
			return true
		}
	}
	return false
}

// hasUnleasedIOSSimulator reports whether any iOS simulator among devices is
// free to take right now. The authoritative claim still happens in the
// checkout loop; this only decides whether reuse is worth attempting.
func hasUnleasedIOSSimulator(rt *runtimeState, devices []DeviceConfig) bool {
	for _, device := range devices {
		if device.Platform != PlatformIOS || device.Type != DeviceTypeSimulator {
			continue
		}
		if !rt.store.locked(device.ID) {
			return true
		}
	}
	return false
}

// onlyBootedIOSSimulators keeps every non-simulator candidate and those iOS
// simulators that are already booted, preserving the caller's ordering.
//
// A simulator this pool does not manage never appears in `devices`, so it is
// never selected here — it occupies capacity and is left strictly alone, which
// is the policy TestIOSBootCapacityCountsManualSimulatorWithoutStoppingIt pins.
func onlyBootedIOSSimulators(devices []DeviceConfig, booted []simctlDevice) []DeviceConfig {
	bootedSerials := make(map[string]struct{}, len(booted))
	for _, simulator := range booted {
		bootedSerials[simulator.UDID] = struct{}{}
	}
	filtered := make([]DeviceConfig, 0, len(devices))
	for _, device := range devices {
		if device.Platform != PlatformIOS || device.Type != DeviceTypeSimulator {
			filtered = append(filtered, device)
			continue
		}
		if _, ok := bootedSerials[device.Serial]; ok {
			filtered = append(filtered, device)
		}
	}
	return filtered
}

func withoutIOSSimulators(devices []DeviceConfig) []DeviceConfig {
	filtered := devices[:0]
	for _, device := range devices {
		if device.Platform != PlatformIOS || device.Type != DeviceTypeSimulator {
			filtered = append(filtered, device)
		}
	}
	return filtered
}

func formatSimulators(devices []simctlDevice) string {
	formatted := make([]string, 0, len(devices))
	for _, device := range devices {
		formatted = append(formatted, fmt.Sprintf("%s %s", device.Name, device.UDID))
	}
	return strings.Join(formatted, ", ")
}

func (a *App) statuses(ctx context.Context, rt *runtimeState) []DeviceStatus {
	statuses := make([]DeviceStatus, 0, len(rt.config.Devices))
	for _, device := range rt.config.Devices {
		statuses = append(statuses, a.status(ctx, rt, device))
	}
	sort.SliceStable(statuses, func(i, j int) bool {
		return statuses[i].ID < statuses[j].ID
	})
	return statuses
}

func (a *App) status(ctx context.Context, rt *runtimeState, device DeviceConfig) DeviceStatus {
	metadata := a.leaseStatus(rt, device)
	health := rt.backends.forDevice(device).health(ctx, device)
	return DeviceStatus{
		LeaseStatus:  metadata,
		Healthy:      health.healthy,
		HealthReason: health.reason,
	}
}

func (a *App) leaseStatus(rt *runtimeState, device DeviceConfig) LeaseStatus {
	locked := rt.store.locked(device.ID)
	var lease *Lease
	var holderAlive *bool
	if locked {
		if current, err := rt.store.readLease(device.ID); err == nil {
			if current.Platform == "" {
				current.Platform = device.Platform
			}
			lease = current
			if current.HolderPID > 0 && current.Hostname == rt.store.hostname {
				alive := processAlive(current.HolderPID)
				holderAlive = &alive
			}
		}
	}
	return LeaseStatus{
		ID:          device.ID,
		Platform:    device.Platform,
		Type:        device.Type,
		Serial:      device.Serial,
		Labels:      append([]string(nil), device.Labels...),
		Metadata:    cloneMetadata(device.Metadata),
		Locked:      locked,
		Lease:       lease,
		HolderAlive: holderAlive,
	}
}

func parseCheckoutOptions(args []string, defaultTTL time.Duration, withLease bool, stderr io.Writer) (checkoutOptions, error) {
	fs := newFlagSet("checkout", stderr)
	platformRaw := fs.String("platform", string(PlatformAndroid), "target platform")
	typeRaw := fs.String("type", string(DeviceTypeAny), "device type")
	serial := fs.String("serial", "", "serial")
	ttlRaw := fs.String("ttl", defaultTTL.String(), "lease ttl")
	waitRaw := fs.String("wait", defaultWait.String(), "wait timeout")
	// Standalone checkout exits immediately. Only with-lease or an explicit
	// long-lived host-local supervisor can supply a meaningful holder PID.
	holderPID := fs.Int("holder-pid", 0, "holder pid (0 = untracked, expires at TTL)")
	jsonMode := fs.Bool("json", false, "print JSON")
	labels := repeatedFlag{}
	fs.Var(&labels, "label", "required label")
	if err := fs.Parse(args); err != nil {
		return checkoutOptions{}, err
	}
	if *holderPID < 0 {
		return checkoutOptions{}, fmt.Errorf("holder pid must be nonnegative")
	}
	// PID 1 is init, which is never the process that took a lease. Recording it is strictly
	// worse than recording no holder: `stale` asks whether the holder is still alive, init
	// always is, so the lease survives its caller's death and stays locked until TTL while
	// still reading as tracked. Callers that have no long-lived holder process want 0, which
	// says so honestly and is bounded by TTL alone.
	if !isHolderPID(*holderPID) {
		return checkoutOptions{}, fmt.Errorf(
			"holder pid %d cannot hold a lease; pass 0 for an untracked lease that expires at TTL",
			*holderPID)
	}
	if withLease && *jsonMode {
		return checkoutOptions{}, fmt.Errorf("with-lease does not support --json")
	}
	platform := Platform(*platformRaw)
	switch platform {
	case PlatformAny, PlatformAndroid, PlatformIOS:
	default:
		return checkoutOptions{}, fmt.Errorf("--platform must be android, ios, or any")
	}
	deviceType := DeviceType(*typeRaw)
	switch deviceType {
	case DeviceTypeAny, DeviceTypeEmulator, DeviceTypeSimulator, DeviceTypePhysical:
	default:
		return checkoutOptions{}, fmt.Errorf("--type must be emulator, simulator, device, or any")
	}
	ttl, err := parseDuration(*ttlRaw, defaultTTL)
	if err != nil {
		return checkoutOptions{}, fmt.Errorf("--ttl: %w", err)
	}
	if ttl <= 0 {
		return checkoutOptions{}, fmt.Errorf("--ttl must be greater than zero")
	}
	wait, err := parseDuration(*waitRaw, defaultWait)
	if err != nil {
		return checkoutOptions{}, fmt.Errorf("--wait: %w", err)
	}
	if wait < 0 {
		return checkoutOptions{}, fmt.Errorf("--wait must be zero or greater")
	}
	return checkoutOptions{
		platform:   platform,
		deviceType: deviceType,
		serial:     *serial,
		labels:     labels,
		ttl:        ttl,
		wait:       wait,
		holderPID:  *holderPID,
		json:       *jsonMode,
	}, nil
}

func filterDevices(devices []DeviceConfig, platform Platform, deviceType DeviceType, serial string, labels []string) []DeviceConfig {
	var filtered []DeviceConfig
	for _, device := range devices {
		if platform != "" && platform != PlatformAny && device.Platform != platform {
			continue
		}
		if deviceType != "" && deviceType != DeviceTypeAny && device.Type != deviceType {
			continue
		}
		if serial != "" && device.Serial != serial {
			continue
		}
		matches := true
		for _, label := range labels {
			if !hasLabel(device, label) {
				matches = false
				break
			}
		}
		if matches {
			filtered = append(filtered, device)
		}
	}
	return filtered
}

func hasLabel(device DeviceConfig, label string) bool {
	for _, candidate := range device.Labels {
		if candidate == label {
			return true
		}
	}
	return false
}

func findDevice(devices []DeviceConfig, id string) (DeviceConfig, bool) {
	for _, device := range devices {
		if device.ID == id {
			return device, true
		}
	}
	return DeviceConfig{}, false
}

func splitCommand(args []string) ([]string, []string, bool) {
	for i, arg := range args {
		if arg == "--" {
			return args[:i], args[i+1:], true
		}
	}
	return nil, nil, false
}

type repeatedFlag []string

func (f *repeatedFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *repeatedFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func environmentWithout(environment []string, keys ...string) []string {
	excluded := make(map[string]bool, len(keys))
	for _, key := range keys {
		excluded[key] = true
	}
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		key, _, _ := strings.Cut(entry, "=")
		if !excluded[key] {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func exampleConfig() string {
	return `{
  "version": 1,
  "stateDir": "~/.local/share/roboranch",
  "androidSdk": "",
  "defaultTTL": "30m",
  "repairTimeout": "2m",
  "devices": [
    {
      "id": "ranch-hand-1",
      "type": "emulator",
      "serial": "emulator-5554",
      "launchdLabel": "com.roboranch.pool-1",
      "systemdUnit": "roboranch-pool-1.service",
      "labels": ["emulator", "api36", "x86_64", "pool-1"],
      "notes": "Example AVD loaded from a ci-clean snapshot"
    },
    {
      "id": "physical-1",
      "type": "device",
      "serial": "REPLACE_WITH_USB_SERIAL",
      "labels": ["device", "physical"],
      "cleanup": {"enabled": false},
      "notes": "Physical devices are not cleaned unless cleanup.enabled is true"
    }
  ]
}
`
}
