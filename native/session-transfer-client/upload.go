package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Upload flow
// -----------
//  1. resolve local_path to an existing directory and scan it (digests included)
//  2. validate the scan against the approved manifest (config.files)
//  3. build the tar bundle and measure its size and sha256
//  4. POST /objects/begin with size_bytes/sha256/format
//  5. tile the bundle into parts, merge the local checkpoint with the server's
//     completed_parts, sign and PUT the pending parts
//  6. POST /objects/complete; success iff the relay answers uploaded == true

type uploadProgress func(uploaded, total int64)

// uploadCheckpoint is the official checkpoint file.
type uploadCheckpoint struct {
	Version      int                    `json:"version"`
	Identity     string                 `json:"identity"`
	SourceSize   int64                  `json:"source_size"`
	SourceSHA256 string                 `json:"source_sha256"`
	PartSize     int64                  `json:"part_size"`
	Completed    []uploadCheckpointPart `json:"completed"`
}

type uploadCheckpointPart struct {
	Number int    `json:"number"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	ETag   string `json:"etag"`
}

// uploadPartState is one finished part.
type uploadPartState struct {
	number int
	offset int64
	size   int64
	sha256 string
	etag   string
}

func runUpload(ctx context.Context, cfg *Configuration, control *transferControlClient, report uploadProgress) error {
	snapshotRoot, err := resolveSnapshotRoot(cfg.LocalPath)
	if err != nil {
		return err
	}

	if !isLowerHex64(cfg.ManifestHash) {
		return validationErrorf("approved transfer manifest mismatch")
	}

	entries, err := collectSnapshotFiles(snapshotRoot)
	if err != nil {
		return err
	}
	if err := validateApprovedManifest(entries, cfg.Files); err != nil {
		return err
	}

	// The bundle is built once and the part layout is derived from its
	// measured byte length; archive/tar may emit extra blocks per entry, so
	// any duplicated header arithmetic would drift.
	stream, err := newBundleFromEntries(snapshotRoot, entries)
	if err != nil {
		return err
	}
	defer stream.Close()

	bundleSize := stream.total
	bundleSHA, err := stream.SHA256()
	if err != nil {
		return err
	}

	begin, err := beginUpload(ctx, control, cfg, bundleSize, bundleSHA)
	if err != nil {
		return err
	}
	if begin.Uploaded {
		// The relay already holds the whole object: nothing to upload and
		// nothing to complete.
		report(bundleSize, bundleSize)
		return nil
	}
	if begin.PartSize <= 0 {
		return validationErrorf("multipart part size invalid: %d", begin.PartSize)
	}

	plan := planUploadParts(bundleSize, begin.PartSize)
	identity := uploadIdentity(control.transferID, begin.UploadID, cfg.ManifestHash, cfg.SourceRevisionID)

	completed, err := reconcileUploadCheckpoint(cfg, identity, bundleSize, bundleSHA, begin, plan)
	if err != nil {
		return err
	}

	persist := func() error {
		return writeUploadCheckpoint(cfg, identity, bundleSize, bundleSHA, begin, plan, completed, stream)
	}
	if err := persist(); err != nil {
		return err
	}

	if err := uploadParts(ctx, control, begin, stream, plan, completed, persist, report); err != nil {
		return err
	}
	return completeUpload(ctx, control, begin, plan, completed)
}

// validateApprovedManifest compares the scanned snapshot with the manifest the
// host approved. Any difference fails the transfer before a single HTTP
// request is made.
func validateApprovedManifest(entries []snapshotEntry, approved []SnapshotFile) error {
	if len(approved) > 10000 || len(entries) > 10000 {
		return validationErrorf("approved transfer manifest mismatch")
	}
	if len(entries) != len(approved) {
		return validationErrorf("approved transfer manifest mismatch")
	}
	byPath := make(map[string]SnapshotFile, len(approved))
	for _, file := range approved {
		if err := validateSnapshotPath(file.RelativePath); err != nil {
			return validationErrorf("approved transfer manifest mismatch")
		}
		if _, seen := byPath[file.RelativePath]; seen {
			return validationErrorf("approved transfer manifest mismatch")
		}
		byPath[file.RelativePath] = file
	}
	for _, entry := range entries {
		file, ok := byPath[entry.relative]
		if !ok {
			return validationErrorf("approved transfer manifest mismatch")
		}
		if file.SizeBytes != entry.size || file.SHA256 != entry.sha256 {
			return validationErrorf("approved transfer manifest mismatch")
		}
	}
	return nil
}

func beginUpload(ctx context.Context, control *transferControlClient, cfg *Configuration, bundleSize int64, bundleSHA string) (*objectTransferBeginResponse, error) {
	var resp objectTransferBeginResponse
	req := &objectTransferBeginRequest{
		Format:           controlFormat,
		SizeBytes:        bundleSize,
		SHA256:           bundleSHA,
		Files:            cfg.Files,
		ManifestHash:     cfg.ManifestHash,
		SourceRevisionID: cfg.SourceRevisionID,
	}
	err := withRetry(ctx, 4, func(ctx context.Context) error {
		return control.do(ctx, "/objects/begin", req, &resp)
	})
	if err != nil {
		return nil, fmt.Errorf("unable to create OSS upload request: %w", err)
	}
	return &resp, nil
}

// filePartPlan describes one contiguous slice of the concatenated tar stream.
type filePartPlan struct {
	partNumber int
	offset     int64
	size       int64
	sha256     string
}

type uploadPlan struct {
	partSize  int64
	parts     []filePartPlan
	totalSize int64
}

// planUploadParts tiles the tar stream [0,totalSize) into contiguous, evenly
// bounded parts that cover it exactly once. It deliberately knows nothing
// about tar internals: the caller must pass the measured size of the real
// bundle, so part boundaries always match the bytes that are uploaded.
func planUploadParts(totalSize, partSize int64) *uploadPlan {
	plan := &uploadPlan{partSize: partSize, totalSize: totalSize}
	offset := int64(0)
	for offset < totalSize {
		take := min64(partSize, totalSize-offset)
		plan.parts = append(plan.parts, filePartPlan{
			partNumber: len(plan.parts) + 1,
			offset:     offset,
			size:       take,
		})
		offset += take
	}
	return plan
}

// uploadParts asks the relay to sign the parts we still need and PUTs them
// concurrently. Every finished part is recorded in the checkpoint immediately.
func uploadParts(
	ctx context.Context,
	control *transferControlClient,
	begin *objectTransferBeginResponse,
	stream *tarStreamReader,
	plan *uploadPlan,
	completed map[int]uploadPartState,
	persist func() error,
	report uploadProgress,
) error {
	pending := make([]filePartPlan, 0, len(plan.parts))
	var uploaded int64
	for _, part := range plan.parts {
		if _, done := completed[part.partNumber]; done {
			uploaded += part.size
			continue
		}
		pending = append(pending, part)
	}
	report(uploaded, plan.totalSize)
	if len(pending) == 0 {
		return nil
	}

	signed, err := signParts(ctx, control, begin, pending, plan)
	if err != nil {
		return err
	}

	concurrency := begin.MaxConcurrency
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > 8 {
		concurrency = 8
	}

	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, concurrency)
	)
	for _, part := range pending {
		part := part
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			etag, sum, err := uploadOnePart(ctx, control, begin, signed[part.partNumber], stream, part)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			completed[part.partNumber] = uploadPartState{
				number: part.partNumber,
				offset: part.offset,
				size:   part.size,
				sha256: sum,
				etag:   etag,
			}
			uploaded += part.size
			report(min64(uploaded, plan.totalSize), plan.totalSize)
			if persist != nil {
				if perr := persist(); perr != nil && firstErr == nil {
					firstErr = perr
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return nil
}

// signParts signs the pending parts in one request.
func signParts(ctx context.Context, control *transferControlClient, begin *objectTransferBeginResponse, pending []filePartPlan, plan *uploadPlan) (map[int]objectTransferSignedPart, error) {
	numbers := make([]int, 0, len(pending))
	for _, part := range pending {
		numbers = append(numbers, part.partNumber)
	}
	req := &objectTransferSignRequest{UploadID: begin.UploadID, PartNumbers: numbers}
	var resp objectTransferSignResponse
	err := withRetry(ctx, 4, func(ctx context.Context) error {
		return control.do(ctx, "/objects/sign", req, &resp)
	})
	if err != nil {
		return nil, fmt.Errorf("unable to create OSS upload request: %w", err)
	}
	signed := make(map[int]objectTransferSignedPart, len(resp.Parts))
	for _, part := range resp.Parts {
		if _, duplicate := signed[part.PartNumber]; duplicate {
			return nil, validationErrorf("OSS signed part plan invalid")
		}
		if part.PartNumber < 1 || part.PartNumber > len(plan.parts) {
			return nil, validationErrorf("OSS signed part plan invalid")
		}
		if part.SizeBytes != 0 && part.SizeBytes != plan.parts[part.PartNumber-1].size {
			return nil, validationErrorf("OSS signed part plan invalid")
		}
		if err := validateSignedPart(part, "part"); err != nil {
			return nil, err
		}
		signed[part.PartNumber] = part
	}
	for _, part := range pending {
		if _, ok := signed[part.partNumber]; !ok {
			return nil, validationErrorf("OSS signed part plan invalid: part %d", part.partNumber)
		}
	}
	return signed, nil
}

// validateSignedPart enforces the official's rules for signed object URLs and
// headers.
func validateSignedPart(part objectTransferSignedPart, kind string) error {
	if part.ExpiresAt > 0 && part.ExpiresAt <= time.Now().UnixMilli() {
		return retryableErrorf("OSS signed %s expired", kind)
	}
	if err := validateAbsoluteURL(part.URL); err != nil {
		return validationErrorf("OSS %s URL invalid", kind)
	}
	if err := validateSignedHeaders(part.Headers); err != nil {
		return err
	}
	if kind == "part" {
		contentType, ok := headerValue(part.Headers, "content-type")
		if !ok || contentType != "application/x-tar" {
			return validationErrorf("OSS signed part plan invalid")
		}
	}
	return nil
}

// validateAbsoluteURL only requires the URL to parse and to be absolute; the
// official does not check the scheme any further.
func validateAbsoluteURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || !parsed.IsAbs() {
		return validationErrorf("OSS URL invalid")
	}
	return nil
}

// validateSignedHeaders enforces the official's allowlist: only content-type,
// content-md5 and x-oss-* may travel with a signed request. Every other key is
// rejected.
func validateSignedHeaders(headers map[string]string) error {
	for key := range headers {
		name := strings.ToLower(strings.TrimSpace(key))
		if name == "content-type" || name == "content-md5" || strings.HasPrefix(name, "x-oss-") {
			continue
		}
		return validationErrorf("OSS upload headers invalid")
	}
	return nil
}

// headerValue looks a header up case-insensitively and trims its value.
func headerValue(headers map[string]string, name string) (string, bool) {
	for key, value := range headers {
		if strings.EqualFold(strings.TrimSpace(key), name) {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

// uploadOnePart PUTs exactly the planned slice of the bundle. A retryable
// failure re-signs that single part and tries once more after 200 ms; the
// same URL is never reused.
func uploadOnePart(
	ctx context.Context,
	control *transferControlClient,
	begin *objectTransferBeginResponse,
	signed objectTransferSignedPart,
	stream *tarStreamReader,
	part filePartPlan,
) (string, string, error) {
	etag, sum, err := uploadPartOnce(ctx, signed, stream, part)
	if err == nil {
		return etag, sum, nil
	}
	if !isRetryableError(err) {
		return "", "", err
	}
	select {
	case <-ctx.Done():
		return "", "", ctx.Err()
	case <-time.After(200 * time.Millisecond):
	}
	resigned, signErr := signOnePart(ctx, control, begin, part.partNumber)
	if signErr != nil {
		return "", "", signErr
	}
	return uploadPartOnce(ctx, resigned, stream, part)
}

// uploadPartOnce performs a single PUT of the planned slice. The body is
// streamed from the bundle, never buffered in memory, and every attempt uses a
// fresh request and a fresh reader.
func uploadPartOnce(
	ctx context.Context,
	signed objectTransferSignedPart,
	stream *tarStreamReader,
	part filePartPlan,
) (string, string, error) {
	sum, err := hashPart(stream, part)
	if err != nil {
		return "", "", fmt.Errorf("unable to hash multipart source: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, signed.URL,
		io.NewSectionReader(stream, part.offset, part.size))
	if err != nil {
		return "", "", err
	}
	req.ContentLength = part.size
	req.Header.Set("Content-Type", "application/x-tar")
	for key, value := range signed.Headers {
		req.Header.Set(key, value)
	}

	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", markRetryable(fmt.Errorf("OSS part upload failed: %w", err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", &signedObjectError{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", "", validationErrorf("OSS part ETag missing")
	}
	return etag, sum, nil
}

// hashPart streams the planned slice of the bundle through a hash.
func hashPart(stream *tarStreamReader, part filePartPlan) (string, error) {
	hasher := sha256.New()
	section := io.NewSectionReader(stream, part.offset, part.size)
	if _, err := io.Copy(hasher, section); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// signOnePart signs a single part again.
func signOnePart(ctx context.Context, control *transferControlClient, begin *objectTransferBeginResponse, number int) (objectTransferSignedPart, error) {
	req := &objectTransferSignRequest{UploadID: begin.UploadID, PartNumbers: []int{number}}
	var resp objectTransferSignResponse
	if err := withRetry(ctx, 4, func(ctx context.Context) error {
		return control.do(ctx, "/objects/sign", req, &resp)
	}); err != nil {
		return objectTransferSignedPart{}, fmt.Errorf("unable to create OSS upload request: %w", err)
	}
	for _, part := range resp.Parts {
		if part.PartNumber != number {
			continue
		}
		if err := validateSignedPart(part, "part"); err != nil {
			return objectTransferSignedPart{}, err
		}
		return part, nil
	}
	return objectTransferSignedPart{}, validationErrorf("OSS signed part plan invalid: part %d", number)
}

// completeUpload hands the part list back to the relay. The transfer only
// counts as done when the relay answers uploaded == true.
func completeUpload(ctx context.Context, control *transferControlClient, begin *objectTransferBeginResponse, plan *uploadPlan, completed map[int]uploadPartState) error {
	parts := make([]completedPart, 0, len(plan.parts))
	for _, part := range plan.parts {
		state, ok := completed[part.partNumber]
		if !ok {
			return validationErrorf("multipart upload incomplete: part %d missing", part.partNumber)
		}
		parts = append(parts, completedPart{
			PartNumber: part.partNumber,
			ETag:       state.etag,
			SizeBytes:  state.size,
		})
	}
	req := &objectTransferCompleteRequest{UploadID: begin.UploadID, Parts: parts}
	var resp objectTransferCompleteResponse
	err := withRetry(ctx, 4, func(ctx context.Context) error {
		return control.do(ctx, "/objects/complete", req, &resp)
	})
	if err != nil {
		return fmt.Errorf("unable to publish upload checkpoint: %w", err)
	}
	if !resp.Uploaded {
		return validationErrorf("transfer control rejected completion")
	}
	return nil
}

// reconcileUploadCheckpoint merges the local checkpoint with the server's
// completed_parts. A checkpoint that describes a different upload session,
// bundle or part layout is discarded.
func reconcileUploadCheckpoint(
	cfg *Configuration,
	identity string,
	sourceSize int64,
	sourceSHA string,
	begin *objectTransferBeginResponse,
	plan *uploadPlan,
) (map[int]uploadPartState, error) {
	completed := map[int]uploadPartState{}

	raw, err := os.ReadFile(uploadCheckpointPath(cfg))
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("unable to read upload checkpoint: %w", err)
		}
	} else {
		var checkpoint uploadCheckpoint
		if err := json.Unmarshal(raw, &checkpoint); err != nil {
			return nil, validationErrorf("upload checkpoint invalid")
		}
		if checkpoint.Version == 1 &&
			checkpoint.Identity == identity &&
			checkpoint.SourceSize == sourceSize &&
			checkpoint.SourceSHA256 == sourceSHA &&
			checkpoint.PartSize == begin.PartSize {
			for _, part := range checkpoint.Completed {
				if part.Number < 1 || part.Number > len(plan.parts) {
					continue
				}
				if part.ETag == "" {
					continue
				}
				planned := plan.parts[part.Number-1]
				if part.Offset != planned.offset || part.Size != planned.size {
					// The recorded byte range does not describe the part
					// we would upload, so it cannot be trusted.
					continue
				}
				completed[part.Number] = uploadPartState{
					number: part.Number,
					offset: part.Offset,
					size:   part.Size,
					sha256: part.SHA256,
					etag:   part.ETag,
				}
			}
		}
	}

	// The server's view wins: it knows which parts really landed.
	for _, part := range begin.CompletedParts {
		if part.PartNumber < 1 || part.PartNumber > len(plan.parts) {
			return nil, validationErrorf("server multipart checkpoint invalid")
		}
		planned := plan.parts[part.PartNumber-1]
		if part.SizeBytes != 0 && part.SizeBytes != planned.size {
			return nil, validationErrorf("server multipart checkpoint invalid")
		}
		if part.ETag == "" {
			return nil, validationErrorf("server multipart checkpoint invalid")
		}
		completed[part.PartNumber] = uploadPartState{
			number: part.PartNumber,
			offset: planned.offset,
			size:   planned.size,
			etag:   part.ETag,
		}
	}
	return completed, nil
}

// writeUploadCheckpoint stores the official checkpoint shape.
func writeUploadCheckpoint(
	cfg *Configuration,
	identity string,
	sourceSize int64,
	sourceSHA string,
	begin *objectTransferBeginResponse,
	plan *uploadPlan,
	completed map[int]uploadPartState,
	stream *tarStreamReader,
) error {
	// Stable ordering keeps the checkpoint diffable between attempts.
	numbers := make([]int, 0, len(completed))
	for number := range completed {
		numbers = append(numbers, number)
	}
	sort.Ints(numbers)
	parts := make([]uploadCheckpointPart, 0, len(numbers))
	for _, number := range numbers {
		state := completed[number]
		sum := state.sha256
		if sum == "" && stream != nil {
			if computed, err := hashStreamRange(stream, state.offset, state.size); err == nil {
				sum = computed
			}
		}
		parts = append(parts, uploadCheckpointPart{
			Number: state.number,
			Offset: state.offset,
			Size:   state.size,
			SHA256: sum,
			ETag:   state.etag,
		})
	}
	payload, err := json.Marshal(uploadCheckpoint{
		Version:      1,
		Identity:     identity,
		SourceSize:   sourceSize,
		SourceSHA256: sourceSHA,
		PartSize:     begin.PartSize,
		Completed:    parts,
	})
	if err != nil {
		return fmt.Errorf("unable to encode upload checkpoint: %w", err)
	}
	return writeAtomic(uploadCheckpointPath(cfg), payload)
}

// writeAtomic publishes a file through a temporary name so a crash can never
// leave a half-written checkpoint behind.
func writeAtomic(path string, payload []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return fmt.Errorf("unable to create checkpoint: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("unable to publish checkpoint: %w", err)
	}
	return nil
}

// hashStreamRange returns the sha256 of a slice of the bundle.
func hashStreamRange(stream *tarStreamReader, offset, size int64) (string, error) {
	if size <= 0 {
		return "", nil
	}
	buffer := make([]byte, size)
	if err := readFullAt(stream, buffer, offset); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buffer)
	return hex.EncodeToString(sum[:]), nil
}

func uploadCheckpointPath(cfg *Configuration) string {
	return filepath.Join(cfg.DataDirectory, "upload-checkpoint.json")
}

func downloadCheckpointPath(cfg *Configuration) string {
	return filepath.Join(cfg.DataDirectory, "download-checkpoint.json")
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// readFullAt fills buf completely from r starting at off. Unlike a bare
// ReadAt, it treats short reads (even with io.EOF) as an error: a part that is
// not fully covered by real file bytes must never be uploaded.
func readFullAt(r io.ReaderAt, buf []byte, off int64) error {
	read := 0
	for read < len(buf) {
		n, err := r.ReadAt(buf[read:], off+int64(read))
		read += n
		if n == 0 && err == nil {
			return fmt.Errorf("short read at offset %d: got %d of %d bytes: %w", off, read, len(buf), io.ErrNoProgress)
		}
		if err != nil {
			return fmt.Errorf("short read at offset %d: got %d of %d bytes: %w", off, read, len(buf), err)
		}
	}
	return nil
}
