package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Control plane
// -------------
// The official client speaks five JSON endpoints:
//
//	POST {endpoint}/objects/begin            -> upload_id, part_size, completed_parts, uploaded
//	POST {endpoint}/objects/sign             -> signed URLs for the pending parts
//	POST {endpoint}/objects/complete         -> finalises an upload (uploaded == true)
//	POST {endpoint}/objects/downloads        -> the download plan
//	POST {endpoint}/objects/download-complete -> acknowledges a finished download
//
// Every request body carries transfer_id, access_token and side (always 1).
// The transfer id is derived from the endpoint URL, the access token is the
// ticket the host handed us, and the HTTP headers are exactly the ones the
// host supplied in relay.headers.

const (
	controlSide   = 1
	controlFormat = "tar-v1"
)

// ControlRequest carries the three fields every control body has.
type ControlRequest struct {
	TransferID  string `json:"transfer_id"`
	AccessToken string `json:"access_token"`
	Side        int    `json:"side"`
}

func (r *ControlRequest) setControl(v ControlRequest) { *r = v }

// controlRequestCarrier is implemented by every control request struct.
type controlRequestCarrier interface{ setControl(ControlRequest) }

type objectTransferBeginRequest struct {
	ControlRequest
	Format           string         `json:"format"`
	SizeBytes        int64          `json:"size_bytes"`
	SHA256           string         `json:"sha256"`
	Files            []SnapshotFile `json:"files"`
	ManifestHash     string         `json:"manifest_hash"`
	SourceRevisionID string         `json:"source_revision_id"`
}

type objectTransferBeginResponse struct {
	UploadID       string                `json:"upload_id"`
	PartSize       int64                 `json:"part_size"`
	MaxConcurrency int                   `json:"max_concurrency"`
	CompletedParts []serverCompletedPart `json:"completed_parts"`
	Uploaded       bool                  `json:"uploaded"`
	ExpiresAt      int64                 `json:"expires_at"`
	PartCount      int                   `json:"part_count"`
}

type serverCompletedPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
}

type objectTransferSignRequest struct {
	ControlRequest
	UploadID    string `json:"upload_id"`
	PartNumbers []int  `json:"part_numbers"`
}

type objectTransferSignResponse struct {
	Parts []objectTransferSignedPart `json:"parts"`
}

type objectTransferSignedPart struct {
	PartNumber int               `json:"part_number"`
	URL        string            `json:"url"`
	Headers    map[string]string `json:"headers,omitempty"`
	ExpiresAt  int64             `json:"expires_at,omitempty"`
	SizeBytes  int64             `json:"size_bytes,omitempty"`
}

type objectTransferCompleteRequest struct {
	ControlRequest
	UploadID string          `json:"upload_id"`
	Parts    []completedPart `json:"parts"`
}

type completedPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
}

type objectTransferCompleteResponse struct {
	Uploaded bool `json:"uploaded"`
}

type objectTransferDownloadsRequest struct {
	ControlRequest
}

type objectTransferDownloadsResponse struct {
	Files            []objectTransferDownloadFile `json:"files"`
	PlanHash         string                       `json:"plan_hash"`
	ExpiresAt        int64                        `json:"expires_at"`
	SourceRevisionID string                       `json:"source_revision_id"`
	BaseRevisionID   string                       `json:"base_revision_id"`
	CloudRevisionID  string                       `json:"cloud_revision_id"`
}

type objectTransferDownloadFile struct {
	RelativePath string            `json:"relative_path"`
	Kind         string            `json:"kind"`
	SHA256       string            `json:"sha256"`
	SizeBytes    int64             `json:"size_bytes"`
	Sensitive    bool              `json:"sensitive"`
	URL          string            `json:"url,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	ExpiresAt    int64             `json:"expires_at,omitempty"`
}

type objectTransferDownloadCompleteRequest struct {
	ControlRequest
	PlanHash            string `json:"plan_hash"`
	VerifiedFilesDigest string `json:"verified_files_digest"`
}

type objectTransferDownloadCompleteResponse struct {
	Accepted bool `json:"accepted"`
}

// transferControlClient speaks the relay control plane.
type transferControlClient struct {
	endpoint    string
	transferID  string
	accessToken string
	http        *http.Client

	// refresh is set when the host advertised relay.auth_refresh; it owns
	// stdin and answers 401s with fresh credentials.
	refresh *authController

	// headerMu guards headers and generation, which the auth-refresh path may
	// replace while requests are in flight.
	headerMu   sync.RWMutex
	headers    map[string]string
	generation int
}

func newTransferControlClient(cfg *Configuration) (*transferControlClient, error) {
	endpoint, err := normaliseEndpoint(cfg.Relay.EndpointURL)
	if err != nil {
		return nil, err
	}
	transferID, err := parseTransferID(endpoint)
	if err != nil {
		return nil, err
	}
	return &transferControlClient{
		endpoint:    endpoint,
		transferID:  transferID,
		accessToken: cfg.Relay.AccessToken,
		headers:     copyHeaders(cfg.Relay.Headers),
		http: &http.Client{
			Timeout: 60 * time.Second,
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   15 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				IdleConnTimeout:     30 * time.Second,
				TLSHandshakeTimeout: 5 * time.Second,
				MaxIdleConnsPerHost: 8,
			},
		},
	}, nil
}

// normaliseEndpoint strips any trailing slash and validates the scheme so a
// malformed ticket fails fast instead of producing a confusing HTTP error.
func normaliseEndpoint(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("transfer control endpoint invalid: %q", raw)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("unsupported endpoint scheme: %q", parsed.Scheme)
	}
	return strings.TrimRight(raw, "/"), nil
}

// parseTransferID extracts the transfer id from the endpoint URL: the path
// must contain "/session-transfer/" followed by 1..128 characters of
// [A-Za-z0-9_-] up to the next "/".
func parseTransferID(endpoint string) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("transfer control endpoint invalid: %w", err)
	}
	const marker = "/session-transfer/"
	idx := strings.Index(parsed.Path, marker)
	if idx < 0 {
		return "", validationErrorf("transfer id missing from endpoint")
	}
	rest := parsed.Path[idx+len(marker):]
	id := rest
	if slash := strings.Index(rest, "/"); slash >= 0 {
		id = rest[:slash]
	}
	if len(id) < 1 || len(id) > 128 {
		return "", validationErrorf("transfer id invalid")
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'A' && c <= 'Z':
		case c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
		case c == '_' || c == '-':
		default:
			return "", validationErrorf("transfer id invalid")
		}
	}
	return id, nil
}

func copyHeaders(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// setHeaders replaces the credential headers (used by the auth-refresh path).
func (c *transferControlClient) setHeaders(headers map[string]string, generation int) {
	c.headerMu.Lock()
	defer c.headerMu.Unlock()
	c.headers = copyHeaders(headers)
	c.generation = generation
}

// headerGeneration is the generation of the credentials in use.
func (c *transferControlClient) headerGeneration() int {
	c.headerMu.RLock()
	defer c.headerMu.RUnlock()
	return c.generation
}

// snapshotHeaders returns a copy of the host-supplied headers.
func (c *transferControlClient) snapshotHeaders() map[string]string {
	c.headerMu.RLock()
	defer c.headerMu.RUnlock()
	return copyHeaders(c.headers)
}

// do performs one control-plane request. A 401 is retried once with refreshed
// credentials when the host advertised relay.auth_refresh.
func (c *transferControlClient) do(ctx context.Context, path string, req, resp any) error {
	// The generation this request goes out with: a refresh that lands while it
	// is in flight must not make us ask the host a second time.
	used := c.headerGeneration()
	err := c.doOnce(ctx, path, req, resp)
	if err == nil {
		return nil
	}
	var ce *controlError
	if !errors.As(err, &ce) || ce.status != http.StatusUnauthorized || c.refresh == nil {
		return err
	}
	headers, generation, refreshErr := c.refresh.refresh(ctx, used)
	if refreshErr != nil {
		return refreshErr
	}
	c.setHeaders(headers, generation)
	if retryErr := c.doOnce(ctx, path, req, resp); retryErr != nil {
		var ce2 *controlError
		if errors.As(retryErr, &ce2) && ce2.status == http.StatusUnauthorized {
			// The refreshed credentials were rejected too. The official
			// reports this as retryable: the host may hand us working
			// credentials on the next attempt.
			return markRetryable(&controlError{status: ce2.status, body: "transfer control authorization rejected"})
		}
		return retryErr
	}
	return nil
}

// doOnce performs a single control-plane request and decodes the JSON response.
func (c *transferControlClient) doOnce(ctx context.Context, path string, req, resp any) error {
	if carrier, ok := req.(controlRequestCarrier); ok {
		carrier.setControl(ControlRequest{
			TransferID:  c.transferID,
			AccessToken: c.accessToken,
			Side:        controlSide,
		})
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("transfer control request encoding failed: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("transfer control request creation failed: %w", err)
	}
	for k, v := range c.snapshotHeaders() {
		httpReq.Header.Set(k, v)
	}
	if httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if httpReq.Header.Get("Accept") == "" {
		httpReq.Header.Set("Accept", "application/json")
	}

	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		return markRetryable(fmt.Errorf("transfer control request failed: %w", err))
	}
	defer httpResp.Body.Close()

	payload, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return markRetryable(fmt.Errorf("transfer control request failed: %w", err))
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return &controlError{status: httpResp.StatusCode, body: trimForError(payload)}
	}
	if resp == nil {
		return nil
	}
	if err := json.Unmarshal(payload, resp); err != nil {
		return markRetryable(fmt.Errorf("transfer control response is invalid: %w", err))
	}
	return nil
}

// controlError distinguishes relay-side rejections (not retryable as a rule)
// from transport hiccups, which the caller retries.
type controlError struct {
	status int
	body   string
}

func (e *controlError) Error() string {
	return fmt.Sprintf("transfer control HTTP %d: %s", e.status, e.body)
}

// retryable reports whether another attempt can help.
func (e *controlError) retryable() bool {
	switch e.status {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return e.status >= 500
}

// signedObjectError is a failure of a signed (pre-signed URL) object request.
type signedObjectError struct {
	status int
	body   string
}

func (e *signedObjectError) Error() string {
	return fmt.Sprintf("OSS object HTTP %d: %s", e.status, e.body)
}

// retryable mirrors the official's rules for object-store responses.
func (e *signedObjectError) retryable() bool {
	if e.status == http.StatusForbidden &&
		(e.body == "ExpiredToken" || e.body == "RequestTimeTooSkewed") {
		return true
	}
	switch e.status {
	case http.StatusUnauthorized, http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return e.status >= 500
}

func trimForError(b []byte) string {
	const limit = 200
	s := strings.TrimSpace(string(b))
	if len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}

// withRetry runs fn, retrying transport/5xx failures with a short backoff.
func withRetry(ctx context.Context, attempts int, fn func(context.Context) error) error {
	var last error
	delay := 500 * time.Millisecond
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			delay *= 2
			if delay > 8*time.Second {
				delay = 8 * time.Second
			}
		}
		last = fn(ctx)
		if last == nil {
			return nil
		}
		if !isRetryableError(last) {
			return last
		}
	}
	return last
}
