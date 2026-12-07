package roboranch

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Device metadata is a small string->string map carried from pool.json to
// whoever leases the device: in checkout/status/list JSON, and as
// ROBORANCH_META_* variables under with-lease. QA test accounts are bound to
// devices this way, so a suite that holds a device's lease is the only one
// using the accounts bound to it.

const (
	metadataEnvironmentPrefix = "ROBORANCH_META_"
	metadataMaxValueLength    = 512
)

var metadataKeyPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)

// metadataEnvironmentName is the variable a metadata key is exported as: the
// key upper-cased, anything that is not a letter or digit turned into "_".
func metadataEnvironmentName(key string) string {
	var name strings.Builder
	name.WriteString(metadataEnvironmentPrefix)
	for _, r := range strings.ToUpper(key) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			name.WriteRune(r)
		} else {
			name.WriteByte('_')
		}
	}
	return name.String()
}

// metadataEnvironment is the device's metadata as NAME=value entries, in key
// order so the environment is the same on every run.
func metadataEnvironment(device DeviceConfig) []string {
	environment := make([]string, 0, len(device.Metadata))
	for _, key := range sortedMetadataKeys(device.Metadata) {
		environment = append(environment, metadataEnvironmentName(key)+"="+device.Metadata[key])
	}
	return environment
}

// cloneMetadata copies the map so no reported status or result aliases the
// config, and returns nil for none so omitempty drops the field.
func cloneMetadata(metadata map[string]string) map[string]string {
	if len(metadata) == 0 {
		return nil
	}
	clone := make(map[string]string, len(metadata))
	for key, value := range metadata {
		clone[key] = value
	}
	return clone
}

func sortedMetadataKeys(metadata map[string]string) []string {
	keys := make([]string, 0, len(metadata))
	for key := range metadata {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// validateDeviceMetadata checks one device's metadata on its own. Error text
// names keys but never values: a value may be a credential, and config errors
// end up in logs.
func validateDeviceMetadata(deviceID string, metadata map[string]string) error {
	exportedAs := map[string]string{}
	for _, key := range sortedMetadataKeys(metadata) {
		value := metadata[key]
		if !metadataKeyPattern.MatchString(key) {
			return fmt.Errorf("device %q metadata key %q must match %s", deviceID, key, metadataKeyPattern)
		}
		switch {
		case value == "":
			return fmt.Errorf("device %q metadata %q value must not be empty", deviceID, key)
		case utf8.RuneCountInString(value) > metadataMaxValueLength:
			return fmt.Errorf("device %q metadata %q value must be at most %d characters", deviceID, key, metadataMaxValueLength)
		case strings.ContainsAny(value, "\r\n\x00"):
			return fmt.Errorf("device %q metadata %q value must not contain newlines or NUL", deviceID, key)
		}
		name := metadataEnvironmentName(key)
		if other, taken := exportedAs[name]; taken {
			return fmt.Errorf("device %q metadata keys %q and %q would both be exported as %s", deviceID, other, key, name)
		}
		exportedAs[name] = key
	}
	return nil
}

// validateMetadataUniqueness rejects one value under one key on two devices of
// a config. The point of metadata is binding an account to a single device, so
// the same account on two of them lets two suites run as it at once.
// Uniqueness across hosts is not checked: each host has its own pool.json.
func validateMetadataUniqueness(devices []DeviceConfig) error {
	owner := map[string]map[string]string{} // key -> value -> device id
	for _, device := range devices {
		for _, key := range sortedMetadataKeys(device.Metadata) {
			value := device.Metadata[key]
			if owner[key] == nil {
				owner[key] = map[string]string{}
			}
			if first, taken := owner[key][value]; taken {
				return fmt.Errorf("metadata %q has the same value on devices %q and %q; give each device its own", key, first, device.ID)
			}
			owner[key][value] = device.ID
		}
	}
	return nil
}

// environmentWithoutPrefix drops every entry whose name starts with prefix.
func environmentWithoutPrefix(environment []string, prefix string) []string {
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		if !strings.HasPrefix(entry, prefix) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}
