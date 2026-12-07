package roboranch

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type LeaseStore struct {
	stateDir  string
	locksDir  string
	usedDir   string
	cyclesDir string
	hostname  string
}

type staleLease struct {
	ID     string
	Reason string
}

func newLeaseStore(stateDir string) (*LeaseStore, error) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	store := &LeaseStore{
		stateDir:  stateDir,
		locksDir:  filepath.Join(stateDir, "locks"),
		usedDir:   filepath.Join(stateDir, "last-used"),
		cyclesDir: filepath.Join(stateDir, "cycles"),
		hostname:  host,
	}
	if err := os.MkdirAll(store.locksDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "logs"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(store.usedDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(store.cyclesDir, 0o755); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *LeaseStore) lockPath(id string) string {
	return filepath.Join(s.locksDir, id+".lock")
}

func (s *LeaseStore) leasePath(id string) string {
	return filepath.Join(s.locksDir, id+".lease.json")
}

func (s *LeaseStore) cleanupPath(id string) string {
	return filepath.Join(s.locksDir, id+".cleanup")
}

func (s *LeaseStore) operationPath(name string) string {
	return filepath.Join(s.locksDir, "."+name+".operation")
}

func (s *LeaseStore) usedPath(id string) string {
	return filepath.Join(s.usedDir, id+".used")
}

func (s *LeaseStore) cyclesPath(id string) string {
	return filepath.Join(s.cyclesDir, id+".count")
}

// recordCycle counts one completed lease for a device and returns the running
// total. An unreadable or corrupt count starts again from zero rather than
// failing a release: the counter is hygiene, not bookkeeping anyone depends on.
func (s *LeaseStore) recordCycle(id string) int {
	count := 0
	if data, err := os.ReadFile(s.cyclesPath(id)); err == nil {
		if parsed, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && parsed > 0 {
			count = parsed
		}
	}
	count++
	_ = os.WriteFile(s.cyclesPath(id), []byte(strconv.Itoa(count)+"\n"), 0o644)
	return count
}

// resetCycles forgets a device's count, after the reboot that earned it.
func (s *LeaseStore) resetCycles(id string) {
	_ = os.Remove(s.cyclesPath(id))
}

func (s *LeaseStore) acquire(device DeviceConfig, holderPID int, ttl time.Duration) (*Lease, bool, error) {
	unlock, ok, err := s.claimLifecycle(device.ID)
	if err != nil || !ok {
		return nil, false, err
	}
	defer unlock()
	return s.acquireLocked(device, holderPID, ttl)
}

// Caller holds the lifecycle lock, including any device preparation.
func (s *LeaseStore) acquireLocked(device DeviceConfig, holderPID int, ttl time.Duration) (*Lease, bool, error) {
	lock := s.lockPath(device.ID)
	if ok, err := s.createLock(lock, holderPID); err != nil {
		return nil, false, err
	} else if !ok {
		return nil, false, nil
	}
	now := time.Now().UTC()
	lease := &Lease{
		LeaseID:    newLeaseID(),
		ID:         device.ID,
		Platform:   device.Platform,
		Serial:     device.Serial,
		Type:       device.Type,
		HolderPID:  holderPID,
		Hostname:   s.hostname,
		AcquiredAt: now,
		ExpiresAt:  now.Add(ttl),
	}
	if err := writeJSONAtomic(s.leasePath(device.ID), lease, 0o644); err != nil {
		_ = os.Remove(lock)
		return nil, false, err
	}
	if err := s.audit(lease, "acquired", ""); err != nil {
		_ = s.forceRelease(device.ID)
		return nil, false, err
	}
	_ = os.WriteFile(s.usedPath(device.ID), []byte(now.Format(time.RFC3339Nano)+"\n"), 0o644)
	return lease, true, nil
}

// A stable inode and a kernel lock avoid stale-PID unlink races. Never remove
// these files: an already-open waiter must lock the same inode as new callers.
// Acquisition, release, and GC all hold this lock while changing a device.
func (s *LeaseStore) claimLifecycle(id string) (func(), bool, error) {
	file, err := os.OpenFile(filepath.Join(s.locksDir, "."+id+".lifecycle"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() { _ = file.Close() }, true, nil
}

// Audit records contain an irreversible lease fingerprint, never a release token.
// Each append is serialized across processes and synced before returning.
func (s *LeaseStore) audit(lease *Lease, event, reason string) error {
	if lease == nil {
		return fmt.Errorf("cannot audit missing lease")
	}
	record := struct {
		Timestamp        time.Time `json:"timestamp"`
		Event            string    `json:"event"`
		Device           string    `json:"device"`
		Serial           string    `json:"serial"`
		LeaseFingerprint string    `json:"leaseFingerprint"`
		ActorPID         int       `json:"actorPid"`
		ActorHost        string    `json:"actorHost"`
		HolderPID        int       `json:"holderPid"`
		ExpiresAt        time.Time `json:"expiresAt"`
		Reason           string    `json:"reason,omitempty"`
	}{time.Now().UTC(), event, lease.ID, lease.Serial,
		fmt.Sprintf("%x", sha256.Sum256([]byte(lease.LeaseID))), os.Getpid(), s.hostname,
		lease.HolderPID, lease.ExpiresAt, reason}
	file, err := os.OpenFile(filepath.Join(s.stateDir, "logs", "leases.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if err := json.NewEncoder(file).Encode(record); err != nil {
		return err
	}
	return file.Sync()
}

func (s *LeaseStore) createLock(path string, holderPID int) (bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	defer file.Close()
	_, err = fmt.Fprintf(file, "%d\n", holderPID)
	return err == nil, err
}

func (s *LeaseStore) claimCleanup(id string, holderPID int) (bool, error) {
	return s.claimTransientLock(s.cleanupPath(id), holderPID)
}

func (s *LeaseStore) claimOperation(name string, holderPID int) (bool, error) {
	return s.claimTransientLock(s.operationPath(name), holderPID)
}

// How long a transient lock may sit without a readable pid before it is treated
// as abandoned. The window between creating the file and writing the pid is
// microseconds; this is far beyond it.
const unparseableLockGrace = 30 * time.Second

func (s *LeaseStore) claimTransientLock(path string, holderPID int) (bool, error) {
	ok, err := s.createLock(path, holderPID)
	if err != nil || ok {
		return ok, err
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		return false, nil
	}
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
	if parseErr != nil {
		// createLock creates the file and then writes the pid, so a claimant killed
		// between the two leaves a lock with no pid that no liveness check can ever
		// clear. Treating that as held wedged every iOS checkout for 21 hours. A file
		// this young may still be mid-write by a live claimant; an old one is abandoned.
		info, statErr := os.Stat(path)
		if statErr != nil || time.Since(info.ModTime()) < unparseableLockGrace {
			return false, nil
		}
	} else if processAlive(pid) {
		return false, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return s.createLock(path, holderPID)
}

func (s *LeaseStore) clearCleanup(id string) {
	_ = os.Remove(s.cleanupPath(id))
}

func (s *LeaseStore) clearOperation(name string) {
	_ = os.Remove(s.operationPath(name))
}

func (s *LeaseStore) stale(id string, now time.Time) (bool, string) {
	lease, err := s.readLease(id)
	if err != nil {
		return true, "no lease metadata"
	}
	if lease.ExpiresAt.Before(now.UTC()) {
		return true, "expired"
	}
	// A lease already on disk can carry a holder that cannot be one — init, most often, from
	// a caller that wanted TTL-only semantics and reached for pid 1 to get them. Treat it as
	// untracked rather than as permanently alive, so the lease is bounded by its TTL instead
	// of by a liveness check that can never fail.
	if isHolderPID(lease.HolderPID) && lease.HolderPID > 0 &&
		lease.Hostname == s.hostname && !processAlive(lease.HolderPID) {
		return true, fmt.Sprintf("pid %d dead", lease.HolderPID)
	}
	return false, ""
}

func (s *LeaseStore) readLease(id string) (*Lease, error) {
	data, err := os.ReadFile(s.leasePath(id))
	if err != nil {
		return nil, err
	}
	var lease Lease
	if err := json.Unmarshal(data, &lease); err != nil {
		return nil, err
	}
	return &lease, nil
}

func (s *LeaseStore) release(id string, expectedLease string) error {
	unlock, ok, err := s.claimLifecycle(id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("device operation already in progress for %s", id)
	}
	defer unlock()
	if err := s.validateRelease(id, expectedLease); err != nil {
		return err
	}
	return s.forceRelease(id)
}

func (s *LeaseStore) validateRelease(id string, expectedLease string) error {
	if !s.locked(id) {
		return fmt.Errorf("%s is not leased", id)
	}
	lease, err := s.readLease(id)
	if err != nil {
		if expectedLease == "" {
			return nil
		}
		return err
	}
	if expectedLease != "" && lease.LeaseID != expectedLease {
		return fmt.Errorf("lease mismatch for %s", id)
	}
	return nil
}

func (s *LeaseStore) forceRelease(id string) error {
	leaseErr := os.Remove(s.leasePath(id))
	if leaseErr != nil && !errors.Is(leaseErr, os.ErrNotExist) {
		return leaseErr
	}
	lockErr := os.Remove(s.lockPath(id))
	if lockErr != nil && !errors.Is(lockErr, os.ErrNotExist) {
		return lockErr
	}
	return nil
}

func (s *LeaseStore) locked(id string) bool {
	_, err := os.Stat(s.lockPath(id))
	return err == nil
}

func (s *LeaseStore) lastUsed(id string) time.Time {
	data, err := os.ReadFile(s.usedPath(id))
	if err == nil {
		if t, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data))); parseErr == nil {
			return t
		}
	}
	info, err := os.Stat(s.usedPath(id))
	if err == nil {
		return info.ModTime()
	}
	return time.Time{}
}

func (s *LeaseStore) orderByLastUsed(devices []DeviceConfig) {
	sort.SliceStable(devices, func(i, j int) bool {
		left := s.lastUsed(devices[i].ID)
		right := s.lastUsed(devices[j].ID)
		if left.Equal(right) {
			return devices[i].ID < devices[j].ID
		}
		if left.IsZero() {
			return true
		}
		if right.IsZero() {
			return false
		}
		return left.Before(right)
	})
}

// preferPhysical moves physical devices ahead of emulators and simulators, keeping the
// least-recently-used order within each group. A phone brings its own CPU, while every
// emulator shares the host's, so a checkout that accepts either takes a free phone first.
func preferPhysical(devices []DeviceConfig) {
	sort.SliceStable(devices, func(i, j int) bool {
		return devices[i].Type == DeviceTypePhysical && devices[j].Type != DeviceTypePhysical
	})
}

func (s *LeaseStore) staleLeases(now time.Time) []staleLease {
	entries, err := os.ReadDir(s.locksDir)
	if err != nil {
		return nil
	}
	var staleEntries []staleLease
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".lock") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".lock")
		if stale, reason := s.stale(id, now); stale {
			staleEntries = append(staleEntries, staleLease{ID: id, Reason: reason})
		}
	}
	return staleEntries
}

func writeJSONAtomic(path string, value any, perm os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func newLeaseID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(b[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

// isHolderPID reports whether a pid could be the process that took a lease.
//
// 0 is the documented "untracked" value. 1 is init: it is always alive, so accepting it as a
// holder turns the liveness check into a permanent yes. Negative values are not pids.
func isHolderPID(pid int) bool {
	return pid == 0 || pid > 1
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	cmd := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "pid=")
	return cmd.Run() == nil
}
