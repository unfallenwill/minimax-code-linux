package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

// run performs one transfer described by the configuration line on stdin.
//
// When the host advertises relay.auth_refresh it keeps stdin open and expects
// us to ask for refreshed credentials by emitting
// {"type":"refresh_auth","generation":N}; the host answers on stdin with
// {"type":"auth_headers","generation":N+1,"headers":{...}}. A single reader
// goroutine owns stdin so refresh replies and the control plane never race.
func run() error {
	reader := bufio.NewReader(os.Stdin)

	cfg, err := readConfiguration(reader)
	if err != nil {
		return err
	}
	if cfg.DataDirectory != "" {
		if err := os.MkdirAll(cfg.DataDirectory, 0o700); err != nil {
			return fmt.Errorf("unable to prepare upload checkpoint: %w", err)
		}
	}

	// The whole transfer runs under a 30 minute deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	// Ctrl-C / SIGTERM must cancel in-flight HTTP work rather than orphan it.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			cancel()
		case <-ctx.Done():
		}
	}()

	control, err := newTransferControlClient(cfg)
	if err != nil {
		return err
	}

	reporter := newProgressReporter()
	defer reporter.flush()

	if cfg.Relay.AuthRefresh {
		// The host keeps stdin open while it is willing to refresh our
		// credentials; if it closes stdin we can no longer authenticate, so
		// the transfer is cancelled instead of hanging.
		auth := newAuthController(reader, os.Stdout, cancel)
		control.refresh = auth
		go auth.listen()
	}

	switch cfg.Direction {
	case "upload":
		err = runUpload(ctx, cfg, control, reporter.report)
	case "download":
		err = runDownload(ctx, cfg, control, reporter.report)
	default:
		return fmt.Errorf("transfer direction invalid: %q", cfg.Direction)
	}
	reporter.flush()
	return err
}

// progressReporter throttles stdout progress messages. The host caps total
// stdout at 64 KiB and rejects a total that moves backwards, so we only emit on
// meaningful change and never more than once per tick.
type progressReporter struct {
	mu         sync.Mutex
	lastSent   int64
	total      int64
	lastEmitAt time.Time
	throttle   time.Duration
}

func newProgressReporter() *progressReporter {
	return &progressReporter{throttle: 200 * time.Millisecond}
}

func (p *progressReporter) report(uploaded, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// The host rejects progress that exceeds the total or moves backwards,
	// and aborts the whole transfer if we ever send it.
	if uploaded < 0 || total < 0 || uploaded > total {
		return
	}
	if total != p.total {
		p.total = total
		p.lastSent = 0
	}
	// A new phase can legitimately restart the byte count (downloads report
	// per-file totals), but within one total the count must not regress.
	if uploaded < p.lastSent {
		return
	}
	now := time.Now()
	// Always emit the first message and the final one; throttle the rest.
	if p.lastSent > 0 && now.Sub(p.lastEmitAt) < p.throttle {
		return
	}
	if uploaded != p.lastSent {
		p.lastSent = uploaded
		p.lastEmitAt = now
		writeJSONLine(os.Stdout, progressMessage{
			Type:          "progress",
			UploadedBytes: uploaded,
			TotalBytes:    total,
		})
	}
}

func (p *progressReporter) flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.total > 0 && p.lastSent != p.total {
		p.lastSent = p.total
		writeJSONLine(os.Stdout, progressMessage{
			Type:          "progress",
			UploadedBytes: p.total,
			TotalBytes:    p.total,
		})
	}
}

// authController owns stdin while the transfer runs and answers the host's
// credential refresh requests.
//
// Refreshes are single-flight: the host aborts a transfer when it sees two
// refresh_auth messages with the same generation, so only one refresh may be
// outstanding. A caller whose request used an older generation reuses the
// headers of a refresh that already finished instead of asking again.
type authController struct {
	reader *bufio.Reader
	out    io.Writer
	cancel context.CancelFunc

	mu        sync.Mutex
	current   int
	headers   map[string]string
	inflight  chan struct{}
	responses chan authHeadersMessage
}

func newAuthController(reader *bufio.Reader, out io.Writer, cancel context.CancelFunc) *authController {
	return &authController{
		reader:    reader,
		out:       out,
		cancel:    cancel,
		responses: make(chan authHeadersMessage, 8),
	}
}

// listen reads the host's answers until stdin reaches EOF.
func (a *authController) listen() {
	for {
		line, err := readLine(a.reader)
		if err != nil {
			// stdin is closed: the host can no longer refresh our
			// credentials, so the transfer cannot succeed.
			a.cancel()
			return
		}
		var msg authHeadersMessage
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		if msg.Type != "auth_headers" {
			continue
		}
		a.mu.Lock()
		expected := a.current + 1
		a.mu.Unlock()
		if msg.Generation != expected {
			// The host rejects a refresh_auth whose generation is not the
			// current one, so stale answers are dropped.
			continue
		}
		select {
		case a.responses <- msg:
		default:
		}
	}
}

// refresh returns credentials that are newer than the generation the caller
// used. Only one refresh is ever in flight.
func (a *authController) refresh(ctx context.Context, used int) (map[string]string, int, error) {
	for {
		a.mu.Lock()
		if a.current > used {
			// A refresh already finished for a newer generation: reuse its
			// headers instead of asking the host again.
			headers := a.headers
			generation := a.current
			a.mu.Unlock()
			return headers, generation, nil
		}
		if a.inflight == nil {
			done := make(chan struct{})
			a.inflight = done
			a.mu.Unlock()

			headers, generation, err := a.performRefresh(ctx, used)

			a.mu.Lock()
			a.inflight = nil
			if err == nil {
				a.current = generation
				a.headers = headers
			}
			a.mu.Unlock()
			close(done)
			return headers, generation, err
		}
		done := a.inflight
		a.mu.Unlock()

		select {
		case <-done:
			// The other refresh finished; look at the state again.
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(30 * time.Second):
			return nil, 0, retryableErrorf("auth refresh timed out")
		}
	}
}

// performRefresh asks the host for fresh credentials and waits for the answer.
func (a *authController) performRefresh(ctx context.Context, used int) (map[string]string, int, error) {
	writeJSONLine(a.out, refreshAuthMessage{Type: "refresh_auth", Generation: used})

	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg := <-a.responses:
			if msg.Generation != used+1 {
				continue
			}
			if !hasBearerAuthorization(msg.Headers) {
				return nil, 0, retryableErrorf("auth refresh headers invalid")
			}
			return msg.Headers, msg.Generation, nil
		case <-timer.C:
			return nil, 0, retryableErrorf("auth refresh timed out")
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
}

// hasBearerAuthorization reports whether the refreshed headers carry a bearer
// token, which the official requires.
func hasBearerAuthorization(headers map[string]string) bool {
	for key, value := range headers {
		if strings.EqualFold(strings.TrimSpace(key), "authorization") {
			return strings.HasPrefix(strings.TrimSpace(value), "Bearer ")
		}
	}
	return false
}
