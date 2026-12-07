package main

import (
	"strings"
	"testing"
)

// The official client's digests are checked by the relay, so they are pinned
// here with the vectors that were computed independently from the formulas in
// the official-behavior spec.
func specFiles() []manifestEntry {
	return []manifestEntry{
		{RelativePath: "a/b.txt", Kind: "file", SHA256: strings.Repeat("aa", 32), SizeBytes: 12},
		{RelativePath: "c.txt", Kind: "file", SHA256: strings.Repeat("bb", 32), SizeBytes: 0, Sensitive: true},
		{RelativePath: "gone.txt", Kind: "delete", SHA256: strings.Repeat("cc", 32), SizeBytes: 5},
	}
}

func TestDigestEntry(t *testing.T) {
	want := "7:a/b.txt4:file64:" + strings.Repeat("aa", 32) + "2:120"
	got := digestEntry(specFiles()[0])
	if got != want {
		t.Fatalf("entry(a/b.txt)\n got %q\nwant %q", got, want)
	}
}

func TestVerifiedFilesDigest(t *testing.T) {
	const want = "1e0b2142590829152f5bae93798d375610f2795f4382e5f66d99108e91f4db33"
	if got := verifiedFilesDigest(specFiles()); got != want {
		t.Fatalf("verified_files_digest\n got %s\nwant %s", got, want)
	}
}

func TestDownloadPlanHash(t *testing.T) {
	const want = "0ada035d699f52181c14f2a0e3e7eb1baea003971d8121a96b811964bf813752"
	plan := downloadPlan{
		Files:            specFiles(),
		SourceRevisionID: "rev-src",
		BaseRevisionID:   "rev-base",
		CloudRevisionID:  "rev-cloud",
	}
	if got := downloadPlanHash("tx1", plan); got != want {
		t.Fatalf("plan_hash\n got %s\nwant %s", got, want)
	}
}

func TestUploadIdentity(t *testing.T) {
	const want = "48766135a6e5599e275523d2074346b01e41132298d781fce63b3810e9ee8e6a-1"
	if got := uploadIdentity("tx1", "upl-1", "mh", "rev-src"); got != want {
		t.Fatalf("upload_identity\n got %s\nwant %s", got, want)
	}
}

func TestDownloadPlanIdentity(t *testing.T) {
	const (
		planHash = "0ada035d699f52181c14f2a0e3e7eb1baea003971d8121a96b811964bf813752"
		want     = "ea6b1b8a5f6b9ce6dbd44a7eabcc3b512d102b4230d319336d2c581ef409999e"
	)
	got := downloadPlanIdentity("tx1", planHash, "rev-src", "rev-base", "rev-cloud")
	if got != want {
		t.Fatalf("download_plan_identity\n got %s\nwant %s", got, want)
	}
}

// The tombstone must not be part of the verified-files digest, and the order
// of the files must not matter.
func TestVerifiedFilesDigestIgnoresTombstonesAndOrder(t *testing.T) {
	files := specFiles()
	reversed := []manifestEntry{files[2], files[1], files[0]}
	if verifiedFilesDigest(files) != verifiedFilesDigest(reversed) {
		t.Fatal("verified-files digest must not depend on the file order")
	}
	withoutTombstone := []manifestEntry{files[0], files[1]}
	if verifiedFilesDigest(files) != verifiedFilesDigest(withoutTombstone) {
		t.Fatal("a tombstone must not change the verified-files digest")
	}
}

// The plan hash covers every file, tombstones included.
func TestDownloadPlanHashCoversTombstones(t *testing.T) {
	plan := downloadPlan{
		Files:            specFiles(),
		SourceRevisionID: "rev-src",
		BaseRevisionID:   "rev-base",
		CloudRevisionID:  "rev-cloud",
	}
	withoutTombstone := plan
	withoutTombstone.Files = plan.Files[:2]
	if downloadPlanHash("tx1", plan) == downloadPlanHash("tx1", withoutTombstone) {
		t.Fatal("the plan hash must cover tombstones")
	}
}
