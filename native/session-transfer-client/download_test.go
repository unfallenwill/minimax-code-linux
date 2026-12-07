package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// httptestServer serves content and returns the URL of the object.
func httptestServer(t *testing.T, content []byte) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(content)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/object"
}

// validDownloadPlan is a plan that passes every rule.
func validDownloadPlan(t *testing.T) downloadPlan {
	t.Helper()
	plan := downloadPlan{
		Files: []manifestEntry{{
			RelativePath: "session/messages.json",
			Kind:         "add",
			SHA256:       strings.Repeat("aa", 32),
			SizeBytes:    12,
			URL:          "https://relay.invalid/object",
		}},
		SourceRevisionID: testSourceRevision,
		BaseRevisionID:   testBaseRevision,
		CloudRevisionID:  testCloudRevision,
		ExpiresAt:        time.Now().Add(time.Hour).UnixMilli(),
	}
	plan.PlanHash = downloadPlanHash("tx1", plan)
	return plan
}

// Every rule of the download plan validation.
func TestDownloadPlanValidation(t *testing.T) {
	if err := validateDownloadPlan("tx1", validDownloadPlan(t)); err != nil {
		t.Fatalf("a valid plan must be accepted: %v", err)
	}

	cases := []struct {
		name      string
		mutate    func(plan *downloadPlan)
		retryable bool
	}{
		{name: "source and base differ", mutate: func(p *downloadPlan) { p.BaseRevisionID = "rev-2" }},
		{name: "source empty", mutate: func(p *downloadPlan) { p.SourceRevisionID = "" }},
		{name: "base empty", mutate: func(p *downloadPlan) { p.BaseRevisionID = "" }},
		{name: "cloud empty", mutate: func(p *downloadPlan) { p.CloudRevisionID = "" }},
		{name: "plan expired", mutate: func(p *downloadPlan) { p.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli() }},
		{name: "plan expiry missing", mutate: func(p *downloadPlan) { p.ExpiresAt = 0 }},
		{name: "duplicate path", mutate: func(p *downloadPlan) {
			p.Files = append(p.Files, p.Files[0])
		}},
		{name: "unknown kind", mutate: func(p *downloadPlan) { p.Files[0].Kind = "file" }},
		{name: "missing kind", mutate: func(p *downloadPlan) { p.Files[0].Kind = "" }},
		{name: "tombstone with a size", mutate: func(p *downloadPlan) {
			p.Files[0] = manifestEntry{RelativePath: "gone.json", Kind: "delete", SizeBytes: 3}
		}},
		{name: "tombstone with a digest", mutate: func(p *downloadPlan) {
			p.Files[0] = manifestEntry{RelativePath: "gone.json", Kind: "delete", SHA256: strings.Repeat("aa", 32)}
		}},
		{name: "tombstone with an url", mutate: func(p *downloadPlan) {
			p.Files[0] = manifestEntry{RelativePath: "gone.json", Kind: "delete", URL: "https://relay.invalid/o"}
		}},
		{name: "tombstone with headers", mutate: func(p *downloadPlan) {
			p.Files[0] = manifestEntry{RelativePath: "gone.json", Kind: "delete", Headers: map[string]string{"x-oss-meta": "v"}}
		}},
		{name: "tombstone with an expiry", mutate: func(p *downloadPlan) {
			p.Files[0] = manifestEntry{RelativePath: "gone.json", Kind: "delete", ExpiresAt: time.Now().UnixMilli()}
		}},
		{name: "negative size", mutate: func(p *downloadPlan) { p.Files[0].SizeBytes = -1 }},
		{name: "short digest", mutate: func(p *downloadPlan) { p.Files[0].SHA256 = "abcd" }},
		{name: "upper case digest", mutate: func(p *downloadPlan) { p.Files[0].SHA256 = strings.Repeat("AA", 32) }},
		{name: "missing url", mutate: func(p *downloadPlan) { p.Files[0].URL = "" }},
		{name: "relative url", mutate: func(p *downloadPlan) { p.Files[0].URL = "/object" }},
		{name: "forbidden header", mutate: func(p *downloadPlan) {
			p.Files[0].Headers = map[string]string{"Authorization": "Bearer x"}
		}},
		{name: "unknown header", mutate: func(p *downloadPlan) {
			p.Files[0].Headers = map[string]string{"X-Custom": "v"}
		}},
		{name: "plan hash mismatch", mutate: func(p *downloadPlan) { p.PlanHash = strings.Repeat("0", 64) }},
		{name: "expired file", mutate: func(p *downloadPlan) {
			p.Files[0].ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
		}, retryable: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			plan := validDownloadPlan(t)
			testCase.mutate(&plan)
			err := validateDownloadPlan("tx1", plan)
			if err == nil {
				t.Fatal("the plan must be rejected")
			}
			if isRetryableError(err) != testCase.retryable {
				t.Fatalf("retryable = %v, want %v (%v)", isRetryableError(err), testCase.retryable, err)
			}
		})
	}
}

// A download writes straight into the destination root and leaves no staging
// tree behind.
func TestDownloadWritesInPlace(t *testing.T) {
	root := t.TempDir()
	content := []byte("hello world")
	file := manifestEntry{
		RelativePath: "session/messages.json",
		Kind:         "add",
		SHA256:       sha256Hex(content),
		SizeBytes:    int64(len(content)),
		URL:          "https://relay.invalid/object",
	}
	// The download itself needs the object; the verification rules are
	// covered elsewhere, so the file is written by a local server.
	server := httptestServer(t, content)
	file.URL = server

	if err := downloadFile(context.Background(), file, root); err != nil {
		t.Fatalf("downloadFile: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "session", "messages.json"))
	if err != nil {
		t.Fatalf("the file was not written in place: %v", err)
	}
	if string(got) != string(content) {
		t.Fatalf("content = %q", got)
	}
	// No staging tree and no temporary file may survive.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "session" {
		t.Fatalf("unexpected leftovers: %v", entries)
	}
	inner, err := os.ReadDir(filepath.Join(root, "session"))
	if err != nil {
		t.Fatal(err)
	}
	if len(inner) != 1 || inner[0].Name() != "messages.json" {
		t.Fatalf("unexpected leftovers: %v", inner)
	}
}

// A symlinked component or a symlinked target is refused.
func TestDownloadRejectsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	content := []byte("hello world")
	server := httptestServer(t, content)
	file := manifestEntry{
		RelativePath: "link/messages.json",
		Kind:         "add",
		SHA256:       sha256Hex(content),
		SizeBytes:    int64(len(content)),
		URL:          server,
	}

	// A symlinked component must not be traversed.
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := downloadFile(context.Background(), file, root); err == nil {
		t.Fatal("a symlinked component must be rejected")
	} else if isRetryableError(err) {
		t.Fatalf("a symlinked component must not be retryable: %v", err)
	}

	// A symlinked target must not be written through.
	target := manifestEntry{
		RelativePath: "messages.json",
		Kind:         "add",
		SHA256:       sha256Hex(content),
		SizeBytes:    int64(len(content)),
		URL:          server,
	}
	if err := os.Symlink(filepath.Join(outside, "target.json"), filepath.Join(root, "messages.json")); err != nil {
		t.Fatal(err)
	}
	if err := downloadFile(context.Background(), target, root); err == nil {
		t.Fatal("a symlinked target must be rejected")
	}
	if _, err := os.Stat(filepath.Join(outside, "target.json")); err == nil {
		t.Fatal("the symlink target was written through")
	}
}

// The download root must be a real directory.
func TestDownloadRootRules(t *testing.T) {
	base := t.TempDir()
	if _, err := resolveDownloadRoot(filepath.Join(base, "new")); err != nil {
		t.Fatalf("a missing root must be created: %v", err)
	}
	if info, err := os.Stat(filepath.Join(base, "new")); err != nil || !info.IsDir() {
		t.Fatalf("the root was not created: %v", err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveDownloadRoot(file); err == nil {
		t.Fatal("a file must not be accepted as the download root")
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveDownloadRoot(link); err == nil {
		t.Fatal("a symlink must not be accepted as the download root")
	}
}
