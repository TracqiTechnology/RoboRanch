package roboranch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A pooled emulator resumed from a snapshot can come back months behind. Sixty seconds is
// Measured, not guessed: a snapshot-resumed emulator sits 80-130s behind until
// Android's NTP poll corrects it (the poll interval is 18 hours), and the whole
// healthy pool passes every TLS-touching E2E in that state. 60s would therefore
// mark a working pool unhealthy after every launchd restart. What actually broke
// certificate validation was a 4.5-MONTH lag on a stale snapshot. 15 minutes is
// far above resume-lag noise and far below anything a cert's validity window
// notices, so it separates "NTP hasn't caught up yet" from "this device will
// fail every handshake".
const maxClockSkew = 15 * time.Minute

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

type deviceHealth struct {
	healthy bool
	reason  string
}

type deviceBackend interface {
	health(context.Context, DeviceConfig) deviceHealth
	repair(context.Context, Config, DeviceConfig) error
	cleanup(context.Context, Config, DeviceConfig, io.Writer) error
	recycle(context.Context, Config, DeviceConfig, io.Writer) error
	memory(context.Context, DeviceConfig) (MemoryUsage, error)
	repairable(DeviceConfig) bool
	environment(DeviceConfig) []string
}

type backendRegistry struct {
	android androidBackend
	ios     iosBackend
}

func newBackendRegistry(cfg Config, runner CommandRunner) backendRegistry {
	return backendRegistry{
		android: androidBackend{
			adb:  newADB(cfg.adbPath(), runner),
			host: newHostManager(runner),
		},
		ios: iosBackend{runner: runner, prebootedOnly: cfg.Limits.IOSSimulators.PrebootedOnly},
	}
}

func (r backendRegistry) forDevice(device DeviceConfig) deviceBackend {
	if device.Platform == PlatformIOS {
		return r.ios
	}
	return r.android
}

type androidBackend struct {
	adb  ADB
	host HostManager
}

func (b androidBackend) health(ctx context.Context, device DeviceConfig) deviceHealth {
	if !b.adb.healthy(ctx, device) {
		return deviceHealth{reason: "ADB target is offline or unavailable"}
	}
	// Reachable is not the same as usable. Reporting a wedged emulator healthy is worse
	// than reporting it down: repair skips it, the pool keeps handing it out, and every
	// consumer fails somewhere unrelated to the reason.
	if b.adb.wedged(ctx, device) {
		return deviceHealth{reason: "an Application Not Responding dialog owns the screen"}
	}
	// Same class again: adb reachable, framework not serving. An install during a
	// system_server restart fails with "system providers are not installed".
	if !b.adb.frameworkUp(ctx, device) {
		return deviceHealth{reason: "the package manager is not answering; system_server is down or restarting"}
	}
	// Same class of problem as wedged, different symptom: reachable, idle, and useless.
	// A clock this far out fails every TLS chain on the device.
	if skew, ok := b.adb.clockSkew(ctx, device); ok && absDuration(skew) > maxClockSkew {
		return deviceHealth{reason: fmt.Sprintf(
			"clock is %s from this host; TLS chains will fail notBefore validation",
			absDuration(skew).Round(time.Second),
		)}
	}
	return deviceHealth{healthy: true}
}

func (b androidBackend) repair(ctx context.Context, cfg Config, device DeviceConfig) error {
	return b.host.repair(ctx, cfg, b.adb, device)
}

func (b androidBackend) cleanup(ctx context.Context, cfg Config, device DeviceConfig, stderr io.Writer) error {
	err := b.cleanupOnce(ctx, cfg, device, stderr)
	if err == nil || !b.repairable(device) || ctx.Err() != nil {
		return err
	}
	// A failed cleanup retains the lease — at release, and again at every GC after the TTL,
	// because GC runs this same cleanup. repair skips leased devices, so an emulator that
	// broke under its lease was never restarted and left the pool for good. On 2026-10-10
	// ci-pool-3 (package manager dead: "Can't find service: package") and ci-pool-6 (ANR
	// dialog; cleanup hit its deadline) were both stranded that way. Repair it the way
	// checkout would — repair restarts only a device that health would fail — then retry.
	fmt.Fprintf(stderr, "roboranch: cleanup: %s failed (%v); repairing and retrying\n", device.ID, err)
	repairCtx, cancel := context.WithTimeout(ctx, cfg.repairTimeoutDuration()+deviceBootTimeout(cfg, device))
	defer cancel()
	if repairErr := b.repair(repairCtx, cfg, device); repairErr != nil {
		return fmt.Errorf("%w; repair failed: %v", err, repairErr)
	}
	if retryErr := b.cleanupOnce(ctx, cfg, device, stderr); retryErr != nil {
		return fmt.Errorf("after repair: %w (first attempt: %v)", retryErr, err)
	}
	return nil
}

func (b androidBackend) cleanupOnce(ctx context.Context, cfg Config, device DeviceConfig, stderr io.Writer) error {
	cleanupCtx, cancel := context.WithTimeout(ctx, cfg.repairTimeoutDuration())
	defer cancel()
	return b.adb.cleanup(cleanupCtx, device, stderr)
}

// recycle restarts an emulator from its snapshot, the way repair does: the
// service's own command line decides what it boots, so the AVD and its clean
// snapshot are exactly what a repair would bring back, and nothing is wiped.
// Only an emulator that runs as a launchd or systemd service can be restarted;
// a physical Android device is never rebooted.
//
// Unlike repair this restarts a healthy emulator, so it waits for the old qemu
// to be replaced by a new one before it trusts adb's answer.
func (b androidBackend) recycle(ctx context.Context, cfg Config, device DeviceConfig, stderr io.Writer) error {
	if device.Type != DeviceTypeEmulator {
		return fmt.Errorf("%s is not an emulator", device.ID)
	}
	if device.LaunchdLabel == "" && device.SystemdUnit == "" {
		return fmt.Errorf("%s has no launchdLabel or systemdUnit to restart it with", device.ID)
	}
	probe := newMemoryProbe(b.adb.runner)
	oldPID, _ := probe.emulatorPID(ctx, device)
	recycleCtx, cancel := context.WithTimeout(ctx, cfg.repairTimeoutDuration()+deviceBootTimeout(cfg, device))
	defer cancel()
	fmt.Fprintf(stderr, "roboranch: recycling %s (%s) — restart from snapshot, no wipe\n", device.ID, device.Serial)
	err := b.host.restartAndWait(recycleCtx, cfg, b.adb, device, func(ctx context.Context) bool {
		if oldPID == 0 {
			return true
		}
		current, err := probe.emulatorPID(ctx, device)
		return err == nil && current != oldPID
	})
	if err != nil {
		return fmt.Errorf("restart emulator %s: %w", device.ID, err)
	}
	fmt.Fprintf(stderr, "roboranch: recycle done for %s\n", device.ID)
	return nil
}

func (b androidBackend) memory(ctx context.Context, device DeviceConfig) (MemoryUsage, error) {
	if device.Type != DeviceTypeEmulator {
		return MemoryUsage{}, fmt.Errorf("%s is not an emulator", device.ID)
	}
	return newMemoryProbe(b.adb.runner).emulator(ctx, device)
}

func (b androidBackend) repairable(device DeviceConfig) bool {
	return device.Type == DeviceTypeEmulator
}

func (b androidBackend) environment(device DeviceConfig) []string {
	return []string{"ANDROID_SERIAL=" + device.Serial}
}

type iosBackend struct {
	runner        CommandRunner
	prebootedOnly bool
}

type simctlDevice struct {
	Name        string `json:"name"`
	UDID        string `json:"udid"`
	State       string `json:"state"`
	IsAvailable bool   `json:"isAvailable"`
}

type simctlDeviceList struct {
	Devices map[string][]simctlDevice `json:"devices"`
}

func (b iosBackend) health(ctx context.Context, device DeviceConfig) deviceHealth {
	if device.Type == DeviceTypeSimulator {
		return b.simulatorHealth(ctx, device)
	}
	return b.physicalHealth(ctx, device)
}

func (b iosBackend) simulatorHealth(ctx context.Context, device DeviceConfig) deviceHealth {
	listing, err := b.simulatorList(ctx)
	if err != nil {
		return deviceHealth{reason: err.Error()}
	}
	for _, runtimeDevices := range listing.Devices {
		for _, candidate := range runtimeDevices {
			if candidate.UDID != device.Serial {
				continue
			}
			if !candidate.IsAvailable {
				return deviceHealth{reason: "simulator runtime is unavailable"}
			}
			if candidate.State != "Booted" {
				return deviceHealth{reason: "simulator is " + strings.ToLower(candidate.State)}
			}
			if b.prebootedOnly {
				probe, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				out, err := b.runner.Run(probe, "xcrun", "simctl", "spawn", device.Serial, "launchctl", "print", "user/foreground/com.apple.SpringBoard")
				if err != nil || !strings.Contains(out, "\n\tstate = running\n") {
					return deviceHealth{reason: "SpringBoard is not running or did not answer"}
				}
			}
			return deviceHealth{healthy: true}
		}
	}
	return deviceHealth{reason: "simulator UDID was not found"}
}

func (b iosBackend) simulatorList(ctx context.Context) (simctlDeviceList, error) {
	out, err := b.runner.Run(ctx, "xcrun", "simctl", "list", "devices", "--json")
	if err != nil {
		return simctlDeviceList{}, fmt.Errorf("simctl list failed: %w", err)
	}
	var listing simctlDeviceList
	if err := json.Unmarshal([]byte(out), &listing); err != nil {
		return simctlDeviceList{}, fmt.Errorf("invalid simctl JSON: %w", err)
	}
	return listing, nil
}

func (b iosBackend) bootedSimulators(ctx context.Context) ([]simctlDevice, error) {
	listing, err := b.simulatorList(ctx)
	if err != nil {
		return nil, err
	}
	var booted []simctlDevice
	for runtimeID, devices := range listing.Devices {
		if !strings.Contains(runtimeID, ".iOS-") {
			continue
		}
		for _, device := range devices {
			if device.IsAvailable && device.State == "Booted" {
				booted = append(booted, device)
			}
		}
	}
	return booted, nil
}

func (b iosBackend) repair(ctx context.Context, cfg Config, device DeviceConfig) error {
	if device.Type != DeviceTypeSimulator {
		return fmt.Errorf("%s is not a simulator", device.ID)
	}
	bootCtx, cancel := context.WithTimeout(ctx, deviceBootTimeout(cfg, device))
	defer cancel()
	if _, err := b.runner.Run(bootCtx, "xcrun", "simctl", "bootstatus", device.Serial, "-b"); err != nil {
		return fmt.Errorf("boot simulator %s: %w", device.ID, err)
	}
	return nil
}

func (b iosBackend) cleanup(ctx context.Context, cfg Config, device DeviceConfig, stderr io.Writer) error {
	mode := device.cleanupMode()
	if mode == CleanupNone {
		return nil
	}
	if device.Type != DeviceTypeSimulator {
		return fmt.Errorf("cleanup is unsupported for physical iOS device %s", device.ID)
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, deviceBootTimeout(cfg, device))
	defer cancel()
	fmt.Fprintf(stderr, "roboranch: cleaning up %s (%s)\n", device.ID, device.Serial)
	if mode == CleanupTrim {
		return b.trim(cleanupCtx, device, stderr)
	}
	if err := b.shutdownSimulator(cleanupCtx, device); err != nil {
		return err
	}
	if mode == CleanupShutdown {
		fmt.Fprintf(stderr, "roboranch: cleanup done for %s (shutdown)\n", device.ID)
		return nil
	}
	if _, err := b.runner.Run(cleanupCtx, "xcrun", "simctl", "erase", device.Serial); err != nil {
		return fmt.Errorf("erase simulator %s: %w", device.ID, err)
	}
	if _, err := b.runner.Run(cleanupCtx, "xcrun", "simctl", "bootstatus", device.Serial, "-b"); err != nil {
		return fmt.Errorf("warm boot simulator %s: %w", device.ID, err)
	}
	fmt.Fprintf(stderr, "roboranch: cleanup done for %s\n", device.ID)
	return nil
}

// simulatorTrimPaths are regenerable OS caches that grow without bound in a
// long-lived prebooted simulator, relative to the device's data root.
// coresymbolicationd re-caches symbols on demand — it balloons because every CI
// build launches fresh binaries and nothing reaps the cache — and the poster
// extension data store is rebuilt by its own daemon. On a worn pool device these
// two held ~23 GB between them while the installed apps' sandboxes were ~1.5 GB,
// so trimming them, not uninstalling apps, is what reclaims the disk.
var simulatorTrimPaths = []string{
	"Library/Caches/com.apple.coresymbolicationd",
	"Library/Application Support/PRBPosterExtensionDataStore",
}

// trim reclaims disk from a worn simulator without erasing it or shutting it
// down: it deletes the regenerable OS caches above and leaves the device booted
// with its installed app intact, so the next lease pays neither a reinstall nor
// a cold boot. Best effort per path — a device that is already slim is not an
// error, and failing a release over a cache delete would strand the lease.
func (b iosBackend) trim(ctx context.Context, device DeviceConfig, stderr io.Writer) error {
	root, err := simulatorDataRoot(device.Serial)
	if err != nil {
		return fmt.Errorf("locate data root for %s: %w", device.ID, err)
	}
	for _, rel := range simulatorTrimPaths {
		if _, err := b.runner.Run(ctx, "rm", "-rf", filepath.Join(root, rel)); err != nil {
			fmt.Fprintf(stderr, "roboranch: trim: %s rm %s failed: %s\n", device.ID, rel, err)
		}
	}
	fmt.Fprintf(stderr, "roboranch: cleanup done for %s (trim)\n", device.ID)
	return nil
}

// simulatorDataRoot is the on-disk data directory of a simulator, the parent of
// the per-device Library that trim prunes. CoreSimulator fixes this layout under
// the user's home, keyed by UDID.
func simulatorDataRoot(serial string) (string, error) {
	if serial == "" {
		return "", fmt.Errorf("simulator serial is empty")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices", serial, "data"), nil
}

func (b iosBackend) shutdownSimulator(ctx context.Context, device DeviceConfig) error {
	if _, err := b.runner.Run(ctx, "xcrun", "simctl", "shutdown", device.Serial); err == nil {
		return nil
	} else if health := b.simulatorHealth(ctx, device); health.reason == "simulator is shutdown" {
		return nil
	} else {
		return fmt.Errorf("shutdown simulator %s: %w", device.ID, err)
	}
}

// recycle restores a worn simulator without erasing it: the installed app
// survives, which is what lets a prepare-once pool use this at all
// (tracqi-ios#1154).
func (b iosBackend) recycle(ctx context.Context, cfg Config, device DeviceConfig, stderr io.Writer) error {
	if device.Type != DeviceTypeSimulator {
		return fmt.Errorf("%s is not a simulator", device.ID)
	}
	recycleCtx, cancel := context.WithTimeout(ctx, deviceBootTimeout(cfg, device))
	defer cancel()
	fmt.Fprintf(stderr, "roboranch: recycling %s (%s) — reboot, no erase\n", device.ID, device.Serial)
	_, _ = b.runner.Run(recycleCtx, "xcrun", "simctl", "shutdown", device.Serial)
	if _, err := b.runner.Run(recycleCtx, "xcrun", "simctl", "bootstatus", device.Serial, "-b"); err != nil {
		return fmt.Errorf("boot simulator %s: %w", device.ID, err)
	}
	b.warm(recycleCtx, device, stderr)
	fmt.Fprintf(stderr, "roboranch: recycle done for %s\n", device.ID)
	return nil
}

func (b iosBackend) memory(ctx context.Context, device DeviceConfig) (MemoryUsage, error) {
	if device.Type != DeviceTypeSimulator {
		return MemoryUsage{}, fmt.Errorf("%s is not a simulator", device.ID)
	}
	return newMemoryProbe(b.runner).simulator(ctx, device)
}

// warm makes a freshly booted simulator useful, not merely booted.
//
// Best effort throughout: the device is already rebooted and serviceable, and
// failing a release over an optimisation would strand the lease. Every warm-up
// error is reported and swallowed.
func (b iosBackend) warm(ctx context.Context, device DeviceConfig, stderr io.Writer) {
	// Reads the install database, which is the first thing a test host asks for
	// and the first thing that is slow on a cold device. Needs no app, so it
	// runs for every pool.
	if _, err := b.runner.Run(ctx, "xcrun", "simctl", "listapps", device.Serial); err != nil {
		fmt.Fprintf(stderr, "roboranch: warm: %s listapps failed: %s\n", device.ID, err)
	}

	bundleID := device.warmBundleID()
	if bundleID == "" {
		return
	}
	// The real warm-up where a pool has an app installed: the first launch is
	// what the next consumer would otherwise pay for.
	if _, err := b.runner.Run(ctx, "xcrun", "simctl", "launch", device.Serial, bundleID); err != nil {
		fmt.Fprintf(stderr, "roboranch: warm: %s launch failed: %s\n", device.ID, err)
		return
	}
	if _, err := b.runner.Run(ctx, "xcrun", "simctl", "terminate", device.Serial, bundleID); err != nil {
		fmt.Fprintf(stderr, "roboranch: warm: %s terminate failed: %s\n", device.ID, err)
	}
}

func (b iosBackend) repairable(device DeviceConfig) bool {
	return device.Type == DeviceTypeSimulator
}

func (b iosBackend) environment(device DeviceConfig) []string {
	platform := "iOS"
	if device.Type == DeviceTypeSimulator {
		platform = "iOS Simulator"
	}
	return []string{
		"ROBORANCH_IOS_UDID=" + device.Serial,
		"ROBORANCH_XCODE_DESTINATION=platform=" + platform + ",id=" + device.Serial,
	}
}

type deviceCtlDevice struct {
	Identifier           string `json:"identifier"`
	ConnectionProperties struct {
		PairingState string `json:"pairingState"`
		TunnelState  string `json:"tunnelState"`
	} `json:"connectionProperties"`
	DeviceProperties struct {
		DeveloperModeStatus  string `json:"developerModeStatus"`
		DDIServicesAvailable bool   `json:"ddiServicesAvailable"`
	} `json:"deviceProperties"`
	HardwareProperties struct {
		UDID         string `json:"udid"`
		SerialNumber string `json:"serialNumber"`
	} `json:"hardwareProperties"`
}

type deviceCtlListResult struct {
	Devices []deviceCtlDevice `json:"devices"`
}

type deviceCtlEnvelope[T any] struct {
	Info struct {
		Outcome string `json:"outcome"`
	} `json:"info"`
	Result T `json:"result"`
}

func (b iosBackend) physicalHealth(ctx context.Context, device DeviceConfig) deviceHealth {
	var listing deviceCtlEnvelope[deviceCtlListResult]
	if err := b.runDeviceCtlJSON(ctx, &listing, "list", "devices"); err != nil {
		return deviceHealth{reason: fmt.Sprintf("devicectl list failed: %s", err)}
	}
	var found *deviceCtlDevice
	for i := range listing.Result.Devices {
		candidate := &listing.Result.Devices[i]
		if device.Serial == candidate.Identifier || device.Serial == candidate.HardwareProperties.UDID || device.Serial == candidate.HardwareProperties.SerialNumber {
			found = candidate
			break
		}
	}
	if found == nil {
		return deviceHealth{reason: "physical iPhone was not found"}
	}
	var details deviceCtlEnvelope[deviceCtlDevice]
	if err := b.runDeviceCtlJSON(ctx, &details, "device", "info", "details", "--device", device.Serial, "--timeout", "10"); err != nil {
		return deviceHealth{reason: fmt.Sprintf("device details check failed: %s", err)}
	}
	current := details.Result
	if current.ConnectionProperties.PairingState != "paired" {
		return deviceHealth{reason: "physical iPhone is not paired"}
	}
	if current.DeviceProperties.DeveloperModeStatus != "enabled" {
		return deviceHealth{reason: "Developer Mode is not enabled"}
	}
	if !current.DeviceProperties.DDIServicesAvailable {
		return deviceHealth{reason: "developer services are unavailable"}
	}
	var lockState deviceCtlEnvelope[map[string]any]
	if err := b.runDeviceCtlJSON(ctx, &lockState, "device", "info", "lockState", "--device", device.Serial, "--timeout", "10"); err != nil {
		return deviceHealth{reason: fmt.Sprintf("lock-state check failed: %s", err)}
	}
	locked, ok := findLockState(lockState.Result)
	if !ok {
		return deviceHealth{reason: "lock-state response did not report whether the iPhone is locked"}
	}
	if locked {
		return deviceHealth{reason: "physical iPhone is locked"}
	}
	return deviceHealth{healthy: true}
}

func (b iosBackend) runDeviceCtlJSON(ctx context.Context, target any, args ...string) error {
	dir, err := os.MkdirTemp("", "roboranch-devicectl-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	output := filepath.Join(dir, "output.json")
	fullArgs := append([]string{"devicectl"}, args...)
	fullArgs = append(fullArgs, "--json-output", output, "--quiet")
	if _, err := b.runner.Run(ctx, "xcrun", fullArgs...); err != nil {
		return err
	}
	data, err := os.ReadFile(output)
	if err != nil {
		return err
	}
	var metadata struct {
		Info struct {
			Outcome string `json:"outcome"`
		} `json:"info"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return err
	}
	if metadata.Info.Outcome != "" && metadata.Info.Outcome != "success" {
		return fmt.Errorf("devicectl outcome was %s", metadata.Info.Outcome)
	}
	if err := json.Unmarshal(data, target); err != nil {
		return err
	}
	return nil
}

func findLockState(value any) (bool, bool) {
	switch typed := value.(type) {
	case map[string]any:
		for key, candidate := range typed {
			normalized := strings.ToLower(key)
			if normalized == "islocked" || normalized == "locked" || normalized == "passcoderequired" {
				if result, ok := candidate.(bool); ok {
					return result, true
				}
			}
		}
		for _, candidate := range typed {
			if result, ok := findLockState(candidate); ok {
				return result, true
			}
		}
	case []any:
		for _, candidate := range typed {
			if result, ok := findLockState(candidate); ok {
				return result, true
			}
		}
	}
	return false, false
}
