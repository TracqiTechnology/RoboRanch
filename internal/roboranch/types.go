package roboranch

import "time"

const (
	exitOK          = 0
	exitUnavailable = 1
	exitUsage       = 2
	exitUnhealthy   = 3
)

const (
	defaultTTL           = 30 * time.Minute
	defaultWait          = 0 * time.Second
	defaultRepairTimeout = 2 * time.Minute
)

type Platform string

const (
	PlatformAny     Platform = "any"
	PlatformAndroid Platform = "android"
	PlatformIOS     Platform = "ios"
)

type DeviceType string

const (
	DeviceTypeAny       DeviceType = "any"
	DeviceTypeEmulator  DeviceType = "emulator"
	DeviceTypeSimulator DeviceType = "simulator"
	DeviceTypePhysical  DeviceType = "device"
)

type Config struct {
	Version       int                      `json:"version"`
	StateDir      string                   `json:"stateDir,omitempty"`
	AndroidSDK    string                   `json:"androidSdk,omitempty"`
	DefaultTTL    string                   `json:"defaultTTL,omitempty"`
	RepairTimeout string                   `json:"repairTimeout,omitempty"`
	Limits        LimitsConfig             `json:"limits,omitempty"`
	Backends      map[string]BackendConfig `json:"backends,omitempty"`
	Devices       []DeviceConfig           `json:"devices"`
}

type LimitsConfig struct {
	IOSSimulators IOSSimulatorLimits `json:"iosSimulators,omitempty"`
	Memory        MemoryLimits       `json:"memory,omitempty"`
}

// MemoryLimits are the per-type defaults for `recycle --over-memory`. Unset
// turns the limit off, so a pool that configures nothing is never recycled
// for memory. A device overrides them with cleanup.recycleAboveMB.
type MemoryLimits struct {
	Simulator MemoryLimit `json:"simulator,omitempty"`
	Emulator  MemoryLimit `json:"emulator,omitempty"`
}

type IOSSimulatorLimits struct {
	MaxBooted     *int `json:"maxBooted,omitempty"`
	PrebootedOnly bool `json:"prebootedOnly,omitempty"`
}

type BackendConfig struct {
	Type string `json:"type"`
}

type DeviceConfig struct {
	ID            string            `json:"id"`
	Platform      Platform          `json:"platform,omitempty"`
	Type          DeviceType        `json:"type"`
	Serial        string            `json:"serial"`
	Labels        []string          `json:"labels,omitempty"`
	Notes         string            `json:"notes,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	Cleanup       *CleanupConfig    `json:"cleanup,omitempty"`
	Backend       string            `json:"backend,omitempty"`
	LaunchdLabel  string            `json:"launchdLabel,omitempty"`
	SystemdUnit   string            `json:"systemdUnit,omitempty"`
	AVD           string            `json:"avd,omitempty"`
	Port          int               `json:"port,omitempty"`
	Snapshot      string            `json:"snapshot,omitempty"`
	LogPath       string            `json:"logPath,omitempty"`
	BootTimeout   string            `json:"bootTimeout,omitempty"`
	EmulatorFlags []string          `json:"emulatorFlags,omitempty"`
}

type CleanupConfig struct {
	Enabled *bool  `json:"enabled,omitempty"`
	Mode    string `json:"mode,omitempty"`

	// RecycleAfter is how many leases a simulator serves before it is shut down
	// and booted again — no erase, so the installed app survives.
	//
	// CoreSimulator wears out: after roughly 350 launch/teardown cycles on one
	// booted device the runner could no longer install or launch, reporting
	// `Mach error -308 (ipc/mig) server died` (tracqi-ios#1154). A cleanup mode
	// that refreshes the device fixes it, which is why a pool running
	// `cleanup.mode: none` — the prepare-once pools, where a reset would wipe the
	// installed app — needs this instead.
	//
	// 0 turns recycling off. Unset means defaultRecycleAfterCycles.
	RecycleAfter *int `json:"recycleAfter,omitempty"`

	// WarmBundleID is an app to launch and quit after a recycle, so the next
	// consumer does not pay the first-launch cost of a freshly booted device.
	//
	// `bootstatus -b` waits for the boot to finish, not for the device to be
	// useful: across two conformance batteries the first request after a reboot
	// timed out on 2 of 8 recycles and recovered on the next run
	// (tracqi-ios#1154). Unset falls back to a generic warm-up that needs no
	// app.
	WarmBundleID string `json:"warmBundleId,omitempty"`

	// RecycleAboveMB reboots this device when it is idle and its footprint
	// (MB = 1,048,576 bytes) is over the limit. Overrides limits.memory for the
	// device; 0 turns the limit off for it, unset inherits the type's.
	// `recycle --over-memory` applies it; nothing else does.
	RecycleAboveMB *int `json:"recycleAboveMB,omitempty"`

	// RecycleAboveProcessMB is the same for the largest single process, which
	// catches one leaking daemon that the total hides. Simulators only.
	RecycleAboveProcessMB *int `json:"recycleAboveProcessMB,omitempty"`
}

type CleanupMode string

const (
	CleanupNone     CleanupMode = "none"
	CleanupReset    CleanupMode = "reset"
	CleanupShutdown CleanupMode = "shutdown"
	// CleanupTrim reclaims disk from a worn simulator by deleting known
	// regenerable OS caches, leaving the device booted and its installed app
	// intact. It suits a prebooted pool: unlike reset it needs no erase or cold
	// boot, and unlike none it stops symbolication and poster caches from
	// growing without bound across leases.
	CleanupTrim CleanupMode = "trim"
)

func (d DeviceConfig) cleanupMode() CleanupMode {
	if d.Cleanup != nil && d.Cleanup.Mode != "" {
		return CleanupMode(d.Cleanup.Mode)
	}
	if d.Cleanup != nil && d.Cleanup.Enabled != nil {
		if *d.Cleanup.Enabled {
			return CleanupReset
		}
		return CleanupNone
	}
	if d.Type == DeviceTypeEmulator || d.Type == DeviceTypeSimulator {
		return CleanupReset
	}
	return CleanupNone
}

// Well under the ~350 cycles that killed CoreSimulator, and cheap: a shutdown
// and boot costs seconds against a battery that runs for hours.
const defaultRecycleAfterCycles = 50

// recycleAfterCycles is how many leases this device serves between reboots.
// Only simulators recycle: an emulator has its own snapshot lifecycle and a
// physical device cannot be rebooted from here.
func (d DeviceConfig) recycleAfterCycles() int {
	if d.Type != DeviceTypeSimulator {
		return 0
	}
	if d.Cleanup != nil && d.Cleanup.RecycleAfter != nil {
		return *d.Cleanup.RecycleAfter
	}
	return defaultRecycleAfterCycles
}

// warmBundleID is the app to launch and quit after a recycle, if one is named.
func (d DeviceConfig) warmBundleID() string {
	if d.Cleanup == nil {
		return ""
	}
	return d.Cleanup.WarmBundleID
}

// recycleDue reports whether a device that has served `cycles` leases is owed a
// reboot before the next one.
func (d DeviceConfig) recycleDue(cycles int) bool {
	after := d.recycleAfterCycles()
	return after > 0 && cycles >= after
}

func (d DeviceConfig) cleanupEnabled() bool {
	return d.cleanupMode() != CleanupNone
}

type Lease struct {
	LeaseID    string     `json:"lease"`
	ID         string     `json:"id"`
	Platform   Platform   `json:"platform,omitempty"`
	Serial     string     `json:"serial"`
	Type       DeviceType `json:"type"`
	HolderPID  int        `json:"holderPid"`
	Hostname   string     `json:"hostname"`
	AcquiredAt time.Time  `json:"acquiredAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
}

// LeaseStatus is broker metadata only. Reading it never probes the device.
type LeaseStatus struct {
	ID          string            `json:"id"`
	Platform    Platform          `json:"platform"`
	Type        DeviceType        `json:"type"`
	Serial      string            `json:"serial"`
	Labels      []string          `json:"labels,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Locked      bool              `json:"locked"`
	Lease       *Lease            `json:"lease,omitempty"`
	HolderAlive *bool             `json:"holderAlive,omitempty"`
}

type DeviceStatus struct {
	LeaseStatus
	Healthy      bool   `json:"healthy"`
	HealthReason string `json:"healthReason,omitempty"`
}

type CheckoutResult struct {
	Lease     string            `json:"lease"`
	ID        string            `json:"id"`
	Platform  Platform          `json:"platform"`
	Serial    string            `json:"serial"`
	Type      DeviceType        `json:"type"`
	ExpiresAt time.Time         `json:"expiresAt"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}
