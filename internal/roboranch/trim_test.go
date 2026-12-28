package roboranch

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Pool simulators that were never erased reached 28 to 32 GB each: 10 to 14 GB of
// symbols of old CI builds, and 9 to 11 GB of lock-screen posters, one set per
// boot. A running simulator keeps both open.

type trimFixture struct {
	device  DeviceConfig
	symbols string
	posters string
	app     string
	state   string // what simctl list reports
	calls   []string
	onCall  func(call string)
}

func newTrimFixture(t *testing.T, mode CleanupMode, symbolBytes int64) *trimFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	data := filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices", "SIM-1", "data")
	f := &trimFixture{
		device: DeviceConfig{
			ID: "sim", Platform: PlatformIOS, Type: DeviceTypeSimulator, Serial: "SIM-1",
			Cleanup: &CleanupConfig{Mode: string(mode)},
		},
		symbols: filepath.Join(data, "Library", "Caches", "com.apple.coresymbolicationd", "data"),
		posters: filepath.Join(data, "Library", "Application Support", "PRBPosterExtensionDataStore", "61", "store.sqlite3"),
		app:     filepath.Join(data, "Containers", "Bundle", "app"),
		state:   "Booted",
	}
	for _, file := range []string{f.symbols, f.posters, f.app} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Sparse: the size counts, the disk is not filled.
	if err := os.Truncate(f.symbols, symbolBytes); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *trimFixture) backend() iosBackend {
	return iosBackend{runner: runnerFunc(func(_ context.Context, name string, args ...string) (string, error) {
		call := name + " " + strings.Join(args, " ")
		f.calls = append(f.calls, call)
		if f.onCall != nil {
			f.onCall(call)
		}
		if strings.HasPrefix(call, "xcrun simctl list ") {
			return `{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-2":[{"udid":"SIM-1","state":"` +
				f.state + `","isAvailable":true}]}}`, nil
		}
		return "", nil
	})}
}

func present(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestTrimRemovesALargeSymbolCacheOnRelease(t *testing.T) {
	f := newTrimFixture(t, CleanupTrim, 4<<30)
	f.onCall = func(string) {
		if !present(f.symbols) {
			t.Error("the daemon has the cache mapped, so it must stop before the file goes")
		}
	}

	if err := f.backend().cleanup(context.Background(), Config{}, f.device, ioDiscard{}); err != nil {
		t.Fatal(err)
	}

	if present(filepath.Dir(f.symbols)) {
		t.Error("a 4 GB symbol cache must go")
	}
	if !present(f.posters) || !present(f.app) {
		t.Error("the open poster store and the installed app must stay on a running simulator")
	}
	want := "xcrun simctl spawn SIM-1 launchctl kill SIGKILL user/foreground/com.apple.coresymbolicationd"
	if got := strings.Join(f.calls, "\n"); got != want {
		t.Errorf("trim must stop the symbol daemon and touch nothing else; calls:\n%s", got)
	}
}

func TestTrimLeavesASmallSymbolCacheForTheNextRun(t *testing.T) {
	f := newTrimFixture(t, CleanupTrim, 4<<30-1)

	if err := f.backend().cleanup(context.Background(), Config{}, f.device, ioDiscard{}); err != nil {
		t.Fatal(err)
	}

	if !present(f.symbols) || len(f.calls) != 0 {
		t.Errorf("a cache under 4 GB must stay and its daemon keep running; calls: %v", f.calls)
	}
}

func TestTrimNeverHoldsTheLeaseOverACacheItCannotDelete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newTrimFixture(t, CleanupTrim, 4<<30)
	caches := filepath.Dir(filepath.Dir(f.symbols))
	if err := os.Chmod(caches, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(caches, 0o755) })
	var stderr bytes.Buffer

	if err := f.backend().cleanup(context.Background(), Config{}, f.device, &stderr); err != nil {
		t.Fatalf("a failed delete must not fail the release: %v", err)
	}
	if !strings.Contains(stderr.String(), "sim symbol cache:") {
		t.Errorf("a failed delete must be reported, got %q", stderr.String())
	}
}

func TestThePosterStoreGoesWhileTheSimulatorIsDown(t *testing.T) {
	boots := map[string]func(iosBackend, DeviceConfig) error{
		"recycle": func(b iosBackend, d DeviceConfig) error {
			return b.recycle(context.Background(), Config{}, d, ioDiscard{})
		},
		"repair": func(b iosBackend, d DeviceConfig) error { return b.repair(context.Background(), Config{}, d) },
	}
	tests := []struct {
		name  string
		mode  CleanupMode
		state string
		stays bool
	}{
		{"shut down", CleanupTrim, "Shutdown", false},
		{"still running", CleanupTrim, "Booted", true},
		{"still shutting down", CleanupTrim, "Shutting Down", true},
		{"another cleanup mode", CleanupNone, "Shutdown", true},
	}
	for path, boot := range boots {
		for _, test := range tests {
			t.Run(path+"/"+test.name, func(t *testing.T) {
				f := newTrimFixture(t, test.mode, 1)
				f.state = test.state
				booted, atBoot := false, false
				f.onCall = func(call string) {
					if strings.Contains(call, "bootstatus") {
						booted, atBoot = true, present(f.posters)
					}
				}

				if err := boot(f.backend(), f.device); err != nil {
					t.Fatal(err)
				}

				if !booted {
					t.Fatal("the simulator was never booted")
				}
				if atBoot != test.stays {
					t.Errorf("poster store present at boot = %v, want %v", atBoot, test.stays)
				}
				if !present(f.app) {
					t.Error("the installed app must survive")
				}
			})
		}
	}
}

func TestTrimRefusesAUDIDThatIsAPath(t *testing.T) {
	for _, serial := range []string{"", ".", "..", "../SIM-1", "SIM-1/data"} {
		if path, err := simulatorDataPath(serial, simulatorSymbolCache); err == nil {
			t.Errorf("UDID %q gave %s, want an error", serial, path)
		}
	}
}

// Trim leaves the device booted, so it wears out like one in mode none.
func TestATrimmedSimulatorStillRebootsAtItsThreshold(t *testing.T) {
	var calls []string
	t.Setenv("HOME", t.TempDir())
	device := DeviceConfig{
		ID: "sim", Platform: PlatformIOS, Type: DeviceTypeSimulator, Serial: "SIM-1",
		Cleanup: &CleanupConfig{Mode: string(CleanupTrim), RecycleAfter: intPtr(1)},
	}
	app, rt := newRecycleRuntime(t, device, &calls)

	app.maintainAfterRelease(context.Background(), rt, device)

	if !strings.Contains(strings.Join(calls, "\n"), "bootstatus SIM-1") {
		t.Fatalf("expected a reboot at the threshold, got %v", calls)
	}
}
