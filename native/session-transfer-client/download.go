package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Download flow
// -------------
//  1. POST /objects/downloads -> the plan
//  2. validate the plan (revisions, kinds, digests, urls, headers, expiry and
//     the plan hash the relay computed)
//  3. load the local checkpoint and keep it only when it still describes the
//     same plan and every completed file still verifies
//  4. download every file that is not a tombstone straight into the download
//     root, verify it, and record it in the checkpoint
//  5. POST /objects/download-complete

// downloadCheckpoint is the official checkpoint file.
type downloadCheckpoint struct {
	Version   int              `json:"version"`
	Identity  string           `json:"identity"`
	PlanHash  string           `json:"plan_hash"`
	Files     []checkpointFile `json:"files"`
	Completed []string         `json:"completed"`
}

func runDownload(ctx context.Context, cfg *Configuration, control *transferControlClient, report uploadProgress) error {
	plan, err := fetchDownloadPlan(ctx, control, cfg)
	if err != nil {
		return err
	}
	if err := validateDownloadPlan(control.transferID, plan); err != nil {
		return err
	}
	if len(plan.Files) == 0 {
		return validationErrorf("OSS download plan invalid")
	}

	destination, err := resolveDownloadRoot(cfg.LocalPath)
	if err != nil {
		return err
	}

	identity := downloadPlanIdentity(
		control.transferID,
		plan.PlanHash,
		plan.SourceRevisionID,
		plan.BaseRevisionID,
		plan.CloudRevisionID,
	)

	done, err := restoreDownloadCheckpoint(cfg, identity, plan, destination)
	if err != nil {
		return err
	}

	var total int64
	for _, file := range plan.Files {
		if file.Kind == "delete" {
			continue
		}
		total += file.SizeBytes
	}
	report(0, total)

	var downloaded int64
	for _, file := range plan.Files {
		if file.Kind == "delete" {
			continue
		}
		if done[file.RelativePath] {
			downloaded += file.SizeBytes
			report(downloaded, total)
			continue
		}
		if err := downloadFile(ctx, file, destination); err != nil {
			return err
		}
		done[file.RelativePath] = true
		downloaded += file.SizeBytes
		report(downloaded, total)
		if err := writeDownloadCheckpoint(cfg, identity, plan, done); err != nil {
			return err
		}
	}

	digest := verifiedFilesDigest(plan.Files)
	return acknowledgeDownload(ctx, control, plan, digest)
}

func fetchDownloadPlan(ctx context.Context, control *transferControlClient, cfg *Configuration) (downloadPlan, error) {
	var resp objectTransferDownloadsResponse
	req := &objectTransferDownloadsRequest{}
	err := withRetry(ctx, 4, func(ctx context.Context) error {
		return control.do(ctx, "/objects/downloads", req, &resp)
	})
	if err != nil {
		return downloadPlan{}, fmt.Errorf("unable to resolve download root: %w", err)
	}
	plan := downloadPlan{
		PlanHash:         resp.PlanHash,
		SourceRevisionID: resp.SourceRevisionID,
		BaseRevisionID:   resp.BaseRevisionID,
		CloudRevisionID:  resp.CloudRevisionID,
		ExpiresAt:        resp.ExpiresAt,
	}
	for _, file := range resp.Files {
		// The relay's kind is used verbatim: the digests cover it.
		plan.Files = append(plan.Files, manifestEntry{
			RelativePath: file.RelativePath,
			Kind:         file.Kind,
			SHA256:       file.SHA256,
			SizeBytes:    file.SizeBytes,
			Sensitive:    file.Sensitive,
			URL:          file.URL,
			Headers:      file.Headers,
			ExpiresAt:    file.ExpiresAt,
		})
	}
	return plan, nil
}

// validateDownloadPlan enforces every rule the official applies to a plan.
func validateDownloadPlan(transferID string, plan downloadPlan) error {
	if plan.SourceRevisionID == "" || plan.BaseRevisionID == "" || plan.SourceRevisionID != plan.BaseRevisionID {
		return validationErrorf("OSS download plan invalid")
	}
	if plan.CloudRevisionID == "" {
		return validationErrorf("OSS download plan invalid")
	}
	if len(plan.Files) > 10000 {
		return validationErrorf("OSS download plan invalid")
	}
	seen := make(map[string]bool, len(plan.Files))
	for _, file := range plan.Files {
		if seen[file.RelativePath] {
			return validationErrorf("OSS download plan invalid")
		}
		seen[file.RelativePath] = true
	}
	if plan.ExpiresAt <= 0 || plan.ExpiresAt <= time.Now().UnixMilli() {
		return validationErrorf("OSS download plan invalid")
	}
	for _, file := range plan.Files {
		switch file.Kind {
		case "add", "modify", "delete":
		default:
			return validationErrorf("OSS download plan invalid")
		}
		if file.Kind == "delete" {
			// A tombstone carries nothing but its path.
			if file.SizeBytes != 0 || file.SHA256 != "" || file.URL != "" ||
				len(file.Headers) != 0 || file.ExpiresAt != 0 {
				return validationErrorf("OSS download plan invalid")
			}
			continue
		}
		if file.SizeBytes < 0 {
			return validationErrorf("OSS download plan invalid")
		}
		if !isLowerHex64(file.SHA256) {
			return validationErrorf("OSS download plan invalid")
		}
		if file.URL == "" {
			return validationErrorf("OSS download plan invalid")
		}
		if err := validateAbsoluteURL(file.URL); err != nil {
			return validationErrorf("OSS download plan invalid")
		}
		if err := validateSignedHeaders(file.Headers); err != nil {
			return validationErrorf("OSS download plan invalid")
		}
		if file.ExpiresAt > 0 && file.ExpiresAt <= time.Now().UnixMilli() {
			return retryableErrorf("OSS signed download expired")
		}
	}
	if downloadPlanHash(transferID, plan) != plan.PlanHash {
		return validationErrorf("OSS download plan hash invalid")
	}
	return nil
}

// downloadFile writes one file straight into the download root. The bytes
// land in a temporary file first, are verified there, and are only then
// renamed into place.
func downloadFile(ctx context.Context, file manifestEntry, root string) error {
	target, err := resolveWithinRoot(root, file.RelativePath)
	if err != nil {
		return err
	}
	if err := ensureNoSymlink(root, file.RelativePath); err != nil {
		return err
	}
	directory := filepath.Dir(target)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("unable to prepare download directory: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, file.URL, nil)
	if err != nil {
		return err
	}
	for key, value := range file.Headers {
		req.Header.Set(key, value)
	}
	client := &http.Client{Timeout: 30 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return markRetryable(fmt.Errorf("OSS file download failed: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &signedObjectError{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
	}

	tmp, err := os.CreateTemp(directory, ".session-transfer-download-*")
	if err != nil {
		return fmt.Errorf("unable to create download staging file: %w", err)
	}
	tempName := tmp.Name()
	// The temporary file must not survive a failure.
	defer os.Remove(tempName)

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), resp.Body)
	if err != nil {
		tmp.Close()
		return markRetryable(fmt.Errorf("OSS file download failed: %w", err))
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("unable to secure download staging file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("unable to flush download staging file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("unable to close download staging file: %w", err)
	}
	if got := hex.EncodeToString(hasher.Sum(nil)); got != file.SHA256 {
		return validationErrorf("OSS downloaded file verification failed: %s", file.RelativePath)
	}
	if written != file.SizeBytes {
		return validationErrorf("OSS downloaded file verification failed: %s", file.RelativePath)
	}
	if err := os.Rename(tempName, target); err != nil {
		return fmt.Errorf("unable to publish download staging file: %w", err)
	}
	return nil
}

func acknowledgeDownload(ctx context.Context, control *transferControlClient, plan downloadPlan, digest string) error {
	req := &objectTransferDownloadCompleteRequest{
		PlanHash:            plan.PlanHash,
		VerifiedFilesDigest: digest,
	}
	var resp objectTransferDownloadCompleteResponse
	err := withRetry(ctx, 4, func(ctx context.Context) error {
		return control.do(ctx, "/objects/download-complete", req, &resp)
	})
	if err != nil {
		return fmt.Errorf("unable to write download checkpoint: %w", err)
	}
	if !resp.Accepted {
		return validationErrorf("transfer control rejected completion")
	}
	return nil
}

// resolveWithinRoot joins rel onto root, refusing anything that escapes it.
func resolveWithinRoot(root, rel string) (string, error) {
	clean := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
	if clean != root && !hasPathPrefix(clean, root) {
		return "", validationErrorf("download path invalid")
	}
	return clean, nil
}

func hasPathPrefix(path, root string) bool {
	return len(path) > len(root) && path[:len(root)] == root
}

// ensureNoSymlink refuses to traverse a symlinked component below root, and
// refuses a symlinked final target.
func ensureNoSymlink(root, rel string) error {
	current := root
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return validationErrorf("download target invalid")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return validationErrorf("download target invalid")
		}
	}
	return nil
}

// restoreDownloadCheckpoint keeps the previous run's work only when it still
// describes this exact plan and every completed file still verifies in place.
func restoreDownloadCheckpoint(cfg *Configuration, identity string, plan downloadPlan, root string) (map[string]bool, error) {
	done := map[string]bool{}
	raw, err := os.ReadFile(downloadCheckpointPath(cfg))
	if err != nil {
		if os.IsNotExist(err) {
			return done, nil
		}
		return nil, fmt.Errorf("unable to read download checkpoint: %w", err)
	}
	var checkpoint downloadCheckpoint
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		return nil, validationErrorf("download checkpoint invalid")
	}
	if checkpoint.Version != 1 || checkpoint.Identity != identity || checkpoint.PlanHash != plan.PlanHash {
		return done, nil
	}
	if !sameCheckpointFiles(checkpoint.Files, plan.Files) {
		return done, nil
	}
	byPath := make(map[string]manifestEntry, len(plan.Files))
	for _, file := range plan.Files {
		byPath[file.RelativePath] = file
	}
	for _, rel := range checkpoint.Completed {
		file, ok := byPath[rel]
		if !ok || file.Kind == "delete" {
			continue
		}
		target, err := resolveWithinRoot(root, rel)
		if err != nil {
			continue
		}
		ok, err = fileMatches(target, file)
		if err != nil || !ok {
			continue
		}
		done[rel] = true
	}
	return done, nil
}

// writeDownloadCheckpoint stores the official checkpoint shape.
func writeDownloadCheckpoint(cfg *Configuration, identity string, plan downloadPlan, done map[string]bool) error {
	completed := make([]string, 0, len(done))
	for rel := range done {
		completed = append(completed, rel)
	}
	sortStrings(completed)
	payload, err := json.Marshal(downloadCheckpoint{
		Version:   1,
		Identity:  identity,
		PlanHash:  plan.PlanHash,
		Files:     checkpointFilesOf(plan.Files),
		Completed: completed,
	})
	if err != nil {
		return fmt.Errorf("unable to encode download checkpoint: %w", err)
	}
	return writeAtomic(downloadCheckpointPath(cfg), payload)
}

func sameCheckpointFiles(a []checkpointFile, b []manifestEntry) bool {
	if len(a) != len(b) {
		return false
	}
	left := make([]checkpointFile, len(a))
	copy(left, a)
	right := checkpointFilesOf(b)
	sortCheckpointFiles(left)
	sortCheckpointFiles(right)
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func sortCheckpointFiles(files []checkpointFile) {
	for i := 1; i < len(files); i++ {
		for j := i; j > 0 && files[j].RelativePath < files[j-1].RelativePath; j-- {
			files[j], files[j-1] = files[j-1], files[j]
		}
	}
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// fileMatches reports whether the file on disk still has the planned digest
// and size.
func fileMatches(path string, file manifestEntry) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if info.Size() != file.SizeBytes {
		return false, nil
	}
	sum, err := hashFile(path)
	if err != nil {
		return false, err
	}
	return sum == file.SHA256, nil
}
