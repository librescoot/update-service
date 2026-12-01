package delta

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// ApplyChain applies a chain of delta patches: unpack once → apply all → repack once.
// Progress is based on total bytes processed across all I/O phases.
func (a *Applier) ApplyChain(ctx context.Context, oldMenderPath string, deltaPaths []string, newMenderPath string, progress ProgressCallback) error {
	n := len(deltaPaths)
	if n == 0 {
		return fmt.Errorf("no deltas provided")
	}

	// Reject a chain that was built against a different base before touching
	// the base at all: unpacking it and decompressing its payload is a minute
	// of CPU and several hundred megabytes of eMMC writes on the target, and
	// xdelta3 would only reject it afterwards.
	if err := a.verifyChainApplies(oldMenderPath, deltaPaths); err != nil {
		return err
	}
	// Running out of space mid-assembly costs the same unpack and eMMC
	// writes and then falls back to a full download anyway.
	if err := a.checkFreeSpace(oldMenderPath, deltaPaths); err != nil {
		return err
	}

	workDir, err := os.MkdirTemp(a.tempDir, "delta-chain-*")
	if err != nil {
		return fmt.Errorf("create work dir: %w", err)
	}
	defer os.RemoveAll(workDir)

	outputDir := filepath.Join(workDir, "output")
	dataDir := filepath.Join(outputDir, "data")
	work := filepath.Join(workDir, "work")
	for _, d := range []string{outputDir, dataDir, work} {
		if err := os.MkdirAll(d, 0755); err != nil {
			return fmt.Errorf("mkdir %s: %w", d, err)
		}
	}

	// The result keeps the base's payload compression. A zstd base needs the
	// zstd tool for both ends, so a system without it refuses now rather than
	// after the base has been unpacked.
	format, err := BasePayloadFormat(oldMenderPath)
	if err != nil {
		return fmt.Errorf("read base payload format: %w", err)
	}
	if format == PayloadZstd && !ZstdAvailable() {
		return ErrZstdUnavailable
	}

	// Extract old.mender (fast, no tracking)
	a.logger.Printf("Extracting old mender (chain of %d deltas)", n)
	if err := UnpackMender(oldMenderPath, outputDir); err != nil {
		return fmt.Errorf("unpack old mender: %w", err)
	}

	compressedPayload, foundFormat, err := findPayload(dataDir)
	if err != nil {
		return fmt.Errorf("unpacked base: %w", err)
	}
	if foundFormat != format {
		return fmt.Errorf("base payload is %s but its member list said %s", foundFormat, format)
	}
	payloadPath := filepath.Join(work, "payload")

	compressedInfo, _ := os.Stat(compressedPayload)
	compressedSize := int64(0)
	if compressedInfo != nil {
		compressedSize = compressedInfo.Size()
	}

	// Try to get the decompressed payload size from the first delta's metadata
	// to avoid the inaccurate compressedSize * 3.5 estimate
	estimatedPayload := decompressedSizeFromDelta(deltaPaths[0])
	if estimatedPayload == 0 {
		estimatedPayload = compressedSize * 7 / 2
	}
	// Total work: 1 decompress + n delta steps + 1 compress
	totalWork := estimatedPayload * (int64(n) + 2)

	tracker := newProgressTracker(totalWork, progress)

	// Decompress payload (slow — tracked)
	if err := decompressPayload(format, compressedPayload, payloadPath, tracker); err != nil {
		return fmt.Errorf("decompress payload: %w", err)
	}
	// Best-effort: compressedPayload lives under workDir, which is removed
	// wholesale by the deferred cleanup at the end of this function.
	_ = os.Remove(compressedPayload)

	// If we used an estimate, recalculate with the actual decompressed size
	if payloadInfo, err := os.Stat(payloadPath); err == nil {
		actualPayload := payloadInfo.Size()
		newTotal := tracker.processed + actualPayload*int64(n+1)
		// Only recalculate if it would not cause progress to go backwards
		if newTotal > tracker.total {
			tracker.setTotal(newTotal)
		}
	}

	var lastMetadata *DeltaMetadata

	// Apply each delta (slow — tracked)
	for i, deltaPath := range deltaPaths {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		deltaNum := i + 1
		a.logger.Printf("[Delta %d/%d] applying", deltaNum, n)

		deltaDir := filepath.Join(workDir, fmt.Sprintf("delta_%d", i))
		if err := os.MkdirAll(deltaDir, 0755); err != nil {
			return err
		}
		if err := ShellTarExtract(deltaPath, deltaDir); err != nil {
			return fmt.Errorf("extract delta %d: %w", deltaNum, err)
		}

		metaBytes, err := os.ReadFile(filepath.Join(deltaDir, "metadata.json"))
		if err != nil {
			return fmt.Errorf("read metadata delta %d: %w", deltaNum, err)
		}
		var metadata DeltaMetadata
		if err := json.Unmarshal(metaBytes, &metadata); err != nil {
			return fmt.Errorf("parse metadata delta %d: %w", deltaNum, err)
		}
		lastMetadata = &metadata

		for relPath, change := range metadata.Changes {
			outputFilePath := filepath.Join(outputDir, relPath)
			if err := os.MkdirAll(filepath.Dir(outputFilePath), 0755); err != nil {
				return fmt.Errorf("mkdir for %s: %w", relPath, err)
			}

			switch change.Type {
			case "new":
				if err := copyFile(filepath.Join(deltaDir, "new_files", relPath), outputFilePath); err != nil {
					return fmt.Errorf("copy new file %s: %w", relPath, err)
				}

			case "modified":
				patchPath := filepath.Join(deltaDir, "patches", change.Patch)
				nextPayload := filepath.Join(work, "payload.next")

				var sha256hex string
				var err error
				switch change.Algorithm {
				case "", "xdelta3":
					sha256hex, err = ApplyXdelta(ctx, payloadPath, patchPath, nextPayload, tracker)
				case "hdiffpatch":
					sha256hex, err = ApplyHDiff(ctx, payloadPath, patchPath, nextPayload, tracker)
				default:
					return fmt.Errorf("unsupported delta algorithm %q", change.Algorithm)
				}
				if err != nil {
					return fmt.Errorf("xdelta delta %d %s: %w", deltaNum, relPath, err)
				}

				if change.NewMeta.DecompressedSHA256 != "" && sha256hex != change.NewMeta.DecompressedSHA256 {
					_ = os.Remove(nextPayload)
					return fmt.Errorf("checksum mismatch after delta %d for %s: got %s, want %s",
						deltaNum, relPath, sha256hex, change.NewMeta.DecompressedSHA256)
				}

				// Rename replaces the destination atomically, so a failure to
				// remove it first is harmless; the Rename error below is what
				// actually matters.
				_ = os.Remove(payloadPath)
				if err := os.Rename(nextPayload, payloadPath); err != nil {
					return fmt.Errorf("rename payload: %w", err)
				}

			case "deleted":
				if err := os.Remove(outputFilePath); err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("delete %s: %w", relPath, err)
				}
			}
		}

		// Best-effort: deltaDir lives under workDir, which is removed
		// wholesale by the deferred cleanup at the end of this function.
		_ = os.RemoveAll(deltaDir)
		a.logger.Printf("[Delta %d/%d] verified", deltaNum, n)
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Compress + rootfs checksum (slow — tracked)
	rootfsChecksum, err := compressPayloadAndHash(format, payloadPath, compressedPayload, tracker)
	if err != nil {
		return fmt.Errorf("compress payload: %w", err)
	}
	// Best-effort: payloadPath lives under workDir, which is removed
	// wholesale by the deferred cleanup at the end of this function.
	_ = os.Remove(payloadPath)

	if lastMetadata != nil && lastMetadata.NewPayloadChecksum != "" {
		if rootfsChecksum != lastMetadata.NewPayloadChecksum {
			return fmt.Errorf("rootfs checksum mismatch: got %s, want %s",
				rootfsChecksum, lastMetadata.NewPayloadChecksum)
		}
		a.logger.Printf("Rootfs checksum verified: %s", rootfsChecksum)
	}

	// The manifest and header.tar.gz shipped in the delta are used as-is;
	// only verify the reconstructed payload is what the manifest promises.
	if err := VerifyPayloadAgainstManifest(outputDir, rootfsChecksum); err != nil {
		return err
	}

	if err := RepackMender(outputDir, newMenderPath); err != nil {
		return fmt.Errorf("repack mender: %w", err)
	}

	progress(100, fmt.Sprintf("complete (%d deltas)", n))
	return nil
}

// decompressedSizeFromDelta extracts the old decompressed payload size from a
// delta's metadata.json, if available (v3+ with size fields).
func decompressedSizeFromDelta(deltaPath string) int64 {
	meta, err := ReadMetadata(deltaPath)
	if err != nil {
		return 0
	}
	for _, change := range meta.Changes {
		if change.Type == "modified" && change.OldMeta.DecompressedSize > 0 {
			return change.OldMeta.DecompressedSize
		}
	}
	return 0
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := out.ReadFrom(in); err != nil {
		return err
	}
	return out.Close()
}
