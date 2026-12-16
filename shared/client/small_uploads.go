package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/chironjit/serversend/shared/api"
)

// Coalesce concurrently prepared uploads, keeping the durable queue's worker
// and memory limits. No temporary archive or additional source read is needed.
// A group is sent when full, when no upload has joined it for smallIdle, or
// smallWait after its first one: a lone file is not held up, and a steady
// stream of files fills requests instead of sending one every few files.
type smallUploadQueue struct {
	mu      sync.Mutex
	pending []*smallUpload
	bytes   int64 // of the request body so far
	header  int64 // of its JSON header
	targets map[string]bool
	started time.Time // first upload of the group
	joined  time.Time // latest one
}

const (
	smallIdle = 2 * time.Millisecond
	smallWait = 100 * time.Millisecond
)

// flushSmallLater sends the group that first began, unless it was sent full.
func (c *Client) flushSmallLater(first *smallUpload) {
	time.AfterFunc(smallIdle, func() {
		q := &c.smallUploads
		q.mu.Lock()
		var pending []*smallUpload
		if len(q.pending) > 0 && q.pending[0] == first {
			if time.Since(q.joined) < smallIdle && time.Since(q.started) < smallWait {
				c.flushSmallLater(first)
			} else {
				pending = q.take()
			}
		}
		q.mu.Unlock()
		if len(pending) > 0 {
			c.sendSmallUploads(pending)
		}
	})
}

// take empties the queue for sending. The caller holds mu.
func (q *smallUploadQueue) take() []*smallUpload {
	pending := q.pending
	q.pending, q.bytes, q.header, q.targets = nil, 0, 0, nil
	return pending
}

type smallUpload struct {
	ctx   context.Context
	entry api.BatchUploadFile
	data  []byte
	done  chan smallUploadResult
}
type smallUploadResult struct {
	result api.FinalizeResult
	err    error
}

func (c *Client) uploadSmallCheckpoint(ctx context.Context, file *os.File, info os.FileInfo, cp *UploadCheckpoint, save func(*UploadCheckpoint) error, progress Progress) (api.FinalizeResult, error) {
	data := make([]byte, cp.Manifest.TotalBytes)
	if len(data) > 0 {
		if _, err := file.ReadAt(data, 0); err != nil {
			return api.FinalizeResult{}, ErrSourceChanged
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != string(cp.Manifest.Chunks[0].SHA256) {
			return api.FinalizeResult{}, ErrSourceChanged
		}
	}
	current, err := file.Stat()
	if err != nil {
		return api.FinalizeResult{}, err
	}
	if current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return api.FinalizeResult{}, ErrSourceChanged
	}
	if err := ctx.Err(); err != nil {
		return api.FinalizeResult{}, err
	}
	manifest, err := json.Marshal(cp.Manifest)
	if err != nil {
		return api.FinalizeResult{}, err
	}
	item := &smallUpload{ctx: ctx, entry: api.BatchUploadFile{IdempotencyKey: cp.IdempotencyKey, Manifest: manifest, CreateUploadRequest: cp.Intent, ResolveTarget: cp.ResolveTarget}, data: data, done: make(chan smallUploadResult, 1)}
	encoded, err := json.Marshal(item.entry)
	if err != nil {
		return api.FinalizeResult{}, err
	}
	headerBytes := int64(len(encoded) + 1)
	itemBytes := headerBytes + int64(len(data))
	limits, _ := c.batchLimits()
	const framing = int64(len(`{"files":[]}`))
	q := &c.smallUploads
	q.mu.Lock()
	// One request names each file once. Uploads to the same file ID, or to the
	// same name in a folder, go in separate requests: the second then meets
	// the first's result, as a conflict or as the next version.
	id, name := "id/"+string(item.entry.FileID), "name/"+string(item.entry.ParentID)+"/"+cp.Manifest.Standard.Name
	duplicate := q.targets[id] || q.targets[name]
	// Flush early when full; the timer for the old group becomes a no-op.
	if len(q.pending) > 0 && (len(q.pending) >= limits.MaxFiles || q.bytes+itemBytes > limits.MaxBytes-framing || q.header+headerBytes > limits.MaxHeaderBytes-framing || duplicate) {
		go c.sendSmallUploads(q.take())
	}
	if q.targets == nil {
		q.targets = map[string]bool{}
	}
	q.targets[id], q.targets[name] = true, true
	q.pending = append(q.pending, item)
	q.bytes += itemBytes
	q.header += headerBytes
	q.joined = time.Now()
	if len(q.pending) == 1 {
		q.started = q.joined
		c.flushSmallLater(item)
	}
	q.mu.Unlock()
	// Once shared, wait for the actual outcome even after cancellation. This
	// ensures a committed response is checkpointed before releasing the worker.
	outcome := <-item.done
	if outcome.err != nil {
		return api.FinalizeResult{}, outcome.err
	}
	// The server chose the file; the manifest it stored names that file.
	cp.Manifest.FileID, cp.Intent.FileID = outcome.result.FileID, outcome.result.FileID
	cp.UploadID = outcome.result.UploadID
	cp.Result = &outcome.result
	cp.Acknowledged = nil
	if len(cp.Manifest.Chunks) > 0 {
		cp.Acknowledged = []api.ChunkRange{{Start: 0, End: 1}}
	}
	cp.AcknowledgedBytes = cp.Manifest.TotalBytes
	if err := save(cp); err != nil {
		return api.FinalizeResult{}, err
	}
	if progress != nil {
		progress(cp.AcknowledgedBytes, cp.Manifest.TotalBytes)
	}
	return checkpointResult(cp)
}

func (c *Client) sendSmallUploads(pending []*smallUpload) {
	live := make([]*smallUpload, 0, len(pending))
	request := api.BatchUploadRequest{}
	for _, item := range pending {
		if err := item.ctx.Err(); err != nil {
			item.done <- smallUploadResult{err: err}
			continue
		}
		live = append(live, item)
		request.Files = append(request.Files, item.entry)
	}
	if len(live) == 0 {
		return
	}
	header, err := json.Marshal(request)
	var result api.BatchUploadResponse
	if err == nil {
		size := len(header)
		for _, item := range live {
			size += len(item.data)
		}
		body := make([]byte, 0, size)
		body = append(body, header...)
		for _, item := range live {
			body = append(body, item.data...)
		}
		// A single paused file must not cancel its neighbours. Bound shared work
		// independently; per-file pause/cancel still wins in the durable store.
		// The bound grows with the body, as the server's deadline does.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(live[0].ctx), api.BatchTimeout(int64(len(body))))
		defer cancel()
		err = retryTransfer(ctx, func() error {
			response, e := c.do(ctx, call{method: "POST", path: api.BatchUploadPath, token: c.token(), body: body, header: http.Header{http.CanonicalHeaderKey(api.BatchHeaderBytesHeader): {strconv.Itoa(len(header))}, "Content-Type": {"application/octet-stream"}}})
			if e != nil {
				return e
			}
			defer response.Body.Close()
			result, e = api.DecodeBatchUploadResponse(response.Body)
			return e
		})
		if err == nil && len(result.Results) != len(live) {
			err = errors.New("the server sent an invalid batch result")
		}
		// Validate the entire response before exposing any of it to callers.
		if err == nil {
			for i, r := range result.Results {
				if r.Result != nil && ((r.Result.FileID != live[i].entry.FileID && !live[i].entry.ResolveTarget) || r.Result.VersionID != live[i].entry.VersionID) {
					err = errors.New("the server sent an invalid batch result")
					break
				}
			}
		}
	}
	for i, item := range live {
		outcome := smallUploadResult{err: err}
		if err == nil {
			r := result.Results[i]
			if r.Error != nil {
				outcome.err = *r.Error
			} else {
				outcome.result = *r.Result
			}
		}
		item.done <- outcome
	}
}
