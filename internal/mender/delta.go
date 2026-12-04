package mender

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/librescoot/update-service/internal/mender/delta"
)

const defaultTempDir = "/data/ota/tmp"

// ErrDeltaBaseMismatch reports a delta built against a different base image
// than the one on disk. Callers distinguish it from a delta that failed while
// being applied: nothing was attempted, so the staged base is untouched.
var ErrDeltaBaseMismatch = delta.ErrBaseMismatch

// ErrDeltaInsufficientSpace reports a chain refused before unpacking because
// its peak disk use exceeds the free space under the temp dir.
var ErrDeltaInsufficientSpace = delta.ErrInsufficientSpace

// DeltaApplier handles applying delta updates to generate new mender files
type DeltaApplier struct {
	logger  *log.Logger
	tempDir string
	applier *delta.Applier
}

// NewDeltaApplier creates a delta applier that unpacks under tempDir.
func NewDeltaApplier(logger *log.Logger, tempDir string) *DeltaApplier {
	return &DeltaApplier{
		logger:  logger,
		tempDir: tempDir,
		applier: delta.NewApplier(logger, tempDir),
	}
}

// DeltaProgressCallback is called with progress updates during delta application
// percent: 0-100 indicating progress
type DeltaProgressCallback func(percent int)

// ApplyDelta applies a single delta update (delegates to ApplyDeltaChain with one delta).
func (a *DeltaApplier) ApplyDelta(ctx context.Context, oldMenderPath, deltaPath, newMenderPath string, progressCallback DeltaProgressCallback) error {
	return a.ApplyDeltaChain(ctx, oldMenderPath, []string{deltaPath}, newMenderPath, progressCallback)
}

// ApplyDeltaChain applies multiple deltas: unpack once → apply all → repack once.
func (a *DeltaApplier) ApplyDeltaChain(ctx context.Context, oldMenderPath string, deltaPaths []string, newMenderPath string, progressCallback DeltaProgressCallback) error {
	if len(deltaPaths) == 0 {
		return fmt.Errorf("no delta paths provided")
	}

	// Verify inputs exist
	if _, err := os.Stat(oldMenderPath); err != nil {
		return fmt.Errorf("old mender file does not exist: %s", oldMenderPath)
	}
	for i, dp := range deltaPaths {
		if _, err := os.Stat(dp); err != nil {
			return fmt.Errorf("delta file %d does not exist: %s", i+1, dp)
		}
	}

	oldAbs, err := filepath.Abs(oldMenderPath)
	if err != nil {
		return fmt.Errorf("resolve old mender path: %w", err)
	}
	newAbs, err := filepath.Abs(newMenderPath)
	if err != nil {
		return fmt.Errorf("resolve output mender path: %w", err)
	}
	if oldAbs == newAbs {
		return fmt.Errorf("output mender path must differ from the base artifact")
	}

	if err := os.MkdirAll(filepath.Dir(newMenderPath), 0755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	// Ensure temp dir exists
	if err := os.MkdirAll(a.tempDir, 0755); err != nil {
		return fmt.Errorf("create temp directory: %w", err)
	}

	progress := func(percent int, message string) {
		a.logger.Printf("Delta chain: %d%% - %s", percent, message)
		if progressCallback != nil {
			progressCallback(percent)
		}
	}

	if err := a.applier.ApplyChain(ctx, oldMenderPath, deltaPaths, newMenderPath, progress); err != nil {
		return fmt.Errorf("apply delta chain: %w", err)
	}

	// Log result
	if info, err := os.Stat(newMenderPath); err == nil {
		a.logger.Printf("Delta chain complete: %s (%d bytes)", filepath.Base(newMenderPath), info.Size())
	}

	return nil
}

// CleanupDeltaFile removes a delta file after successful application
func (a *DeltaApplier) CleanupDeltaFile(deltaPath string) error {
	a.logger.Printf("Cleaning up delta file: %s", deltaPath)
	if err := os.Remove(deltaPath); err != nil {
		a.logger.Printf("Warning: failed to remove delta file %s: %v", deltaPath, err)
		return err
	}
	return nil
}
