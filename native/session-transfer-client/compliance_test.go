package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A retryable part failure re-signs that part and sends the bytes again.
func TestUploadPartRetriesAfterResigning(t *testing.T) {
	root := makeSnapshot(t, map[string][]byte{"a.bin": bytes.Repeat([]byte("a"), 3000)})
	stream, err := newBundle(root)
	if err != nil {
		t.Fatalf("bundle: %v", err)
	}
	defer stream.Close()

	var mu sync.Mutex
	var puts [][]byte
	var putPaths []string
	var signs int
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/objects/sign"):
			mu.Lock()
			signs++
			number := signs
			mu.Unlock()
			writeJSON(w, map[string]any{"parts": []map[string]any{{
				"part_number": 1,
				"url":         fmt.Sprintf("%s/put/%d", server.URL, number),
				"headers":     map[string]string{"Content-Type": "application/x-tar"},
			}}})
		case strings.HasPrefix(r.URL.Path, "/put/"):
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			puts = append(puts, body)
			putPaths = append(putPaths, r.URL.Path)
			count := len(puts)
			mu.Unlock()
			if count == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("ETag", `"etag"`)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := newTransferControlClient(&Configuration{
		Relay: RelayConfiguration{EndpointURL: server.URL + "/session-transfer/tx1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	begin := &objectTransferBeginResponse{UploadID: "up-1", PartSize: 512}
	plan := planUploadParts(stream.total, 512)
	part := plan.parts[0]
	signed := objectTransferSignedPart{
		PartNumber: 1,
		URL:        fmt.Sprintf("%s/put/0", server.URL),
		Headers:    map[string]string{"Content-Type": "application/x-tar"},
	}

	etag, sum, err := uploadOnePart(context.Background(), client, begin, signed, stream, part)
	if err != nil {
		t.Fatalf("uploadOnePart: %v", err)
	}
	if etag != `"etag"` {
		t.Fatalf("etag = %q", etag)
	}
	if len(sum) != 64 {
		t.Fatalf("part digest = %q", sum)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(puts) != 2 {
		t.Fatalf("the part was sent %d times, expected 2", len(puts))
	}
	if !bytes.Equal(puts[0], puts[1]) {
		t.Fatal("the retry must send the same bytes")
	}
	if putPaths[0] == putPaths[1] {
		t.Fatal("the retry must use a freshly signed URL")
	}
	// The first attempt used a hand-made URL, so only the re-sign went
	// through the relay.
	if signs != 1 {
		t.Fatalf("the part was signed %d times, expected 1", signs)
	}
}

// A successful upload response without an ETag is an error.
func TestUploadPartRequiresETag(t *testing.T) {
	root := makeSnapshot(t, map[string][]byte{"a.bin": bytes.Repeat([]byte("a"), 1000)})
	stream, err := newBundle(root)
	if err != nil {
		t.Fatalf("bundle: %v", err)
	}
	defer stream.Close()

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/objects/sign"):
			writeJSON(w, map[string]any{"parts": []map[string]any{{
				"part_number": 1,
				"url":         server.URL + "/put",
				"headers":     map[string]string{"Content-Type": "application/x-tar"},
			}}})
		case r.URL.Path == "/put":
			w.WriteHeader(http.StatusOK) // no ETag
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := newTransferControlClient(&Configuration{
		Relay: RelayConfiguration{EndpointURL: server.URL + "/session-transfer/tx1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	begin := &objectTransferBeginResponse{UploadID: "up-1", PartSize: 512}
	plan := planUploadParts(stream.total, 512)
	signed := objectTransferSignedPart{
		PartNumber: 1,
		URL:        server.URL + "/put",
		Headers:    map[string]string{"Content-Type": "application/x-tar"},
	}
	_, _, err = uploadOnePart(context.Background(), client, begin, signed, stream, plan.parts[0])
	if err == nil {
		t.Fatal("a response without an ETag must be an error")
	}
	if isRetryableError(err) {
		t.Fatalf("a missing ETag must not be retryable: %v", err)
	}
}

// A checkpointed part is only trusted when its byte range matches the plan.
func TestCheckpointPartMustMatchPlan(t *testing.T) {
	cfg := &Configuration{DataDirectory: t.TempDir()}
	plan := planUploadParts(4*512, 512)
	begin := &objectTransferBeginResponse{UploadID: "up-1", PartSize: 512}

	if err := writeUploadCheckpoint(cfg, "id", 4*512, "sha", begin, plan, map[int]uploadPartState{
		1: {number: 1, offset: 0, size: 512, etag: `"ok"`},
		2: {number: 2, offset: 12345, size: 512, etag: `"bad-offset"`},
		3: {number: 3, offset: 1024, size: 7, etag: `"bad-size"`},
	}, nil); err != nil {
		t.Fatal(err)
	}
	completed, err := reconcileUploadCheckpoint(cfg, "id", 4*512, "sha", begin, plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := completed[1]; !ok {
		t.Fatal("the matching part must be restored")
	}
	if _, ok := completed[2]; ok {
		t.Fatal("a part with a wrong offset must be dropped")
	}
	if _, ok := completed[3]; ok {
		t.Fatal("a part with a wrong size must be dropped")
	}
}

// Only the official's local system errors are retryable.
func TestLocalRetryClassification(t *testing.T) {
	retryable := []error{syscall.ENOSPC, syscall.EBUSY, syscall.EMFILE, syscall.ENFILE, syscall.EAGAIN}
	for _, target := range retryable {
		if !isRetryableError(fmt.Errorf("write: %w", target)) {
			t.Fatalf("%v must be retryable", target)
		}
	}
	notRetryable := []error{os.ErrNotExist, os.ErrPermission, syscall.EIO, syscall.ENOSYS}
	for _, target := range notRetryable {
		if isRetryableError(fmt.Errorf("write: %w", target)) {
			t.Fatalf("%v must not be retryable", target)
		}
	}
	if isRetryableError(os.ErrNotExist) {
		t.Fatal("a missing file must not be retryable")
	}
}

// Two concurrent 401s must produce exactly one refresh_auth message.
func TestAuthRefreshIsSingleFlight(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader(""))
	var out bytes.Buffer
	controller := newAuthController(reader, &out, func() {})

	go func() {
		// The host answers once the client asked for new credentials.
		time.Sleep(50 * time.Millisecond)
		controller.responses <- authHeadersMessage{
			Type:       "auth_headers",
			Generation: 1,
			Headers:    map[string]string{"Authorization": "Bearer refreshed"},
		}
	}()

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		headers []map[string]string
	)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, generation, err := controller.refresh(context.Background(), 0)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("refresh failed: %v", err)
				return
			}
			if generation != 1 {
				t.Errorf("generation = %d", generation)
			}
			headers = append(headers, got)
		}()
	}
	wg.Wait()

	if lines := strings.Count(out.String(), "refresh_auth"); lines != 1 {
		t.Fatalf("the client wrote %d refresh_auth messages, expected 1: %s", lines, out.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(headers) != 2 {
		t.Fatalf("%d callers got headers", len(headers))
	}
	if headers[0]["Authorization"] != "Bearer refreshed" || headers[1]["Authorization"] != "Bearer refreshed" {
		t.Fatalf("the callers did not share the refreshed headers: %v", headers)
	}
}

// A 401 whose answer arrives after another request already refreshed the
// credentials must reuse those credentials instead of asking the host again:
// the host aborts a transfer that sees a second refresh_auth for one
// generation. The generation a request went out with is what counts, not the
// generation current when the 401 is read.
func TestAuthRefreshReusesCredentialsForStaleRequest(t *testing.T) {
	var (
		mu       sync.Mutex
		calls    int
		auths    = map[int]string{}
		bArrived = make(chan struct{})
		aDenied  = make(chan struct{})
		release  = make(chan struct{})
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		auths[n] = r.Header.Get("Authorization")
		mu.Unlock()
		switch n {
		case 1: // The stale request: answered only after the other refresh landed.
			close(bArrived)
			<-release
			w.WriteHeader(http.StatusUnauthorized)
		case 2: // The other request's first attempt.
			close(aDenied)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			writeJSON(w, map[string]any{"uploaded": true})
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	controller := newAuthController(bufio.NewReader(strings.NewReader("")), &out, func() {})
	control, err := newTransferControlClient(&Configuration{
		Relay: RelayConfiguration{
			EndpointURL: server.URL + "/session-transfer/tx1",
			AccessToken: "ticket",
			Headers:     map[string]string{"Authorization": "Bearer original"},
			AuthRefresh: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	control.refresh = controller

	// The host answers the refresh as soon as the second request was denied.
	go func() {
		<-aDenied
		controller.responses <- authHeadersMessage{
			Type:       "auth_headers",
			Generation: 1,
			Headers:    map[string]string{"Authorization": "Bearer refreshed"},
		}
	}()

	staleDone := make(chan error, 1)
	go func() {
		var resp objectTransferCompleteResponse
		staleDone <- control.do(context.Background(), "/objects/complete", &objectTransferCompleteRequest{}, &resp)
	}()
	<-bArrived

	freshDone := make(chan error, 1)
	go func() {
		var resp objectTransferCompleteResponse
		freshDone <- control.do(context.Background(), "/objects/complete", &objectTransferCompleteRequest{}, &resp)
	}()
	if err := <-freshDone; err != nil {
		t.Fatalf("the request that refreshed first failed: %v", err)
	}

	close(release)
	if err := <-staleDone; err != nil {
		t.Fatalf("the stale request failed: %v", err)
	}

	if lines := strings.Count(out.String(), "refresh_auth"); lines != 1 {
		t.Fatalf("the client wrote %d refresh_auth messages, expected 1: %s", lines, out.String())
	}
	mu.Lock()
	defer mu.Unlock()
	for _, n := range []int{3, 4} {
		if auths[n] != "Bearer refreshed" {
			t.Fatalf("request %d used %q, expected the refreshed credentials", n, auths[n])
		}
	}
}

// The signed part plan must be consistent: unique part numbers and the
// planned part size.
func TestSignedPartPlanValidation(t *testing.T) {
	begin := &objectTransferBeginResponse{UploadID: "up-1", PartSize: 512}
	plan := planUploadParts(4*512, 512)
	pending := []filePartPlan{plan.parts[0], plan.parts[1]}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"parts": []map[string]any{
			{"part_number": 1, "url": "https://relay.invalid/1", "headers": map[string]string{"Content-Type": "application/x-tar"}},
			{"part_number": 1, "url": "https://relay.invalid/1", "headers": map[string]string{"Content-Type": "application/x-tar"}},
		}})
	}))
	defer server.Close()

	client, err := newTransferControlClient(&Configuration{
		Relay: RelayConfiguration{EndpointURL: server.URL + "/session-transfer/tx1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signParts(context.Background(), client, begin, pending, plan); err == nil {
		t.Fatal("a duplicated part number must be rejected")
	}

	// A part that announces the wrong size must be rejected.
	wrongSize := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"parts": []map[string]any{
			{"part_number": 1, "url": "https://relay.invalid/1", "size_bytes": 7, "headers": map[string]string{"Content-Type": "application/x-tar"}},
		}})
	}))
	defer wrongSize.Close()
	wrongClient, err := newTransferControlClient(&Configuration{
		Relay: RelayConfiguration{EndpointURL: wrongSize.URL + "/session-transfer/tx1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signParts(context.Background(), wrongClient, begin, pending[:1], plan); err == nil {
		t.Fatal("a part with the wrong size must be rejected")
	}
}

// The upload part number is parsed from the signed URL path in the mock relay
// used by the integration tests; this keeps strconv imported for them.
var _ = strconv.Itoa
