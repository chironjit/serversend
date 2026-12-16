package api

import (
	"errors"
	"io"
	"time"

	"github.com/chironjit/serversend/shared/protocol"
)

// Batched small-file uploads publish many single-chunk files with one request
// and one metadata transaction. The request body is the JSON BatchUploadRequest
// of exactly BatchHeaderBytesHeader bytes, followed by each file's bytes in
// order. Every file keeps its own idempotency key, so a retried batch returns
// the recorded results of files that were already published.
const (
	FeatureBatchUpload = "batch_upload"
	// FeatureBatchTarget: the server honours BatchUploadFile.ResolveTarget.
	FeatureBatchTarget     = "batch_upload_target"
	BatchUploadPath        = "/uploads/batch"
	BatchHeaderBytesHeader = "ServerSend-Batch-Header-Bytes"
	// Ceilings of this protocol version. A server advertises its own limits
	// in Capabilities.Batch; one that advertises none has the legacy limits.
	MaxBatchFiles         = 4096
	MaxBatchBytes         = 32 << 20
	MaxBatchHeaderBytes   = 8 << 20
	MaxBatchResponseBytes = 4 << 20
	legacyBatchFiles      = 256
	legacyBatchBytes      = 4 << 20
)

// BatchLimits bounds one batch request: its files, its whole body (header
// and file bytes) and its JSON header, which the server holds in memory.
type BatchLimits struct {
	MaxFiles       int   `json:"max_files"`
	MaxBytes       int64 `json:"max_bytes"`
	MaxHeaderBytes int64 `json:"max_header_bytes"`
}

func (b BatchLimits) Validate() error {
	if b.MaxFiles <= 0 || b.MaxHeaderBytes <= 0 || b.MaxBytes < b.MaxHeaderBytes {
		return errors.New("batch limits must be positive and ordered")
	}
	return nil
}

// BatchLimits returns the limits a client may use: the advertised ones, never
// above this version's ceilings, or the legacy limits of an older server.
func (c Capabilities) BatchLimits() BatchLimits {
	if c.Batch == nil {
		return BatchLimits{MaxFiles: legacyBatchFiles, MaxBytes: min(legacyBatchBytes, c.Limits.MaxRequestBytes), MaxHeaderBytes: MaxControlBytes}
	}
	return BatchLimits{MaxFiles: min(c.Batch.MaxFiles, MaxBatchFiles), MaxBytes: min(c.Batch.MaxBytes, MaxBatchBytes), MaxHeaderBytes: min(c.Batch.MaxHeaderBytes, MaxBatchHeaderBytes)}
}

// BatchTimeout is the time both peers allow a batch body of n bytes: five
// minutes, plus 30 seconds for every 4 MiB. The cost of a batch follows its
// file count more than its bytes, so the base covers MaxBatchFiles files
// that each take tens of milliseconds to store on slow storage.
func BatchTimeout(n int64) time.Duration {
	return 5*time.Minute + 30*time.Second*time.Duration(max(n, 0)/(4<<20))
}

type BatchUploadFile struct {
	IdempotencyKey string `json:"idempotency_key"`
	CreateUploadRequest
	// Manifest holds the exact manifest bytes, as finalization would receive them.
	Manifest []byte `json:"manifest"`
	// ResolveTarget asks the server to publish this file as the next version
	// of the visible file with the same name in the parent folder, if there is
	// one, instead of the client looking it up first. FileID is then only a
	// proposal for a new file and ExpectedHead must be "0". The result carries
	// the actual file ID, and the stored manifest names it in place of the
	// proposed one. Requires FeatureBatchTarget.
	ResolveTarget bool `json:"resolve_target,omitempty"`
}

type BatchUploadRequest struct {
	Files []BatchUploadFile `json:"files"`
}

// Validate checks framing only; each file's manifest is validated by the
// server individually so one bad file cannot reject the others.
func (b BatchUploadRequest) Validate(limits protocol.TransferLimits, batch BatchLimits) error {
	if len(b.Files) == 0 || len(b.Files) > batch.MaxFiles {
		return errors.New("batch holds no files or too many")
	}
	keys := make(map[string]bool, len(b.Files))
	ids := make(map[protocol.ID]bool, len(b.Files))
	var total int64
	for _, file := range b.Files {
		if file.IdempotencyKey == "" || len(file.IdempotencyKey) > 128 || keys[file.IdempotencyKey] || ids[file.FileID] {
			return errors.New("each batched file needs a distinct idempotency key and file ID")
		}
		keys[file.IdempotencyKey], ids[file.FileID] = true, true
		if err := file.CreateUploadRequest.Validate(limits); err != nil {
			return err
		}
		if file.ChunkCount > 1 || int64(len(file.Manifest)) != file.ManifestBytes || (file.ResolveTarget && file.ExpectedHead != "0") {
			return errors.New("batched files must be single-chunk with exact manifest lengths")
		}
		total += file.TransmittedBytes
		if total > batch.MaxBytes {
			return errors.New("batch exceeds the server's request limit")
		}
	}
	return nil
}

func DecodeBatchUpload(r io.Reader, limits protocol.TransferLimits, batch BatchLimits) (BatchUploadRequest, error) {
	var value BatchUploadRequest
	if err := decode(r, batch.MaxHeaderBytes, &value); err != nil {
		return BatchUploadRequest{}, err
	}
	return value, value.Validate(limits, batch)
}

// BatchUploadResult reports one file, in request order: exactly one of
// Result and Error is present.
type BatchUploadResult struct {
	Result *FinalizeResult `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

type BatchUploadResponse struct {
	Results []BatchUploadResult `json:"results"`
}

func (b BatchUploadResponse) Validate() error {
	if len(b.Results) == 0 || len(b.Results) > MaxBatchFiles {
		return errors.New("invalid batch result count")
	}
	for _, result := range b.Results {
		if (result.Result == nil) == (result.Error == nil) {
			return errors.New("each batch result needs exactly one outcome")
		}
		if result.Result != nil {
			if err := result.Result.Validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

func DecodeBatchUploadResponse(r io.Reader) (BatchUploadResponse, error) {
	return decodeValidated[BatchUploadResponse](r, MaxBatchResponseBytes)
}
