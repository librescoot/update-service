package delta

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// ErrInsufficientSpace reports a chain that cannot be assembled in the free
// space under the applier's temp dir. Nothing has been unpacked.
var ErrInsufficientSpace = errors.New("not enough free space to assemble the delta chain")

func statfsAvailable(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// chainSpaceNeeded is ApplyChain's peak disk use, assuming the temp dir and the
// output share a filesystem: two decompressed payloads and an extracted delta
// while a patch applies, the payload beside the base's compressed copy while
// decompressing, and two compressed copies while repacking.
func chainSpaceNeeded(baseSize, payloadSize, largestDelta int64) int64 {
	return max(2*payloadSize+largestDelta, payloadSize+baseSize, 2*baseSize)
}

func payloadSizeFromMetadata(meta *DeltaMetadata) int64 {
	var size int64
	for _, change := range meta.Changes {
		if change.Type == "modified" {
			size = max(size, change.OldMeta.DecompressedSize, change.NewMeta.DecompressedSize)
		}
	}
	return size
}

// checkFreeSpace refuses a chain whose peak disk use exceeds the free space
// under the temp dir. A delta whose metadata carries no decompressed size
// leaves the peak unknown, and the chain is not checked.
func (a *Applier) checkFreeSpace(baseMenderPath string, deltaPaths []string) error {
	base, err := os.Stat(baseMenderPath)
	if err != nil {
		return fmt.Errorf("stat base: %w", err)
	}
	var payload, largestDelta int64
	for i, deltaPath := range deltaPaths {
		info, err := os.Stat(deltaPath)
		if err != nil {
			return fmt.Errorf("stat delta %d: %w", i+1, err)
		}
		largestDelta = max(largestDelta, info.Size())
		meta, err := ReadMetadata(deltaPath)
		if err != nil {
			return fmt.Errorf("read metadata delta %d: %w", i+1, err)
		}
		size := payloadSizeFromMetadata(meta)
		if size == 0 {
			a.logger.Printf("[Delta %d/%d] metadata has no decompressed size, skipping free-space check", i+1, len(deltaPaths))
			return nil
		}
		payload = max(payload, size)
	}

	need := chainSpaceNeeded(base.Size(), payload, largestDelta)
	free, err := a.freeSpace(a.tempDir)
	if err != nil {
		return fmt.Errorf("read free space under %s: %w", a.tempDir, err)
	}
	if free < need {
		return fmt.Errorf("%w: needs %d MiB under %s, %d MiB free", ErrInsufficientSpace, need>>20, a.tempDir, free>>20)
	}
	return nil
}
