package roboranch

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// Per-device metadata: a pool.json device may carry string->string pairs, and
// whoever holds the lease reads them back. QA test accounts are bound to
// devices this way, so a suite that leases a device is the only one using the
// accounts bound to it.

var qaMetadata = map[string]string{
	"qa.billfold.member":    "tracqi.qa+11@tracqi.com",
	"qa.billfold.firmOwner": "tracqi.qa+12@tracqi.com",
}

func metadataConfig(devices ...DeviceConfig) Config {
	return Config{Version: 1, Devices: devices}
}

func androidDevice(id string, metadata map[string]string) DeviceConfig {
	return DeviceConfig{ID: id, Type: DeviceTypeEmulator, Serial: "serial-" + id, Metadata: metadata}
}

func TestConfigParsesDeviceMetadataFromJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	raw := `{"version": 1, "stateDir": "` + t.TempDir() + `", "devices": [
		{"id": "a", "type": "emulator", "serial": "emulator-5554",
		 "metadata": {"qa.billfold.member": "tracqi.qa+11@tracqi.com", "qa.billfold.firmOwner": "tracqi.qa+12@tracqi.com"}},
		{"id": "b", "type": "emulator", "serial": "emulator-5556"}
	]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Devices[0].Metadata, qaMetadata) {
		t.Fatalf("metadata = %#v, want %#v", cfg.Devices[0].Metadata, qaMetadata)
	}
	if len(cfg.Devices[1].Metadata) != 0 {
		t.Fatalf("device without metadata got %#v", cfg.Devices[1].Metadata)
	}
}

func TestConfigRejectsMetadataWithNonStringValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	raw := `{"version": 1, "devices": [{"id": "a", "type": "emulator", "serial": "s", "metadata": {"qa.slot": 11}}]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadConfig(path); err == nil {
		t.Fatal("expected a numeric metadata value to be rejected")
	}
}

func TestConfigAcceptsMetadataAtTheLimits(t *testing.T) {
	cfg := metadataConfig(androidDevice("a", map[string]string{
		"A" + strings.Repeat("b", 63): strings.Repeat("v", 512), // 64-char key, 512-char value
		"qa.billfold.member_1-x":      "tracqi.qa+11@tracqi.com",
	}))
	if err := cfg.applyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigRejectsInvalidMetadata(t *testing.T) {
	for _, test := range []struct {
		name  string
		pairs map[string]string
		match string
	}{
		{"empty key", map[string]string{"": "v"}, "key"},
		{"key starts with digit", map[string]string{"1qa": "v"}, "key"},
		{"key starts with dot", map[string]string{".qa": "v"}, "key"},
		{"key starts with underscore", map[string]string{"_qa": "v"}, "key"},
		{"key has space", map[string]string{"qa member": "v"}, "key"},
		{"key has slash", map[string]string{"qa/member": "v"}, "key"},
		{"key has equals", map[string]string{"qa=member": "v"}, "key"},
		{"key is not ascii", map[string]string{"qa.\u00e9": "v"}, "key"},
		{"key too long", map[string]string{"a" + strings.Repeat("b", 64): "v"}, "key"},
		{"empty value", map[string]string{"qa.member": ""}, "value"},
		{"value too long", map[string]string{"qa.member": strings.Repeat("v", 513)}, "value"},
		{"value with newline", map[string]string{"qa.member": "a\nb"}, "value"},
		{"value with carriage return", map[string]string{"qa.member": "a\rb"}, "value"},
		{"value with NUL", map[string]string{"qa.member": "a\x00b"}, "value"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := metadataConfig(androidDevice("dev-1", test.pairs))
			err := cfg.applyDefaultsAndValidate()
			if err == nil {
				t.Fatalf("expected an error for %#v", test.pairs)
			}
			for _, want := range []string{"metadata", test.match, `"dev-1"`} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

func TestConfigRejectsMetadataKeysThatShareAnEnvironmentName(t *testing.T) {
	// Both would export ROBORANCH_META_QA_MEMBER; one would silently win.
	cfg := metadataConfig(androidDevice("dev-1", map[string]string{
		"qa.member": "one@example.com",
		"qa-member": "two@example.com",
	}))
	err := cfg.applyDefaultsAndValidate()
	if err == nil {
		t.Fatal("expected keys that map to one environment variable to be rejected")
	}
	for _, want := range []string{`"dev-1"`, "qa.member", "qa-member", "ROBORANCH_META_QA_MEMBER"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

func TestConfigRejectsOneMetadataValueOnTwoDevices(t *testing.T) {
	cfg := metadataConfig(
		androidDevice("dev-1", map[string]string{"qa.billfold.member": "tracqi.qa+11@tracqi.com"}),
		androidDevice("dev-2", nil),
		androidDevice("dev-3", map[string]string{"qa.billfold.member": "tracqi.qa+11@tracqi.com"}),
	)
	err := cfg.applyDefaultsAndValidate()
	if err == nil {
		t.Fatal("expected one account bound to two devices to be rejected")
	}
	for _, want := range []string{`"dev-1"`, `"dev-3"`, "qa.billfold.member"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "tracqi.qa+11") {
		t.Fatalf("error leaks the metadata value: %q", err)
	}
}

func TestConfigAllowsSharedValuesAcrossDifferentKeysAndDistinctValuesPerKey(t *testing.T) {
	cfg := metadataConfig(
		androidDevice("dev-1", map[string]string{
			"qa.billfold.member": "tracqi.qa+11@tracqi.com",
			"qa.region":          "us",
		}),
		androidDevice("dev-2", map[string]string{
			"qa.billfold.member": "tracqi.qa+21@tracqi.com",
			"qa.region":          "eu",
			// The same value as dev-1's member, under another key: not a clash.
			"qa.billfold.firmOwner": "tracqi.qa+11@tracqi.com",
		}),
	)
	if err := cfg.applyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}
}

func TestMetadataEnvironmentName(t *testing.T) {
	for key, want := range map[string]string{
		"qa.billfold.member":    "ROBORANCH_META_QA_BILLFOLD_MEMBER",
		"qa.billfold.firmOwner": "ROBORANCH_META_QA_BILLFOLD_FIRMOWNER",
		"qa-billfold_x":         "ROBORANCH_META_QA_BILLFOLD_X",
		"A":                     "ROBORANCH_META_A",
	} {
		if got := metadataEnvironmentName(key); got != want {
			t.Errorf("metadataEnvironmentName(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestMetadataEnvironmentIsSortedAndComplete(t *testing.T) {
	got := metadataEnvironment(DeviceConfig{Metadata: qaMetadata})
	want := []string{
		"ROBORANCH_META_QA_BILLFOLD_FIRMOWNER=tracqi.qa+12@tracqi.com",
		"ROBORANCH_META_QA_BILLFOLD_MEMBER=tracqi.qa+11@tracqi.com",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("metadataEnvironment = %#v, want %#v", got, want)
	}
	if env := metadataEnvironment(DeviceConfig{}); len(env) != 0 {
		t.Fatalf("device without metadata exported %#v", env)
	}
}

// leasePoolWithMetadata is leaseTestPool with metadata written onto devices.
func leasePoolWithMetadata(t *testing.T, byDevice map[string]map[string]string) (string, string) {
	t.Helper()
	config, state := leaseTestPool(t)
	cfg, _, err := LoadConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	for i := range cfg.Devices {
		cfg.Devices[i].Metadata = byDevice[cfg.Devices[i].ID]
	}
	if err := writeJSONAtomic(config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	return config, state
}

func runCLI(t *testing.T, config string, args ...string) []byte {
	t.Helper()
	cmd := leaseTestCommand(config, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("roboranch %s: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, out, stderr.String())
	}
	return out
}

func decodeObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, raw)
	}
	return object
}

func sortedKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func TestCheckoutJSONCarriesMetadata(t *testing.T) {
	config, _ := leasePoolWithMetadata(t, map[string]map[string]string{"test-1": qaMetadata})
	out := runCLI(t, config, "checkout", "--serial", "synthetic-1", "--ttl", "5m", "--json")
	object := decodeObject(t, out)

	metadata, ok := object["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("checkout JSON has no metadata object: %s", out)
	}
	if len(metadata) != len(qaMetadata) {
		t.Fatalf("metadata = %#v, want %#v", metadata, qaMetadata)
	}
	for key, want := range qaMetadata {
		if metadata[key] != want {
			t.Fatalf("metadata[%q] = %v, want %q", key, metadata[key], want)
		}
	}

	// Every field a current parser reads is still there, with the same shape.
	var result CheckoutResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatal(err)
	}
	if result.ID != "test-1" || result.Serial != "synthetic-1" || result.Lease == "" ||
		result.Platform != PlatformAndroid || result.Type != DeviceTypeEmulator || result.ExpiresAt.IsZero() {
		t.Fatalf("existing checkout fields changed: %#v", result)
	}
	if !reflect.DeepEqual(result.Metadata, qaMetadata) {
		t.Fatalf("decoded metadata = %#v", result.Metadata)
	}
}

func TestCheckoutJSONWithoutMetadataKeepsItsExactShape(t *testing.T) {
	config, _ := leasePoolWithMetadata(t, map[string]map[string]string{"test-1": qaMetadata})
	out := runCLI(t, config, "checkout", "--serial", "synthetic-2", "--ttl", "5m", "--json")
	got := sortedKeys(decodeObject(t, out))
	want := []string{"expiresAt", "id", "lease", "platform", "serial", "type"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("checkout JSON keys = %v, want exactly %v (no metadata for a device without any)", got, want)
	}
}

func TestStatusJSONCarriesMetadata(t *testing.T) {
	config, _ := leasePoolWithMetadata(t, map[string]map[string]string{"test-1": qaMetadata})
	leased := runCLI(t, config, "checkout", "--serial", "synthetic-1", "--ttl", "5m", "--json")
	var lease CheckoutResult
	if err := json.Unmarshal(leased, &lease); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"status", "--id", "test-1", "--json"},
		{"status", "--id", "test-1", "--json", "--lease-only"},
	} {
		out := runCLI(t, config, args...)
		var status DeviceStatus
		if err := json.Unmarshal(out, &status); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(status.Metadata, qaMetadata) {
			t.Fatalf("%v: metadata = %#v, want %#v\n%s", args, status.Metadata, qaMetadata, out)
		}
		if !status.Locked || status.Lease == nil || status.Lease.LeaseID != lease.Lease {
			t.Fatalf("%v: lease fields changed: %s", args, out)
		}
	}

	// A device without metadata keeps its old status shape.
	out := runCLI(t, config, "status", "--id", "test-2", "--json", "--lease-only")
	if _, present := decodeObject(t, out)["metadata"]; present {
		t.Fatalf("status for a device without metadata gained a metadata field: %s", out)
	}
}

func TestListJSONCarriesMetadata(t *testing.T) {
	config, _ := leasePoolWithMetadata(t, map[string]map[string]string{"test-1": qaMetadata})
	out := runCLI(t, config, "list", "--json")
	var listing struct {
		Devices []DeviceStatus `json:"devices"`
	}
	if err := json.Unmarshal(out, &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Devices) != 2 {
		t.Fatalf("list returned %d devices: %s", len(listing.Devices), out)
	}
	for _, device := range listing.Devices {
		switch device.ID {
		case "test-1":
			if !reflect.DeepEqual(device.Metadata, qaMetadata) {
				t.Fatalf("test-1 metadata = %#v", device.Metadata)
			}
		case "test-2":
			if len(device.Metadata) != 0 {
				t.Fatalf("test-2 metadata = %#v", device.Metadata)
			}
		}
	}
}

func TestWithLeaseExportsMetadataAsEnvironment(t *testing.T) {
	config, _ := leasePoolWithMetadata(t, map[string]map[string]string{"test-1": qaMetadata})
	cmd := leaseTestCommand(config, "with-lease", "--serial", "synthetic-1", "--ttl", "5m", "--", "env")
	// A leftover from an enclosing lease must not survive into this one.
	cmd.Env = append(cmd.Env, "ROBORANCH_META_STALE_ACCOUNT=leaked@example.com")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("with-lease: %v\n%s", err, stderr.String())
	}
	env := string(out)
	for _, want := range []string{
		"ROBORANCH_META_QA_BILLFOLD_MEMBER=tracqi.qa+11@tracqi.com\n",
		"ROBORANCH_META_QA_BILLFOLD_FIRMOWNER=tracqi.qa+12@tracqi.com\n",
		"ROBORANCH_DEVICE_ID=test-1\n",
		"ANDROID_SERIAL=synthetic-1\n",
	} {
		if !strings.Contains(env, want) {
			t.Errorf("child environment is missing %q", strings.TrimSpace(want))
		}
	}
	if strings.Contains(env, "ROBORANCH_META_STALE_ACCOUNT") {
		t.Errorf("inherited ROBORANCH_META_ variable leaked into the lease:\n%s", env)
	}
}

func TestWithLeaseExportsNoMetadataForADeviceWithout(t *testing.T) {
	config, _ := leasePoolWithMetadata(t, map[string]map[string]string{"test-1": qaMetadata})
	cmd := leaseTestCommand(config, "with-lease", "--serial", "synthetic-2", "--ttl", "5m", "--", "env")
	// Test 1's accounts, inherited from an enclosing lease, must not reach test-2's holder.
	cmd.Env = append(cmd.Env, "ROBORANCH_META_QA_BILLFOLD_MEMBER=tracqi.qa+11@tracqi.com")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "ROBORANCH_META_") {
		t.Fatalf("device without metadata inherited metadata variables:\n%s", out)
	}
}

func TestDoctorSurfacesMetadataConfigErrors(t *testing.T) {
	config, _ := leasePoolWithMetadata(t, map[string]map[string]string{
		"test-1": {"qa.billfold.member": "tracqi.qa+11@tracqi.com"},
		"test-2": {"qa.billfold.member": "tracqi.qa+11@tracqi.com"},
	})
	cmd := leaseTestCommand(config, "doctor")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("doctor passed a config that binds one account to two devices:\n%s", out)
	}
	for _, want := range []string{"config: missing or invalid", "test-1", "test-2", "qa.billfold.member"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("doctor output does not mention %q:\n%s", want, out)
		}
	}
}
