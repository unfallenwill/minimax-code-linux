package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"sort"
)

// Digests and identities
// ----------------------
// The official binary derives three different digests over the same file
// metadata, and the relay checks them, so they must match byte for byte:
//
//	LP(s)                      = decimal byte length of s, ":", s
//	entry(f)                   = LP(relative_path) + LP(kind) + LP(sha256)
//	                             + LP(decimal(size_bytes)) + ("1"|"0")
//	verifiedFilesDigest(files) = hex(sha256(LP("mavis.session-transfer.verified-files.v1")
//	                             + LP(decimal(n)) + entry(f1..fn)))
//	downloadPlanHash(id, plan) = hex(sha256(LP("mavis.session-transfer.download-plan.v1")
//	                             + LP(transferID) + LP(source_revision_id)
//	                             + LP(base_revision_id) + LP(cloud_revision_id)
//	                             + LP(decimal(len(files))) + entry(f1..fn)))
//	uploadIdentity             = hex(sha256(transferID \0 uploadID \0 manifestHash
//	                             \0 sourceRevisionID)) + "-1"
//	downloadPlanIdentity       = hex(sha256(transferID \0 planHash \0 sourceRevisionID
//	                             \0 baseRevisionID \0 cloudRevisionID))
//
// "\0" is a single NUL byte and every sha256 output is lowercase hex.

// manifestEntry is one file as the relay describes it. The digest fields are
// the ones the official hashes; URL/headers/expiry only exist for downloads.
type manifestEntry struct {
	RelativePath string            `json:"relative_path"`
	Kind         string            `json:"kind"`
	SHA256       string            `json:"sha256"`
	SizeBytes    int64             `json:"size_bytes"`
	Sensitive    bool              `json:"sensitive"`
	URL          string            `json:"url,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	ExpiresAt    int64             `json:"expires_at,omitempty"`
}

// checkpointFile is the manifest entry as it is stored in the download
// checkpoint: the signed URL is deliberately not persisted.
type checkpointFile struct {
	RelativePath string `json:"relative_path"`
	Kind         string `json:"kind"`
	SHA256       string `json:"sha256"`
	SizeBytes    int64  `json:"size_bytes"`
	Sensitive    bool   `json:"sensitive"`
}

func checkpointFilesOf(files []manifestEntry) []checkpointFile {
	out := make([]checkpointFile, 0, len(files))
	for _, f := range files {
		out = append(out, checkpointFile{
			RelativePath: f.RelativePath,
			Kind:         f.Kind,
			SHA256:       f.SHA256,
			SizeBytes:    f.SizeBytes,
			Sensitive:    f.Sensitive,
		})
	}
	return out
}

// lp is the length-prefixed encoding used by every digest above.
func lp(s string) string { return itoa(int64(len(s))) + ":" + s }

// digestEntry encodes one file for the digests above.
func digestEntry(f manifestEntry) string {
	out := lp(f.RelativePath) + lp(f.Kind) + lp(f.SHA256) + lp(itoa(f.SizeBytes))
	if f.Sensitive {
		out += "1"
	} else {
		out += "0"
	}
	return out
}

// sortManifestEntries sorts by relative_path, byte-wise ascending.
func sortManifestEntries(entries []manifestEntry) []manifestEntry {
	out := make([]manifestEntry, len(entries))
	copy(out, entries)
	sort.Slice(out, func(i, j int) bool { return out[i].RelativePath < out[j].RelativePath })
	return out
}

// verifiedFilesDigest covers the files that were actually transferred:
// tombstones ("delete") are excluded.
func verifiedFilesDigest(files []manifestEntry) string {
	included := make([]manifestEntry, 0, len(files))
	for _, f := range files {
		if f.Kind == "delete" {
			continue
		}
		included = append(included, f)
	}
	included = sortManifestEntries(included)

	h := sha256.New()
	h.Write([]byte(lp("mavis.session-transfer.verified-files.v1")))
	h.Write([]byte(lp(itoa(int64(len(included))))))
	for _, f := range included {
		h.Write([]byte(digestEntry(f)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// downloadPlan is the relay's download plan.
type downloadPlan struct {
	Files            []manifestEntry
	PlanHash         string
	SourceRevisionID string
	BaseRevisionID   string
	CloudRevisionID  string
	ExpiresAt        int64
}

// downloadPlanHash hashes the whole plan, tombstones included.
func downloadPlanHash(transferID string, plan downloadPlan) string {
	files := sortManifestEntries(plan.Files)

	h := sha256.New()
	h.Write([]byte(lp("mavis.session-transfer.download-plan.v1")))
	h.Write([]byte(lp(transferID)))
	h.Write([]byte(lp(plan.SourceRevisionID)))
	h.Write([]byte(lp(plan.BaseRevisionID)))
	h.Write([]byte(lp(plan.CloudRevisionID)))
	h.Write([]byte(lp(itoa(int64(len(files))))))
	for _, f := range files {
		h.Write([]byte(digestEntry(f)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// uploadIdentity identifies one upload session.
func uploadIdentity(transferID, uploadID, manifestHash, sourceRevisionID string) string {
	sum := sha256.Sum256([]byte(transferID + "\x00" + uploadID + "\x00" + manifestHash + "\x00" + sourceRevisionID))
	return hex.EncodeToString(sum[:]) + "-1"
}

// downloadPlanIdentity identifies one download plan.
func downloadPlanIdentity(transferID, planHash, sourceRevisionID, baseRevisionID, cloudRevisionID string) string {
	sum := sha256.Sum256([]byte(transferID + "\x00" + planHash + "\x00" + sourceRevisionID + "\x00" + baseRevisionID + "\x00" + cloudRevisionID))
	return hex.EncodeToString(sum[:])
}

// isLowerHex64 reports whether s is 64 lowercase hex characters.
func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

// hashFile returns the lowercase hex sha256 of a file.
func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
