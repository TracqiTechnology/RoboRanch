package roboranch

import (
	"context"
	"fmt"
	"os"
	"time"
)

func (a *App) cmdPreparePool(args []string) error {
	fs := newFlagSet("prepare-pool", a.stderr)
	label := fs.String("label", "", "required fixed pool label")
	wait := fs.Duration("wait", 2*time.Hour, "deadline to acquire the maintenance window and prepare the pool")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *label == "" || *wait <= 0 || fs.NArg() != 0 {
		return fmt.Errorf("prepare-pool requires --label and a positive wait duration")
	}
	rt, err := a.load()
	if err != nil {
		return err
	}
	members := filterDevices(rt.config.Devices, PlatformIOS, DeviceTypeSimulator, "", []string{*label})
	if !rt.config.Limits.IOSSimulators.PrebootedOnly || len(members) == 0 {
		return fmt.Errorf("prepare-pool requires matching prebooted-only iOS simulators")
	}
	if limit := rt.config.iosSimulatorMaxBooted(); limit > 0 && len(members) > limit {
		return fmt.Errorf("%d designated members exceed the boot cap of %d", len(members), limit)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *wait)
	defer cancel()
	if err := a.preparePool(ctx, rt, members); err != nil {
		return commandError{code: exitUnhealthy, err: err}
	}
	fmt.Fprintf(a.stdout, "%d fixed iOS pool members are healthy\n", len(members))
	return nil
}

func (a *App) preparePool(ctx context.Context, rt *runtimeState, members []DeviceConfig) error {
	const lock = "ios-simulator-capacity"
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	for {
		claimed, err := rt.store.claimOperation(lock, os.Getpid())
		if err != nil {
			return err
		}
		if claimed {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
	}
	defer rt.store.clearOperation(lock)

	// A healthy pool needs no maintenance, even while its devices are leased.
	needsRepair := false
	for _, device := range members {
		if !rt.backends.ios.health(ctx, device).healthy {
			needsRepair = true
			break
		}
	}
	if !needsRepair {
		return nil
	}
	fmt.Fprintln(a.stderr, "roboranch: waiting for active simulator leases to drain")
	for id := rt.leasedSimulator(); id != ""; id = rt.leasedSimulator() {
		// A crashed local holder cannot release its lease. Use the broker's
		// normal cleanup path, with the existing under-lock ownership check.
		device, _ := findDevice(rt.config.Devices, id)
		status := a.leaseStatus(rt, device)
		if status.HolderAlive != nil && !*status.HolderAlive {
			if n, _ := a.reapStaleDevice(ctx, rt, id, nil); n > 0 {
				continue
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
	}
	for _, device := range members {
		if err := ctx.Err(); err != nil {
			return err
		}
		if rt.backends.ios.health(ctx, device).healthy {
			continue
		}
		fmt.Fprintf(a.stderr, "roboranch: preparing %s\n", device.ID)
		err := rt.maintainIdleSimulator(ctx, device, func() error { return rt.backends.ios.repair(ctx, rt.config, device) })
		if err != nil {
			return err
		}
	}
	// A later boot can affect an earlier member. Verify the entire pool together.
	for _, device := range members {
		if health := rt.backends.ios.health(ctx, device); !health.healthy {
			return fmt.Errorf("%s failed final health check: %s", device.ID, health.reason)
		}
	}
	return nil
}
