package delta

import "log"

type DeltaMetadata struct {
	OldArtifactName    string                `json:"old_artifact_name,omitempty"`
	NewArtifactName    string                `json:"new_artifact_name,omitempty"`
	OldPayloadChecksum string                `json:"old_payload_checksum"`
	NewPayloadChecksum string                `json:"new_payload_checksum"`
	CreatedAt          string                `json:"created_at,omitempty"`
	Version            int                   `json:"version"`
	Changes            map[string]ChangeInfo `json:"changes"`
}

type ChangeInfo struct {
	Type      string   `json:"type"` // "new", "modified", "deleted"
	Patch     string   `json:"patch"`
	Algorithm string   `json:"algorithm,omitempty"`
	OldMeta   FileMeta `json:"old_meta"`
	NewMeta   FileMeta `json:"new_meta"`
}

type FileMeta struct {
	OriginalName       string `json:"original_name"`
	Compressed         bool   `json:"compressed"`
	SHA256             string `json:"sha256"`
	DecompressedSHA256 string `json:"decompressed_sha256"`
	Size               int64  `json:"size,omitempty"`
	DecompressedSize   int64  `json:"decompressed_size,omitempty"`
}

type ProgressCallback func(percent int, message string)

type Applier struct {
	logger    *log.Logger
	tempDir   string
	freeSpace func(path string) (int64, error)
}

func NewApplier(logger *log.Logger, tempDir string) *Applier {
	return &Applier{
		logger:    logger,
		tempDir:   tempDir,
		freeSpace: statfsAvailable,
	}
}
