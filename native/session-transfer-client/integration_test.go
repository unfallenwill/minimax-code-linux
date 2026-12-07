package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The integration tests drive the binary exactly the way the host does: no
// arguments, an empty environment, one configuration line on stdin and
// newline-delimited JSON on stdout.

var cliPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "session-transfer-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "unable to create build directory: %v\n", err)
		os.Exit(1)
	}
	cliPath = filepath.Join(dir, "mavis-session-transfer-client")
	cmd := exec.Command("go", "build", "-o", cliPath, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build failed: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// The revisions the mock relay reports; the download plan hash covers them.
const (
	testSourceRevision = "rev-1"
	testBaseRevision   = "rev-1"
	testCloudRevision  = "rev-cloud"
)

// mockRelay implements the control plane and a small object store. It records
// every decoded control request body so the tests can assert the exact wire
// format.
type mockRelay struct {
	server *httptest.Server

	mu           sync.Mutex
	bodies       map[string][]map[string]any
	authSeen     []string
	partPuts     map[int]int
	fileGets     map[string]int
	objectBodies map[int][]byte

	// knobs
	beginStatus     int
	beginUploaded   bool
	beginCompleted  []map[string]any
	beginDelay      time.Duration
	signStatus      int
	completeStatus  int
	completeBody    map[string]any
	downloadsStatus int
	planFiles       []map[string]any
	planHash        string
	putStatus       map[int]int
	getStatus       map[string]int
	requireAuth     string
	failBeginOnce   bool
	beginCalls      int
	signCalls       int
	completeCalls   int
	downloadsCalls  int
	dlCompleteCalls int
}

func newMockRelay(t *testing.T) *mockRelay {
	t.Helper()
	m := &mockRelay{
		bodies:       map[string][]map[string]any{},
		partPuts:     map[int]int{},
		fileGets:     map[string]int{},
		objectBodies: map[int][]byte{},
		putStatus:    map[int]int{},
		getStatus:    map[string]int{},
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

// endpoint is the relay URL the client is configured with. The transfer id
// lives in the path, exactly like the official endpoint.
func (m *mockRelay) endpoint() string { return m.server.URL + "/session-transfer/tx1" }

func (m *mockRelay) handle(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/session-transfer/tx1")
	var raw []byte
	if r.Method == http.MethodPost {
		raw, _ = io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		m.mu.Lock()
		m.bodies[path] = append(m.bodies[path], body)
		m.authSeen = append(m.authSeen, r.Header.Get("Authorization"))
		m.mu.Unlock()
	}
	switch path {
	case "/objects/begin":
		m.handleBegin(w, r)
	case "/objects/sign":
		m.handleSign(w, r, raw)
	case "/objects/complete":
		m.handleComplete(w, r)
	case "/objects/downloads":
		m.handleDownloads(w, r)
	case "/objects/download-complete":
		m.handleDownloadComplete(w, r)
	default:
		if strings.HasPrefix(path, "/store/") {
			m.handleStore(w, r, path)
			return
		}
		http.NotFound(w, r)
	}
}

func (m *mockRelay) handleBegin(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.beginCalls++
	fail := m.failBeginOnce
	m.failBeginOnce = false
	delay := m.beginDelay
	status := m.beginStatus
	uploaded := m.beginUploaded
	completed := m.beginCompleted
	m.mu.Unlock()

	if fail {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	body := map[string]any{
		"upload_id":       "up-1",
		"part_size":       65536,
		"max_concurrency": 1,
		"uploaded":        uploaded,
		"expires_at":      time.Now().Add(time.Hour).UnixMilli(),
	}
	if completed != nil {
		body["completed_parts"] = completed
	}
	writeJSON(w, body)
}

func (m *mockRelay) handleSign(w http.ResponseWriter, r *http.Request, raw []byte) {
	m.mu.Lock()
	m.signCalls++
	status := m.signStatus
	m.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	var req objectTransferSignRequest
	_ = json.Unmarshal(raw, &req)
	parts := make([]objectTransferSignedPart, 0, len(req.PartNumbers))
	for _, number := range req.PartNumbers {
		parts = append(parts, objectTransferSignedPart{
			PartNumber: number,
			URL:        fmt.Sprintf("%s/store/%d", m.server.URL, number),
			Headers:    map[string]string{"Content-Type": "application/x-tar"},
		})
	}
	writeJSON(w, map[string]any{"parts": parts})
}

func (m *mockRelay) handleComplete(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.completeCalls++
	status := m.completeStatus
	body := m.completeBody
	m.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if body != nil {
		writeJSON(w, body)
		return
	}
	writeJSON(w, map[string]any{"uploaded": true})
}

func (m *mockRelay) handleDownloads(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.downloadsCalls++
	status := m.downloadsStatus
	files := m.planFiles
	hash := m.planHash
	m.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	response := map[string]any{
		"files":              files,
		"expires_at":         time.Now().Add(time.Hour).UnixMilli(),
		"source_revision_id": testSourceRevision,
		"base_revision_id":   testBaseRevision,
		"cloud_revision_id":  testCloudRevision,
	}
	if hash != "" {
		response["plan_hash"] = hash
	}
	writeJSON(w, response)
}

func (m *mockRelay) handleDownloadComplete(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.dlCompleteCalls++
	m.mu.Unlock()
	writeJSON(w, map[string]any{"accepted": true})
}

func (m *mockRelay) handleStore(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method == http.MethodPut {
		number := 0
		fmt.Sscanf(strings.TrimPrefix(path, "/store/"), "%d", &number)
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.partPuts[number]++
		m.objectBodies[number] = body
		status := m.putStatus[number]
		m.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		sum := sha256Hex(body)
		w.Header().Set("ETag", `"`+sum+`"`)
		w.WriteHeader(http.StatusOK)
		return
	}
	m.mu.Lock()
	m.fileGets[path]++
	status := m.getStatus[path]
	body := m.objectBodies[numberForPath(path)]
	m.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if body == nil {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(body)
}

func numberForPath(path string) int {
	number := 0
	fmt.Sscanf(strings.TrimPrefix(path, "/store/"), "%d", &number)
	return number
}

func (m *mockRelay) body(t *testing.T, path string) map[string]any {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.bodies[path]
	if len(list) == 0 {
		t.Fatalf("no %s request was made", path)
	}
	return list[len(list)-1]
}

func (m *mockRelay) bodiesFor(path string) []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]map[string]any, len(m.bodies[path]))
	copy(out, m.bodies[path])
	return out
}

func (m *mockRelay) requestCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	total := 0
	for _, list := range m.bodies {
		total += len(list)
	}
	return total
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// The host parses every stdout line as JSON and validates it strictly. This
// mirrors parseNativeMessage/parseNativeResult from transfer-client.ts so the
// test fails if we ever emit something the real host would reject.
func validateHostMessages(t *testing.T, stdout string) (progress int, result map[string]any, refreshes []int) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimRight(stdout, "\n"), "\n") {
		if line == "" {
			continue
		}
		var value any
		if err := json.Unmarshal([]byte(line), &value); err != nil {
			t.Fatalf("host could not parse stdout line %q: %v", line, err)
		}
		object, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("host requires a JSON object, got %T", line)
		}
		switch object["type"] {
		case "progress":
			uploaded, ok1 := object["uploaded_bytes"].(float64)
			total, ok2 := object["total_bytes"].(float64)
			if !ok1 || !ok2 {
				t.Fatalf("progress fields must be numbers: %v", object)
			}
			if uploaded < 0 || total < 0 || uploaded > total {
				t.Fatalf("host rejects out-of-range progress: %v", object)
			}
			progress++
		case "refresh_auth":
			generation, ok := object["generation"].(float64)
			if !ok {
				t.Fatalf("refresh_auth must carry a generation: %v", object)
			}
			refreshes = append(refreshes, int(generation))
		default:
			if result != nil {
				t.Fatalf("host accepts exactly one result, saw a second: %v", object)
			}
			result = object
		}
	}
	return progress, result, refreshes
}

// runClient spawns the binary and feeds it the configuration.
func runClient(t *testing.T, cfg Configuration, stdinExtra string) (stdout, stderr string, exitCode int) {
	t.Helper()
	payload, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cliPath)
	cmd.Env = []string{}
	cmd.Stdin = bytes.NewReader(append(append(payload, '\n'), []byte(stdinExtra)...))
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err = cmd.Run()
	code := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("unable to run the client: %v", err)
		}
		code = exitErr.ExitCode()
	}
	return out.String(), errBuf.String(), code
}

func makeSnapshotTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	payload := strings.Repeat("session-content-", 20000) // comfortably > 64 KiB
	if err := os.WriteFile(filepath.Join(root, "messages.json"), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "meta.json"), []byte(`{"id":"s1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// manifestFor builds the approved manifest the host would hand us.
func manifestFor(t *testing.T, root string) []SnapshotFile {
	t.Helper()
	entries, err := collectSnapshotFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]SnapshotFile, 0, len(entries))
	for _, entry := range entries {
		files = append(files, SnapshotFile{
			RelativePath: entry.relative,
			SHA256:       entry.sha256,
			SizeBytes:    entry.size,
		})
	}
	return files
}

func uploadConfig(root, dataDir string, relay *mockRelay, files []SnapshotFile) Configuration {
	return Configuration{
		Direction:        "upload",
		LocalPath:        root,
		RemoteRoot:       "/",
		DataDirectory:    dataDir,
		SourceRevisionID: "rev-1",
		ManifestHash:     strings.Repeat("ab", 32),
		Files:            files,
		Relay: RelayConfiguration{
			EndpointURL: relay.endpoint(),
			AccessToken: "ticket-token",
			Headers: map[string]string{
				"Authorization": "Bearer login-token",
				"X-Client":      "test",
			},
		},
	}
}

// End-to-end upload: the control plane must see exactly the official request
// bodies and headers.
func TestUploadEndToEnd(t *testing.T) {
	relay := newMockRelay(t)
	snapshot := makeSnapshotTree(t)
	dataDir := t.TempDir()
	files := manifestFor(t, snapshot)

	cfg := uploadConfig(snapshot, dataDir, relay, files)
	stdout, stderr, code := runClient(t, cfg, "")
	if code != 0 {
		t.Fatalf("upload failed with exit %d\nstderr: %s\nstdout: %s", code, stderr, stdout)
	}
	progress, result, refreshes := validateHostMessages(t, stdout)
	if result == nil {
		t.Fatalf("no terminal result emitted; stdout=%q stderr=%s", stdout, stderr)
	}
	if result["success"] != true {
		t.Fatalf("expected success, got %v", result)
	}
	if _, bad := result["retryable"]; bad {
		t.Fatalf("success must not carry retryable: %v", result)
	}
	if progress == 0 {
		t.Fatal("expected at least one progress message")
	}
	if len(refreshes) != 0 {
		t.Fatalf("no refresh_auth expected, got %v", refreshes)
	}

	// begin
	begin := relay.body(t, "/objects/begin")
	if begin["transfer_id"] != "tx1" {
		t.Fatalf("begin transfer_id = %v", begin["transfer_id"])
	}
	if begin["access_token"] != "ticket-token" {
		t.Fatalf("begin access_token = %v", begin["access_token"])
	}
	if begin["side"] != float64(1) {
		t.Fatalf("begin side = %v", begin["side"])
	}
	if begin["format"] != "tar-v1" {
		t.Fatalf("begin format = %v", begin["format"])
	}
	if begin["manifest_hash"] != strings.Repeat("ab", 32) {
		t.Fatalf("begin manifest_hash = %v", begin["manifest_hash"])
	}
	if begin["source_revision_id"] != "rev-1" {
		t.Fatalf("begin source_revision_id = %v", begin["source_revision_id"])
	}
	// The bundle size and digest must match the tar we actually upload.
	bundleSize, ok := begin["size_bytes"].(float64)
	if !ok || bundleSize <= 0 {
		t.Fatalf("begin size_bytes = %v", begin["size_bytes"])
	}
	bundleSHA, _ := begin["sha256"].(string)
	if len(bundleSHA) != 64 {
		t.Fatalf("begin sha256 = %q", bundleSHA)
	}
	var assembled bytes.Buffer
	relay.mu.Lock()
	for number := 1; number <= len(relay.partPuts); number++ {
		if body, ok := relay.objectBodies[number]; ok {
			assembled.Write(body)
		}
	}
	relay.mu.Unlock()
	if int64(assembled.Len()) != int64(bundleSize) {
		t.Fatalf("uploaded %d bytes, begin announced %v", assembled.Len(), begin["size_bytes"])
	}
	if got := sha256Hex(assembled.Bytes()); got != bundleSHA {
		t.Fatalf("uploaded bundle digest %s, begin announced %s", got, bundleSHA)
	}
	manifest, ok := begin["files"].([]any)
	if !ok || len(manifest) != len(files) {
		t.Fatalf("begin files = %v", begin["files"])
	}

	// sign
	sign := relay.body(t, "/objects/sign")
	if sign["transfer_id"] != "tx1" || sign["access_token"] != "ticket-token" || sign["side"] != float64(1) {
		t.Fatalf("sign body = %v", sign)
	}
	if sign["upload_id"] != "up-1" {
		t.Fatalf("sign upload_id = %v", sign["upload_id"])
	}
	numbers, ok := sign["part_numbers"].([]any)
	if !ok || len(numbers) == 0 {
		t.Fatalf("sign part_numbers = %v", sign["part_numbers"])
	}
	if numbers[0] != float64(1) {
		t.Fatalf("part numbers must start at 1: %v", numbers)
	}

	// complete
	complete := relay.body(t, "/objects/complete")
	if complete["transfer_id"] != "tx1" || complete["access_token"] != "ticket-token" || complete["side"] != float64(1) {
		t.Fatalf("complete body = %v", complete)
	}
	if complete["upload_id"] != "up-1" {
		t.Fatalf("complete upload_id = %v", complete["upload_id"])
	}
	parts, ok := complete["parts"].([]any)
	if !ok || len(parts) != len(numbers) {
		t.Fatalf("complete parts = %v", complete["parts"])
	}

	// Every control request carries exactly the host-supplied headers.
	relay.mu.Lock()
	seen := append([]string(nil), relay.authSeen...)
	relay.mu.Unlock()
	for i, header := range seen {
		if header != "Bearer login-token" {
			t.Fatalf("control request %d carried Authorization=%q", i, header)
		}
	}

	// The checkpoint must exist and have the official shape.
	raw, err := os.ReadFile(filepath.Join(dataDir, "upload-checkpoint.json"))
	if err != nil {
		t.Fatalf("upload checkpoint was not written: %v", err)
	}
	var checkpoint uploadCheckpoint
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		t.Fatalf("upload checkpoint is not valid JSON: %v", err)
	}
	if checkpoint.Version != 1 {
		t.Fatalf("checkpoint version = %d", checkpoint.Version)
	}
	if checkpoint.Identity != uploadIdentity("tx1", "up-1", strings.Repeat("ab", 32), "rev-1") {
		t.Fatalf("checkpoint identity = %q", checkpoint.Identity)
	}
	if checkpoint.SourceSize != int64(bundleSize) || checkpoint.SourceSHA256 != bundleSHA {
		t.Fatalf("checkpoint source = %d/%s", checkpoint.SourceSize, checkpoint.SourceSHA256)
	}
	if checkpoint.PartSize != 65536 {
		t.Fatalf("checkpoint part_size = %d", checkpoint.PartSize)
	}
	if len(checkpoint.Completed) != len(numbers) {
		t.Fatalf("checkpoint completed = %d entries", len(checkpoint.Completed))
	}
	for _, part := range checkpoint.Completed {
		if part.Number < 1 || part.ETag == "" || part.Size <= 0 || len(part.SHA256) != 64 {
			t.Fatalf("checkpoint part = %+v", part)
		}
	}
}

// The transfer id is parsed from the endpoint URL; an endpoint without it must
// fail before any HTTP request is made.
func TestEndpointWithoutTransferIDFails(t *testing.T) {
	relay := newMockRelay(t)
	snapshot := makeSnapshotTree(t)
	files := manifestFor(t, snapshot)
	cfg := uploadConfig(snapshot, t.TempDir(), relay, files)
	cfg.Relay.EndpointURL = relay.server.URL

	stdout, stderr, code := runClient(t, cfg, "")
	if code != 1 {
		t.Fatalf("expected exit 1, got %d (stderr=%s)", code, stderr)
	}
	_, result, _ := validateHostMessages(t, stdout)
	if result == nil || result["success"] != false {
		t.Fatalf("expected a failure result, got %v", result)
	}
	if relay.requestCount() != 0 {
		t.Fatalf("the relay saw %d requests", relay.requestCount())
	}
}

// An upload needs a well-formed manifest hash.
func TestUploadRequiresManifestHash(t *testing.T) {
	for _, manifestHash := range []string{"", "mh-1", strings.Repeat("AB", 32), strings.Repeat("ab", 31)} {
		relay := newMockRelay(t)
		snapshot := makeSnapshotTree(t)
		files := manifestFor(t, snapshot)
		cfg := uploadConfig(snapshot, t.TempDir(), relay, files)
		cfg.ManifestHash = manifestHash

		stdout, stderr, code := runClient(t, cfg, "")
		if code != 1 {
			t.Fatalf("manifest hash %q: expected exit 1, got %d (stderr=%s)", manifestHash, code, stderr)
		}
		_, result, _ := validateHostMessages(t, stdout)
		if result == nil || result["success"] != false {
			t.Fatalf("manifest hash %q: expected a failure result, got %v", manifestHash, result)
		}
		if result["retryable"] != false {
			t.Fatalf("manifest hash %q: must not be retryable: %v", manifestHash, result)
		}
		if relay.requestCount() != 0 {
			t.Fatalf("manifest hash %q: the relay saw %d requests", manifestHash, relay.requestCount())
		}
	}
}

// The approved manifest must match the snapshot exactly, and a mismatch must
// be detected before the relay is contacted.
func TestUploadManifestValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, root string, files []SnapshotFile) []SnapshotFile
	}{
		{
			name: "extra file",
			mutate: func(t *testing.T, root string, files []SnapshotFile) []SnapshotFile {
				if err := os.WriteFile(filepath.Join(root, "extra.json"), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				return files
			},
		},
		{
			name: "missing file",
			mutate: func(t *testing.T, root string, files []SnapshotFile) []SnapshotFile {
				if err := os.Remove(filepath.Join(root, "meta.json")); err != nil {
					t.Fatal(err)
				}
				return files
			},
		},
		{
			name: "changed size",
			mutate: func(t *testing.T, root string, files []SnapshotFile) []SnapshotFile {
				for i := range files {
					if files[i].RelativePath == "meta.json" {
						files[i].SizeBytes = 999
					}
				}
				return files
			},
		},
		{
			name: "changed content",
			mutate: func(t *testing.T, root string, files []SnapshotFile) []SnapshotFile {
				if err := os.WriteFile(filepath.Join(root, "meta.json"), []byte(`{"id":"changed"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				return files
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			relay := newMockRelay(t)
			snapshot := makeSnapshotTree(t)
			files := testCase.mutate(t, snapshot, manifestFor(t, snapshot))
			cfg := uploadConfig(snapshot, t.TempDir(), relay, files)

			stdout, stderr, code := runClient(t, cfg, "")
			if code != 1 {
				t.Fatalf("expected exit 1, got %d (stderr=%s)", code, stderr)
			}
			_, result, _ := validateHostMessages(t, stdout)
			if result == nil || result["success"] != false {
				t.Fatalf("expected a failure result, got %v", result)
			}
			if result["retryable"] != false {
				t.Fatalf("a manifest mismatch must not be retryable: %v", result)
			}
			if result["error"] != "session transfer failed" {
				t.Fatalf("unexpected error text: %v", result)
			}
			if relay.requestCount() != 0 {
				t.Fatalf("the relay saw %d requests", relay.requestCount())
			}
		})
	}
}

// A plan whose hash does not match the computed plan hash must fail before a
// single file is downloaded.
func TestDownloadPlanHashMismatchFails(t *testing.T) {
	relay := newMockRelay(t)
	content := []byte("payload")
	relay.planFiles = []map[string]any{{
		"relative_path": "session/messages.json",
		"kind":          "add",
		"url":           relay.server.URL + "/store/1",
		"size_bytes":    len(content),
		"sha256":        sha256Hex(content),
	}}
	relay.planHash = strings.Repeat("0", 64)

	destination := filepath.Join(t.TempDir(), "restored")
	cfg := Configuration{
		Direction:     "download",
		LocalPath:     destination,
		RemoteRoot:    "/",
		DataDirectory: t.TempDir(),
		Relay: RelayConfiguration{
			EndpointURL: relay.endpoint(),
			AccessToken: "ticket-token",
			Headers:     map[string]string{"Authorization": "Bearer login-token"},
		},
	}
	stdout, stderr, code := runClient(t, cfg, "")
	if code != 1 {
		t.Fatalf("expected exit 1, got %d (stderr=%s)", code, stderr)
	}
	_, result, _ := validateHostMessages(t, stdout)
	if result == nil || result["success"] != false {
		t.Fatalf("expected a failure result, got %v", result)
	}
	if result["retryable"] != false {
		t.Fatalf("a plan hash mismatch must not be retryable: %v", result)
	}
	relay.mu.Lock()
	gets := len(relay.fileGets)
	relay.mu.Unlock()
	if gets != 0 {
		t.Fatalf("the client downloaded %d files", gets)
	}
}

// A successful download: the tombstone is neither downloaded nor part of the
// verified-files digest, and the download-complete body carries the relay's
// plan hash.
func TestDownloadEndToEnd(t *testing.T) {
	relay := newMockRelay(t)
	content := []byte(strings.Repeat("downloaded-", 5000))
	relay.planFiles = []map[string]any{
		{
			"relative_path": "session/messages.json",
			"kind":          "add",
			"url":           relay.server.URL + "/store/1",
			"size_bytes":    len(content),
			"sha256":        sha256Hex(content),
		},
		{
			"relative_path": "session/old.json",
			"kind":          "delete",
			"size_bytes":    0,
			"sha256":        "",
		},
	}
	relay.getStatus["/store/1"] = 0

	// Serve the object from the store endpoint.
	relay.mu.Lock()
	relay.objectBodies[1] = content
	relay.mu.Unlock()

	// The plan hash must be the one the official computes.
	plan := downloadPlan{
		Files: []manifestEntry{
			{RelativePath: "session/messages.json", Kind: "add", SHA256: sha256Hex(content), SizeBytes: int64(len(content))},
			{RelativePath: "session/old.json", Kind: "delete"},
		},
		SourceRevisionID: testSourceRevision,
		BaseRevisionID:   testBaseRevision,
		CloudRevisionID:  testCloudRevision,
	}
	relay.planHash = downloadPlanHash("tx1", plan)

	destination := filepath.Join(t.TempDir(), "restored")
	dataDir := t.TempDir()
	cfg := Configuration{
		Direction:     "download",
		LocalPath:     destination,
		RemoteRoot:    "/",
		DataDirectory: dataDir,
		Relay: RelayConfiguration{
			EndpointURL: relay.endpoint(),
			AccessToken: "ticket-token",
			Headers:     map[string]string{"Authorization": "Bearer login-token"},
		},
	}
	stdout, stderr, code := runClient(t, cfg, "")
	if code != 0 {
		t.Fatalf("download failed with exit %d\nstderr: %s\nstdout: %s", code, stderr, stdout)
	}
	_, result, _ := validateHostMessages(t, stdout)
	if result == nil || result["success"] != true {
		t.Fatalf("expected success, got %v (stderr=%s)", result, stderr)
	}

	got, err := os.ReadFile(filepath.Join(destination, "session", "messages.json"))
	if err != nil {
		t.Fatalf("downloaded file missing: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatal("downloaded content does not match what the relay served")
	}
	if _, err := os.Stat(filepath.Join(destination, "session", "old.json")); !os.IsNotExist(err) {
		t.Fatal("a tombstone must not be materialised")
	}

	downloads := relay.body(t, "/objects/downloads")
	if downloads["transfer_id"] != "tx1" || downloads["access_token"] != "ticket-token" || downloads["side"] != float64(1) {
		t.Fatalf("downloads body = %v", downloads)
	}

	complete := relay.body(t, "/objects/download-complete")
	if complete["transfer_id"] != "tx1" || complete["access_token"] != "ticket-token" || complete["side"] != float64(1) {
		t.Fatalf("download-complete body = %v", complete)
	}
	if complete["plan_hash"] != relay.planHash {
		t.Fatalf("download-complete plan_hash = %v", complete["plan_hash"])
	}
	wantDigest := verifiedFilesDigest(plan.Files)
	if complete["verified_files_digest"] != wantDigest {
		t.Fatalf("download-complete verified_files_digest = %v, want %v", complete["verified_files_digest"], wantDigest)
	}

	// Every control request carries exactly the host-supplied headers.
	relay.mu.Lock()
	seen := append([]string(nil), relay.authSeen...)
	relay.mu.Unlock()
	for i, header := range seen {
		if header != "Bearer login-token" {
			t.Fatalf("control request %d carried Authorization=%q", i, header)
		}
	}

	// The checkpoint must have the official shape.
	raw, err := os.ReadFile(filepath.Join(dataDir, "download-checkpoint.json"))
	if err != nil {
		t.Fatalf("download checkpoint was not written: %v", err)
	}
	var checkpoint downloadCheckpoint
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		t.Fatalf("download checkpoint is not valid JSON: %v", err)
	}
	if checkpoint.Version != 1 || checkpoint.PlanHash != relay.planHash {
		t.Fatalf("download checkpoint = %+v", checkpoint)
	}
	if checkpoint.Identity != downloadPlanIdentity("tx1", relay.planHash, testSourceRevision, testBaseRevision, testCloudRevision) {
		t.Fatalf("download checkpoint identity = %q", checkpoint.Identity)
	}
	if len(checkpoint.Completed) != 1 || checkpoint.Completed[0] != "session/messages.json" {
		t.Fatalf("download checkpoint completed = %v", checkpoint.Completed)
	}
}

// A begin response that says the object is already uploaded short-circuits
// the transfer.
func TestBeginUploadedShortCircuits(t *testing.T) {
	relay := newMockRelay(t)
	relay.beginUploaded = true
	snapshot := makeSnapshotTree(t)
	files := manifestFor(t, snapshot)
	cfg := uploadConfig(snapshot, t.TempDir(), relay, files)

	stdout, stderr, code := runClient(t, cfg, "")
	if code != 0 {
		t.Fatalf("expected success, got exit %d (stderr=%s)", code, stderr)
	}
	_, result, _ := validateHostMessages(t, stdout)
	if result == nil || result["success"] != true {
		t.Fatalf("expected success, got %v", result)
	}
	relay.mu.Lock()
	puts := len(relay.partPuts)
	completes := relay.completeCalls
	relay.mu.Unlock()
	if puts != 0 {
		t.Fatalf("the client uploaded %d parts", puts)
	}
	if completes != 0 {
		t.Fatalf("the client called complete %d times", completes)
	}
}

// complete only succeeds when the relay answers uploaded == true.
func TestCompleteUploadedFalseFails(t *testing.T) {
	for _, body := range []map[string]any{{"uploaded": false}, {}} {
		relay := newMockRelay(t)
		relay.completeBody = body
		snapshot := makeSnapshotTree(t)
		files := manifestFor(t, snapshot)
		cfg := uploadConfig(snapshot, t.TempDir(), relay, files)

		stdout, stderr, code := runClient(t, cfg, "")
		if code != 1 {
			t.Fatalf("expected exit 1 for %v, got %d (stderr=%s)", body, code, stderr)
		}
		_, result, _ := validateHostMessages(t, stdout)
		if result == nil || result["success"] != false {
			t.Fatalf("expected a failure result, got %v", result)
		}
		if result["retryable"] != false {
			t.Fatalf("a rejected completion must not be retryable: %v", result)
		}
	}
}

// With auth_refresh the client asks the host for fresh credentials and
// retries the rejected request.
func TestAuthRefreshRetriesWithFreshCredentials(t *testing.T) {
	relay := newMockRelay(t)
	relay.failBeginOnce = true
	snapshot := makeSnapshotTree(t)
	files := manifestFor(t, snapshot)
	cfg := uploadConfig(snapshot, t.TempDir(), relay, files)
	cfg.Relay.AuthRefresh = true

	stdout, stderr, code := runWithAuthRefresh(t, cfg, nil)
	if code != 0 {
		t.Fatalf("expected success, got exit %d (stderr=%s stdout=%s)", code, stderr, stdout)
	}
	_, result, refreshes := validateHostMessages(t, stdout)
	if result == nil || result["success"] != true {
		t.Fatalf("expected success, got %v", result)
	}
	if len(refreshes) != 1 {
		t.Fatalf("expected exactly one refresh_auth message, got %v", refreshes)
	}
	if refreshes[0] != 0 {
		t.Fatalf("the first refresh_auth must carry generation 0, got %d", refreshes[0])
	}
	relay.mu.Lock()
	seen := append([]string(nil), relay.authSeen...)
	relay.mu.Unlock()
	if len(seen) < 2 {
		t.Fatalf("expected two control requests, got %d", len(seen))
	}
	if seen[0] != "Bearer login-token" {
		t.Fatalf("the first request carried Authorization=%q", seen[0])
	}
	if seen[1] != "Bearer refreshed-token" {
		t.Fatalf("the retried request carried Authorization=%q", seen[1])
	}
}

// Without auth_refresh a 401 is fatal and the client must not ask the host
// for new credentials.
func TestAuthRefreshDisabledFailsOn401(t *testing.T) {
	relay := newMockRelay(t)
	relay.beginStatus = http.StatusUnauthorized
	snapshot := makeSnapshotTree(t)
	files := manifestFor(t, snapshot)
	cfg := uploadConfig(snapshot, t.TempDir(), relay, files)

	stdout, stderr, code := runClient(t, cfg, "")
	if code != 1 {
		t.Fatalf("expected exit 1, got %d (stderr=%s)", code, stderr)
	}
	_, result, refreshes := validateHostMessages(t, stdout)
	if result == nil || result["success"] != false {
		t.Fatalf("expected a failure result, got %v", result)
	}
	if result["retryable"] != false {
		t.Fatalf("a 401 without auth_refresh must not be retryable: %v", result)
	}
	if len(refreshes) != 0 {
		t.Fatalf("no refresh_auth expected, got %v", refreshes)
	}
}

// The host may close stdin at any time; the client must fail cleanly instead
// of panicking.
func TestStdinClosedDuringTransferFails(t *testing.T) {
	relay := newMockRelay(t)
	relay.beginDelay = time.Second
	snapshot := makeSnapshotTree(t)
	files := manifestFor(t, snapshot)
	cfg := uploadConfig(snapshot, t.TempDir(), relay, files)
	cfg.Relay.AuthRefresh = true

	stdout, stderr, code := runClient(t, cfg, "")
	if code != 1 {
		t.Fatalf("expected exit 1, got %d (stderr=%s)", code, stderr)
	}
	if strings.Contains(stderr, "panic") {
		t.Fatalf("the client panicked: %s", stderr)
	}
	_, result, _ := validateHostMessages(t, stdout)
	if result == nil || result["success"] != false {
		t.Fatalf("expected a failure result, got %v", result)
	}
}

// The retry classification of the terminal result follows the official's
// table.
func TestFailureClassification(t *testing.T) {
	cases := []struct {
		status    int
		retryable bool
	}{
		{http.StatusServiceUnavailable, true},
		{http.StatusTooManyRequests, true},
		{http.StatusRequestTimeout, true},
		{http.StatusBadRequest, false},
		{http.StatusForbidden, false},
	}
	for _, testCase := range cases {
		t.Run(strconv.Itoa(testCase.status), func(t *testing.T) {
			relay := newMockRelay(t)
			relay.beginStatus = testCase.status
			snapshot := makeSnapshotTree(t)
			files := manifestFor(t, snapshot)
			cfg := uploadConfig(snapshot, t.TempDir(), relay, files)

			stdout, stderr, code := runClient(t, cfg, "")
			if code != 1 {
				t.Fatalf("expected exit 1, got %d (stderr=%s)", code, stderr)
			}
			_, result, _ := validateHostMessages(t, stdout)
			if result == nil || result["success"] != false {
				t.Fatalf("expected a failure result, got %v", result)
			}
			if result["error"] != "session transfer failed" {
				t.Fatalf("unexpected error text: %v", result)
			}
			if result["retryable"] != testCase.retryable {
				t.Fatalf("status %d: retryable = %v, want %v", testCase.status, result["retryable"], testCase.retryable)
			}
		})
	}
}

// An interrupted upload resumes: the parts the checkpoint already knows about
// are not uploaded again.
func TestUploadResumesWithoutReuploading(t *testing.T) {
	relay := newMockRelay(t)
	relay.putStatus[2] = http.StatusBadRequest
	snapshot := makeSnapshotTree(t)
	files := manifestFor(t, snapshot)
	dataDir := t.TempDir()
	cfg := uploadConfig(snapshot, dataDir, relay, files)

	stdout, stderr, code := runClient(t, cfg, "")
	if code != 1 {
		t.Fatalf("expected the first run to fail, got exit %d (stderr=%s)", code, stderr)
	}
	_, result, _ := validateHostMessages(t, stdout)
	if result == nil || result["success"] != false {
		t.Fatalf("expected a failure result, got %v", result)
	}
	relay.mu.Lock()
	firstRun := relay.partPuts[1]
	relay.mu.Unlock()
	if firstRun != 1 {
		t.Fatalf("part 1 was uploaded %d times in the first run", firstRun)
	}

	// The second run must not upload the part the checkpoint already knows.
	relay.mu.Lock()
	relay.putStatus[2] = 0
	relay.mu.Unlock()
	stdout, stderr, code = runClient(t, cfg, "")
	if code != 0 {
		t.Fatalf("the resumed run failed with exit %d (stderr=%s stdout=%s)", code, stderr, stdout)
	}
	_, result, _ = validateHostMessages(t, stdout)
	if result == nil || result["success"] != true {
		t.Fatalf("expected success, got %v", result)
	}
	relay.mu.Lock()
	total := relay.partPuts[1]
	relay.mu.Unlock()
	if total != 1 {
		t.Fatalf("part 1 was uploaded %d times, the resume re-uploaded it", total)
	}
}

// The server's completed_parts are trusted as well: a part the relay already
// has is not uploaded again.
func TestUploadSkipsServerCompletedParts(t *testing.T) {
	relay := newMockRelay(t)
	relay.beginCompleted = []map[string]any{{"part_number": 1, "etag": `"server-etag"`, "size_bytes": 65536}}
	snapshot := makeSnapshotTree(t)
	files := manifestFor(t, snapshot)
	cfg := uploadConfig(snapshot, t.TempDir(), relay, files)

	stdout, stderr, code := runClient(t, cfg, "")
	if code != 0 {
		t.Fatalf("upload failed with exit %d (stderr=%s stdout=%s)", code, stderr, stdout)
	}
	_, result, _ := validateHostMessages(t, stdout)
	if result == nil || result["success"] != true {
		t.Fatalf("expected success, got %v", result)
	}
	relay.mu.Lock()
	puts := relay.partPuts[1]
	relay.mu.Unlock()
	if puts != 0 {
		t.Fatalf("the client uploaded the part the server already had (%d PUTs)", puts)
	}
	complete := relay.body(t, "/objects/complete")
	parts, _ := complete["parts"].([]any)
	if len(parts) == 0 {
		t.Fatal("the completed part must be reported back to the relay")
	}
	first, _ := parts[0].(map[string]any)
	if first["etag"] != `"server-etag"` {
		t.Fatalf("the server etag was lost: %v", first)
	}
}

// An interrupted download resumes: the files the checkpoint knows about are
// not downloaded again.
func TestDownloadResumesWithoutRedownloading(t *testing.T) {
	relay := newMockRelay(t)
	contentA := []byte(strings.Repeat("a", 1024))
	contentB := []byte(strings.Repeat("b", 1024))
	relay.mu.Lock()
	relay.objectBodies[1] = contentA
	relay.objectBodies[2] = contentB
	relay.mu.Unlock()
	relay.getStatus["/store/2"] = http.StatusInternalServerError

	files := []manifestEntry{
		{RelativePath: "a.json", Kind: "add", SHA256: sha256Hex(contentA), SizeBytes: int64(len(contentA))},
		{RelativePath: "b.json", Kind: "add", SHA256: sha256Hex(contentB), SizeBytes: int64(len(contentB))},
	}
	relay.planFiles = []map[string]any{
		{"relative_path": "a.json", "kind": "add", "url": relay.server.URL + "/store/1", "size_bytes": len(contentA), "sha256": sha256Hex(contentA)},
		{"relative_path": "b.json", "kind": "add", "url": relay.server.URL + "/store/2", "size_bytes": len(contentB), "sha256": sha256Hex(contentB)},
	}
	relay.planHash = downloadPlanHash("tx1", downloadPlan{
		Files:            files,
		SourceRevisionID: testSourceRevision,
		BaseRevisionID:   testBaseRevision,
		CloudRevisionID:  testCloudRevision,
	})

	destination := filepath.Join(t.TempDir(), "restored")
	cfg := Configuration{
		Direction:     "download",
		LocalPath:     destination,
		RemoteRoot:    "/",
		DataDirectory: t.TempDir(),
		Relay: RelayConfiguration{
			EndpointURL: relay.endpoint(),
			AccessToken: "ticket-token",
			Headers:     map[string]string{"Authorization": "Bearer login-token"},
		},
	}
	stdout, stderr, code := runClient(t, cfg, "")
	if code != 1 {
		t.Fatalf("expected the first run to fail, got exit %d (stderr=%s)", code, stderr)
	}
	relay.mu.Lock()
	gets := relay.fileGets["/store/1"]
	relay.mu.Unlock()
	if gets != 1 {
		t.Fatalf("the first file was fetched %d times", gets)
	}

	relay.mu.Lock()
	relay.getStatus["/store/2"] = 0
	relay.mu.Unlock()
	stdout, stderr, code = runClient(t, cfg, "")
	if code != 0 {
		t.Fatalf("the resumed run failed with exit %d (stderr=%s stdout=%s)", code, stderr, stdout)
	}
	relay.mu.Lock()
	total := relay.fileGets["/store/1"]
	relay.mu.Unlock()
	if total != 1 {
		t.Fatalf("the first file was downloaded %d times, the resume re-downloaded it", total)
	}
	got, err := os.ReadFile(filepath.Join(destination, "a.json"))
	if err != nil || !bytes.Equal(got, contentA) {
		t.Fatalf("the resumed file is wrong: %v", err)
	}
}

// lineCollector captures stdout line by line and can react to them while the
// process is still running.
type lineCollector struct {
	mu     sync.Mutex
	lines  []string
	buffer []byte
	onLine func(string)
}

func (w *lineCollector) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buffer = append(w.buffer, p...)
	for {
		index := bytes.IndexByte(w.buffer, '\n')
		if index < 0 {
			break
		}
		line := string(w.buffer[:index])
		w.buffer = w.buffer[index+1:]
		w.lines = append(w.lines, line)
		if w.onLine != nil {
			w.onLine(line)
		}
	}
	return len(p), nil
}

func (w *lineCollector) output() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.lines, "\n")
}

// runWithAuthRefresh spawns the client and answers its refresh_auth message
// with fresh credentials.
func runWithAuthRefresh(t *testing.T, cfg Configuration, answer map[string]any) (stdout, stderr string, exitCode int) {
	t.Helper()
	payload, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cliPath)
	cmd.Env = []string{}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	collector := &lineCollector{}
	collector.onLine = func(line string) {
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil {
			return
		}
		if msg["type"] != "refresh_auth" {
			return
		}
		generation, ok := msg["generation"].(float64)
		if !ok {
			return
		}
		reply := map[string]any{
			"type":       "auth_headers",
			"generation": int(generation) + 1,
			"headers":    map[string]string{"Authorization": "Bearer refreshed-token"},
		}
		if answer != nil {
			reply = answer
		}
		encoded, err := json.Marshal(reply)
		if err != nil {
			return
		}
		_, _ = stdin.Write(append(encoded, '\n'))
	}
	var errBuf bytes.Buffer
	cmd.Stdout = collector
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := stdin.Write(append(payload, '\n')); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	code := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("unable to run the client: %v", err)
		}
		code = exitErr.ExitCode()
	}
	return collector.output(), errBuf.String(), code
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
