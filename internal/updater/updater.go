package updater

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	ipc "github.com/librescoot/redis-ipc"
	"github.com/librescoot/update-service/internal/backoff"
	"github.com/librescoot/update-service/internal/boot"
	"github.com/librescoot/update-service/internal/commitgate"
	"github.com/librescoot/update-service/internal/config"
	"github.com/librescoot/update-service/internal/dbcstate"
	"github.com/librescoot/update-service/internal/inhibitor"
	"github.com/librescoot/update-service/internal/mender"
	"github.com/librescoot/update-service/internal/power"
	"github.com/librescoot/update-service/internal/redis"
	"github.com/librescoot/update-service/internal/status"
	"github.com/librescoot/update-service/internal/version"
)

type dbcInstallGuard interface {
	AddDBCInstallInhibit() error
	RemoveDBCInstallInhibit() error
}

// Updater represents the component-aware update orchestrator
type Updater struct {
	config            *config.Config
	redis             *redis.Client // Client from internal/redis
	inhibitor         *inhibitor.Client
	power             *power.Client
	mender            *mender.Manager
	observeUpdate     func() (mender.UpdateObservation, error)
	runningVersion    func() (string, error)
	commitUpdate      func() error
	resumeUpdate      func() error
	rollbackUpdate    func() error
	installArtifact   func(string, mender.InstallProgressCallback) error
	applyDeltaChain   func(context.Context, []string, []string, string, mender.DeltaProgressCallback) (string, error)
	dbcInstallGuard   dbcInstallGuard
	localReboot       func() error
	localBootUpdate   func()
	dbcStateCache     string
	activationAttempt string
	bootID            func() (string, error)
	bootState         func() (mender.BootState, error)
	rootfsOrigin      func() (mender.RootfsOrigin, error)
	artifactInfo      func(string) (*mender.ArtifactInfo, error)
	readV2Marker      func() ([]byte, error)
	checkV2Decoder    func() error
	// Commit gate. gateEvaluate is nil in production and falls back to
	// evaluateCommitGateProbes; the gate tests substitute it, as they do
	// observeUpdate and runningVersion above.
	gateStore     *commitgate.Store
	gateEvaluate  func(config.CommitGateSettings) []gateProbeResult
	gateNow       func() time.Time
	gateReboot    func() error
	gateTrialBoot func() error

	// gateWindow guards gateWindowOpen, which is true while the gate is
	// evaluating a pending artifact. Commands that would install on top of it
	// consult this rather than the component status, because their own refusal
	// paths write the status and error fields the gate reads as health.
	gateWindowMu     sync.RWMutex
	gateWindowOpen   bool
	backoff          *backoff.Store
	status           *status.Reporter
	bootUpdater      boot.Updater       // nil if --boot-update not set
	bootStatus       *status.Reporter   // reporter for "{component}-boot" keys
	dbcStatus        *status.Reporter   // reporter for "dbc" keys (MDB-only, for clearing stale DBC state)
	flatMirror       *status.FlatMirror // mirrors mdb+dbc status into the flat pair (MDB-only)
	githubAPI        *GitHubAPI
	logger           *log.Logger
	ctx              context.Context
	cancel           context.CancelFunc
	standbyMu        sync.RWMutex
	standbyStartTime time.Time // Tracks when vehicle entered standby state

	// Update method configuration
	updateMethodMu sync.RWMutex
	updateMethod   string

	// Prevent concurrent update checks
	updateCheckMu sync.Mutex

	// Serializes channel previews. TryLock, not Lock: a preview is a question
	// about a channel the user is looking at right now, and queueing several
	// behind a GetReleases retry ladder would answer with stale channels long
	// after the screen moved on.
	previewMu sync.Mutex

	// Serializes every long-running update operation (file install, URL install,
	// full, delta). Held for the full duration of the operation — startup's
	// pending-file install used to race with a concurrent `check-now` delta, and
	// the file install's `complete-dbc` would cut dashboard power mid-delta.
	updateOpMu sync.Mutex
	// corruptRetried is the last deleted corrupt file that triggered an
	// immediate re-check. Guarded by updateOpMu.
	corruptRetried string

	// recoveryFailed is set before Start when startup reconciliation failed.
	recoveryFailed bool

	// DBC orchestration (MDB-only)
	orchestrateDBCMu      sync.RWMutex
	orchestrateDBCEnabled bool
	dbcOrchestrating      sync.Mutex // prevents overlapping orchestration

	// Wakes updateCheckLoop to reload config.CheckInterval and reset its timer
	// when the setting changes at runtime (e.g., set to 0 to disable checks).
	checkIntervalChanged chan struct{}

	// Reference count for startHeartbeat: guards heartbeatCount and
	// heartbeatStop so nested/sibling long operations share one ticking
	// goroutine and one heartbeat-field lifecycle. See startHeartbeat.
	heartbeatMu    sync.Mutex
	heartbeatCount int
	heartbeatStop  chan struct{}

	// Track active update goroutines for clean shutdown
	wg sync.WaitGroup
}

// menderInstallProgressCb returns a callback that reports mender-update install
// progress (parsed from stderr) to the status reporter as 0-100%.
func (u *Updater) menderInstallProgressCb() mender.InstallProgressCallback {
	return func(percent int) {
		if err := u.status.SetInstallProgress(u.ctx, percent); err != nil {
			u.logger.Printf("Failed to set install progress: %v", err)
		}
	}
}

// installMender blocks power transitions during every DBC rootfs write.
func (u *Updater) installMender(path string) error {
	if u.config.Component == "dbc" {
		if err := u.dbcInstallGuard.AddDBCInstallInhibit(); err != nil {
			return fmt.Errorf("add DBC install inhibit: %w", err)
		}
		defer func() {
			if err := u.dbcInstallGuard.RemoveDBCInstallInhibit(); err != nil {
				u.logger.Printf("Failed to remove DBC install inhibit: %v", err)
			}
		}()
	}

	if err := u.recordInstallIntent(path); err != nil {
		return fmt.Errorf("persist activation intent before install: %w", err)
	}
	installErr := u.installArtifact(path, u.menderInstallProgressCb())
	if u.ctx.Err() != nil {
		return installErr
	}
	observation, err := u.observeUpdate()
	if err != nil {
		return fmt.Errorf("observe install result (install error %v): %w", installErr, err)
	}
	if _, err := u.reconcileActivation(observation); err != nil {
		return fmt.Errorf("verify install result (install error %v): %w", installErr, err)
	}
	if installErr != nil {
		return installErr
	}
	if observation.PendingArtifact == "" || observation.State != mender.StateNeedsCommit {
		return fmt.Errorf("install did not leave a staged Mender artifact")
	}
	attempt, err := dbcstate.LoadActivationAttempt(u.activationAttempt)
	if err != nil {
		return err
	}
	attempt.Phase = "staged"
	return dbcstate.SaveActivationAttempt(u.activationAttempt, attempt)
}

// New creates a new component-aware updater
func New(ctx context.Context, cfg *config.Config, redisClient *redis.Client, inhibitorClient *inhibitor.Client, powerClient *power.Client, bootUpdater boot.Updater, logger *log.Logger) *Updater {
	updaterCtx, cancel := context.WithCancel(ctx)

	// Determine download directory
	downloadDir := cfg.DownloadDir
	if downloadDir == "" {
		downloadDir = filepath.Join("/data/ota", cfg.Component)
	}

	var bootStatusReporter *status.Reporter
	if bootUpdater != nil {
		bootStatusReporter = status.NewReporter(redisClient.GetClient(), cfg.Component+"-boot", logger)
	}

	var dbcStatusReporter *status.Reporter
	var flatMirror *status.FlatMirror
	if cfg.Component == "mdb" {
		dbcStatusReporter = status.NewReporter(redisClient.GetClient(), "dbc", logger)
		// The MDB instance mirrors both components into the flat status pair:
		// it already watches the ota hash and holds a dbc-scoped reporter, and
		// an MDB update reboots the whole vehicle just like a DBC one, so the
		// flat pair needs to reflect either.
		flatMirror = status.NewFlatMirror(redisClient.GetClient(), logger)
	}

	statusReporter := status.NewReporter(redisClient.GetClient(), cfg.Component, logger)

	// A closure, not a snapshot: cfg.DownloadBudget() is called fresh at
	// the top of every download attempt, so a runtime settings change takes
	// effect on the next attempt without reconstructing the Manager.
	manager := mender.NewManager(downloadDir, func() mender.Budget {
		maxDuration, stallWindow, stallMinBytes := cfg.DownloadBudget()
		return mender.Budget{
			MaxDuration:   maxDuration,
			StallWindow:   stallWindow,
			StallMinBytes: stallMinBytes,
		}
	}, logger)

	u := &Updater{
		config:          cfg,
		redis:           redisClient,
		inhibitor:       inhibitorClient,
		power:           powerClient,
		mender:          manager,
		observeUpdate:   manager.ObserveUpdate,
		runningVersion:  manager.RunningVersion,
		commitUpdate:    manager.Commit,
		resumeUpdate:    manager.Resume,
		rollbackUpdate:  manager.Rollback,
		installArtifact: manager.Install,
		applyDeltaChain: manager.ApplyDownloadedDeltaChain,
		dbcInstallGuard: inhibitorClient,
		localReboot: func() error {
			return localRebootCommand().Run()
		},
		dbcStateCache:     dbcstate.DefaultPath,
		activationAttempt: filepath.Join("/data/ota", cfg.Component+"-activation-attempt"),
		bootState:         func() (mender.BootState, error) { return mender.ReadBootState(updaterCtx) },
		rootfsOrigin:      mender.ReadRootfsOrigin,
		artifactInfo:      mender.ReadArtifactInfo,
		readV2Marker:      readV2Marker,
		checkV2Decoder:    checkV2Decoder,
		bootID: func() (string, error) {
			data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
			return strings.TrimSpace(string(data)), err
		},
		gateStore:            commitgate.NewStore(cfg.Component),
		gateNow:              time.Now,
		backoff:              backoff.NewStore(downloadDir, logger),
		status:               statusReporter,
		bootUpdater:          bootUpdater,
		bootStatus:           bootStatusReporter,
		dbcStatus:            dbcStatusReporter,
		flatMirror:           flatMirror,
		githubAPI:            NewGitHubAPI(updaterCtx, cfg.ReleasesURL, logger),
		logger:               logger,
		ctx:                  updaterCtx,
		cancel:               cancel,
		checkIntervalChanged: make(chan struct{}, 1),
	}

	u.githubAPI.selectBaseURL = u.releaseFeedBase
	u.githubAPI.capabilities = runtimeCapabilities
	u.localBootUpdate = u.performLocalBootUpdate

	// Initialize update method from Redis
	updateMethod, err := redisClient.GetUpdateMethod(cfg.Component)
	if err != nil {
		logger.Printf("Failed to get initial update method for %s: %v (defaulting to delta)", cfg.Component, err)
		updateMethod = "delta"
	}
	u.updateMethod = updateMethod

	// Initialize DBC orchestration setting (MDB-only)
	if cfg.Component == "mdb" {
		u.orchestrateDBCEnabled = u.resolveOrchestrateDBC()
		logger.Printf("DBC orchestration: %v", u.orchestrateDBCEnabled)
	}

	return u
}

// checkAndCommitPendingUpdate is the immediate-commit half of reconciliation,
// used when the commit gate is not running a window: reconstruct pending state
// from Mender, verify that the pending artifact is actually running, commit it,
// then verify the durable Mender state again. The gate reaches the same commit
// and verification tail through commitVerifiedUpdate.
func (u *Updater) checkAndCommitPendingUpdate(expectedArtifact string) (needsReboot bool, err error) {
	observation, err := u.observeUpdate()
	if err != nil {
		return false, fmt.Errorf("observe Mender state: %w", err)
	}

	if expectedArtifact != "" && observation.PendingArtifact != "" && observation.PendingArtifact != expectedArtifact {
		return false, u.pendingCommitError(fmt.Errorf(
			"Mender pending artifact changed from %q to %q during recovery", expectedArtifact, observation.PendingArtifact))
	}

	if settled, err := u.reconcileActivation(observation); err != nil || settled {
		return false, err
	}

	if observation.PendingVersion != "" {
		if err := u.reconstructPendingState(observation); err != nil {
			return false, err
		}
	}

	switch observation.State {
	case mender.StateNeedsReboot:
		u.logger.Printf("Mender has %s installed and waiting for reboot", observation.PendingArtifact)
		return true, nil

	case mender.StateNeedsCommit:
		runningVersion, err := u.runningVersion()
		if err != nil {
			return false, u.pendingCommitError(fmt.Errorf("read running version: %w", err))
		}
		active, err := u.pendingImageRunning()
		if err != nil {
			return false, u.pendingCommitError(err)
		}
		if !active || !sameObservedVersion(runningVersion, observation.PendingVersion) {
			// Mender enters Before_ArtifactCommit_Enter before reboot as well as
			// after it. Seeing the still-committed rootfs means the reboot request
			// was interrupted; it is not a failed activation yet.
			if sameObservedVersion(runningVersion, observation.CommittedVersion) {
				u.logger.Printf("Pending artifact %s is not active yet; reboot still required", observation.PendingArtifact)
				return true, nil
			}
			return false, u.pendingCommitError(fmt.Errorf(
				"refusing to commit: running version %q matches neither pending %q nor committed %q",
				runningVersion, observation.PendingVersion, observation.CommittedVersion))
		}

		u.logger.Printf("Verified running version %s; committing %s", runningVersion, observation.PendingArtifact)
		if err := u.commitVerifiedUpdate(observation); err != nil {
			return false, err
		}
		return false, nil

	case mender.StateNeedsResume:
		before := observation
		if err := u.resumeUpdate(); err != nil {
			return false, u.pendingCommitError(fmt.Errorf("resume Mender state %s: %w", observation.MenderState, err))
		}
		after, err := u.observeUpdate()
		if err != nil {
			return false, u.pendingCommitError(fmt.Errorf("observe resumed Mender state: %w", err))
		}
		if after.State == before.State && after.MenderState == before.MenderState &&
			after.PendingArtifact == before.PendingArtifact {
			return false, u.pendingCommitError(fmt.Errorf("Mender resume made no progress from %s", before.MenderState))
		}
		return u.checkAndCommitPendingUpdate(before.PendingArtifact)

	case mender.StateInconsistent:
		return false, u.pendingCommitError(fmt.Errorf("Mender reports an inconsistent update state"))
	}

	if expectedArtifact != "" {
		if observation.CommittedArtifact != expectedArtifact {
			return false, u.pendingCommitError(fmt.Errorf(
				"Mender resumed %q but committed artifact is %q", expectedArtifact, observation.CommittedArtifact))
		}
		running, err := u.runningVersion()
		if err != nil || !sameObservedVersion(running, observation.CommittedVersion) {
			return false, u.pendingCommitError(fmt.Errorf(
				"resumed artifact %q is not verified running (running=%q committed=%q err=%v)",
				expectedArtifact, running, observation.CommittedVersion, err))
		}
		if err := u.finishVerifiedUpdate(observation.CommittedArtifact); err != nil {
			return false, err
		}
		return false, nil
	}

	// A cache restored while this DBC was off is observational only. Once the
	// live DBC proves there is no standalone update, replace it with idle rather
	// than interpreting the cached target as a lifecycle to complete.
	if u.config.Component == "dbc" {
		facts, _ := u.redis.GetDBCStateFacts()
		if facts.Origin == "cached" {
			if err := u.status.SetIdle(u.ctx); err != nil {
				return false, err
			}
			if err := u.redis.SetDBCStateOrigin("live"); err != nil {
				return false, err
			}
			return false, nil
		}
	}

	// Retry the small completion gap after a verified commit. The marker is
	// retained until complete-dbc is accepted, even though status is already
	// idle and the ordinary update target has been cleared.
	if u.config.Component == "dbc" {
		pendingCompletion, _ := u.redis.GetPendingLifecycleCompletion("dbc")
		if pendingCompletion != "" {
			if pendingCompletion != observation.CommittedArtifact {
				return false, u.pendingCommitError(fmt.Errorf(
					"pending DBC lifecycle completion %q does not match committed artifact %q",
					pendingCompletion, observation.CommittedArtifact))
			}
			return false, u.finishVerifiedUpdate(observation.CommittedArtifact)
		}
	}

	// Complete a lifecycle interrupted after Mender committed but before Redis
	// was cleared. Unlike the old generic stuck-state cleanup, fail closed when
	// committed identity does not corroborate the pending target.
	expectedVersion, _ := u.redis.GetTargetVersion(u.config.Component)
	currentStatus, _ := u.status.GetStatus(u.ctx)
	otaData, _ := u.redis.GetOTAStatus("ota")
	recoveryError := currentStatus == status.StatusError &&
		otaData[fmt.Sprintf("error:%s", u.config.Component)] == "recovery-failed"
	if currentStatus == status.StatusPendingReboot || recoveryError {
		if expectedVersion == "" || !sameObservedVersion(expectedVersion, observation.CommittedVersion) {
			return false, u.pendingCommitError(fmt.Errorf(
				"pending target %q does not match committed version %q",
				expectedVersion, observation.CommittedVersion))
		}
		if err := u.finishVerifiedUpdate(observation.CommittedArtifact); err != nil {
			return false, err
		}
	}
	return false, nil
}

func sameObservedVersion(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func (u *Updater) pendingCommitError(err error) error {
	if statusErr := u.status.SetError(u.ctx, "recovery-failed", err.Error()); statusErr != nil {
		u.logger.Printf("Also failed to publish recovery error: %v", statusErr)
	}
	return err
}

// reconstructPendingState publishes the pending artifact's identity and, on the
// DBC, restores the update lifecycle a reboot interrupted. Redis is an output of
// this reconstruction: Mender's store is the source.
func (u *Updater) reconstructPendingState(observation mender.UpdateObservation) error {
	if observation.PendingVersion == "" {
		return nil
	}
	if err := u.status.SetPendingRebootForVersion(u.ctx, observation.PendingVersion); err != nil {
		return err
	}
	if u.config.Component == "dbc" {
		if err := u.redis.PushUpdateCommand("start-dbc"); err != nil {
			return fmt.Errorf("restore DBC update lifecycle: %w", err)
		}
	}
	return nil
}

// commitVerifiedUpdate runs the commit and proves Mender recorded it: nothing is
// pending any more and the committed artifact is the one that was running.
func (u *Updater) commitVerifiedUpdate(observation mender.UpdateObservation) error {
	if settled, err := u.reconcileActivation(observation); err != nil || settled {
		return u.pendingCommitError(fmt.Errorf("activation changed before commit (settled=%v): %v", settled, err))
	}
	active, err := u.pendingImageRunning()
	if err != nil || !active {
		return u.pendingCommitError(fmt.Errorf("pending slot is not verified running: %v", err))
	}
	attempt, err := dbcstate.LoadActivationAttempt(u.activationAttempt)
	if err != nil {
		return u.pendingCommitError(err)
	}
	if err := u.commitUpdate(); err != nil {
		return u.pendingCommitError(fmt.Errorf("commit pending update: %w", err))
	}

	verified, err := u.observeUpdate()
	if err != nil {
		return u.pendingCommitError(fmt.Errorf("verify committed Mender state: %w", err))
	}
	if verified.State != mender.StateNoUpdate || verified.PendingArtifact != "" ||
		verified.CommittedArtifact != observation.PendingArtifact {
		return u.pendingCommitError(fmt.Errorf(
			"commit verification failed: pending=%q committed=%q state=%d",
			verified.PendingArtifact, verified.CommittedArtifact, verified.State))
	}

	boot, err := u.bootState()
	if err != nil || !settledBoot(boot) || boot.RunningSlot != attempt.TargetSlot || boot.OtherSlot != attempt.OriginalSlot {
		return u.pendingCommitError(fmt.Errorf("committed boot selection is not verified: %v", err))
	}
	if err := u.finishVerifiedUpdate(verified.CommittedArtifact); err != nil {
		return err
	}
	u.logger.Printf("Update %s committed and verified", verified.CommittedArtifact)
	return nil
}

func (u *Updater) finishVerifiedUpdate(committedArtifact string) error {
	if u.config.Component == "dbc" {
		if err := u.redis.SetPendingLifecycleCompletion("dbc", committedArtifact); err != nil {
			return fmt.Errorf("persist DBC lifecycle completion: %w", err)
		}
	}
	if err := u.status.SetIdle(u.ctx); err != nil {
		return fmt.Errorf("publish committed update: %w", err)
	}
	if u.config.Component != "dbc" {
		return u.completeActivation(committedArtifact)
	}
	if err := u.redis.PushUpdateCommand("complete-dbc"); err != nil {
		return fmt.Errorf("complete DBC update lifecycle: %w", err)
	}
	if err := u.completeActivation(committedArtifact); err != nil {
		return fmt.Errorf("close activation attempt: %w", err)
	}
	if err := u.redis.SetPendingLifecycleCompletion("dbc", ""); err != nil {
		return fmt.Errorf("clear DBC lifecycle completion: %w", err)
	}
	return nil
}

// finalizeRolledBackActivation only invokes rollback after proving its saved
// destination is already the mounted and selected rootfs. Rollback is not just
// bookkeeping: rootfs-image can change the next boot selection.
func (u *Updater) finalizeRolledBackActivation(observation mender.UpdateObservation) error {
	attempt, err := dbcstate.LoadActivationAttempt(u.activationAttempt)
	if err != nil {
		return u.pendingCommitError(err)
	}
	origin, err := u.activationOrigin(observation)
	if err != nil {
		return u.pendingCommitError(err)
	}
	boot, err := u.bootState()
	if err != nil {
		return u.pendingCommitError(err)
	}
	if attempt.Schema != 1 || attempt.Component != u.config.Component || attempt.Artifact != observation.PendingArtifact ||
		attempt.CommittedArtifact != observation.CommittedArtifact || origin.OriginalSlot != attempt.OriginalSlot ||
		!settledBoot(boot) || boot.RunningSlot != attempt.OriginalSlot || boot.OtherSlot != attempt.TargetSlot {
		return u.pendingCommitError(fmt.Errorf("refusing rollback without corroborated fallback evidence"))
	}
	current, err := u.observeUpdate()
	if err != nil {
		return u.pendingCommitError(err)
	}
	runningBefore, err := u.runningVersion()
	if err != nil || current.PendingArtifact != attempt.Artifact || current.CommittedArtifact != attempt.CommittedArtifact ||
		current.State != observation.State || !sameObservedVersion(runningBefore, current.CommittedVersion) {
		return u.pendingCommitError(fmt.Errorf("Mender or running image changed before rollback (%v)", err))
	}
	attempt.Phase = "rolling-back"
	if err := dbcstate.SaveActivationAttempt(u.activationAttempt, attempt); err != nil {
		return u.pendingCommitError(err)
	}
	if u.gateStore == nil {
		return u.pendingCommitError(fmt.Errorf("activation quarantine unavailable"))
	}
	if err := u.quarantineArtifact(attempt.Artifact); err != nil {
		return u.pendingCommitError(err)
	}
	if err := u.rollbackUpdate(); err != nil {
		return u.pendingCommitError(fmt.Errorf("rollback failed activation: %w", err))
	}
	verified, err := u.observeUpdate()
	if err != nil {
		return u.pendingCommitError(err)
	}
	boot, err = u.bootState()
	if err != nil {
		return u.pendingCommitError(err)
	}
	running, err := u.runningVersion()
	if err != nil || verified.State != mender.StateNoUpdate || verified.PendingArtifact != "" ||
		verified.CommittedArtifact != attempt.CommittedArtifact || !sameObservedVersion(running, verified.CommittedVersion) ||
		!settledBoot(boot) || boot.RunningSlot != attempt.OriginalSlot || boot.OtherSlot != attempt.TargetSlot {
		return u.pendingCommitError(fmt.Errorf("rollback did not leave verified committed rootfs and boot selection (%v)", err))
	}
	return u.finishFailedActivation(attempt)
}

// completeDBCLifecycleIfSafe releases the MDB-owned lifecycle only when the
// operation failed before Mender staged anything. Once a standalone update
// exists, the hold must span the DBC reboot and is released by verified startup
// commit recovery.
func (u *Updater) completeDBCLifecycleIfSafe() {
	observation, err := u.observeUpdate()
	if err != nil {
		u.logger.Printf("Retaining DBC update lifecycle: cannot observe Mender state: %v", err)
		return
	}
	if observation.PendingArtifact != "" {
		u.logger.Printf("Retaining DBC update lifecycle across reboot for %s", observation.PendingArtifact)
		return
	}
	u.logger.Printf("Completing DBC update lifecycle (nothing staged)")
	if err := u.redis.PushUpdateCommand("complete-dbc"); err != nil {
		u.logger.Printf("Failed to send complete-dbc command: %v", err)
	}
}

func stableDBCStatus(value string) bool {
	switch value {
	case "idle", "pending-reboot", "error":
		return true
	default:
		return false
	}
}

func (u *Updater) restoreDBCStateCache() {
	existing, err := u.redis.GetDBCStateFacts()
	if err == nil && existing.RunningVersion != "" {
		return
	}
	snapshot, err := dbcstate.Load(u.dbcStateCache)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			u.logger.Printf("Cannot restore DBC state cache: %v", err)
		}
		return
	}
	facts := redis.DBCStateFacts{
		RunningVersion: snapshot.RunningVersion,
		TargetVersion:  snapshot.TargetVersion,
		Status:         snapshot.Status,
	}
	restored, err := u.redis.RestoreDBCStateFacts(facts)
	if err != nil {
		u.logger.Printf("Cannot restore DBC state cache into Redis: %v", err)
		return
	}
	if restored {
		u.logger.Printf("Restored cached DBC state (running=%s status=%s)", snapshot.RunningVersion, snapshot.Status)
	}
}

func (u *Updater) monitorDBCStateCache() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		facts, err := u.redis.GetDBCStateFacts()
		if err == nil && facts.RunningVersion == "" {
			u.restoreDBCStateCache()
		} else {
			u.persistDBCStateCache()
		}
		select {
		case <-u.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (u *Updater) persistDBCStateCache() {
	facts, err := u.redis.GetDBCStateFacts()
	if err != nil || facts.Origin == "cached" || facts.RunningVersion == "" || !stableDBCStatus(facts.Status) {
		return
	}
	// Avoid wearing persistent storage and falsely refreshing ObservedAt while
	// the DBC is powered off and its last live Redis values remain unchanged.
	if old, err := dbcstate.Load(u.dbcStateCache); err == nil &&
		old.RunningVersion == facts.RunningVersion && old.TargetVersion == facts.TargetVersion && old.Status == facts.Status {
		return
	}
	snapshot := dbcstate.Snapshot{
		RunningVersion: facts.RunningVersion,
		TargetVersion:  facts.TargetVersion,
		Status:         facts.Status,
		ObservedAt:     time.Now().UTC(),
	}
	if err := dbcstate.Save(u.dbcStateCache, snapshot); err != nil {
		u.logger.Printf("Cannot persist DBC state cache: %v", err)
	}
}

func (u *Updater) publishLocalDurableState() {
	ota, _ := u.redis.GetOTAStatus("ota")
	rawStatus := ota[fmt.Sprintf("status:%s", u.config.Component)]
	wasCached := u.config.Component == "dbc" && ota["state-origin:dbc"] == "cached"

	running, err := u.runningVersion()
	if err == nil && running != "" {
		if err := u.redis.SetComponentRunningVersion(u.config.Component, running); err != nil {
			u.logger.Printf("Cannot republish running version: %v", err)
		}
	}

	observation, err := u.observeUpdate()
	if err == nil {
		switch observation.State {
		case mender.StateNeedsCommit:
			// Commit-enter is the only stable standalone phase that means the
			// payload is installed. Other phases must be resumed, not advertised
			// to UMS as reboot-ready.
			if observation.PendingVersion != "" && (rawStatus == "" || rawStatus == string(status.StatusIdle) || wasCached) {
				if err := u.status.SetPendingRebootForVersion(u.ctx, observation.PendingVersion); err != nil {
					u.logger.Printf("Cannot reconstruct pending update state: %v", err)
				}
			}
		case mender.StateNoUpdate:
			if rawStatus == "" || wasCached {
				if err := u.status.SetIdle(u.ctx); err != nil {
					u.logger.Printf("Cannot reconstruct idle update state: %v", err)
				}
			}
		}
	}
	if u.config.Component == "dbc" {
		if err := u.redis.SetDBCStateOrigin("live"); err != nil {
			u.logger.Printf("Cannot mark DBC state live: %v", err)
		}
	}
}

func (u *Updater) monitorLocalDurableState() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		u.publishLocalDurableState()
		select {
		case <-u.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Start starts the updater. rec carries what startup reconciliation decided:
// whether Mender is holding an update for a reboot this startup did not perform,
// and whether the commit gate owns a commit that is owed.
func (u *Updater) Start(rec Reconciliation) error {
	menderNeedsReboot := rec.NeedsReboot
	// Mender holds a pending artifact in either case. Nothing may install on top
	// of it, and a pending-reboot status is not a completed update.
	// After a failed startup reconcile the rootfs state is unknown: hold it as pending.
	holdsPendingArtifact := menderNeedsReboot || rec.Gated != nil || u.recoveryFailed

	u.pruneCommitGateQuarantine()

	if u.config.Component == "mdb" {
		u.restoreDBCStateCache()
	}

	// Clean up stale temp files from previous runs (killed mid-update etc.)
	if err := u.cleanupDeltaTempDirs(); err != nil {
		u.logger.Printf("Warning: Failed to cleanup stale temp dirs: %v", err)
	}

	// Remove leftover OTA artifacts at /data/ota/ (legacy location, before per-component subdirs)
	u.cleanupLegacyOtaFiles()

	// Remove old .mender files, keeping only the newest one
	u.mender.CleanupStaleMenderFiles()

	// Reap stale delta artifacts against the newest local .mender. Runs before
	// any download goroutine launches, so there is no concurrent writer.
	u.mender.CleanupStaleDeltaFiles(deltaMaxAge)

	// Release our own suspend inhibit unconditionally, before anything else
	// in this process can take it. A prior run that crashed, was killed, or
	// lost power mid-transfer leaves download-transfer:{component} behind:
	// pm-service applies no TTL to Redis inhibits, so an orphaned suspend-only
	// hold blocks MDB suspend forever. Removing a key that was never held is a
	// harmless no-op, so this runs every startup regardless of whether the
	// previous run actually left one behind.
	if err := u.inhibitor.RemoveDownloadSuspendInhibit(u.config.Component); err != nil {
		u.logger.Printf("Warning: Failed to clear stale download suspend inhibit: %v", err)
	}

	// Clear the boot block before no-assets/current/pending-rootfs checks can skip it.
	if err := cleanupBootUpdate(u.inhibitor, u.config.Component); err != nil {
		u.logger.Printf("Warning: Failed to clear stale boot install inhibit: %v", err)
	}

	// Clear a DBC install block left by an unclean exit.
	if u.config.Component == "dbc" {
		if err := u.inhibitor.RemoveDBCInstallInhibit(); err != nil {
			u.logger.Printf("Warning: Failed to clear stale DBC install inhibit: %v", err)
		}
	}

	// Recover from any stuck status on startup
	if err := u.recoverFromStuckState(menderNeedsReboot, rec.Gated != nil); err != nil {
		u.logger.Printf("Warning: Failed to recover from stuck state: %v", err)
	}

	// MDB-only: mirror both components' statuses into the flat status pair.
	// Runs after recoverFromStuckState so a stuck local status is already
	// cleared to idle by the time the watcher's startup sync reads it.
	if u.flatMirror != nil {
		go u.monitorFlatStatus()
	}

	// Standby tracking must be live before performLocalBootUpdate: it seeds the
	// standby timer that the backgrounded reboot wait polls. checkInitialStandbyState
	// captures the state at startup and monitorVehicleState keeps it current.
	u.checkInitialStandbyState()
	go u.monitorVehicleState()

	// A pending rootfs must earn its commit before it can supply boot assets.
	// The gate resumes maintenance after a verified commit.
	u.maintainLocalBoot(holdsPendingArtifact)

	// Initialize Redis keys if they don't exist
	if err := u.initializeRedisKeys(); err != nil {
		u.logger.Printf("Warning: Failed to initialize Redis keys: %v", err)
	}

	// Check if we have a mender file newer than the running version (e.g., from
	// an interrupted update). If so, install it directly without re-downloading.
	u.installPendingMenderFile(holdsPendingArtifact)

	// Run the commit gate window in the background when a commit is owed and the
	// gate owns the decision. Started after recoverFromStuckState so the status
	// the gate publishes is not cleared by startup recovery.
	if rec.Gated != nil {
		u.startCommitGate(rec.Gated)
	}

	// Start monitoring for settings changes
	go u.monitorSettingsChanges()

	// Start listening for Redis commands
	go u.listenForCommands()

	// Start the update check loop
	go u.updateCheckLoop()
	go u.monitorLocalDurableState()
	if u.config.Component == "mdb" {
		go u.monitorDBCStateCache()
	}

	// Recover a crash after staging but before the original activation request.
	// TriggerReboot preserves the MDB's UMS ownership and vehicle-state policy.
	if menderNeedsReboot && !u.config.DryRun {
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			defer u.startHeartbeat()()
			select {
			case <-u.ctx.Done():
				return
			case <-time.After(time.Second):
			}
			if err := u.TriggerReboot(u.config.Component, false); err != nil {
				u.pendingCommitError(fmt.Errorf("recover pending %s reboot: %w", u.config.Component, err))
			}
		}()
	}

	return nil
}

// Stop stops the updater
func (u *Updater) Stop() {
	u.cancel()
}

// Close performs cleanup when the updater is shutting down
func (u *Updater) Close() {
	u.logger.Printf("Shutting down updater for component %s", u.config.Component)
	u.Stop()
	u.wg.Wait()
}

// getUpdateMethod returns the current update method (thread-safe)
func (u *Updater) getUpdateMethod() string {
	u.updateMethodMu.RLock()
	defer u.updateMethodMu.RUnlock()
	return u.updateMethod
}

// setUpdateMethod sets the current update method (thread-safe)
func (u *Updater) setUpdateMethod(method string) {
	u.updateMethodMu.Lock()
	defer u.updateMethodMu.Unlock()
	if u.updateMethod != method {
		u.logger.Printf("Update method for %s changed from %s to %s", u.config.Component, u.updateMethod, method)
		u.updateMethod = method
	}
}

// installPendingMenderFile checks if a mender file newer than the running
// version exists on disk (e.g., from an interrupted update) and installs it.
// When Mender already holds a pending artifact, attempting another install would
// fail with "already in progress", and when the commit gate owns that artifact,
// installing over it would discard an image that still owes a verdict.
func (u *Updater) installPendingMenderFile(holdsPendingArtifact bool) {
	if holdsPendingArtifact {
		u.logger.Printf("Skipping pending mender file check (mender has an active update)")
		return
	}

	currentVersion, err := u.getCurrentVersion()
	if err != nil || currentVersion == "" {
		return
	}

	menderPath, menderVersion, found := u.mender.FindLatestMenderFile(u.config.GetChannel())
	if !found || menderVersion == "" {
		return
	}

	// Skip unless the pending file is strictly newer than the running version.
	// version.Compare is semver-aware for stable (v0.9.0 < v0.10.0) and
	// lexicographic for timestamp-based nightly/testing. The old lexicographic
	// compare wrongly treated a stale stable build (v0.9.0 > v0.10.0) as newer
	// and downgraded the scooter at startup.
	if version.Compare(strings.ToLower(menderVersion), strings.ToLower(currentVersion)) <= 0 {
		return
	}

	// A staged file the gate rolled back stays on disk as the delta base and as
	// evidence, but reinstalling it would reproduce the image that just failed.
	// Checked after the version comparison so a version already running is
	// skipped as current rather than reported as rejected.
	if u.gateQuarantinedVersions()[strings.ToLower(menderVersion)] {
		u.logger.Printf("Not installing staged %s: the commit gate rolled this version back", menderVersion)
		return
	}

	u.logger.Printf("Found pending mender file %s (running %s), installing", menderVersion, currentVersion)

	// Publish non-idle status synchronously before spawning the goroutine —
	// otherwise a command like `check-now` arriving in the same millisecond can
	// see StatusIdle, skip the guard in checkForUpdates, and spawn a concurrent
	// delta update that races the file install.
	if err := u.status.SetDownloading(u.ctx, strings.ToLower(menderVersion), "full"); err != nil {
		u.logger.Printf("Failed to set downloading status before pending install: %v", err)
	}

	// Install in background so we don't block startup
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		u.handleUpdateFromFile(menderPath)
	}()
}

// dbcStateIsStaleOnPowerOff reports whether a DBC OTA status left behind when
// the dashboard powers off is stale and should be cleared by the MDB. See the
// rationale at the dashboard:power watcher: only the states the DBC's own
// recoverFromStuckState clears unconditionally qualify. installing and
// pending-reboot deliberately do not.
func dbcStateIsStaleOnPowerOff(dbcStatus string) bool {
	switch dbcStatus {
	case string(status.StatusDownloading), string(status.StatusPreparing):
		return true
	default:
		return false
	}
}

// recoverFromStuckState recovers from any stuck status on startup.
// The menderNeedsReboot parameter indicates if mender has an update waiting for reboot.
// recoverFromStuckState recovers from any stuck status on startup.
//
// gateOpen reports that the commit gate is running a window over the pending
// artifact. That matters at pending-reboot: without it, "menderNeedsReboot is
// false" reads as "the reboot happened and commit recovery already handled it",
// which clears the status and, on the DBC, tells vehicle-service the dashboard
// update is complete while the image still owes a health verdict.
func (u *Updater) recoverFromStuckState(menderNeedsReboot, gateOpen bool) error {
	currentStatus, err := u.status.GetStatus(u.ctx)
	if err != nil {
		return fmt.Errorf("failed to get current status: %w", err)
	}

	// Rootfs and boot updates have independent recovery states.
	if currentStatus == status.StatusIdle || currentStatus == "" {
		if u.bootStatus != nil && !menderNeedsReboot && !gateOpen {
			return u.recoverBootStatus()
		}
		return nil
	}

	u.logger.Printf("Found %s status for %s on startup", currentStatus, u.config.Component)

	switch currentStatus {
	case status.StatusDownloading, status.StatusPreparing:
		// Check if file exists for logging purposes
		targetVersion, _ := u.redis.GetTargetVersion(u.config.Component)
		if targetVersion != "" {
			if filePath, exists := u.mender.FindMenderFileForVersion(targetVersion); exists {
				u.logger.Printf("Found complete file %s, next check will resume install", filePath)
			}
		}

		u.logger.Printf("Clearing %s status", currentStatus)
		if err := u.status.SetIdle(u.ctx); err != nil {
			return fmt.Errorf("failed to clear %s status: %w", currentStatus, err)
		}

	case status.StatusInstalling:
		if menderNeedsReboot {
			// Mender install completed but needs reboot
			u.logger.Printf("Mender install complete, setting status to pending-reboot")
			if err := u.status.SetPendingReboot(u.ctx); err != nil {
				return fmt.Errorf("failed to set pending-reboot status: %w", err)
			}
		} else {
			// Mender install failed or was interrupted
			u.logger.Printf("Clearing installing status (mender has no pending update)")
			if err := u.status.SetIdle(u.ctx); err != nil {
				return fmt.Errorf("failed to clear installing status: %w", err)
			}
		}

	case status.StatusPendingReboot:
		if menderNeedsReboot {
			// Mender still has a staged update waiting for reboot — keep status
			u.logger.Printf("Keeping pending-reboot status (mender still needs reboot)")
		} else if gateOpen {
			// The reboot happened but the commit has not been earned yet, so this
			// is not a completed update and no lifecycle may be completed for it.
			u.logger.Printf("Keeping pending-reboot status (commit gate is evaluating the new image)")
		} else {
			// Reboot happened, commit was already attempted by startup reconciliation
			u.logger.Printf("Clearing pending-reboot status (reboot completed)")
			if err := u.status.SetIdle(u.ctx); err != nil {
				return fmt.Errorf("failed to clear pending-reboot status: %w", err)
			}

			// For DBC component, notify vehicle-service that update is complete
			// (the defer that normally sends this didn't execute due to reboot)
			if u.config.Component == "dbc" {
				bootBusy := false
				if u.bootStatus != nil {
					bootState, err := u.redis.GetClient().Raw().HGet(u.ctx, "ota", "status:dbc-boot").Result()
					if err != nil && !errors.Is(err, ipc.ErrNil) {
						return fmt.Errorf("read DBC boot status: %w", err)
					}
					bootBusy = bootState != "" && bootState != "idle" && bootState != "error" && bootState != "staged-noop"
				}
				if !bootBusy {
					u.logger.Printf("Sending complete-dbc command after reboot")
					if err := u.redis.PushUpdateCommand("complete-dbc"); err != nil {
						u.logger.Printf("Failed to send complete-dbc command: %v", err)
					}
				}
			}
		}

	case status.StatusError:
		if u.hasUnresolvedActivation() {
			u.logger.Printf("Retaining recovery error for unresolved activation")
			return nil
		}
		u.logger.Printf("Clearing error status to allow retry")
		if err := u.status.SetIdle(u.ctx); err != nil {
			return fmt.Errorf("failed to clear error status: %w", err)
		}
	}

	// A rootfs reboot or health verdict still owns the DBC lifecycle.
	if menderNeedsReboot || gateOpen || (currentStatus != status.StatusDownloading && currentStatus != status.StatusPreparing && currentStatus != status.StatusInstalling && currentStatus != status.StatusPendingReboot && currentStatus != status.StatusError) {
		return nil
	}
	// Recover boot status independently
	if u.bootStatus != nil {
		if err := u.recoverBootStatus(); err != nil {
			u.logger.Printf("Warning: Failed to recover boot status: %v", err)
		}
	}

	return nil
}

// recoverBootStatus reconciles boot update state after process startup.
func (u *Updater) recoverBootStatus() error {
	bootComp := bootComponent(u.config.Component)
	value, err := u.redis.GetClient().Raw().HGet(u.ctx, "ota", "status:"+bootComp).Result()
	if err != nil && !errors.Is(err, ipc.ErrNil) {
		return fmt.Errorf("failed to get boot status: %w", err)
	}
	currentStatus := status.Status(value)

	if currentStatus == status.StatusIdle || currentStatus == "" {
		if u.config.Component == "dbc" {
			return u.finishDBCBootCompletion()
		}
		return nil
	}

	u.logger.Printf("Found %s status for %s-boot on startup", currentStatus, u.config.Component)

	switch currentStatus {
	case status.StatusPendingReboot:
		if u.config.Component == "dbc" {
			id, err := u.currentBootIdentity()
			if err != nil {
				return err
			}
			raw := u.redis.GetClient().Raw()
			previous, err := raw.HGet(u.ctx, "ota", dbcBootRebootID).Result()
			if err != nil && !errors.Is(err, ipc.ErrNil) {
				return fmt.Errorf("read boot reboot identity: %w", err)
			}
			if previous == "" {
				// Legacy pending statuses have no evidence of a completed reboot.
				return raw.HSet(u.ctx, "ota", dbcBootRebootID, id).Err()
			}
			if previous == id {
				return nil
			}
		}
		if err := u.bootStatus.SetIdle(u.ctx); err != nil {
			return fmt.Errorf("failed to clear pending-reboot status: %w", err)
		}
		if u.config.Component == "dbc" {
			return u.finishDBCBootCompletion()
		}
	case status.StatusInstalling:
		if u.config.Component == "dbc" {
			// A crash during the flash leaves its outcome unknown. It is not
			// evidence that the boot update completed or can be skipped.
			return nil
		}
		fallthrough
	case status.StatusDownloading, status.StatusPreparing, status.StatusError:
		u.logger.Printf("Clearing %s-boot %s status", bootComp, currentStatus)
		if err := u.bootStatus.SetIdle(u.ctx); err != nil {
			return fmt.Errorf("failed to clear %s status: %w", currentStatus, err)
		}
	}

	return nil
}

// cleanupLegacyOtaFiles removes leftover OTA artifacts (.mender, .mender.tmp,
// .delta, .delta.tmp) at /data/ota/ (non-recursive). Per-component downloads now
// live in /data/ota/{component}/, so any such file at the top level is a leftover
// from older versions of the service.
func (u *Updater) cleanupLegacyOtaFiles() {
	removeLegacyOtaFiles("/data/ota", u.mender.GetDownloadDir(), u.logger)
}

// removeLegacyOtaFiles globs the four legacy OTA suffixes directly under baseDir
// and removes each match. The glob MUST stay non-recursive: live per-component
// downloads sit one level deeper at baseDir/{component}/ and must not be touched.
// Any file whose parent dir equals downloadDir is skipped, so a misconfigured
// DownloadDir pointing at baseDir itself cannot delete live downloads.
func removeLegacyOtaFiles(baseDir, downloadDir string, logger *log.Logger) {
	patterns := []string{
		filepath.Join(baseDir, "*.mender"),
		filepath.Join(baseDir, "*.mender.tmp"),
		filepath.Join(baseDir, "*.delta"),
		filepath.Join(baseDir, "*.delta.tmp"),
		filepath.Join(baseDir, "*.hdelta"),
		filepath.Join(baseDir, "*.hdelta.tmp"),
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			if logger != nil {
				logger.Printf("Warning: Failed to glob legacy OTA files %q: %v", pattern, err)
			}
			continue
		}
		for _, file := range matches {
			if filepath.Clean(filepath.Dir(file)) == filepath.Clean(downloadDir) {
				continue
			}
			if logger != nil {
				logger.Printf("Removing legacy OTA file: %s", file)
			}
			if err := os.Remove(file); err != nil && logger != nil {
				logger.Printf("Warning: Failed to remove legacy OTA file %s: %v", file, err)
			}
		}
	}
}

// cleanupDeltaTempDirs removes stale temporary directories created by mender-apply-delta.py
// The script creates temp dirs in /data/ota/tmp/ that need cleanup after interruptions
func (u *Updater) cleanupDeltaTempDirs() error {
	tmpDir := "/data/ota/tmp"

	// Check if tmp directory exists
	if _, err := os.Stat(tmpDir); os.IsNotExist(err) {
		return nil // Nothing to clean
	} else if err != nil {
		return fmt.Errorf("failed to stat tmp directory: %w", err)
	}

	// Read all entries in the tmp directory
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return fmt.Errorf("failed to read tmp directory: %w", err)
	}

	// Remove all temp directories (created by Python's tempfile.TemporaryDirectory)
	for _, entry := range entries {
		if entry.IsDir() {
			dirPath := filepath.Join(tmpDir, entry.Name())
			u.logger.Printf("Removing stale delta temp directory: %s", dirPath)
			if err := os.RemoveAll(dirPath); err != nil {
				u.logger.Printf("Warning: Failed to remove temp directory %s: %v", dirPath, err)
			}
		}
	}

	return nil
}

// initializeRedisKeys ensures Redis keys for this component are initialized
func (u *Updater) initializeRedisKeys() error {
	// Check if status key exists and get its value
	statusKey := fmt.Sprintf("status:%s", u.config.Component)
	statusValue, err := u.redis.GetOTAField("ota", statusKey)

	// Initialize if key doesn't exist or if it's empty
	needsInit := err != nil || statusValue == ""

	if needsInit {
		u.logger.Printf("Initializing Redis OTA keys for component %s", u.config.Component)

		// Get the configured update method
		updateMethod := u.getUpdateMethod()

		// Initialize keys: status=idle, download-progress=0, update-method=<configured>
		if err := u.status.Initialize(u.ctx, updateMethod); err != nil {
			return fmt.Errorf("failed to initialize OTA keys: %w", err)
		}
	}

	return nil
}

func (u *Updater) getStandbyStartTime() time.Time {
	u.standbyMu.RLock()
	defer u.standbyMu.RUnlock()
	return u.standbyStartTime
}

func (u *Updater) setStandbyStartTime(t time.Time) {
	u.standbyMu.Lock()
	defer u.standbyMu.Unlock()
	u.standbyStartTime = t
}

// monitorVehicleState keeps standbyStartTime in sync with the actual vehicle state.
// This runs for the lifetime of the service so TriggerReboot always has current data.
func (u *Updater) monitorVehicleState() {
	watcher := u.redis.NewVehicleWatcher(config.VehicleHashKey)

	// MDB-only: when the DBC is powered off mid-OTA its status field is left
	// frozen at whatever it was, because the DBC process dies without writing a
	// terminal state. Any such leftover blocks orchestrateDBC, which skips a DBC
	// that is not idle, and the DBC cannot clear it itself because it has no
	// power. That deadlocks until a reboot.
	//
	// Only clear the states the DBC's own recoverFromStuckState would clear
	// unconditionally anyway: downloading and preparing. Their resume data lives
	// on disk (the partial .tmp and FindMenderFileForVersion), not in this field,
	// so dropping it loses nothing. Deliberately NOT installing: that recovery
	// branch is conditional on menderNeedsReboot and can legitimately end at
	// pending-reboot, which is a decision only the DBC can make. Clearing it here
	// would make the DBC boot into idle and skip that branch. An interrupted
	// install therefore still self-heals the slow way, when the rider next powers
	// the scooter on.
	//
	// pending-reboot is excluded for the same reason. The DBC is powered off in
	// stand-by right after a successful install, so seeing it here is the normal
	// end of an update rather than a stuck state: the image is staged and needs
	// only the next power-on. recoverFromStuckState handles that on the DBC
	// itself, keeping the status while mender still needs the reboot and clearing
	// it (and notifying vehicle-service) once the reboot has happened. Clearing
	// it from here skips all of that. It was cleared here once, to stop a stuck
	// pending-reboot from making orchestrateDBC skip the DBC forever; that now
	// lives where it belongs, in orchestrateDBC not treating pending-reboot as
	// busy.
	if u.dbcStatus != nil {
		watcher.OnField("dashboard:power", func(power string) error {
			if power != "off" {
				return nil
			}
			dbcOTA, err := u.redis.GetDBCOTAStatus()
			if err != nil || !dbcStateIsStaleOnPowerOff(dbcOTA) {
				return nil
			}
			u.logger.Printf("[dbc-orchestrate] DBC powered off while status=%s; clearing stale state", dbcOTA)
			if err := u.dbcStatus.SetIdle(u.ctx); err != nil {
				u.logger.Printf("[dbc-orchestrate] Failed to clear DBC %s state: %v", dbcOTA, err)
			}
			return nil
		})
	}

	watcher.OnField("state", func(state string) error {
		if state == "stand-by" {
			if u.getStandbyStartTime().IsZero() {
				_, stateTs, err := u.redis.GetVehicleStateWithTimestamp(config.VehicleHashKey)
				if err == nil && !stateTs.IsZero() {
					u.setStandbyStartTime(stateTs)
					u.logger.Printf("Vehicle entered 'stand-by' at %s", stateTs.Format(time.RFC3339))
				} else {
					u.setStandbyStartTime(time.Now())
					u.logger.Printf("Vehicle entered 'stand-by' (no timestamp, using current time)")
				}
			}
		} else {
			prev := u.getStandbyStartTime()
			if !prev.IsZero() {
				u.logger.Printf("Vehicle left 'stand-by' (now: %s). Clearing standby timer.", state)
				u.setStandbyStartTime(time.Time{})
			}
		}
		return nil
	})

	if err := watcher.StartWithSync(); err != nil {
		u.logger.Printf("Failed to start vehicle state watcher: %v (standby tracking may be stale)", err)
		return
	}

	// Block until context is cancelled
	<-u.ctx.Done()
	_ = watcher.Stop()
}

// checkInitialStandbyState checks the initial vehicle state on startup and sets standby timestamp
func (u *Updater) checkInitialStandbyState() {
	currentState, stateTs, err := u.redis.GetVehicleStateWithTimestamp(config.VehicleHashKey)
	if err != nil {
		u.logger.Printf("Vehicle state: unknown (%v)", err)
		return
	}

	if currentState == "stand-by" {
		if !stateTs.IsZero() {
			u.setStandbyStartTime(stateTs)
			u.logger.Printf("Vehicle in 'stand-by' since %s (%v ago)", stateTs.Format(time.RFC3339), time.Since(stateTs))
		} else {
			u.setStandbyStartTime(time.Now())
			u.logger.Printf("Vehicle in 'stand-by' (no timestamp, using current time)")
		}
	} else {
		u.logger.Printf("Vehicle state: %s (will wait for stand-by before reboot)", currentState)
	}
}

// revalidateStandbyState re-validates the vehicle state after long-running operations
// If vehicle stayed in standby, state:timestamp will be unchanged and we preserve the original time.
// If vehicle left and re-entered standby, state:timestamp will reflect the new entry time.
func (u *Updater) revalidateStandbyState() {
	currentState, stateTs, err := u.redis.GetVehicleStateWithTimestamp(config.VehicleHashKey)
	if err != nil {
		u.logger.Printf("Failed to get vehicle state after long-running operation: %v (clearing standby timestamp)", err)
		u.setStandbyStartTime(time.Time{})
		return
	}

	if currentState == "stand-by" {
		if !stateTs.IsZero() {
			prev := u.getStandbyStartTime()
			if stateTs.Equal(prev) {
				u.logger.Printf("Vehicle still in 'stand-by' since %s (%v elapsed)", stateTs.Format(time.RFC3339), time.Since(stateTs))
			} else {
				u.setStandbyStartTime(stateTs)
				u.logger.Printf("Vehicle re-entered 'stand-by' at %s (%v ago)", stateTs.Format(time.RFC3339), time.Since(stateTs))
			}
		} else {
			u.setStandbyStartTime(time.Now())
			u.logger.Printf("Vehicle in 'stand-by' after operation (no timestamp) - using current time")
		}
	} else {
		u.logger.Printf("Vehicle not in 'stand-by' after operation (current: %s) - clearing standby timestamp", currentState)
		u.setStandbyStartTime(time.Time{})
	}
}

// listenForCommands listens for Redis commands on scooter:update:{component}
func (u *Updater) listenForCommands() {
	// Use redis-ipc HandleRequests to process commands
	u.redis.HandleUpdateCommands(u.config.Component, func(command string) error {
		u.handleCommand(command)
		return nil
	})
}

// handleCommand handles incoming Redis commands
func (u *Updater) handleCommand(command string) {
	switch {
	case strings.HasPrefix(command, "probe-hdelta:"):
		nonce := strings.TrimPrefix(command, "probe-hdelta:")
		if len(nonce) != 32 || strings.Trim(nonce, "0123456789abcdef") != "" {
			return
		}
		supported := "0"
		if _, err := exec.LookPath("hpatchz"); err == nil {
			supported = "1"
		}
		if err := u.redis.GetClient().Set("ota:hdelta-probe:"+u.config.Component+":"+nonce, supported, time.Minute); err != nil {
			u.logger.Printf("Failed to answer hdelta capability probe: %v", err)
		}

	case command == "check-now":
		u.logger.Printf("Manual update check triggered")
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			u.checkForUpdates(true)
		}()

	case strings.HasPrefix(command, "preview-channel:"):
		channel := strings.TrimSpace(strings.TrimPrefix(command, "preview-channel:"))
		if channel == "" {
			u.logger.Printf("Received preview-channel command with empty channel")
			return
		}
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			u.previewChannel(channel)
		}()

	case command == "apply-staged-updates":
		// Path-free: UMS stages the artifacts in this component's download
		// dir (the canonical /data/ota/<component>) and update-service
		// discovers what to install. See handleApplyStagedUpdates.
		u.logger.Printf("Received apply-staged-updates command")
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			u.handleApplyStagedUpdates()
		}()

	case strings.HasPrefix(command, "update-from-file:"):
		filePath := strings.TrimSpace(strings.TrimPrefix(command, "update-from-file:"))
		if filePath == "" {
			u.logger.Printf("Received invalid update-from-file command with empty path")
			return
		}
		u.logger.Printf("Received update-from-file command: %s", filePath)
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			u.handleUpdateFromFile(filePath)
		}()

	case strings.HasPrefix(command, "update-from-url:"):
		url := strings.TrimPrefix(command, "update-from-url:")
		u.logger.Printf("Received update-from-url command: %s", url)
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			u.handleUpdateFromURL(url)
		}()

	default:
		u.logger.Printf("Unknown update command: %s", command)
	}
}

// parseUpdateSource parses an update source (file path or URL) and extracts optional checksum
// Returns: (source, checksum, isURL)
func (u *Updater) parseUpdateSource(source string) (string, string, bool) {
	src, checksum := source, ""
	// Optional checksum suffix, returned as "sha256:<hex>" (the format
	// VerifyChecksum expects). Preferred "#sha256=<hex>" keeps the source a
	// valid URL (a fragment HTTP clients strip); ":sha256:<hex>" is the legacy
	// form. Match on the whole marker so the scheme colon in http(s):// or
	// file:// isn't mistaken for the separator.
	if idx := strings.Index(source, "#sha256="); idx != -1 {
		src = source[:idx]
		checksum = "sha256:" + source[idx+len("#sha256="):]
	} else if idx := strings.Index(source, ":sha256:"); idx != -1 {
		src = source[:idx]
		checksum = "sha256:" + source[idx+len(":sha256:"):]
	}
	return src, checksum, u.isURL(src)
}

// assetChecksum returns the "sha256:<hex>" checksum for the release asset with
// the given URL, taken from the channel JSON, or "" if absent (older channels
// without checksums still install, just unverified).
func assetChecksum(release Release, url string) string {
	for _, a := range release.Assets {
		if a.URL == url && a.Sha256 != "" {
			return "sha256:" + a.Sha256
		}
	}
	return ""
}

// installErrorCode classifies a mender install failure for the ota hash. An
// artifact too large for its slot is refused before anything is written, which
// is a different situation for whoever reads the hash than a failure partway
// through, so it gets its own code.
func installErrorCode(err error) string {
	if errors.Is(err, mender.ErrArtifactTooLarge) {
		return "image-too-large"
	}
	return "install-failed"
}

// isURL checks if the given string is a URL
func (u *Updater) isURL(source string) bool {
	return strings.HasPrefix(source, "http://") ||
		strings.HasPrefix(source, "https://") ||
		strings.HasPrefix(source, "file://")
}

// handleUpdateFromFile processes an update from a local file path
// Supports format: /path/to/file.mender or /path/to/file.mender:sha256:checksum
//
// Unlike the release path this does no variant matching, because there is no
// release asset name to match against: the file is whatever was staged. The
// artifact still carries artifact_depends.device_type in its header, and
// mender-update checks that against /var/lib/mender/device_type before it
// touches a partition, so a DBC image staged on an MDB is refused there rather
// than here. Size is the case mender does not cover, see checkArtifactFits.
func (u *Updater) handleUpdateFromFile(filePath string) {
	source, checksum, _ := u.parseUpdateSource(filePath)
	isURL := u.isURL(filePath)

	if isURL {
		u.handleUpdateFromURL(filePath)
		return
	}

	if !u.updateOpMu.TryLock() {
		u.logger.Printf("Update already in progress, ignoring file request: %s", source)
		if err := u.status.SetInstallRefused(u.ctx, "the scooter is already running an update"); err != nil {
			u.logger.Printf("Failed to record install refusal: %v", err)
		}
		return
	}
	defer u.updateOpMu.Unlock()

	// Refused without touching the status: this is not a failure of the image
	// under test, and the gate reads the component's status and error fields as
	// evidence about that image.
	if u.gateWindowIsOpen() {
		u.logger.Printf("Ignoring file update %s: the commit gate is evaluating a pending update", source)
		if err := u.status.SetInstallRefused(u.ctx, "the scooter is still completing the previous update"); err != nil {
			u.logger.Printf("Failed to record install refusal: %v", err)
		}
		return
	}

	u.logger.Printf("Processing update from local file: %s", source)

	if _, err := os.Stat(source); err != nil {
		u.logger.Printf("Error: file not found: %s", source)
		if err := u.status.SetError(u.ctx, "file-not-found", fmt.Sprintf("File not found: %s", source)); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	// Committed to work past this point (isURL delegation, lock contention and
	// a missing file are all handled above), so the heartbeat now covers both
	// the delta and full-image branches below.
	defer u.startHeartbeat()()

	switch {
	case strings.HasSuffix(source, ".mender"):
		// full image: continues with the flow below
	case isDeltaPath(source):
		// locally delivered delta (BLE OTA path): apply against the base
		// image of the running version, then install the assembled .mender.
		// A single delta is the one-file case of the chain path.
		u.applyLocalDeltaChainLocked([]string{source}, checksum)
		return
	default:
		u.logger.Printf("Error: file is not a .mender, .delta or .hdelta file: %s", source)
		if err := u.status.SetError(u.ctx, "invalid-file", fmt.Sprintf("File is not a .mender, .delta or .hdelta file: %s", source)); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	u.installLocalFullImage(source, checksum)
}

// installLocalFullImage publishes the target version, runs the DBC lifecycle
// around a local .mender install and installs through the shared tail. Caller
// must hold updateOpMu and have started the heartbeat (both callers do).
func (u *Updater) installLocalFullImage(source, checksum string) {
	// Fail early on a same-version full image instead of after the full
	// artifact write (see sameVersionInstallErr).
	if current, err := u.getCurrentVersion(); err != nil {
		u.logger.Printf("Cannot read installed %s version, skipping same-version check: %v", u.config.Component, err)
	} else if err := sameVersionInstallErr(version.FromFilename(source), current); err != nil {
		u.logger.Printf("Refusing update from file: %v", err)
		if err := u.status.SetError(u.ctx, "already-installed", err.Error()); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	u.logger.Printf("File exists: %s", source)

	var version string
	filename := filepath.Base(source)
	filename = strings.TrimSuffix(filename, ".mender")

	if strings.Contains(filename, "nightly-") {
		version = strings.ToLower(filename)
	} else if strings.Contains(filename, "testing-") {
		version = strings.ToLower(filename)
	} else if strings.HasPrefix(filename, "v") {
		version = filename
	} else {
		version = filename
	}

	u.logger.Printf("Detected version from filename: %s", version)

	if err := u.status.SetDownloading(u.ctx, version, "full"); err != nil {
		u.logger.Printf("Failed to set downloading status: %v", err)
		return
	}

	// The install hold must cover the checksum verification below, which reads
	// the whole artifact, exactly as it did when this tail lived in
	// handleUpdateFromFile. installAssembledAndReboot takes the same hold again
	// (idempotent) and removes it on the way out.
	if u.config.Component == "mdb" {
		if err := u.inhibitor.AddInstallInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to add install inhibit: %v", err)
		}
		defer func() {
			if err := u.inhibitor.RemoveInstallInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove install inhibit: %v", err)
			}
		}()
	}

	if u.config.Component == "dbc" {
		u.logger.Printf("Starting DBC file update - sending start-dbc command")
		if err := u.redis.PushUpdateCommand("start-dbc"); err != nil {
			u.logger.Printf("Failed to send start-dbc command: %v", err)
		}
		defer u.completeDBCLifecycleIfSafe()
	}

	if checksum != "" {
		u.logger.Printf("Verifying checksum for %s", source)
		if err := u.mender.VerifyChecksum(source, checksum); err != nil {
			u.logger.Printf("Checksum verification failed for %s: %v", source, err)
			if err := u.status.SetError(u.ctx, "checksum-mismatch", fmt.Sprintf("Checksum verification failed: %v", err)); err != nil {
				u.logger.Printf("Failed to set error status: %v", err)
			}
			return
		}
	}

	// A corrupt full image is removed so the next check re-fetches it instead
	// of failing on the same bytes. Deltas are verified by the applier, so
	// only this path needs the retry.
	u.installAssembledAndReboot(source, func(err error) bool {
		errStr := err.Error()
		isCorruptionError := strings.Contains(errStr, "gzip") ||
			strings.Contains(errStr, "checksum") ||
			strings.Contains(errStr, "corrupt") ||
			strings.Contains(errStr, "truncated")
		if !isCorruptionError {
			return false
		}
		u.logger.Printf("Installation failed due to file corruption, deleting corrupted file: %s", source)
		if removeErr := u.mender.RemoveFile(source); removeErr != nil {
			u.logger.Printf("Warning: Failed to delete corrupted file: %v", removeErr)
			return false
		}
		u.logger.Printf("Deleted corrupted file, restarting update check")
		u.restartCheckAfterCorruptFile(source, true)
		return true
	}, nil, true, "")
}

// normalizeDeltaBase normalizes an installed version_id for comparison against
// version tokens extracted from delta filenames: lowercase, "v" prefix for
// stable semver, and the channel prefix for legacy bare nightly/testing
// timestamps (os-release VERSION_IDs predating the "channel-" convention).
func normalizeDeltaBase(current, targetChannel string) string {
	c := strings.ToLower(strings.TrimSpace(current))
	if c == "" {
		return c
	}
	switch targetChannel {
	case "nightly", "testing":
		if !strings.HasPrefix(c, targetChannel+"-") && c[0] >= '0' && c[0] <= '9' {
			c = targetChannel + "-" + c
		}
	case "stable":
		if !strings.HasPrefix(c, "v") {
			c = "v" + c
		}
	}
	return c
}

// validateDeltaTarget checks that a locally delivered delta (target version
// from its filename) is applicable on top of the currently installed version.
// Returns nil and the normalized base version when the delta applies. The
// error strings are short on purpose: they are relayed to the phone via the
// ota hash with a 60-character limit.
func validateDeltaTarget(target, current string) (string, error) {
	if target == "" {
		return "", fmt.Errorf("cannot parse delta target version")
	}
	targetChannel := version.Channel(target)
	if targetChannel == "" {
		return "", fmt.Errorf("cannot determine delta channel")
	}
	if strings.TrimSpace(current) == "" {
		return "", fmt.Errorf("installed version unknown")
	}
	base := normalizeDeltaBase(current, targetChannel)
	if version.Channel(base) != targetChannel {
		return "", fmt.Errorf("delta is for channel %s, installed is %s", targetChannel, base)
	}
	if version.Compare(strings.ToLower(target), base) <= 0 {
		return "", fmt.Errorf("delta target %s not newer than installed", target)
	}
	return base, nil
}

// sameVersionInstallErr reports whether a locally delivered full .mender
// carries the version that is already running, so the caller can fail before
// the multi-minute mender write and the reboot / DBC power cycle it would
// trigger. Deltas are gated by validateDeltaTarget; this is the full-image
// equivalent. Best-effort by design: an unparseable target, an unknown
// installed version, or a channel mismatch proceeds — we can't tell, so we
// don't block (and a cross-channel reinstall may well be intentional).
func sameVersionInstallErr(target, current string) error {
	if target == "" {
		return nil
	}
	base := normalizeDeltaBase(current, version.Channel(target))
	if base == "" {
		return nil
	}
	if version.Compare(strings.ToLower(target), base) == 0 {
		return fmt.Errorf("%s is already installed", target)
	}
	return nil
}

// validateDeltaChain checks an ordered chain of delta target versions: every
// target must parse and sit on one channel, each must be strictly newer than
// the one before, and the first must be a valid successor of the installed
// version (validateDeltaTarget). It returns the normalized base version for
// the first link.
//
// Only the first link can be judged against the running version; a later
// link's real base is the previous delta's output. Whether the chain is
// contiguous in that sense — each delta's recorded old payload checksum
// matching the previous delta's new one — is checked against the deltas
// themselves by ApplyDownloadedDeltaChain, before anything is unpacked.
func validateDeltaChain(targets []string, current string) (string, error) {
	if len(targets) == 0 {
		return "", fmt.Errorf("empty delta chain")
	}
	base, err := validateDeltaTarget(targets[0], current)
	if err != nil {
		return "", err
	}
	channel := version.Channel(targets[0])
	for i := 1; i < len(targets); i++ {
		target := targets[i]
		if target == "" {
			return "", fmt.Errorf("cannot parse delta %d target version", i+1)
		}
		if version.Channel(target) != channel {
			return "", fmt.Errorf("delta %d is for channel %s, chain is %s", i+1, version.Channel(target), channel)
		}
		if version.Compare(strings.ToLower(target), strings.ToLower(targets[i-1])) <= 0 {
			return "", fmt.Errorf("delta %d (%s) not newer than %s", i+1, target, targets[i-1])
		}
	}
	return base, nil
}

// stagedPlan is what artifacts staged in a component download dir resolve to:
// exactly one of fullImage or deltas is set. The paths are absolute paths
// inside that download dir.
type stagedPlan struct {
	fullImage   string
	deltas      []string
	baseVersion string
}

// errNoStagedArtifacts is the normal post-success state of the download dir:
// nothing in it is newer than the running version, so there is nothing to
// install. After a completed UMS cycle the staged .mender has become the
// running version and is now the base, so this is not a failure and the
// handler must not publish an error for it.
var errNoStagedArtifacts = errors.New("no staged artifact applies to the running version")

// listStagedArtifacts returns the .mender and .delta files staged in dir, or
// empty slices when the dir does not exist yet. The base image of the running
// version always lives here, so a non-empty result says nothing on its own.
func listStagedArtifacts(dir string) (menders, deltas []string, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		switch {
		case strings.HasSuffix(entry.Name(), ".mender"):
			menders = append(menders, filepath.Join(dir, entry.Name()))
		case isDeltaPath(entry.Name()):
			deltas = append(deltas, filepath.Join(dir, entry.Name()))
		}
	}
	return menders, deltas, nil
}

// planStagedArtifacts classifies the artifacts staged in a component download
// dir against the running version and decides what to install. It implements
// the UMS drop contract:
//
//   - .mender files that are not newer than the running version are the delta
//     bases and old full images that live in this dir permanently. They are
//     ignored: the base for the running version has to be here for a delta to
//     apply at all, so it is never a conflict.
//   - a .mender newer than the running version staged together with any .delta,
//     or two or more such .mender files, is ambiguous. The caller refuses the
//     whole set and installs nothing.
//   - one newer .mender is the full image to install. Otherwise the deltas
//     newer than the running version are validated as one channel, strictly
//     increasing chain that starts at the running version.
//
// Deltas that are not newer than the running version are stale and ignored.
// Chain contiguity (a fork, or a delta that cannot be placed) is checked
// against the deltas' recorded payload checksums by ResolveStagedDeltaChain.
func planStagedArtifacts(current string, menders, deltas []string) (stagedPlan, error) {
	var newerMenders []string
	for _, path := range menders {
		target := version.FromFilename(path)
		if target == "" {
			// Unparsable: it cannot be shown to be newer, so treat it as an
			// old image. mender itself refuses a bad artifact.
			continue
		}
		base := normalizeDeltaBase(current, version.Channel(target))
		// A different channel is not a valid target for this install. Compare
		// falls back to lexicographic order across channels, so a leftover
		// testing-… artifact would rank above the running nightly-… image; gate
		// on the channel first, as the delta branch and the cleanup sweeps do.
		if !version.SameChannel(target, base) {
			continue
		}
		if version.Compare(strings.ToLower(target), base) <= 0 {
			continue
		}
		newerMenders = append(newerMenders, path)
	}

	var candidates []string
	for _, path := range deltas {
		target := version.FromFilename(path)
		if target == "" || version.Channel(target) == "" {
			// Unparsable or unknown channel: like the .mender branch above it
			// cannot be shown to be newer than the running version, so ignore
			// it. A partially transferred file or an artifact with an
			// unrecognised channel prefix must not refuse a legitimate chain
			// staged beside it.
			continue
		}
		if _, err := validateDeltaTarget(target, current); err != nil {
			continue // not newer than the running version; stale
		}
		candidates = append(candidates, path)
	}

	switch {
	case len(newerMenders) > 0 && len(candidates) > 0:
		// Only deltas that UMS could actually have staged count as a conflict.
		// A stray file the version test cannot judge (a partial transfer, a
		// manual/BLE leftover) must not block a legitimately staged image.
		return stagedPlan{}, fmt.Errorf("%d full image(s) newer than the running version staged together with %d delta(s); it is ambiguous whether to full-update or delta-update",
			len(newerMenders), len(candidates))
	case len(newerMenders) > 1:
		return stagedPlan{}, fmt.Errorf("%d full images newer than the running version are staged; it is ambiguous which one to install", len(newerMenders))
	case len(newerMenders) == 1:
		return stagedPlan{fullImage: newerMenders[0]}, nil
	case len(candidates) == 0:
		return stagedPlan{}, fmt.Errorf("%w %s", errNoStagedArtifacts, current)
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		return version.Compare(version.FromFilename(candidates[i]), version.FromFilename(candidates[j])) < 0
	})
	targets := make([]string, len(candidates))
	for i, p := range candidates {
		targets[i] = version.FromFilename(p)
	}
	baseVersion, err := validateDeltaChain(targets, current)
	if err != nil {
		return stagedPlan{}, err
	}
	return stagedPlan{deltas: candidates, baseVersion: baseVersion}, nil
}

// handleApplyStagedUpdates installs whatever UMS staged in this component's
// download dir with one mender install and one reboot. Unlike update-from-file
// the command carries no paths: update-service owns the discovery, so a staged
// delta chain is applied as one image without the caller naming its members.
func (u *Updater) handleApplyStagedUpdates() {
	if !u.updateOpMu.TryLock() {
		u.logger.Printf("Update already in progress, ignoring apply-staged-updates")
		return
	}
	defer u.updateOpMu.Unlock()
	defer u.startHeartbeat()()

	// Refused without touching the status, for the same reason as a file
	// install: a refusal here must not look like a failed image to the gate.
	if u.gateWindowIsOpen() {
		u.logger.Printf("Ignoring apply-staged-updates: the commit gate is evaluating a pending update")
		return
	}

	dir := u.mender.GetDownloadDir()
	menders, deltas, err := listStagedArtifacts(dir)
	if err != nil {
		u.stagedRefusal("staged-read-failed", fmt.Sprintf("cannot read staged updates in %s: %v", dir, err))
		return
	}

	current, err := u.getCurrentVersion()
	if err != nil || strings.TrimSpace(current) == "" {
		u.stagedRefusal("no-running-version", fmt.Sprintf("cannot determine the running %s version: %v", u.config.Component, err))
		return
	}

	plan, err := planStagedArtifacts(current, menders, deltas)
	if err != nil {
		if errors.Is(err, errNoStagedArtifacts) {
			// Not idle: ums-service finishes on this value instead of waiting out
			// its install liveness window.
			u.logger.Printf("No staged updates apply to the running %s version %s; nothing to install", u.config.Component, current)
			if noopErr := u.status.SetStagedNoop(u.ctx); noopErr != nil {
				u.logger.Printf("Failed to set staged-noop status: %v", noopErr)
			}
			return
		}
		u.stagedRefusal("staged-updates-refused", err.Error())
		return
	}

	if plan.fullImage != "" {
		u.logger.Printf("Staged updates resolve to full image %s", filepath.Base(plan.fullImage))
		u.installLocalFullImage(plan.fullImage, "")
		return
	}

	ordered, err := u.mender.ResolveStagedDeltaChain(plan.deltas, plan.baseVersion)
	if err != nil {
		u.stagedRefusal("staged-updates-refused", err.Error())
		return
	}
	u.logger.Printf("Staged updates resolve to a %d-delta chain ending at %s",
		len(ordered), filepath.Base(ordered[len(ordered)-1]))
	u.applyLocalDeltaChainLocked(ordered, "")
}

// applyLocalDeltaChain runs the injected delta-chain applier, falling back to
// the real mender.Manager method when the seam is unset. The production
// constructor always injects it; the fallback only keeps an Updater built
// directly by another test from panicking if its code reaches this path.
func (u *Updater) applyLocalDeltaChain(ctx context.Context, deltaPaths, targets []string, baseVersion string, progress mender.DeltaProgressCallback) (string, error) {
	if u.applyDeltaChain != nil {
		return u.applyDeltaChain(ctx, deltaPaths, targets, baseVersion, progress)
	}
	return u.mender.ApplyDownloadedDeltaChain(ctx, deltaPaths, targets, baseVersion, progress)
}

// stagedRefusal publishes an error status for a staged drop refused before
// anything was installed. A refusal during shutdown is suppressed like every
// other terminal write: a canceled context means the board is rebooting or the
// service is stopping, and the next instance restores the lifecycle.
func (u *Updater) stagedRefusal(code, detail string) {
	u.logger.Printf("Refusing staged updates (%s): %s", code, detail)
	if u.skipTerminalErrorOnShutdown("staged-update refusal") {
		return
	}
	if err := u.status.SetError(u.ctx, code, detail); err != nil {
		u.logger.Printf("Failed to set error status: %v", err)
	}
}

// applyLocalDeltaChainLocked applies a chain of already-staged local .delta
// files against the base image of the running version and installs the
// assembled .mender. A single delta is a chain of one, which is how the
// update-from-file delta path (BLE OTA) and the UMS chain command share this
// routine. checksum is an optional "sha256:<hex>" for the one-delta case;
// chain callers pass "".
//
// Caller must hold updateOpMu.
func (u *Updater) applyLocalDeltaChainLocked(deltaPaths []string, checksum string) {
	if len(deltaPaths) == 0 {
		u.logger.Printf("Error: no delta files provided")
		if u.skipTerminalErrorOnShutdown("empty delta chain") {
			return
		}
		if err := u.status.SetError(u.ctx, "delta-rejected", "no delta files provided"); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	for _, p := range deltaPaths {
		if !isDeltaPath(p) {
			u.logger.Printf("Error: file is not a .delta or .hdelta file: %s", p)
			if u.skipTerminalErrorOnShutdown("invalid delta file") {
				return
			}
			if err := u.status.SetError(u.ctx, "invalid-file", fmt.Sprintf("File is not a .delta or .hdelta file: %s", p)); err != nil {
				u.logger.Printf("Failed to set error status: %v", err)
			}
			return
		}
		if _, err := os.Stat(p); err != nil {
			u.logger.Printf("Error: file not found: %s", p)
			if u.skipTerminalErrorOnShutdown("missing delta file") {
				return
			}
			if err := u.status.SetError(u.ctx, "file-not-found", fmt.Sprintf("File not found: %s", p)); err != nil {
				u.logger.Printf("Failed to set error status: %v", err)
			}
			return
		}
	}

	targets := make([]string, len(deltaPaths))
	for i, p := range deltaPaths {
		targets[i] = version.FromFilename(p)
	}
	finalTarget := targets[len(targets)-1]
	chain := strings.Join(deltaPaths, ", ")

	currentVersion, err := u.getCurrentVersion()
	if err != nil {
		u.logger.Printf("Failed to get current %s version: %v", u.config.Component, err)
	}

	baseVersion, err := validateDeltaChain(targets, currentVersion)
	if err != nil {
		u.logger.Printf("Rejecting delta %s (installed %q): %v", chain, currentVersion, err)
		if u.skipTerminalErrorOnShutdown("delta rejection") {
			return
		}
		if statusErr := u.status.SetError(u.ctx, "delta-rejected", err.Error()); statusErr != nil {
			u.logger.Printf("Failed to set error status: %v", statusErr)
		}
		return
	}

	if _, ok := u.mender.FindMenderFileForVersion(baseVersion); !ok {
		u.logger.Printf("No base image for running version %s, cannot apply delta %s", currentVersion, chain)
		if u.skipTerminalErrorOnShutdown("missing base image") {
			return
		}
		if err := u.status.SetError(u.ctx, "no-base-image", "no base image for delta; full update required"); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	u.logger.Printf("Applying delta from file: %s (%s -> %s)", chain, baseVersion, finalTarget)

	if err := u.status.SetDownloading(u.ctx, strings.ToLower(finalTarget), "delta"); err != nil {
		u.logger.Printf("Failed to set downloading status: %v", err)
		return
	}

	if u.config.Component == "mdb" {
		if err := u.inhibitor.AddPreparingInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to add preparing inhibit: %v", err)
		}
		defer func() {
			if err := u.inhibitor.RemovePreparingInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove preparing inhibit: %v", err)
			}
		}()
	}

	if u.config.Component == "dbc" {
		u.logger.Printf("Starting DBC delta update - sending start-dbc command")
		if err := u.redis.PushUpdateCommand("start-dbc"); err != nil {
			u.logger.Printf("Failed to send start-dbc command: %v", err)
		}
		defer u.completeDBCLifecycleIfSafe()
	}

	if checksum != "" {
		u.logger.Printf("Verifying checksum for %s", deltaPaths[0])
		if err := u.mender.VerifyChecksum(deltaPaths[0], checksum); err != nil {
			u.logger.Printf("Checksum verification failed for %s: %v", deltaPaths[0], err)
			// CleanupDeltaFile logs its own failures; the error status set
			// below is what actually gets reported.
			_ = u.mender.CleanupDeltaFile(deltaPaths[0])
			if err := u.status.SetError(u.ctx, "checksum-mismatch", fmt.Sprintf("Checksum verification failed: %v", err)); err != nil {
				u.logger.Printf("Failed to set error status: %v", err)
			}
			return
		}
	}

	// Delta application is CPU-bound work
	if err := u.status.SetPreparing(u.ctx); err != nil {
		u.logger.Printf("Failed to set preparing status: %v", err)
	}
	if err := u.power.RequestOndemandGovernor(); err != nil {
		u.logger.Printf("Failed to request ondemand governor: %v", err)
	}

	// A chain apply runs for minutes, so hold off idle suspend for its whole
	// duration, as the URL/multi-delta path does. Bounded by
	// download-max-duration; a disabled cap means no hold (see holdSuspend).
	defer u.holdSuspend()()

	installProgressCallback := func(percent int) {
		if err := u.status.SetInstallProgress(u.ctx, percent); err != nil {
			u.logger.Printf("Failed to set install progress: %v", err)
		}
	}

	newMenderPath, err := u.applyLocalDeltaChain(u.ctx, deltaPaths, targets, baseVersion, installProgressCallback)
	if err != nil {
		if u.ctx.Err() != nil {
			u.logger.Printf("Delta apply interrupted (shutdown), staged deltas kept for retry")
			return
		}
		u.logger.Printf("Delta apply failed: %v", err)
		errType, errMsg := "delta-apply-failed", fmt.Sprintf("delta apply failed: %v", err)
		if errors.Is(err, mender.ErrDeltaBaseMismatch) {
			// Short on purpose: relayed to the phone through the ota hash.
			errType, errMsg = "delta-base-mismatch", "delta built for a different base image"
		}
		if err := u.status.SetError(u.ctx, errType, errMsg); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	if u.config.DryRun {
		u.logger.Printf("DRY-RUN: Delta applied, final mender file ready at: %s", newMenderPath)
		u.logger.Printf("DRY-RUN: Skipping mender-update install and reboot")
		if err := u.status.SetIdle(u.ctx); err != nil {
			u.logger.Printf("Failed to set idle status in dry run: %v", err)
		}
		return
	}

	// The preparation phase is over; installAssembledAndReboot takes the
	// install hold before removing the preparing hold, so power stays guarded
	// across the handover. The applier verified the per-file and rootfs
	// checksums of the assembled image, so there is no corruption-retry path
	// here (unlike raw downloads).
	u.installAssembledAndReboot(newMenderPath, nil, func() {
		u.mender.CleanupStaleDeltaFiles(deltaMaxAge)
	}, false, fmt.Sprintf(" (%s -> %s)", baseVersion, finalTarget))
}

// installAssembledAndReboot installs an assembled .mender artifact and drives
// the update through to the reboot. It is the tail every local install path
// shares — the full image from file, a single delta from file, and a delta
// chain from file — so the MDB install inhibit, the installing status, the
// pending-reboot transition, and the reboot-trigger handling exist once.
//
// The caller has already made the component power-safe for the preceding
// phase and published the downloading/preparing status. handleInstallError,
// if non-nil, gets the mender install error before the generic error status
// and returns true when it handled the failure itself (the full-image path
// uses this to drop a corrupt artifact). onInstalled, if non-nil, runs after a
// successful write and before pending-reboot. requireInstallingStatus aborts
// the install when the installing status cannot be published: that is the
// full-image path's long-standing behaviour, kept so a redis outage does not
// write an image it cannot then commit. The delta paths only log. detail is
// appended to the success log line, so the delta path keeps naming the
// base -> target it assembled.
func (u *Updater) installAssembledAndReboot(menderPath string, handleInstallError func(error) bool, onInstalled func(), requireInstallingStatus bool, detail string) {
	if err := u.status.SetInstalling(u.ctx); err != nil {
		u.logger.Printf("Failed to set installing status: %v", err)
		if requireInstallingStatus {
			return
		}
	}

	if u.config.Component == "mdb" {
		// Take the install hold before releasing the preparing hold, so there
		// is no window with neither (the ordering used everywhere else in this
		// file, e.g. the URL path and the release-channel delta path).
		if err := u.inhibitor.AddInstallInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to add install inhibit: %v", err)
		}
		if err := u.inhibitor.RemovePreparingInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to remove preparing inhibit: %v", err)
		}
		defer func() {
			if err := u.inhibitor.RemoveInstallInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove install inhibit: %v", err)
			}
		}()
	}

	if err := u.installMender(menderPath); err != nil {
		u.logger.Printf("Failed to install update from file %s: %v", menderPath, err)
		if handleInstallError != nil && handleInstallError(err) {
			return
		}
		if u.skipTerminalErrorOnShutdown("update install") {
			return
		}
		if err := u.status.SetError(u.ctx, installErrorCode(err), fmt.Sprintf("Failed to install update from file %s: %v", menderPath, err)); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	u.logger.Printf("Successfully installed update from file: %s%s", menderPath, detail)
	if onInstalled != nil {
		onInstalled()
	}

	if err := u.status.SetPendingReboot(u.ctx); err != nil {
		u.logger.Printf("Failed to set pending-reboot status: %v", err)
	}

	if err := u.TriggerReboot(u.config.Component, true); err != nil {
		u.logger.Printf("Failed to trigger %s reboot after file update: %v", u.config.Component, err)
		if !strings.Contains(err.Error(), "DRY-RUN") {
			u.setRebootTriggerError(u.config.Component, err)
			return
		}

		u.logger.Printf("Dry run: setting idle status for %s after file update", u.config.Component)
		if idleErr := u.status.SetIdle(u.ctx); idleErr != nil {
			u.logger.Printf("Failed to set idle status in dry run for %s: %v", u.config.Component, idleErr)
		}
	}
}

// handleUpdateFromURL processes an update from a URL
// Supports format: https://example.com/file.mender or https://example.com/file.mender:sha256:checksum
func (u *Updater) handleUpdateFromURL(url string) {
	source, checksum, _ := u.parseUpdateSource(url)

	if !u.updateOpMu.TryLock() {
		u.logger.Printf("Update already in progress, ignoring URL request: %s", source)
		return
	}
	defer u.updateOpMu.Unlock()
	defer u.startHeartbeat()()

	// Refused without touching the status, for the same reason as a file
	// install: a refusal here must not look like a failed image to the gate.
	if u.gateWindowIsOpen() {
		u.logger.Printf("Ignoring URL update %s: the commit gate is evaluating a pending update", source)
		return
	}

	if checksum != "" {
		u.logger.Printf("Checksum provided: %s", checksum)
	}

	// For DBC updates, notify vehicle-service to keep dashboard power on
	if u.config.Component == "dbc" {
		u.logger.Printf("Starting DBC URL update - sending start-dbc command")
		if err := u.redis.PushUpdateCommand("start-dbc"); err != nil {
			u.logger.Printf("Failed to send start-dbc command: %v", err)
		}
		defer u.completeDBCLifecycleIfSafe()
	}

	// Add download inhibit (MDB only, vehicle-service handles DBC power)
	if u.config.Component == "mdb" {
		if err := u.inhibitor.AddDownloadInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to add download inhibit: %v", err)
		}
		defer func() {
			if err := u.inhibitor.RemoveDownloadInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove download inhibit: %v", err)
			}
			if err := u.inhibitor.RemoveInstallInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove install inhibit: %v", err)
			}
		}()
	}

	u.logger.Printf("Processing update from URL: %s", source)

	updateMethod := u.getUpdateMethod()
	if err := u.status.SetDownloading(u.ctx, "unknown", updateMethod); err != nil {
		u.logger.Printf("Failed to set downloading status: %v", err)
		return
	}

	// Committed to transferring past this point: every early return above
	// this line must not take the inhibit.
	defer u.holdSuspend()()

	for i := range 5 {
		if u.ctx.Err() != nil {
			u.logger.Printf("Context cancelled during download attempt %d", i+1)
			return
		}

		u.logger.Printf("Starting download attempt %d/5", i+1)

		filePath, err := u.mender.DownloadAndVerify(u.ctx, source, checksum, func(downloaded, total int64) {
			if err := u.status.SetDownloadProgress(u.ctx, downloaded, total); err != nil {
				u.logger.Printf("Failed to update download progress: %v", err)
			}
		})

		if err != nil {
			u.logger.Printf("Download failed (attempt %d/5): %v", i+1, err)
			if i < 4 {
				sleepTime := time.Duration(1<<uint(i)) * time.Second
				u.logger.Printf("Waiting %v before retry...", sleepTime)
				select {
				case <-u.ctx.Done():
					return
				case <-time.After(sleepTime):
				}
				continue
			}
			u.logger.Printf("Failed to download update after 5 attempts: %v", err)
			if u.skipTerminalErrorOnShutdown("download") {
				return
			}
			if err := u.status.SetError(u.ctx, "download-failed", fmt.Sprintf("Failed to download update: %v", err)); err != nil {
				u.logger.Printf("Failed to set error status: %v", err)
			}
			return
		}

		u.logger.Printf("Successfully downloaded update to: %s", filePath)

		u.revalidateStandbyState()

		if err := u.status.SetInstalling(u.ctx); err != nil {
			u.logger.Printf("Failed to set installing status: %v", err)
			return
		}

		if u.config.Component == "mdb" {
			if err := u.inhibitor.AddInstallInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to add install inhibit: %v", err)
			}
			if err := u.inhibitor.RemoveDownloadInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove download inhibit: %v", err)
			}
		}

		if err := u.installMender(filePath); err != nil {
			u.logger.Printf("Failed to install update: %v", err)

			errStr := err.Error()
			isCorruptionError := strings.Contains(errStr, "gzip") ||
				strings.Contains(errStr, "checksum") ||
				strings.Contains(errStr, "corrupt") ||
				strings.Contains(errStr, "truncated")

			if isCorruptionError {
				u.logger.Printf("Installation failed due to file corruption, deleting corrupted file: %s", filePath)
				if removeErr := u.mender.RemoveFile(filePath); removeErr != nil {
					u.logger.Printf("Warning: Failed to delete corrupted file: %v", removeErr)
				} else {
					u.logger.Printf("Deleted corrupted file, restarting update check")
					u.restartCheckAfterCorruptFile(filePath, true)
					return
				}
			}

			if u.skipTerminalErrorOnShutdown("install") {
				return
			}
			if err := u.status.SetError(u.ctx, installErrorCode(err), fmt.Sprintf("Failed to install update: %v", err)); err != nil {
				u.logger.Printf("Failed to set error status: %v", err)
			}
			return
		}

		u.logger.Printf("Successfully installed update")

		if err := u.status.SetPendingReboot(u.ctx); err != nil {
			u.logger.Printf("Failed to set pending-reboot status: %v", err)
		}

		if u.config.Component == "mdb" {
			if err := u.inhibitor.RemoveInstallInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove install inhibit: %v", err)
			}
		}

		u.logger.Printf("Update installation complete, system will reboot to apply changes")

		if u.config.Component == "mdb" || u.config.Component == "dbc" {
			u.logger.Printf("%s update installed, triggering reboot", strings.ToUpper(u.config.Component))
			err := u.TriggerReboot(u.config.Component, true)
			if err != nil {
				u.logger.Printf("Failed to trigger %s reboot: %v", u.config.Component, err)
				if !strings.Contains(err.Error(), "DRY-RUN") {
					u.setRebootTriggerError(u.config.Component, err)
				}

				if u.config.DryRun || strings.Contains(err.Error(), "DRY-RUN") {
					u.logger.Printf("Dry run or simulated reboot: Simulating post-reboot state by setting idle status for %s.", u.config.Component)
					if idleErr := u.status.SetIdle(u.ctx); idleErr != nil {
						u.logger.Printf("Failed to set idle status in dry run for %s: %v", u.config.Component, idleErr)
					}
				}
			}
		} else {
			u.logger.Printf("Unknown component %s, cannot determine reboot strategy. Setting to idle.", u.config.Component)
			if err := u.status.SetIdle(u.ctx); err != nil {
				u.logger.Printf("Failed to set idle status for unknown component: %v", err)
			}
		}

		return
	}
}

// monitorSettingsChanges monitors Redis pub/sub for update method configuration changes
func (u *Updater) monitorSettingsChanges() {
	settingKey := fmt.Sprintf("updates.%s.method", u.config.Component)
	watcher := u.redis.NewSettingsWatcher()
	watcher.OnField(settingKey, func(value string) error {
		u.logger.Printf("Received settings change for %s: %s", settingKey, value)

		// Validate the method
		if value != "delta" && value != "full" {
			u.logger.Printf("Invalid update method value '%s', ignoring", value)
			return nil
		}

		// Update the cached value
		u.setUpdateMethod(value)
		return nil
	})

	if u.config.Component == "mdb" {
		watcher.OnField("updates.mdb.orchestrate-dbc", func(value string) error {
			u.logger.Printf("Received settings change for updates.mdb.orchestrate-dbc: %s", value)
			switch value {
			case "true", "false":
				u.setOrchestrateDBC(value == "true")
			default:
				// Setting cleared — fall back to the default (enabled)
				u.setOrchestrateDBC(u.resolveOrchestrateDBC())
			}
			return nil
		})
	}

	// StartWithSync replays the current hash through the handlers after
	// subscribing: settings-service reseeds the (non-persistent) hash at
	// every boot, and plain Start() would miss any field seeded between
	// our startup reads and the subscription.
	if err := watcher.StartWithSync(); err != nil {
		u.logger.Printf("Failed to start settings watcher: %v", err)
		return
	}
	defer watcher.Stop()

	// Wait for context cancellation
	<-u.ctx.Done()
	u.logger.Printf("Settings monitor stopped for %s", u.config.Component)
}

// updateCheckLoop periodically checks for updates. Reacts to runtime changes
// of config.CheckInterval via NotifyCheckIntervalChanged so that setting the
// interval to 0 actually stops the loop and changing it resets the timer.
func (u *Updater) updateCheckLoop() {
	// Initial check on startup if enabled
	if u.config.CheckInterval > 0 {
		u.checkForUpdates(false)
	}

	for {
		interval := u.config.CheckInterval

		if interval <= 0 {
			// Disabled — block until the interval is re-enabled or we shut down
			select {
			case <-u.ctx.Done():
				u.logger.Printf("Update check loop stopped")
				return
			case <-u.checkIntervalChanged:
				continue
			}
		}

		timer := time.NewTimer(interval)
		select {
		case <-u.ctx.Done():
			timer.Stop()
			u.logger.Printf("Update check loop stopped")
			return
		case <-u.checkIntervalChanged:
			if !timer.Stop() {
				<-timer.C
			}
			continue
		case <-timer.C:
			// Re-read in case the config was set to 0 just before the timer fired.
			if u.config.CheckInterval > 0 {
				u.checkForUpdates(false)
			}
		}
	}
}

// isDownloadBudgetAbort reports whether err is a download that was abandoned
// for being too slow, as opposed to a genuine failure. Budget aborts keep the
// partial file and feed the backoff ladder; failures do not.
func isDownloadBudgetAbort(err error) bool {
	return errors.Is(err, mender.ErrDownloadStalled) || errors.Is(err, mender.ErrDownloadBudgetExceeded)
}

// abortReasonFor maps a budget sentinel to the value published in
// download-abort-reason.
func abortReasonFor(err error) string {
	if errors.Is(err, mender.ErrDownloadStalled) {
		return "stalled"
	}
	return "budget-exceeded"
}

// recordDownloadAbort persists the abort against target and publishes the
// resulting skip count. bytesGained is how much this attempt actually
// transferred; an attempt that moved a meaningful amount resets the ladder
// rather than advancing it, because it was interrupted rather than hopeless.
//
// RecordAbort stores a rung index, not a count. The rung-to-count conversion
// happens here, once, right after the index is chosen, using whatever
// check-interval is current. This is the only place that conversion appears
// outside ShouldSkip: SetAborted needs a count to publish immediately, and
// ChecksToSkip is the same function ShouldSkip uses to recompute the count
// later, so the two never disagree about what a given rung means.
func (u *Updater) recordDownloadAbort(target string, err error, bytesGained int64) {
	reason := abortReasonFor(err)
	rungIndex, recErr := u.backoff.RecordAbort(target, bytesGained)
	if recErr != nil {
		u.logger.Printf("Failed to persist download backoff: %v", recErr)
	}
	skipChecks := 0
	if rungIndex >= 0 {
		skipChecks = backoff.ChecksToSkip(rungIndex, u.config.CheckInterval)
	}
	if setErr := u.status.SetAborted(u.ctx, reason, skipChecks); setErr != nil {
		u.logger.Printf("Failed to set aborted status: %v", setErr)
	}
}

// heartbeatInterval is how often a long operation proves it is still alive.
// Comfortably under vehicle-service's short watchdog so a single missed tick
// is not fatal.
const heartbeatInterval = 30 * time.Second

// startHeartbeat publishes a liveness marker for the whole duration of a long
// operation, including the quiet stretches: the delta retry wait and the
// connect-retry backoff both go minutes without writing anything else.
//
// Without it a consumer cannot tell an update that is wedged from one that is
// legitimately between attempts, and has to assume the generous case.
//
// Reference-counted on u.heartbeatCount: a long operation can start another
// long operation on top of itself while still running (performUpdateLocked,
// called directly from performDeltaUpdate's fallback path, while
// performDeltaUpdate's own heartbeat is still active). Without counting,
// that produces two goroutines ticking the same 30s write and racing to
// clear the same field when either one finishes. The goroutine is started
// only on the 0->1 transition and stopped (clearing the field) only on the
// 1->0 transition; every call in between just adjusts the count and shares
// the one goroutine already running.
func (u *Updater) startHeartbeat() func() {
	u.heartbeatMu.Lock()
	u.heartbeatCount++
	if u.heartbeatCount == 1 {
		stop := make(chan struct{})
		u.heartbeatStop = stop

		if err := u.status.SetHeartbeat(u.ctx, time.Now()); err != nil {
			u.logger.Printf("Failed to write initial heartbeat: %v", err)
		}

		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			// A plain defer at goroutine scope, not tied to which branch
			// below triggers the return: it fires exactly once per
			// goroutine on any exit path, including shutdown via
			// u.ctx.Done(), which a refcounted stop cannot observe if the
			// process goes down while the count is still above zero.
			defer func() {
				if err := u.status.ClearHeartbeat(u.ctx); err != nil {
					u.logger.Printf("Failed to clear heartbeat: %v", err)
				}
			}()
			ticker := time.NewTicker(heartbeatInterval)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-u.ctx.Done():
					return
				case <-ticker.C:
					if err := u.status.SetHeartbeat(u.ctx, time.Now()); err != nil {
						u.logger.Printf("Failed to write heartbeat: %v", err)
					}
				}
			}
		}()
	}
	u.heartbeatMu.Unlock()

	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			u.heartbeatMu.Lock()
			u.heartbeatCount--
			var stop chan struct{}
			if u.heartbeatCount <= 0 {
				// Clamp rather than trust the decrement blindly: every real
				// call site pairs start with exactly one stop via defer, so
				// this only ever fires the 1->0 transition in practice, but
				// clamping means a hypothetical extra decrement still can't
				// take the count negative and wedge the next 0->1 check.
				u.heartbeatCount = 0
				stop = u.heartbeatStop
				u.heartbeatStop = nil
			}
			u.heartbeatMu.Unlock()
			if stop != nil {
				close(stop)
			}
		})
	}
}

// holdSuspend takes the suspend inhibit for the duration of a transfer and
// returns the release function. The caller must defer the result on every
// path: a leaked inhibit keeps the MDB awake indefinitely.
//
// Unlike AddDownloadInhibit, this is not gated to the mdb component: the DBC
// downloads over the MDB's modem, so the MDB must stay awake for a DBC
// transfer too.
//
// download-max-duration is the wall-clock cap that bounds how long this hold
// can possibly last; 0 disables it. Taking the inhibit anyway with no cap in
// place would make the hold unbounded the moment a transfer stalls, which is
// exactly the AUX drain this mechanism exists to prevent. The two ship
// together or not at all, so a disabled cap means no hold this attempt.
func (u *Updater) holdSuspend() func() {
	// Read through the accessor, not the field: the settings watcher can
	// rewrite it at any time and the three budget fields are guarded.
	maxDuration, _, _ := u.config.DownloadBudget()
	if maxDuration <= 0 {
		u.logger.Printf("Warning: download-max-duration is disabled, not holding suspend for this transfer")
		return func() {}
	}

	if err := u.inhibitor.AddDownloadSuspendInhibit(u.config.Component); err != nil {
		u.logger.Printf("Failed to add download suspend inhibit: %v", err)
	}
	return func() {
		if err := u.inhibitor.RemoveDownloadSuspendInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to remove download suspend inhibit: %v", err)
		}
	}
}

// progressTracker turns the download progress callback into a bytes-gained
// figure for the backoff ladder. The callback reports cumulative bytes
// including any resumed offset, so the gain for this attempt is the span
// between the first and last report.
type progressTracker struct {
	first int64
	last  int64
	seen  bool
}

func (p *progressTracker) observe(downloaded int64) {
	if !p.seen {
		p.first = downloaded
		p.seen = true
	}
	p.last = downloaded
}

func (p *progressTracker) gained() int64 {
	if !p.seen {
		return 0
	}
	return p.last - p.first
}

// restartCheckAfterCorruptFile clears the current status to idle after a
// corrupted file was deleted, so the error status doesn't block further
// checks. If periodic checks are enabled, also kicks off an immediate check
// in a new goroutine so a fresh download can be attempted right away.
// With CheckInterval=0 (auto-checks disabled), we don't self-trigger and
// wait for the next manual trigger. The manual flag carries the origin of
// the failed update into the restarted check (see checkForUpdates).
func (u *Updater) restartCheckAfterCorruptFile(path string, manual bool) {
	if err := u.status.SetIdle(u.ctx); err != nil {
		u.logger.Printf("Failed to clear status after corrupt file: %v", err)
		return
	}
	// One immediate retry per file: an artifact published corrupt would
	// otherwise be downloaded in a loop. Scheduled checks still retry it.
	if u.config.CheckInterval == 0 || u.corruptRetried == path {
		return
	}
	u.corruptRetried = path
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		u.checkForUpdates(manual)
	}()
}

// NotifyCheckIntervalChanged signals updateCheckLoop to reload the configured
// check interval and reset its timer. Call this after mutating
// config.CheckInterval at runtime. Non-blocking; coalesces pending signals.
func (u *Updater) NotifyCheckIntervalChanged() {
	select {
	case u.checkIntervalChanged <- struct{}{}:
	default:
	}
}

// resolveCheckSettings reads the authoritative values before selecting a release.
// The settings watcher is asynchronous to the command queue; its cached values
// cannot order a preceding HSET relative to check-now.
func (u *Updater) resolveChannel() (string, error) {
	if u.config.ChannelFromCLI {
		return u.config.GetChannel(), nil
	}
	configured, err := u.redis.GetUpdateChannel(u.config.Component)
	if err != nil {
		return "", err
	}
	if configured != "" {
		return configured, nil
	}
	return u.config.FallbackChannel, nil
}

func (u *Updater) resolveCheckSettings() (channel, method string, err error) {
	channel, err = u.resolveChannel()
	if err != nil {
		return channel, "", err
	}
	method, err = u.redis.GetUpdateMethod(u.config.Component)
	return channel, method, err
}

// Values published as updates.<component>.last-attempt-result. They describe
// what one check attempt produced: "running" while it is still in flight, and
// one of the terminal values once it finishes.
const (
	checkResultRunning        = "running"
	checkResultUpdateStarted  = "update-started"
	checkResultUpToDate       = "up-to-date"
	checkResultNoRelease      = "no-release"
	checkResultNoAsset        = "no-asset"
	checkResultBackedOff      = "backed-off"
	checkResultReleasesFailed = "releases-unavailable"
	checkResultSettingsFailed = "settings-unavailable"
	checkResultNoChannel      = "channel-not-configured"
)

// startCheckAttempt records that a check attempt is in flight. The attempt
// timestamp is deliberately separate from last-check-time, which only moves
// once a check actually completes.
func (u *Updater) startCheckAttempt() {
	if err := u.redis.SetLastAttemptTime(u.config.Component, time.Now()); err != nil {
		u.logger.Printf("Warning: Failed to store attempt time: %v", err)
	}
	if err := u.redis.SetLastAttemptResult(u.config.Component, checkResultRunning); err != nil {
		u.logger.Printf("Warning: Failed to store attempt result: %v", err)
	}
}

// finishCheck records a completed check attempt and its result. The result is
// written before the completion time so anything keyed off last-check-time
// always sees the result that belongs to it.
func (u *Updater) finishCheck(result string) {
	if err := u.redis.SetLastAttemptResult(u.config.Component, result); err != nil {
		u.logger.Printf("Warning: Failed to store check result %q: %v", result, err)
	}
	if err := u.redis.SetLastUpdateCheckTime(u.config.Component, time.Now()); err != nil {
		u.logger.Printf("Warning: Failed to store last check time: %v", err)
	}
}

// failCheck records a result for an attempt that could not complete. It leaves
// last-check-time untouched so a failed attempt is not mistaken for a check.
func (u *Updater) failCheck(result string) {
	if err := u.redis.SetLastAttemptResult(u.config.Component, result); err != nil {
		u.logger.Printf("Warning: Failed to store check result %q: %v", result, err)
	}
}

// checkForUpdates checks for updates and initiates the update process if updates are available.
// manual is true when the check was requested explicitly (check-now command) rather than by
// the periodic timer; manual updates skip the 3-minute standby wait before an MDB reboot.
func (u *Updater) checkForUpdates(manual bool) {
	// Prevent concurrent update checks - if an update is already in progress, skip
	if !u.updateCheckMu.TryLock() {
		u.logger.Printf("Update check already in progress for %s, skipping duplicate request", u.config.Component)
		return
	}
	defer u.updateCheckMu.Unlock()

	// Check if we're waiting for a reboot - if so, defer updates
	currentStatus, err := u.status.GetStatus(u.ctx)
	if err != nil {
		u.logger.Printf("Failed to get current status: %v", err)
		return
	}

	// An error from a previous attempt is not "busy", it is a finished attempt
	// that failed. Treating it as busy latches the component: every subsequent
	// check, periodic or manual, returns here and OTA stays dead until the
	// service restarts. Clear it and carry on so a transient failure costs one
	// cycle rather than all of them.
	if currentStatus == status.StatusError {
		if u.hasUnresolvedActivation() {
			u.logger.Printf("Deferring update check: activation recovery is unresolved")
			return
		}
		u.logger.Printf("Component %s is in error state from a previous attempt, clearing it to retry", u.config.Component)
		if err := u.status.SetIdle(u.ctx); err != nil {
			u.logger.Printf("Failed to clear error status: %v", err)
			return
		}
		currentStatus = status.StatusIdle
	}

	if currentStatus != status.StatusIdle && currentStatus != "" {
		u.logger.Printf("Component %s is in %s state, deferring update check", u.config.Component, currentStatus)
		return
	}

	// From here on an attempt is in flight: record it before anything that can
	// fail, so a failed attempt is visible without moving last-check-time.
	u.startCheckAttempt()

	// Read settings when consuming the check, not from an independently updated
	// watcher cache. Keep the selected channel for the whole operation.
	channel, updateMethod, err := u.resolveCheckSettings()
	if err != nil || !config.IsValidChannel(channel) {
		code := checkResultSettingsFailed
		if err == nil {
			err = fmt.Errorf("No valid release channel is configured")
			code = checkResultNoChannel
		}
		u.logger.Printf("Skipping update check: %v", err)
		u.failCheck(code)
		if manual && u.updateOpMu.TryLock() {
			defer u.updateOpMu.Unlock()
			if statusErr := u.status.SetError(u.ctx, code, err.Error()); statusErr != nil {
				u.logger.Printf("Failed to report check configuration error: %v", statusErr)
			}
		}
		return
	}
	u.logger.Printf("Checking for updates for component %s on channel %s", u.config.Component, channel)

	// Get the currently installed version
	currentVersion, err := u.getCurrentVersion()
	if err != nil {
		u.logger.Printf("Failed to get current %s version: %v", u.config.Component, err)
		// Continue anyway - we might not have a version installed yet
		currentVersion = ""
	}

	// The manifest carries the newest release of every channel in one document,
	// which is also what lets the MDB preflight the DBC on the DBC's own channel.
	manifest, err := u.githubAPI.GetLatestByChannel()
	if err != nil {
		u.logger.Printf("Failed to get releases: %v", err)
		u.failCheck(checkResultReleasesFailed)
		return
	}

	// If running on MDB, check if DBC needs an update too (runs in parallel with MDB's own update)
	if u.config.Component == "mdb" {
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			u.orchestrateDBC(manifest)
		}()
	}

	// Get the variant_id to find releases for the correct variant
	variantID, err := u.redis.GetVariantID(u.config.Component)
	if err != nil {
		u.logger.Printf("Failed to get variant_id for component %s: %v (falling back to component name)", u.config.Component, err)
		variantID = u.config.Component
	}

	u.logger.Printf("Update method for %s: %s", u.config.Component, updateMethod)

	// Check for channel switch
	if currentVersion != "" {
		currentChannel := u.inferChannelFromVersion(currentVersion)
		if currentChannel != "" && currentChannel != channel {
			u.logger.Printf("Channel switch detected from %s to %s for component %s. Forcing full update.", currentChannel, channel, u.config.Component)
			updateMethod = "full"
		}
	}

	// If delta updates are configured and we have a current version
	if updateMethod == "delta" && currentVersion != "" {
		// A delta chain is built across several releases, so this path needs the
		// channel's release list and not only its newest entry.
		releases, err := u.githubAPI.GetReleases(channel)
		if err != nil {
			u.logger.Printf("Failed to get releases: %v", err)
			u.failCheck(checkResultReleasesFailed)
			return
		}

		// Attempt delta update for rootfs
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			u.performDeltaUpdate(releases, currentVersion, variantID, channel, false, manual)
		}()

		return
	}

	// Otherwise, use full update (either because full is configured or delta prerequisites not met)
	if updateMethod == "delta" && currentVersion == "" {
		u.logger.Printf("No current version found, using full update for initial installation")
	}

	// Find the latest release for our variant and channel.
	release, found, err := u.latestReleaseFor(manifest, channel, variantID)
	if err != nil {
		u.logger.Printf("Failed to get releases: %v", err)
		u.failCheck(checkResultReleasesFailed)
		return
	}
	if !found {
		u.logger.Printf("No release found for variant_id %s and channel %s", variantID, channel)
		u.finishCheck(checkResultNoRelease)
		return
	}

	u.logger.Printf("Found release %s, looking for asset matching variant_id: %s", release.TagName, variantID)

	// Find the .mender asset for the variant
	var assetURL string
	if asset, ok := releaseAsset(release, variantID, ".mender"); ok {
		assetURL = asset.URL
		u.logger.Printf("Found matching asset: %s", asset.Name)
	}

	if assetURL == "" {
		u.logger.Printf("No .mender asset found for variant_id %s in release %s", variantID, release.TagName)
		u.finishCheck(checkResultNoAsset)
	} else if !u.isUpdateNeeded(release) {
		u.logger.Printf("No update needed for component %s", u.config.Component)
		u.finishCheck(checkResultUpToDate)
	} else if skip, remaining := u.backoff.ShouldSkip(release.TagName, u.config.CheckInterval); skip {
		if err := u.status.SetSkipChecksRemaining(u.ctx, remaining); err != nil {
			u.logger.Printf("Failed to publish remaining backoff checks: %v", err)
		}
		u.logger.Printf("Skipping %s for %s: download backed off",
			release.TagName, u.config.Component)
		u.finishCheck(checkResultBackedOff)
	} else {
		u.logger.Printf("Update needed for %s: %s (using full update)", u.config.Component, release.TagName)
		u.wg.Add(1)
		go func() {
			defer u.wg.Done()
			u.performUpdate(release, assetURL, manual)
		}()
	}

}

// previewTimeout bounds a channel preview end to end. Long enough for one
// retry on a slow cellular link, short enough that the confirm screen reports
// a failure while the rider is still looking at it.
const previewTimeout = 20 * time.Second

// previewChannel answers what a switch to channel would fetch for this
// component, without changing any configuration or starting a download. The
// answer lands in the preview-* fields of the ota hash; scootui-qt asks both
// components and adds the sizes up before prompting the rider.
//
// The size reported is the full .mender artifact, which is what a channel
// switch actually downloads: checkForUpdates forces updateMethod to "full"
// whenever the installed version's channel differs from the configured one,
// because there is no delta base across channels.
func (u *Updater) previewChannel(channel string) {
	if !u.previewMu.TryLock() {
		u.logger.Printf("Channel preview already in progress for %s, ignoring request for %s",
			u.config.Component, channel)
		return
	}
	defer u.previewMu.Unlock()

	if !config.IsValidChannel(channel) {
		u.logger.Printf("Ignoring preview request for invalid channel %q", channel)
		if err := u.status.SetPreviewResult(u.ctx, channel, status.PreviewError, "", 0); err != nil {
			u.logger.Printf("Failed to publish preview result: %v", err)
		}
		return
	}

	if err := u.status.SetPreviewChecking(u.ctx, channel); err != nil {
		u.logger.Printf("Failed to publish preview status: %v", err)
	}

	publish := func(previewStatus, version string, size int64) {
		if err := u.status.SetPreviewResult(u.ctx, channel, previewStatus, version, size); err != nil {
			u.logger.Printf("Failed to publish preview result: %v", err)
		}
	}

	// Someone is standing at the dashboard waiting for this answer, so the
	// preview gets a deadline rather than the full retry ladder a background
	// check is happy to sit through.
	ctx, cancel := context.WithTimeout(u.ctx, previewTimeout)
	defer cancel()

	releases, err := u.githubAPI.GetLatestByChannelContext(ctx)
	if err != nil {
		u.logger.Printf("Preview for %s failed to fetch the release manifest: %v", u.config.Component, err)
		publish(status.PreviewError, "", 0)
		return
	}

	variantID, err := u.redis.GetVariantID(u.config.Component)
	if err != nil {
		u.logger.Printf("Preview failed to get variant_id for %s: %v (falling back to component name)",
			u.config.Component, err)
		variantID = u.config.Component
	}

	release, found, err := u.latestReleaseFor(releases, channel, variantID)
	if err != nil {
		u.logger.Printf("Preview for %s failed to fetch %s releases: %v", u.config.Component, channel, err)
		publish(status.PreviewError, "", 0)
		return
	}
	if !found {
		u.logger.Printf("Preview: no %s release for variant_id %s", channel, variantID)
		publish(status.PreviewUnavailable, "", 0)
		return
	}

	asset, ok := releaseAsset(release, variantID, ".mender")
	if !ok {
		// findLatestRelease already required a .mender asset for this variant,
		// so this only fires if the index changed underneath us.
		u.logger.Printf("Preview: release %s has no .mender asset for variant_id %s", release.TagName, variantID)
		publish(status.PreviewUnavailable, "", 0)
		return
	}

	method, downloadSize := u.previewDownloadPlan(ctx, channel, variantID, release, asset.Size)
	if err := u.status.SetPreviewResultWithPlan(u.ctx, channel, status.PreviewReady, release.TagName, asset.Size, method, downloadSize); err != nil {
		u.logger.Printf("Failed to publish preview result: %v", err)
	}
}

// previewDownloadPlan follows the same full/delta decision as checkForUpdates
// without starting an update. An empty method leaves the estimate unavailable.
func (u *Updater) previewDownloadPlan(ctx context.Context, channel, variantID string, release Release, fullSize int64) (string, int64) {
	if fullSize <= 0 {
		return "", 0
	}
	configuredChannel, updateMethod, err := u.resolveCheckSettings()
	if err != nil {
		return "", 0
	}
	currentVersion, err := u.getCurrentVersion()
	if err != nil || currentVersion == "" || configuredChannel != channel {
		return "full", fullSize
	}
	if !u.isUpdateNeeded(release) {
		return "none", 0
	}
	if currentChannel := u.inferChannelFromVersion(currentVersion); currentChannel != "" && currentChannel != channel {
		return "full", fullSize
	}
	if updateMethod != "delta" || u.mender == nil {
		return "full", fullSize
	}

	baseVersion := currentVersion
	if _, exists := u.mender.FindMenderFileForVersion(currentVersion); !exists {
		_, availableVersion, found := u.mender.FindLatestMenderFile(channel)
		if !found || availableVersion == "" {
			return "full", fullSize
		}
		baseVersion = availableVersion
	}
	releases, err := u.githubAPI.GetReleasesContext(ctx, channel)
	if err != nil {
		u.logger.Printf("Cannot estimate %s download: %v", channel, err)
		return "", 0
	}
	chain, err := u.buildDeltaChain(releases, baseVersion, channel, variantID)
	if err != nil {
		return "full", fullSize
	}
	if len(chain) == 0 {
		return "none", 0
	}
	if chain[0].strictV2 {
		basePath, found := u.mender.FindMenderFileForVersion(baseVersion)
		if !found || validateV2Chain(basePath, variantID, chain) != nil {
			return "full", fullSize
		}
	}
	if !strings.EqualFold(chain[len(chain)-1].TagName, release.TagName) {
		return "", 0
	}
	var total int64
	for _, step := range chain {
		asset, ok := releaseAsset(step, variantID, ".delta")
		if !ok {
			return "full", fullSize
		}
		total += asset.Size
	}
	if total <= 0 || total >= fullSize {
		return "full", fullSize
	}
	return "delta", total
}

// inferChannelFromVersion attempts to infer the channel from the version string
func (u *Updater) inferChannelFromVersion(version string) string {
	// Clean up version string (remove potential codename suffix like " (none)")
	version = strings.Split(version, " ")[0]

	if strings.HasPrefix(version, "nightly-") {
		return "nightly"
	}
	if strings.HasPrefix(version, "testing-") {
		return "testing"
	}
	if strings.HasPrefix(version, "v") || (len(version) > 0 && version[0] >= '0' && version[0] <= '9') {
		// Starts with 'v' or a number, assume stable
		return "stable"
	}
	return ""
}

// latestReleaseFor returns the newest release a channel offers for a variant.
// The manifest carries one release per channel, so when that entry holds no image
// for this variant, or the gate rolled it back, the channel's release list is
// fetched: an older release may still carry one. A manifest that does not carry
// the channel at all is treated the same way, so a manifest that has fallen
// behind or lost a channel does not take the channel down with it.
func (u *Updater) latestReleaseFor(manifest map[string]Release, channel, variantID string) (Release, bool, error) {
	if release, found := u.findLatestRelease(u.withoutGateRejectedReleases(manifestReleases(manifest, channel)), variantID, channel); found {
		return release, true, nil
	}

	releases, err := u.githubAPI.GetReleases(channel)
	if err != nil {
		return Release{}, false, err
	}
	release, found := u.findLatestRelease(u.withoutGateRejectedReleases(releases), variantID, channel)
	return release, found, nil
}

// manifestReleases returns the newest release of a channel as a one-element
// list, or nil when the manifest does not carry that channel. Every selection
// rule then applies the same way it does to a channel's release list.
func manifestReleases(manifest map[string]Release, channel string) []Release {
	release, ok := manifest[channel]
	if !ok {
		return nil
	}
	return []Release{release}
}

// releaseMatchesChannel reports whether a release belongs to a channel. Stable
// uses non-prerelease "v*" tags; nightly and testing use a channel- prefix on
// prereleases.
func releaseMatchesChannel(release Release, channel string) bool {
	switch channel {
	case "nightly":
		return release.Prerelease && strings.HasPrefix(release.TagName, "nightly-")
	case "testing":
		return release.Prerelease && strings.HasPrefix(release.TagName, "testing-")
	case "stable":
		return !release.Prerelease && strings.HasPrefix(release.TagName, "v")
	default:
		return strings.HasPrefix(release.TagName, channel+"-")
	}
}

// findLatestRelease returns the newest release in a list that carries an image
// for the variant.
func (u *Updater) findLatestRelease(releases []Release, variantID, channel string) (Release, bool) {
	var latestRelease Release
	found := false

	for _, release := range releases {
		if !releaseMatchesChannel(release, channel) {
			continue
		}

		// Check if the release has assets for the specified variant
		_, hasVariantAsset := releaseAsset(release, variantID, ".mender")

		if !hasVariantAsset {
			continue
		}

		// Comparison logic
		if !found {
			latestRelease = release
			found = true
			continue
		}

		// For stable, use semantic version comparison
		if channel == "stable" {
			if version.Compare(release.TagName, latestRelease.TagName) > 0 {
				latestRelease = release
			}
		} else {
			// For nightly/testing, rely on PublishedAt
			if release.PublishedAt.After(latestRelease.PublishedAt) {
				latestRelease = release
			}
		}
	}

	return latestRelease, found
}

// isUpdateNeeded checks if an update is needed for the current component
func (u *Updater) isUpdateNeeded(release Release) bool {
	// Get the currently installed version
	currentVersion, err := u.getCurrentVersion()
	if err != nil {
		u.logger.Printf("Failed to get current %s version: %v", u.config.Component, err)
		// If we can't get the current version, assume an update is needed
		return true
	}

	// If no version is installed, an update is needed
	if currentVersion == "" {
		u.logger.Printf("No %s version found, update needed", u.config.Component)
		return true
	}

	channel := config.InferChannelFromVersion(release.TagName)
	if !config.IsValidChannel(channel) {
		u.logger.Printf("Ignoring release with unrecognized channel: %s", release.TagName)
		return false
	}
	if currentChannel := config.InferChannelFromVersion(currentVersion); channel == "stable" && currentChannel != "" && currentChannel != channel {
		u.logger.Printf("Update needed for channel switch: current=%s, release=%s", currentVersion, release.TagName)
		return true
	}

	// Handle stable channel version comparison (vX.Y.Z)
	if channel == "stable" {
		// Current version might be just "1.2.3" or "v1.2.3", release tag is "v1.2.3"
		// Normalize both to ensure comparison works
		normCurrent := currentVersion
		if !strings.HasPrefix(normCurrent, "v") {
			normCurrent = "v" + normCurrent
		}

		if version.Compare(release.TagName, normCurrent) > 0 {
			u.logger.Printf("Update needed for %s (stable): current=%s, release=%s", u.config.Component, currentVersion, release.TagName)
			return true
		}

		u.logger.Printf("No update needed for %s (stable): current=%s, release=%s", u.config.Component, currentVersion, release.TagName)
		return false
	}

	// Handle nightly/testing channels (timestamp based: channel-YYYYMMDD...)
	// Handle nightly/testing channels (timestamp based: channel-YYYYMMDD...)
	normalizedReleaseVersion := strings.ToLower(release.TagName)
	normalizedCurrentVersion := strings.ToLower(currentVersion)

	// If current version is short (legacy), try to match it against the short part of release
	if !strings.HasPrefix(normalizedCurrentVersion, channel+"-") {
		parts := strings.Split(normalizedReleaseVersion, "-")
		if len(parts) >= 2 && normalizedCurrentVersion == parts[1] {
			u.logger.Printf("No update needed for %s: current=%s (legacy), release=%s", u.config.Component, currentVersion, normalizedReleaseVersion)
			return false
		}
	}

	if normalizedCurrentVersion != normalizedReleaseVersion {
		u.logger.Printf("Update needed for %s: current=%s, release=%s", u.config.Component, currentVersion, normalizedReleaseVersion)
		return true
	}

	u.logger.Printf("No update needed for %s: current=%s, release=%s", u.config.Component, currentVersion, normalizedReleaseVersion)
	return false
}

// getCurrentVersion gets the current version for this component
func (u *Updater) getCurrentVersion() (string, error) {
	return u.redis.GetComponentVersion(u.config.Component)
}

// performUpdate is the public entry point for a full update — acquires
// updateOpMu so it won't race with another in-flight update operation.
func (u *Updater) performUpdate(release Release, assetURL string, manual bool) {
	if !u.updateOpMu.TryLock() {
		u.logger.Printf("Update already in progress, skipping full update to %s", release.TagName)
		return
	}
	defer u.updateOpMu.Unlock()
	u.performUpdateLocked(release, assetURL, manual)
}

// performUpdateLocked does the actual update work. Caller must already hold
// updateOpMu — internal callers inside performDeltaUpdate / fallbackToFullUpdate
// run under the same lock and use this entry directly to avoid deadlock.
func (u *Updater) performUpdateLocked(release Release, assetURL string, manual bool) {
	// No early-exit guard here: the caller (performUpdate, or a delta path
	// falling back to a full update) already holds updateOpMu, so every call
	// is committed to doing work.
	defer u.startHeartbeat()()

	var strictAsset Asset
	if release.strictV2 {
		variant, err := u.redis.GetVariantID(u.config.Component)
		if err != nil {
			variant = u.config.Component
		}
		release.capabilities = runtimeCapabilities()
		asset, ok := releaseAsset(release, variant, ".mender")
		if !ok || asset.URL != assetURL {
			u.logger.Printf("V2 full image is no longer eligible")
			u.finishCheck(checkResultNoAsset)
			return
		}
		strictAsset = asset
	}

	u.logger.Printf("Starting update process for %s to version %s", u.config.Component, release.TagName)
	u.finishCheck(checkResultUpdateStarted)

	var version string
	if config.InferChannelFromVersion(release.TagName) == "stable" {
		version = release.TagName
	} else {
		// Use full tag name for nightly/testing too
		version = strings.ToLower(release.TagName)
	}

	// Step 1: Set downloading status, update method, and add download inhibitor
	if err := u.status.SetDownloading(u.ctx, version, "full"); err != nil {
		u.logger.Printf("Failed to set downloading status: %v", err)
		return
	}

	// For DBC updates, notify vehicle-service to keep dashboard power on
	if u.config.Component == "dbc" {
		u.logger.Printf("Starting DBC update - sending start-dbc command")
		if err := u.redis.PushUpdateCommand("start-dbc"); err != nil {
			u.logger.Printf("Failed to send start-dbc command: %v", err)
		}
	}

	if u.config.Component == "mdb" {
		if err := u.inhibitor.AddDownloadInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to add download inhibit: %v", err)
		}
	}

	// Request ondemand CPU governor for optimal download performance
	if err := u.power.RequestOndemandGovernor(); err != nil {
		u.logger.Printf("Failed to request ondemand governor: %v", err)
	}

	defer func() {
		if u.config.Component == "mdb" {
			if err := u.inhibitor.RemoveDownloadInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove download inhibit: %v", err)
			}
			if err := u.inhibitor.RemoveInstallInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove install inhibit: %v", err)
			}
		}
		if u.config.Component == "dbc" {
			u.completeDBCLifecycleIfSafe()
		}
	}()

	// Committed to transferring past this point: every early return above
	// this line must not take the inhibit.
	defer u.holdSuspend()()

	// Step 2: Download and verify the update
	var progress progressTracker
	progressCallback := func(downloaded, total int64) {
		progress.observe(downloaded)
		if err := u.status.SetDownloadProgress(u.ctx, downloaded, total); err != nil {
			u.logger.Printf("Failed to update download progress: %v", err)
		}
	}

	checksum := assetChecksum(release, assetURL)
	if checksum != "" {
		u.logger.Printf("Verifying download against channel checksum %s", checksum)
	} else {
		u.logger.Printf("No checksum in channel for %s; downloading unverified", assetURL)
	}
	filePath, err := u.mender.DownloadAndVerify(u.ctx, assetURL, checksum, progressCallback)
	if err != nil {
		if isDownloadBudgetAbort(err) {
			u.logger.Printf("Download of %s abandoned: %v", release.TagName, err)
			u.recordDownloadAbort(release.TagName, err, progress.gained())
			return
		}
		u.logger.Printf("Failed to download update: %v", err)
		if u.skipTerminalErrorOnShutdown("download") {
			return
		}
		if err := u.status.SetError(u.ctx, "download-failed", fmt.Sprintf("Failed to download update: %v", err)); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	if err := u.backoff.Clear(); err != nil {
		u.logger.Printf("Failed to clear download backoff after success: %v", err)
	}

	u.logger.Printf("Successfully downloaded update to: %s", filePath)
	if release.strictV2 {
		if err := validateV2FullFile(strictAsset, filePath); err != nil {
			u.logger.Printf("V2 full image metadata mismatch: %v", err)
			if removeErr := u.mender.RemoveFile(filePath); removeErr != nil {
				u.logger.Printf("Failed to remove invalid image: %v", removeErr)
			}
			if statusErr := u.status.SetError(u.ctx, "invalid-artifact", err.Error()); statusErr != nil {
				u.logger.Printf("Failed to set error status: %v", statusErr)
			}
			return
		}
	}

	// Re-validate vehicle state after long-running download operation
	// This ensures the 3-minute standby requirement starts fresh from the current state
	u.revalidateStandbyState()

	// Step 3: Set installing status and swap inhibitors
	if err := u.status.SetInstalling(u.ctx); err != nil {
		u.logger.Printf("Failed to set installing status: %v", err)
		return
	}

	if u.config.Component == "mdb" {
		if err := u.inhibitor.AddInstallInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to add install inhibit: %v", err)
		}
		if err := u.inhibitor.RemoveDownloadInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to remove download inhibit: %v", err)
		}
	}

	// Step 4: Install the update
	if err := u.installMender(filePath); err != nil {
		u.logger.Printf("Failed to install update: %v", err)

		// Check if this is a corruption error (gzip decompression, checksum failure, etc.)
		errStr := err.Error()
		isCorruptionError := strings.Contains(errStr, "gzip") ||
			strings.Contains(errStr, "checksum") ||
			strings.Contains(errStr, "corrupt") ||
			strings.Contains(errStr, "truncated")

		if isCorruptionError {
			u.logger.Printf("Installation failed due to file corruption, deleting corrupted file: %s", filePath)
			if removeErr := u.mender.RemoveFile(filePath); removeErr != nil {
				u.logger.Printf("Warning: Failed to delete corrupted file: %v", removeErr)
			} else {
				u.logger.Printf("Deleted corrupted file, restarting update check")
				u.restartCheckAfterCorruptFile(filePath, manual)
				return
			}
		}

		if u.skipTerminalErrorOnShutdown("install") {
			return
		}
		if err := u.status.SetError(u.ctx, installErrorCode(err), fmt.Sprintf("Failed to install update: %v", err)); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	u.logger.Printf("Successfully installed update")

	// The downloaded target is now the newest local .mender; reap any deltas it
	// supersedes before rebooting.
	u.mender.CleanupStaleDeltaFiles(deltaMaxAge)

	// Step 5: Set pending-reboot status and prepare for reboot
	if err := u.status.SetPendingReboot(u.ctx); err != nil {
		u.logger.Printf("Failed to set pending-reboot status: %v", err)
	}

	if u.config.Component == "mdb" {
		if err := u.inhibitor.RemoveInstallInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to remove install inhibit: %v", err)
		}
	}

	// Step 6: Trigger reboot (component will reboot automatically or system will reboot)
	u.logger.Printf("Update installation complete, system will reboot to apply changes")

	// Trigger reboot
	if u.config.Component == "mdb" || u.config.Component == "dbc" {
		u.logger.Printf("%s update installed, triggering reboot", strings.ToUpper(u.config.Component))
		err := u.TriggerReboot(u.config.Component, manual)
		if err != nil {
			u.logger.Printf("Failed to trigger %s reboot: %v", u.config.Component, err)
			// If reboot trigger fails (and not due to dry run), set status to error
			// The TriggerReboot method now logs "DRY-RUN..." itself.
			// We check if the error message contains "DRY-RUN" to avoid setting error status.
			if !strings.Contains(err.Error(), "DRY-RUN") {
				u.setRebootTriggerError(u.config.Component, err)
			}

			// If it was a dry run (error contains "DRY-RUN" or DryRun flag is true), simulate post-reboot.
			if u.config.DryRun || strings.Contains(err.Error(), "DRY-RUN") {
				u.logger.Printf("Dry run or simulated reboot: Simulating post-reboot state by setting idle status for %s.", u.config.Component)
				if idleErr := u.status.SetIdle(u.ctx); idleErr != nil {
					u.logger.Printf("Failed to set idle status in dry run for %s: %v", u.config.Component, idleErr)
				}
			}
		}
		// If TriggerReboot was successful (and not a dry run), the system/component will reboot/restart.
		// Status remains 'pending-reboot'.
	} else {
		u.logger.Printf("Unknown component %s, cannot determine reboot strategy. Setting to idle.", u.config.Component)
		if err := u.status.SetIdle(u.ctx); err != nil {
			u.logger.Printf("Failed to set idle status for unknown component: %v", err)
		}
	}
}

// deltaDownload represents a downloaded delta file
type deltaDownload struct {
	release   Release
	deltaPath string
	deltaURL  string
}

// performDeltaUpdate attempts to apply a chain of delta updates to reach the latest version
// deltaDownloadRetryInterval is how long to wait between download attempts for a
// single delta file. Downloads are resumable, so retries cost minimal bandwidth.
const deltaDownloadRetryInterval = 5 * time.Minute

// deltaDownloadMaxRetryDuration is the maximum total time to keep retrying a
// delta download before giving up and falling back to a full update. Scooters
// may have intermittent connectivity; 15 minutes covers most transient outages.
// Can safely be raised to 24*time.Hour for very patient update behaviour.
const deltaDownloadMaxRetryDuration = 15 * time.Minute

// deltaChecksumFailureLimit bounds retries on a checksum mismatch specifically.
// The time budget above assumes retries are cheap because downloads resume, but
// a failed checksum discards the file, so each further attempt re-fetches the
// whole delta. One re-download covers corruption in transit; a second identical
// failure means the published asset itself is bad and no amount of waiting will
// fix it, so fall back rather than pay for the delta again.
const deltaChecksumFailureLimit = 2

// deltaMaxAge is the age backstop for delta garbage collection: a delta the
// version test cannot judge (cross-channel, unparseable) is reaped once it is
// older than this.
const deltaMaxAge = 30 * 24 * time.Hour

func (u *Updater) performDeltaUpdate(releases []Release, currentVersion, variantID, channel string, isRecheck, manual bool) {
	// The recursive re-check call at the end of this function runs inside the
	// same goroutine that already holds updateOpMu, skip TryLock in that case
	// to avoid self-deadlocking on the non-reentrant mutex. That reasoning
	// still holds and is the one that actually requires this guard.
	//
	// startHeartbeat does not strictly need the same guard, being
	// reference-counted (see startHeartbeat): calling it again on the
	// recursive call would share the already-running goroutine rather than
	// start a second one. It sits under the same condition anyway, grouped
	// with the mutex it must track, so there is one condition to read here
	// instead of two that happen to agree.
	if !isRecheck {
		if !u.updateOpMu.TryLock() {
			u.logger.Printf("Update already in progress, skipping delta update")
			return
		}
		defer u.updateOpMu.Unlock()
		defer u.startHeartbeat()()
	}

	// Step 0: Determine the base version to start from
	// First, check if we have a mender file for the current running version
	baseVersion := currentVersion
	if _, exists := u.mender.FindMenderFileForVersion(currentVersion); !exists {
		// No mender file for current version - find the latest mender file we have for this channel
		_, menderVersion, found := u.mender.FindLatestMenderFile(channel)
		if !found || menderVersion == "" {
			u.logger.Printf("No local mender file for any version on channel %s, need full update", channel)
			u.fallbackToFullUpdate(releases, variantID, channel, "no local mender file to base delta chain on", manual)
			return
		}
		u.logger.Printf("No mender file for running version %s, using available mender file version %s as base", currentVersion, menderVersion)
		baseVersion = menderVersion
	}

	// Step 1: Build the delta chain from the base version
	deltaChain, err := u.buildDeltaChain(releases, baseVersion, channel, variantID)
	if err != nil {
		u.logger.Printf("Failed to build delta chain: %v", err)

		// Fall back to full update. Unlike the fallback that abandons a chain
		// mid-flight, this one is a fresh decision taken before anything has
		// been transferred, so it must honour the backoff: otherwise a scooter
		// whose chain will not build re-downloads the full image on every
		// check and never serves its ladder.
		latestRelease, found := u.findLatestRelease(u.withoutGateRejectedReleases(releases), variantID, channel)
		if !found {
			u.finishCheck(checkResultNoRelease)
			return
		}
		if !u.isUpdateNeeded(latestRelease) {
			u.finishCheck(checkResultUpToDate)
			return
		}
		if skip, remaining := u.backoff.ShouldSkip(latestRelease.TagName, u.config.CheckInterval); skip {
			if err := u.status.SetSkipChecksRemaining(u.ctx, remaining); err != nil {
				u.logger.Printf("Failed to publish remaining backoff checks: %v", err)
			}
			u.finishCheck(checkResultBackedOff)
			return
		}
		menderURL := u.findMenderAsset(latestRelease, variantID)
		if menderURL == "" {
			u.finishCheck(checkResultNoAsset)
			return
		}
		u.logger.Printf("Falling back to full update with latest version")
		u.performUpdateLocked(latestRelease, menderURL, manual)
		return
	}

	if len(deltaChain) == 0 {
		u.logger.Printf("Already at latest version %s (base: %s)", currentVersion, baseVersion)
		u.finishCheck(checkResultUpToDate)
		return
	}

	if deltaChain[0].strictV2 {
		basePath, found := u.mender.FindMenderFileForVersion(baseVersion)
		if !found {
			u.fallbackToFullUpdate(releases, variantID, channel, "delta base missing", manual)
			return
		}
		if err := validateV2Chain(basePath, variantID, deltaChain); err != nil {
			u.fallbackToFullUpdate(releases, variantID, channel, err.Error(), manual)
			return
		}
	}

	// chainTarget is the raw (non-lowercased) tag the chain lands on. It is the
	// key the backoff store is consulted and recorded under, matching the full
	// update path, which keys on release.TagName rather than the lowercased
	// latestVersion below.
	chainTarget := deltaChain[len(deltaChain)-1].TagName
	if skip, remaining := u.backoff.ShouldSkip(chainTarget, u.config.CheckInterval); skip {
		if err := u.status.SetSkipChecksRemaining(u.ctx, remaining); err != nil {
			u.logger.Printf("Failed to publish remaining backoff checks: %v", err)
		}
		u.logger.Printf("Skipping delta chain to %s: download backed off", chainTarget)
		u.finishCheck(checkResultBackedOff)
		return
	}

	// Get latest version from chain
	latestVersion := strings.ToLower(deltaChain[len(deltaChain)-1].TagName)

	// Calculate total delta size and compare with full update size
	var totalDeltaSize int64
	for _, release := range deltaChain {
		if asset, ok := releaseAsset(release, variantID, ".delta"); ok {
			totalDeltaSize += asset.Size
		}
	}

	// Find full update size from the latest release
	latestRelease := deltaChain[len(deltaChain)-1]
	var fullUpdateSize int64
	if asset, ok := releaseAsset(latestRelease, variantID, ".mender"); ok {
		fullUpdateSize = asset.Size
	}

	// If total delta size >= full update size, use full update instead
	if fullUpdateSize > 0 && totalDeltaSize >= fullUpdateSize {
		u.logger.Printf("Total delta size (%d bytes) >= full update size (%d bytes), using full update instead",
			totalDeltaSize, fullUpdateSize)
		menderURL := u.findMenderAsset(latestRelease, variantID)
		if menderURL == "" {
			u.finishCheck(checkResultNoAsset)
			return
		}
		u.performUpdateLocked(latestRelease, menderURL, manual)
		return
	}

	if totalDeltaSize > 0 && fullUpdateSize > 0 {
		u.logger.Printf("Delta chain size: %d bytes, full update: %d bytes (saving %d bytes)",
			totalDeltaSize, fullUpdateSize, fullUpdateSize-totalDeltaSize)
	}

	// Log the delta chain
	deltaVersionList := make([]string, len(deltaChain))
	for i, release := range deltaChain {
		deltaVersionList[i] = release.TagName
	}
	u.logger.Printf("Delta chain for %s: %s -> [%s] (%d deltas, %d bytes vs %d full)",
		u.config.Component, baseVersion, strings.Join(deltaVersionList, ", "), len(deltaChain), totalDeltaSize, fullUpdateSize)

	// Set status
	if err := u.status.SetDownloading(u.ctx, latestVersion, "delta"); err != nil {
		u.logger.Printf("Failed to set downloading status: %v", err)
	}
	u.finishCheck(checkResultUpdateStarted)

	// For DBC updates, notify vehicle-service to keep dashboard power on
	if u.config.Component == "dbc" {
		u.logger.Printf("Starting DBC multi-delta update - sending start-dbc command")
		if err := u.redis.PushUpdateCommand("start-dbc"); err != nil {
			u.logger.Printf("Failed to send start-dbc command: %v", err)
		}
	}

	// Add power inhibit (MDB only, vehicle-service handles DBC power)
	if u.config.Component == "mdb" {
		if err := u.inhibitor.AddDownloadInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to add download inhibit: %v", err)
		}
	}

	// Request ondemand CPU governor
	if err := u.power.RequestOndemandGovernor(); err != nil {
		u.logger.Printf("Failed to request ondemand governor: %v", err)
	}

	defer func() {
		if u.config.Component == "mdb" {
			if err := u.inhibitor.RemoveDownloadInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove download inhibit: %v", err)
			}
			if err := u.inhibitor.RemovePreparingInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove preparing inhibit: %v", err)
			}
			if err := u.inhibitor.RemoveInstallInhibit(u.config.Component); err != nil {
				u.logger.Printf("Failed to remove install inhibit: %v", err)
			}
		}
		if u.config.Component == "dbc" {
			u.completeDBCLifecycleIfSafe()
		}
	}()

	// Committed to transferring past this point: every early return above
	// this line must not take the inhibit. This one hold covers the whole
	// function, including the opportunistic extra-delta download further
	// down and the recursive re-check call: both run inline in this same
	// call, before this defer fires.
	defer u.holdSuspend()()

	// deltaProgress tracks bytes gained by the current download attempt, for
	// the backoff ladder. It is a plain value reset by reassignment at the top
	// of each attempt in the retry loop below: downloadProgressCallback is
	// defined once here and shared across every delta and every retry, but a
	// Go closure captures the variable itself, not a snapshot, so resetting
	// deltaProgress in the loop is visible to the callback without needing a
	// pointer or a separate Reset method.
	var deltaProgress progressTracker

	// Progress callback for downloads (we'll track total across all deltas)
	downloadProgressCallback := func(downloaded, total int64) {
		deltaProgress.observe(downloaded)
		if err := u.status.SetDownloadProgress(u.ctx, downloaded, total); err != nil {
			u.logger.Printf("Failed to set download progress: %v", err)
		}
	}

	// Delta application progress reported as install progress
	installProgressCallback := func(percent int) {
		if err := u.status.SetInstallProgress(u.ctx, percent); err != nil {
			u.logger.Printf("Failed to set install progress: %v", err)
		}
	}

	// Step 2: Download all deltas upfront
	downloads := make([]deltaDownload, len(deltaChain))

	for i, release := range deltaChain {
		// abandonChain discards the deltas fetched so far and falls back to a
		// full update. CleanupDeltaFile logs its own failures; we're already
		// falling back, so there's nowhere further to report them.
		abandonChain := func(reason string) {
			for j := range i {
				if downloads[j].deltaPath != "" {
					_ = u.mender.CleanupDeltaFile(downloads[j].deltaPath)
				}
			}
			u.fallbackToFullUpdate(releases, variantID, channel, reason, manual)
		}

		deltaURL := ""
		if asset, ok := releaseAsset(release, variantID, ".delta"); ok {
			deltaURL = asset.URL
		}

		if deltaURL == "" {
			u.logger.Printf("No delta asset found for %s, cannot continue", release.TagName)
			abandonChain("no delta asset found")
			return
		}

		downloads[i].release = release
		downloads[i].deltaURL = deltaURL

		// Download with patient retry — a download interrupted mid-transfer
		// resumes, so retrying one costs minimal extra bandwidth. A checksum
		// mismatch is the exception: the file is discarded, so the retry pays
		// for the whole delta again. Those get their own, much tighter budget.
		downloadDeadline := time.Now().Add(deltaDownloadMaxRetryDuration)
		checksumFailures := 0
		var deltaPath string
		for attempt := 1; ; attempt++ {
			if attempt > 1 {
				u.logger.Printf("Downloading delta %d/%d: %s (retry %d)", i+1, len(deltaChain), release.TagName, attempt)
			}
			// Reset per attempt, not per delta: the tracker must measure what
			// this attempt gained, since a resumed retry's first callback
			// report already reflects the previous attempt's progress.
			deltaProgress = progressTracker{}
			var err error
			deltaPath, err = u.mender.DownloadDelta(u.ctx, deltaURL, assetChecksum(release, deltaURL), downloadProgressCallback)
			if err == nil {
				break
			}
			if isDownloadBudgetAbort(err) {
				// Do not abandonChain here. abandonChain falls back to the full
				// image, and escalating to a larger artifact because a smaller
				// one was too slow is exactly wrong on a starved link.
				u.logger.Printf("Delta download for %s abandoned: %v", release.TagName, err)
				u.recordDownloadAbort(chainTarget, err, deltaProgress.gained())
				return
			}
			if errors.Is(err, mender.ErrAssetUnavailable) {
				// The release was pruned from the host; the chain can never complete.
				// Stop retrying and fall back to a full update immediately.
				u.logger.Printf("Delta asset for %s unavailable, falling back to full update: %v", release.TagName, err)
				abandonChain(fmt.Sprintf("delta asset unavailable: %v", err))
				return
			}
			if errors.Is(err, mender.ErrChecksumMismatch) {
				checksumFailures++
				if checksumFailures >= deltaChecksumFailureLimit {
					u.logger.Printf("Delta for %s failed verification %d times, the published asset is bad: %v",
						release.TagName, checksumFailures, err)
					abandonChain(fmt.Sprintf("delta failed verification %d times: %v", checksumFailures, err))
					return
				}
			}
			if time.Now().After(downloadDeadline) {
				u.logger.Printf("Download failed after %v of retries: %v", deltaDownloadMaxRetryDuration, err)
				abandonChain(fmt.Sprintf("download failed after retries: %v", err))
				return
			}
			remaining := time.Until(downloadDeadline)
			wait := min(remaining, deltaDownloadRetryInterval)
			u.logger.Printf("Download attempt failed, retrying in %v: %v", wait, err)
			select {
			case <-u.ctx.Done():
				return
			case <-time.After(wait):
			}
		}
		if release.strictV2 {
			asset, ok := releaseAsset(release, variantID, ".delta")
			if !ok || validateV2DeltaFile(asset, deltaPath) != nil {
				_ = u.mender.CleanupDeltaFile(deltaPath)
				abandonChain("downloaded delta metadata differs from v2 index")
				return
			}
		}
		downloads[i].deltaPath = deltaPath
		u.logger.Printf("Downloaded delta %d/%d: %s", i+1, len(deltaChain), release.TagName)
	}

	u.logger.Printf("All %d deltas downloaded, applying chain", len(downloads))

	// Transition to preparing: delta application is CPU-bound work
	if err := u.status.SetPreparing(u.ctx); err != nil {
		u.logger.Printf("Failed to set preparing status: %v", err)
	}

	// Swap inhibitors: preparing inhibit replaces download inhibit
	if u.config.Component == "mdb" {
		if err := u.inhibitor.AddPreparingInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to add preparing inhibit: %v", err)
		}
		if err := u.inhibitor.RemoveDownloadInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to remove download inhibit: %v", err)
		}
	}

	// Step 3: Apply all deltas in a single unpack/repack cycle
	deltaPaths := make([]string, len(downloads))
	deltaVersions := make([]string, len(downloads))
	for i, dl := range downloads {
		deltaPaths[i] = dl.deltaPath
		deltaVersions[i] = strings.ToLower(dl.release.TagName)
	}

	finalMenderPath, err := u.mender.ApplyDownloadedDeltaChain(u.ctx, deltaPaths, deltaVersions, baseVersion, installProgressCallback)
	if err != nil {
		if u.ctx.Err() != nil {
			u.logger.Printf("Delta chain interrupted (shutdown), will retry next run")
			return
		}
		u.logger.Printf("Delta chain apply failed: %v", err)
		u.fallbackToFullUpdate(releases, variantID, channel, fmt.Sprintf("chain apply failed: %v", err), manual)
		return
	}

	workingVersion := deltaVersions[len(deltaVersions)-1]
	u.logger.Printf("Delta chain applied successfully: %d deltas, now at %s", len(downloads), workingVersion)

	if err := u.backoff.Clear(); err != nil {
		u.logger.Printf("Failed to clear download backoff after success: %v", err)
	}

	// Step 4: Check for additional deltas released during the update
	if u.ctx.Err() != nil {
		return
	}
	if !latestRelease.strictV2 {
		freshReleases, err := u.githubAPI.GetReleases(channel)
		if err != nil {
			u.logger.Printf("Warning: Failed to check for new releases: %v (proceeding with install)", err)
		} else {
			additionalChain, err := u.buildDeltaChain(freshReleases, workingVersion, channel, variantID)
			if err == nil && len(additionalChain) > 0 {
				u.logger.Printf("Found %d additional deltas released during update", len(additionalChain))

				newLatestVersion := strings.ToLower(additionalChain[len(additionalChain)-1].TagName)
				if err := u.status.SetUpdateVersion(u.ctx, newLatestVersion); err != nil {
					u.logger.Printf("Failed to update target version: %v", err)
				}

				for i, release := range additionalChain {
					if u.ctx.Err() != nil {
						u.logger.Printf("Shutdown during additional deltas, will resume next run")
						return
					}

					deltaURL := ""
					if asset, ok := releaseAsset(release, variantID, ".delta"); ok {
						deltaURL = asset.URL
					}

					if deltaURL == "" {
						u.logger.Printf("No delta asset for additional release %s, stopping here", release.TagName)
						break
					}

					targetVersion := strings.ToLower(release.TagName)
					u.logger.Printf("Additional delta %d/%d: %s -> %s", i+1, len(additionalChain), workingVersion, targetVersion)

					deltaPath, err := u.mender.DownloadDelta(u.ctx, deltaURL, assetChecksum(release, deltaURL), downloadProgressCallback)
					if err != nil {
						if u.ctx.Err() != nil {
							return
						}
						u.logger.Printf("Failed to download additional delta: %v (proceeding with install)", err)
						break
					}

					newMenderPath, err := u.mender.ApplyDownloadedDelta(u.ctx, deltaPath, workingVersion, installProgressCallback)
					if err != nil {
						if u.ctx.Err() != nil {
							return
						}
						u.logger.Printf("Failed to apply additional delta: %v (proceeding with install)", err)
						break
					}

					workingVersion = targetVersion
					finalMenderPath = newMenderPath
					u.logger.Printf("Additional delta applied: now at %s", workingVersion)
				}
			} else {
				u.logger.Printf("No additional deltas found")
			}
		}
	}

	u.logger.Printf("All deltas applied successfully, final mender file: %s", finalMenderPath)

	// One-time re-check: fetch releases fresh to catch anything published while we were
	// applying the delta chain. If a newer version exists, restart from the just-assembled
	// version rather than installing something already stale.
	// isRecheck guards against looping if nightlies publish faster than deltas apply.
	if !isRecheck && !latestRelease.strictV2 {
		recheckReleases, err := u.githubAPI.GetReleases(channel)
		if err != nil {
			u.logger.Printf("Re-check API call failed: %v (proceeding with install)", err)
		} else if newerChain, err := u.buildDeltaChain(recheckReleases, workingVersion, channel, variantID); err == nil && len(newerChain) > 0 {
			newerVersion := strings.ToLower(newerChain[len(newerChain)-1].TagName)
			u.logger.Printf("Newer version %s published while applying delta chain; restarting from assembled %s", newerVersion, workingVersion)
			u.performDeltaUpdate(recheckReleases, workingVersion, variantID, channel, true, manual)
			return
		}
	}

	// Re-validate vehicle state after long-running delta patch operation
	// This ensures the 3-minute standby requirement starts fresh from the current state
	u.revalidateStandbyState()

	// If dry-run mode, stop here - don't install or reboot
	if u.config.DryRun {
		u.logger.Printf("DRY-RUN: Multi-delta update complete. Final mender file ready at: %s", finalMenderPath)
		u.logger.Printf("DRY-RUN: Skipping mender-update install and reboot")
		if err := u.status.SetIdle(u.ctx); err != nil {
			u.logger.Printf("Failed to set idle status in dry run: %v", err)
		}
		return
	}

	// Step 4: Install the update, swap from preparing to install inhibitor
	if err := u.status.SetInstalling(u.ctx); err != nil {
		u.logger.Printf("Failed to set installing status: %v", err)
	}
	if u.config.Component == "mdb" {
		if err := u.inhibitor.AddInstallInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to add install inhibit: %v", err)
		}
		if err := u.inhibitor.RemovePreparingInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to remove preparing inhibit: %v", err)
		}
	}
	if err := u.installMender(finalMenderPath); err != nil {
		u.logger.Printf("Failed to install delta-generated update: %v", err)

		// Check if this is a corruption error (gzip decompression, checksum failure, etc.)
		errStr := err.Error()
		isCorruptionError := strings.Contains(errStr, "gzip") ||
			strings.Contains(errStr, "checksum") ||
			strings.Contains(errStr, "corrupt") ||
			strings.Contains(errStr, "truncated")

		if isCorruptionError {
			u.logger.Printf("Installation failed due to file corruption, deleting corrupted file: %s", finalMenderPath)
			if removeErr := u.mender.RemoveFile(finalMenderPath); removeErr != nil {
				u.logger.Printf("Warning: Failed to delete corrupted file: %v", removeErr)
			} else {
				u.logger.Printf("Deleted corrupted file, restarting update check")
				u.restartCheckAfterCorruptFile(finalMenderPath, manual)
				return
			}
		}

		if u.skipTerminalErrorOnShutdown("delta-generated install") {
			return
		}
		if err := u.status.SetError(u.ctx, installErrorCode(err), fmt.Sprintf("Failed to install delta-generated update: %v", err)); err != nil {
			u.logger.Printf("Failed to set error status: %v", err)
		}
		return
	}

	u.logger.Printf("Successfully installed delta update")

	// The assembled target mender is the newest local .mender and consumed chain
	// deltas are gone; reap remaining superseded deltas before rebooting.
	u.mender.CleanupStaleDeltaFiles(deltaMaxAge)

	// Step 5: Set pending-reboot status and prepare for reboot
	if err := u.status.SetPendingReboot(u.ctx); err != nil {
		u.logger.Printf("Failed to set pending-reboot status: %v", err)
	}

	if u.config.Component == "mdb" {
		if err := u.inhibitor.RemoveInstallInhibit(u.config.Component); err != nil {
			u.logger.Printf("Failed to remove install inhibit: %v", err)
		}
	}

	// Step 6: Trigger reboot
	u.logger.Printf("Delta update installation complete, system will reboot to apply changes")

	// Trigger reboot
	if u.config.Component == "mdb" || u.config.Component == "dbc" {
		u.logger.Printf("%s delta update installed, triggering reboot", strings.ToUpper(u.config.Component))
		err := u.TriggerReboot(u.config.Component, manual)
		if err != nil {
			u.logger.Printf("Failed to trigger %s reboot: %v", u.config.Component, err)
			if !strings.Contains(err.Error(), "DRY-RUN") {
				u.setRebootTriggerError(u.config.Component, err)
			}

			// If it was a dry run, simulate post-reboot
			if u.config.DryRun || strings.Contains(err.Error(), "DRY-RUN") {
				u.logger.Printf("Dry run or simulated reboot: Simulating post-reboot state by setting idle status for %s.", u.config.Component)
				if idleErr := u.status.SetIdle(u.ctx); idleErr != nil {
					u.logger.Printf("Failed to set idle status in dry run for %s: %v", u.config.Component, idleErr)
				}
			}
		}
	} else {
		u.logger.Printf("Unknown component %s, cannot determine reboot strategy. Setting to idle.", u.config.Component)
		if err := u.status.SetIdle(u.ctx); err != nil {
			u.logger.Printf("Failed to set idle status for unknown component: %v", err)
		}
	}
}

// fallbackToFullUpdate logs the delta failure reason and initiates a full update.
func (u *Updater) fallbackToFullUpdate(releases []Release, variantID, channel, reason string, manual bool) {
	u.logger.Printf("Delta update failed (%s), falling back to full update", reason)

	if err := u.status.SetError(u.ctx, "delta-failed", reason); err != nil {
		u.logger.Printf("Failed to set error status: %v", err)
	}

	time.Sleep(2 * time.Second)

	latestRelease, found := u.findLatestRelease(u.withoutGateRejectedReleases(releases), variantID, channel)
	if !found {
		u.finishCheck(checkResultNoRelease)
		return
	}
	if !u.isUpdateNeeded(latestRelease) {
		u.finishCheck(checkResultUpToDate)
		return
	}
	menderURL := u.findMenderAsset(latestRelease, variantID)
	if menderURL == "" {
		u.finishCheck(checkResultNoAsset)
		return
	}
	u.logger.Printf("Starting full update to %s", latestRelease.TagName)
	u.performUpdateLocked(latestRelease, menderURL, manual)
}

const umsMDBRebootOwnerPath = "/run/librescoot/ums-mdb-reboot-owner"

// setRebootTriggerError records a reboot-trigger failure for the component.
// It never records a terminal error while the updater is shutting down: a
// canceled context means the reboot is already in progress or the service is
// being stopped, and the next instance restores the update lifecycle from
// durable Mender state. Mirrors the delta-apply shutdown handling.
func (u *Updater) setRebootTriggerError(component string, err error) {
	if u.skipTerminalErrorOnShutdown(fmt.Sprintf("%s reboot trigger", component)) {
		return
	}
	if statusErr := u.status.SetError(u.ctx, "reboot-failed", fmt.Sprintf("Failed to trigger %s reboot: %v", component, err)); statusErr != nil {
		u.logger.Printf("Additionally failed to set error status after %s reboot trigger failure: %v", component, statusErr)
	}
}

// skipTerminalErrorOnShutdown reports whether a terminal error status must be
// suppressed because the updater is shutting down. A canceled context means
// the board is rebooting or systemd is stopping the service; the next
// instance restores the lifecycle from Mender state, so recording an error
// now would misreport a successful or resumable operation as failed.
func (u *Updater) skipTerminalErrorOnShutdown(where string) bool {
	if u.ctx.Err() == nil {
		return false
	}
	u.logger.Printf("Shutdown during %s; next instance will restore lifecycle", where)
	return true
}

// dbcRebootAllowedState: only stand-by. Parked is the kickstand-down moment
// and shutting-down is the rider's own power-off; POWER_STATES.md requires
// reboots from stand-by only, and a pending artifact also activates on the
// power cycle stand-by causes.
func dbcRebootAllowedState(state string) bool {
	return state == "stand-by"
}

// TriggerReboot triggers a reboot or restart of the specified component.
// manual marks updates that were requested explicitly (check-now,
// update-from-file/url, local boot assets) rather than found by the periodic
// check. For MDB, manual reboots skip the 3-minute standby-duration
// requirement and fire as soon as the vehicle is in 'stand-by'.
func (u *Updater) TriggerReboot(component string, manual bool) error {
	if u.config.DryRun {
		u.logger.Printf("DRY-RUN: Would reboot/restart %s, but dry-run mode is enabled", component)
		return fmt.Errorf("DRY-RUN: Would reboot/restart %s", component) // Return an error to signal dry run
	}

	switch component {
	case "mdb":
		owner, err := u.redis.GetRebootOwner("mdb")
		if err != nil {
			return fmt.Errorf("read MDB reboot owner: %w", err)
		}
		if owner == "ums" {
			u.logger.Printf("MDB reboot is owned by UMS; leaving update pending")
			return nil
		}
		requiredStandbyDuration := 3 * time.Minute
		const safetyBuffer = 5 * time.Second

		if manual {
			requiredStandbyDuration = 0
			u.logger.Printf("Preparing to reboot MDB (manually requested update). Rebooting as soon as vehicle is in 'stand-by'.")
		} else {
			u.logger.Printf("Preparing to reboot MDB. Waiting for vehicle to be in 'stand-by' state for at least %v.", requiredStandbyDuration)
		}

		// Check if we already have a valid standby timestamp
		standbyStart := u.getStandbyStartTime()
		if !standbyStart.IsZero() {
			durationInStandby := time.Since(standbyStart)
			if durationInStandby >= requiredStandbyDuration {
				// Re-check current state from Redis before firing (belt-and-suspenders
				// in case the watcher missed a transition)
				currentState, _ := u.redis.GetVehicleState(config.VehicleHashKey)
				if currentState != "stand-by" {
					u.logger.Printf("Vehicle state is '%s' (standby timer stale). Waiting for stand-by.", currentState)
					u.setStandbyStartTime(time.Time{})
					return u.waitForStandbyWithSubscription(requiredStandbyDuration)
				}
				u.logger.Printf("Vehicle in 'stand-by' for %v (since %s). Checking DBC before MDB reboot.", durationInStandby, standbyStart.Format(time.RFC3339))
				return u.triggerMDBRebootIfUnowned(requiredStandbyDuration)
			}

			// Calculate exact remaining time plus safety buffer
			remainingTime := requiredStandbyDuration - durationInStandby + safetyBuffer
			u.logger.Printf("Vehicle in 'stand-by' for %v (since %s). Sleeping for %v then rebooting.", durationInStandby, standbyStart.Format(time.RFC3339), remainingTime)

			// Sleep for the exact remaining time plus buffer
			select {
			case <-u.ctx.Done():
				return u.ctx.Err()
			case <-time.After(remainingTime):
				// Verify still in standby before rebooting
				currentState, err := u.redis.GetVehicleState(config.VehicleHashKey)
				if err != nil {
					u.logger.Printf("Failed to verify vehicle state before reboot: %v. Rechecking reboot prerequisites.", err)
				} else if currentState != "stand-by" {
					u.logger.Printf("Vehicle left 'stand-by' state (current: %s) during wait. Restarting wait process.", currentState)
					return u.waitForStandbyWithSubscription(requiredStandbyDuration)
				}

				totalDuration := time.Since(standbyStart)
				u.logger.Printf("Vehicle has been in 'stand-by' for %v (since %s). Checking DBC before MDB reboot.", totalDuration, standbyStart.Format(time.RFC3339))
				return u.triggerMDBRebootIfUnowned(requiredStandbyDuration)
			}
		}

		// No standby timestamp, need to wait for vehicle to enter standby
		u.logger.Printf("Vehicle not in 'stand-by' or no timestamp available. Monitoring for state changes.")
		return u.waitForStandbyWithSubscription(requiredStandbyDuration)

	case "dbc":
		return u.triggerDBCLocalReboot(true)

	default:
		return fmt.Errorf("unknown component for reboot: %s", component)
	}
}

// TriggerBootReboot activates boot-assets-only updates. DBC boot updates use
// the same vehicle-state safety gate as rootfs updates but intentionally do not
// require or create a Mender activation marker.
func (u *Updater) TriggerBootReboot(component string, manual bool) error {
	if component != "dbc" {
		return u.TriggerReboot(component, manual)
	}
	if u.config.DryRun {
		return fmt.Errorf("DRY-RUN: Would reboot/restart %s", component)
	}
	return u.triggerDBCLocalReboot(false)
}

// localRebootCommand asks systemd to enqueue the reboot without waiting for the
// transaction to finish. A blocking `systemctl reboot` is normally terminated
// by systemd while the machine is shutting down, which exec.Cmd reports as a
// command failure even though the reboot was accepted.
// holdBootCountCommand resets U-Boot's boot counter; see holdTrialBoot.
func holdBootCountCommand() *exec.Cmd {
	return exec.Command("fw_setenv", "bootcount", "0")
}

func localRebootCommand() *exec.Cmd {
	return exec.Command("systemctl", "--no-block", "reboot")
}

func (u *Updater) triggerDBCLocalReboot(requireMender bool) error {
	return u.triggerDBCLocalRebootContext(u.ctx, requireMender)
}

func (u *Updater) triggerDBCLocalRebootContext(ctx context.Context, requireMender bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := u.redis.GetVehicleState(config.VehicleHashKey)
		if err == nil && dbcRebootAllowedState(state) {
			break
		}
		if err != nil {
			u.logger.Printf("Cannot read vehicle state before DBC reboot: %v", err)
		} else {
			u.logger.Printf("Deferring DBC reboot while vehicle state is %q", state)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}

	if requireMender {
		observation, err := u.observeUpdate()
		if err != nil {
			return fmt.Errorf("observe pending DBC update before reboot: %w", err)
		}
		if observation.PendingArtifact == "" {
			return fmt.Errorf("refusing DBC rootfs reboot without a pending Mender artifact")
		}
		if settled, err := u.reconcileActivation(observation); err != nil || settled {
			return fmt.Errorf("DBC activation is not reboot-ready (settled=%v): %v", settled, err)
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	u.logger.Printf("Rebooting DBC locally to activate installed changes")
	if err := u.localReboot(); err != nil {
		// Keep the activation marker on failure. `systemctl --no-block reboot`
		// returns before shutdown, but a killed or blocked reboot still reports
		// an error; clearing the marker here would erase the only evidence the
		// next boot needs to tell "the reboot never happened, retry" from "we
		// came back on the committed rootfs, the update rolled back". The
		// boot-ID comparison in checkAndCommitPendingUpdate makes that call.
		return fmt.Errorf("reboot DBC locally: %w", err)
	}
	return nil
}

// waitForStandbyWithSubscription waits until the vehicle has been in stand-by
// for at least requiredDuration, then triggers a reboot. The permanent
// monitorVehicleState watcher keeps standbyStartTime current, so this function
// just polls that value on a short ticker.
func (u *Updater) waitForStandbyWithSubscription(requiredDuration time.Duration) error {
	if requiredDuration > 0 {
		u.logger.Printf("Waiting for vehicle to be in 'stand-by' for %v before rebooting", requiredDuration)
	} else {
		u.logger.Printf("Waiting for vehicle to enter 'stand-by' before rebooting")
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-u.ctx.Done():
			u.logger.Printf("MDB reboot cancelled due to context done.")
			return u.ctx.Err()
		case <-ticker.C:
			standbyStart := u.getStandbyStartTime()
			if standbyStart.IsZero() {
				// monitorVehicleState normally seeds the timer on the transition
				// into stand-by, but a missed edge (no keyspace event, or the
				// vehicle was already in stand-by before the watcher synced)
				// would otherwise leave us waiting forever. Poll Redis directly
				// so the reboot is self-healing.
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

			// Final verification from Redis before rebooting
			currentState, _ := u.redis.GetVehicleState(config.VehicleHashKey)
			if currentState != "stand-by" {
				u.logger.Printf("Vehicle state is '%s' (expected stand-by). Resetting.", currentState)
				u.setStandbyStartTime(time.Time{})
				continue
			}

			u.logger.Printf("Vehicle in 'stand-by' for %v (since %s). Checking DBC before MDB reboot.",
				durationInStandby, standbyStart.Format(time.RFC3339))
			return u.triggerMDBRebootIfUnowned(requiredDuration)
		}
	}
}

// findMenderAsset finds a mender asset in a release for the specified variant
func (u *Updater) findMenderAsset(release Release, variantID string) string {
	if asset, ok := releaseAsset(release, variantID, ".mender"); ok {
		u.logger.Printf("Found mender asset: %s", asset.Name)
		return asset.URL
	}
	return ""
}

// releaseAsset returns the release asset named exactly
// librescoot-{variantID}-{tag}{ext}, the naming scheme CI uses for every
// channel. Substring matching is unsafe here: "unu-mdb" is contained in
// "unu-mdb-minimal", so a loose match could pick a bootstrap image.
// zstdImageExt names a release's zstd-payload copy of a full image.
const zstdImageExt = ".zmender"

func isDeltaPath(path string) bool {
	return strings.HasSuffix(path, ".delta") || strings.HasSuffix(path, ".hdelta")
}

func releaseAsset(release Release, variantID, ext string) (Asset, bool) {
	prefix := "librescoot-" + variantID + "-" + release.TagName
	var normal, hdiff, zstdImage Asset
	var hasNormal, hasHDiff, hasZstdImage bool
	for _, asset := range release.Assets {
		if release.strictV2 && !eligibleV2Asset(asset, release.TagName, variantID, ext, release.capabilities) {
			continue
		}
		if asset.Name == prefix+ext {
			normal, hasNormal = asset, true
		}
		if ext == ".mender" && asset.Name == prefix+zstdImageExt {
			zstdImage, hasZstdImage = asset, true
		}
		if ext == ".delta" && (strings.HasPrefix(release.TagName, "nightly-") || strings.HasPrefix(release.TagName, "testing-")) && asset.Name == prefix+".hdelta" {
			hdiff, hasHDiff = asset, true
		}
	}
	// The zstd copy of a full image is the same artifact with the rootfs payload
	// recompressed, so it is only offered where the zstd tool is installed: an
	// image that ships the tool also ships a Mender client that reads zstd.
	// Anything else keeps taking the gzip artifact every release carries.
	//
	// The extension deliberately does not end in ".mender": clients and tools
	// that pick artifacts by that suffix, including update-service releases
	// that match by substring, must not mistake it for the standard artifact.
	if hasZstdImage && zstdImage.Size > 0 && (!hasNormal || normal.Size <= 0 || zstdImage.Size < normal.Size) {
		if _, err := exec.LookPath("zstd"); err == nil {
			return zstdImage, true
		}
	}
	if hasHDiff && hdiff.Size > 0 && (!hasNormal || normal.Size <= 0 || hdiff.Size < normal.Size) {
		if _, err := exec.LookPath("hpatchz"); err == nil {
			return hdiff, true
		}
	}
	return normal, hasNormal
}

// buildDeltaChain builds a complete chain of deltas from currentVersion to the
// latest release on the channel. Every release in between must carry a delta
// for the variant; one that does not breaks the chain and is reported as an
// error so the caller falls back to a full update. Returns nil when the base is
// already the latest release.
func (u *Updater) buildDeltaChain(releases []Release, currentVersion, channel, variantID string) ([]Release, error) {
	// Filter and sort releases for our channel and variant
	var candidateReleases []Release
	for _, release := range releases {
		if !releaseMatchesChannel(release, channel) {
			continue
		}

		candidateReleases = append(candidateReleases, release)
	}

	// Sort releases ascending. Stable tags (vX.Y.Z) need numeric comparison
	// — lexicographic puts v0.10.0 before v0.2.0. Nightly/testing tags embed
	// a sortable timestamp (channel-YYYYMMDDThhmmss), so lex is correct.
	sort.Slice(candidateReleases, func(i, j int) bool {
		if channel == "stable" {
			return version.Compare(candidateReleases[i].TagName, candidateReleases[j].TagName) < 0
		}
		return strings.ToLower(candidateReleases[i].TagName) < strings.ToLower(candidateReleases[j].TagName)
	})

	// Find where we are in the chain
	currentTag := strings.ToLower(currentVersion)
	if channel == "stable" {
		if !strings.HasPrefix(currentTag, "v") {
			currentTag = "v" + currentTag
		}
	} else if !strings.HasPrefix(currentTag, channel+"-") {
		currentTag = strings.ToLower(channel + "-" + currentVersion)
	}
	var deltaChain []Release
	foundCurrent := false

	for _, release := range candidateReleases {
		if strings.ToLower(release.TagName) == currentTag {
			foundCurrent = true
			continue
		}

		// Collect all releases after current version
		newer := false
		if channel == "stable" {
			newer = version.Compare(release.TagName, currentTag) > 0
		} else {
			newer = strings.ToLower(release.TagName) > currentTag
		}
		if foundCurrent && newer {
			// A release carrying no delta is a hole in the chain, not a release
			// to step over. The next release's delta is built against it, so a
			// chain that skips it has a link whose source is an image no earlier
			// delta produces. xdelta3 rejects that only after the base has been
			// unpacked and every earlier delta applied, so refuse it here where
			// the caller can still fall back to a full update for free.
			if _, ok := releaseAsset(release, variantID, ".delta"); !ok {
				return nil, fmt.Errorf("%s has no delta asset for %s, chain from %s cannot reach the latest release",
					release.TagName, variantID, currentVersion)
			}
			deltaChain = append(deltaChain, release)
		}
	}

	// A quarantined release may stay as an intermediate link, since the next
	// delta is built against it, but the chain must not end on it.
	rejected := u.gateQuarantinedVersions()
	for len(deltaChain) > 0 && rejected[strings.ToLower(deltaChain[len(deltaChain)-1].TagName)] {
		u.logger.Printf("Not targeting release %s: the commit gate rolled it back", deltaChain[len(deltaChain)-1].TagName)
		deltaChain = deltaChain[:len(deltaChain)-1]
	}

	if len(deltaChain) == 0 {
		if !foundCurrent {
			return nil, fmt.Errorf("current version %s not found in %s releases", currentVersion, channel)
		}
		return nil, nil
	}

	return deltaChain, nil
}

func (u *Updater) getOrchestrateDBC() bool {
	u.orchestrateDBCMu.RLock()
	defer u.orchestrateDBCMu.RUnlock()
	return u.orchestrateDBCEnabled
}

func (u *Updater) setOrchestrateDBC(enabled bool) {
	u.orchestrateDBCMu.Lock()
	defer u.orchestrateDBCMu.Unlock()
	if u.orchestrateDBCEnabled != enabled {
		u.logger.Printf("DBC orchestration changed: %v -> %v", u.orchestrateDBCEnabled, enabled)
		u.orchestrateDBCEnabled = enabled
	}
}

// resolveOrchestrateDBC determines the effective value for orchestrate-dbc.
// Priority: explicit Redis setting > default (enabled). The settings schema
// seeds this key to "true" at boot; use the same default when the seed
// hasn't landed yet so orchestration is on for every channel either way.
func (u *Updater) resolveOrchestrateDBC() bool {
	val, isSet := u.redis.GetOrchestrateDBC()
	if isSet {
		return val == "true"
	}
	return true
}
