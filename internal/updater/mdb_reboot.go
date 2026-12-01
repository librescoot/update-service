package updater

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/librescoot/update-service/internal/config"
	"github.com/librescoot/update-service/internal/redis"
	"github.com/librescoot/update-service/internal/status"
)

// mdbRebootWaitLimit bounds one MDB reboot wait. It covers a DBC update that
// is still downloading when the MDB install finishes (download-max-duration
// defaults to an hour) plus its install and activation. An expired wait, like
// one that yields to a UMS claim, leaves the update pending-reboot and resumes
// at the next stand-by entry, so a stale DBC status costs at most this long
// per stand-by episode.
var mdbRebootWaitLimit = 2 * time.Hour

// errMDBRebootOwnedByUMS ends a wait without a reboot. The request stays owed:
// UMS may release its claim without rebooting, and nothing else would.
var errMDBRebootOwnedByUMS = errors.New("MDB reboot is owned by UMS")

type mdbRebootRequest struct {
	required time.Duration
	reporter *status.Reporter
}

func mdbRebootWaitReason(state redis.MDBRebootState) string {
	if state.VehicleState != "stand-by" {
		return "vehicle is not in stand-by"
	}
	// Vehicle leaves this field absent until the first DBC update lifecycle.
	if state.DBCUpdating != "" && state.DBCUpdating != "false" {
		return "DBC update lifecycle has not finished"
	}
	for _, status := range []string{state.DBCStatus, state.DBCBootStatus} {
		switch status {
		case "", "idle", "error", "staged-noop":
		default:
			return "DBC update has not reached a final outcome"
		}
	}
	if state.DashboardPower != "off" {
		return "dashboard shutdown has not finished"
	}
	return ""
}

// requestMDBReboot records the owed reboot and starts its wait in the
// background. Failures after this returns are reported to reporter.
func (u *Updater) requestMDBReboot(manual bool, reporter *status.Reporter) error {
	owner, err := u.redis.GetRebootOwner("mdb")
	if err != nil {
		return fmt.Errorf("read MDB reboot owner: %w", err)
	}
	req := mdbRebootRequest{required: 3 * time.Minute, reporter: reporter}
	if manual {
		req.required = 0
	}
	if owner == "ums" {
		u.logger.Printf("MDB reboot is owned by UMS; leaving update pending")
		u.mdbRebootMu.Lock()
		if !u.mdbRebootWaiting {
			u.mdbReboot = &req
		}
		u.mdbRebootMu.Unlock()
		return nil
	}
	if manual {
		u.logger.Printf("Preparing to reboot MDB (manually requested update). Rebooting as soon as vehicle is in 'stand-by'.")
	} else {
		u.logger.Printf("Preparing to reboot MDB. Waiting for vehicle to be in 'stand-by' state for at least %v.", req.required)
	}
	u.startMDBRebootWait(req)
	return nil
}

func (u *Updater) startMDBRebootWait(req mdbRebootRequest) {
	u.mdbRebootMu.Lock()
	defer u.mdbRebootMu.Unlock()
	if u.mdbRebootWaiting {
		u.logger.Printf("MDB reboot wait already running")
		return
	}
	u.mdbReboot = &req
	u.mdbRebootWaiting = true
	ctx, cancel := context.WithTimeout(u.ctx, mdbRebootWaitLimit)
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		defer cancel()
		u.finishMDBRebootWait(req, u.waitAndRequestMDBReboot(ctx, req.required))
	}()
}

func (u *Updater) finishMDBRebootWait(req mdbRebootRequest, err error) {
	expired := errors.Is(err, context.DeadlineExceeded) && u.ctx.Err() == nil
	owned := errors.Is(err, errMDBRebootOwnedByUMS)
	u.mdbRebootMu.Lock()
	u.mdbRebootWaiting = false
	if !expired && !owned {
		u.mdbReboot = nil
	}
	u.mdbRebootMu.Unlock()

	switch {
	case err == nil || owned || u.ctx.Err() != nil:
	case expired:
		u.logger.Printf("MDB reboot still deferred after %v; update stays pending until the next stand-by entry", mdbRebootWaitLimit)
	default:
		u.logger.Printf("Failed to trigger MDB reboot: %v", err)
		u.reportRebootFailure(req.reporter, "mdb", err)
	}
}

// resumeMDBRebootWait restarts an owed reboot whose wait expired.
func (u *Updater) resumeMDBRebootWait() {
	u.mdbRebootMu.Lock()
	req, waiting := u.mdbReboot, u.mdbRebootWaiting
	u.mdbRebootMu.Unlock()
	if req == nil || waiting {
		return
	}
	u.logger.Printf("Vehicle entered 'stand-by'; resuming the deferred MDB reboot wait")
	u.startMDBRebootWait(*req)
}

func (u *Updater) waitAndRequestMDBReboot(ctx context.Context, required time.Duration) error {
	const safetyBuffer = 5 * time.Second

	standbyStart := u.getStandbyStartTime()
	if standbyStart.IsZero() {
		u.logger.Printf("Vehicle not in 'stand-by' or no timestamp available. Monitoring for state changes.")
		return u.waitForStandby(ctx, required)
	}
	if remaining := required - time.Since(standbyStart); remaining > 0 {
		u.logger.Printf("Vehicle in 'stand-by' since %s. Sleeping for %v then rebooting.", standbyStart.Format(time.RFC3339), remaining+safetyBuffer)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(remaining + safetyBuffer):
		}
	}
	// Re-check current state from Redis before firing in case the watcher
	// missed a transition.
	currentState, err := u.redis.GetVehicleState(config.VehicleHashKey)
	if err == nil && currentState != "stand-by" {
		u.logger.Printf("Vehicle state is '%s' (standby timer stale). Waiting for stand-by.", currentState)
		u.setStandbyStartTime(time.Time{})
		return u.waitForStandby(ctx, required)
	}
	u.logger.Printf("Vehicle in 'stand-by' since %s. Checking DBC before MDB reboot.", standbyStart.Format(time.RFC3339))
	return u.triggerMDBRebootIfUnowned(ctx, required)
}

// waitForStandby waits until the vehicle has been in stand-by for at least
// requiredDuration, then triggers a reboot. The permanent monitorVehicleState
// watcher keeps standbyStartTime current, so this just polls that value.
func (u *Updater) waitForStandby(ctx context.Context, requiredDuration time.Duration) error {
	if requiredDuration > 0 {
		u.logger.Printf("Waiting for vehicle to be in 'stand-by' for %v before rebooting", requiredDuration)
	} else {
		u.logger.Printf("Waiting for vehicle to enter 'stand-by' before rebooting")
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			standbyStart := u.getStandbyStartTime()
			if standbyStart.IsZero() {
				// A missed stand-by edge (no keyspace event, or stand-by before
				// the watcher synced) would otherwise leave this waiting forever.
				currentState, stateTs, err := u.redis.GetVehicleStateWithTimestamp(config.VehicleHashKey)
				if err != nil || currentState != "stand-by" {
					continue
				}
				if stateTs.IsZero() {
					stateTs = time.Now()
				}
				u.setStandbyStartTime(stateTs)
				u.logger.Printf("Vehicle in 'stand-by' since %s (seeded from poll)", stateTs.Format(time.RFC3339))
				standbyStart = stateTs
			}

			durationInStandby := time.Since(standbyStart)
			if durationInStandby < requiredDuration {
				continue
			}

			currentState, _ := u.redis.GetVehicleState(config.VehicleHashKey)
			if currentState != "stand-by" {
				u.logger.Printf("Vehicle state is '%s' (expected stand-by). Resetting.", currentState)
				u.setStandbyStartTime(time.Time{})
				continue
			}

			u.logger.Printf("Vehicle in 'stand-by' for %v (since %s). Checking DBC before MDB reboot.",
				durationInStandby, standbyStart.Format(time.RFC3339))
			return u.triggerMDBRebootIfUnowned(ctx, requiredDuration)
		}
	}
}

func (u *Updater) triggerMDBRebootIfUnowned(ctx context.Context, requiredStandby time.Duration) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastReason := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := os.Stat(umsMDBRebootOwnerPath); err == nil {
			u.logger.Printf("MDB reboot is owned by UMS (local claim); leaving update pending")
			return errMDBRebootOwnedByUMS
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("read local MDB reboot owner: %w", err)
		}

		state, err := u.redis.GetMDBRebootState(ctx)
		reason := "cannot read MDB reboot prerequisites"
		if err == nil {
			if state.Owner == "ums" {
				u.logger.Printf("MDB reboot is owned by UMS; leaving update pending")
				return errMDBRebootOwnedByUMS
			}
			if state.VehicleState != "stand-by" {
				u.setStandbyStartTime(time.Time{})
			} else if !state.StateSince.IsZero() {
				u.setStandbyStartTime(state.StateSince)
			} else if u.getStandbyStartTime().IsZero() {
				u.setStandbyStartTime(time.Now())
			}
			reason = mdbRebootWaitReason(state)
			if reason == "" && time.Since(u.getStandbyStartTime()) < requiredStandby {
				reason = "required stand-by duration has not elapsed"
			}
			// The wait holds no operation lock, so it must not reboot under
			// an install that started meanwhile.
			if reason == "" && !u.updateOpMu.TryLock() {
				reason = "another update operation is running"
			}
			if reason == "" {
				defer u.updateOpMu.Unlock()
				u.logger.Printf("DBC update finished and dashboard powered off; requesting MDB reboot")
				return u.redis.TriggerReboot()
			}
		}
		if reason != lastReason {
			u.logger.Printf("Deferring MDB reboot: %s", reason)
			lastReason = reason
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
