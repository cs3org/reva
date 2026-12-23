// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

// Package embedded transfers the contents of an OCM embedded share (an RO-Crate
// JSON payload listing plain or Zenodo files) to a WebDAV destination,
// streaming each referenced file in the background.
package embedded

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/cs3org/reva/v3/pkg/utils/cfg"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
	"github.com/studio-b12/gowebdav"
)

// Config holds the settings for transferring embedded share payloads.
type Config struct {
	// WebDAVURL is the destination WebDAV endpoint files are uploaded to.
	WebDAVURL string `mapstructure:"webdav_url"`
	// Timeout is the per-file ceiling, in seconds.
	Timeout int `mapstructure:"embedded_transfer_timeout"`
	// IdleTimeout, in seconds, aborts a file attempt if no bytes flow for that long.
	IdleTimeout int `mapstructure:"embedded_transfer_idle_timeout"`
	// Retries is the number of attempts per file (1 = no retry).
	Retries int `mapstructure:"embedded_transfer_retries"`
	// AllowedCIDRs lists private networks to download from. By default only
	// public addresses are allowed. Whoever sends an embedded share chooses the
	// links, and the recipient can read the files.
	AllowedCIDRs []string `mapstructure:"embedded_transfer_allowed_cidrs"`
}

// ApplyDefaults fills in sensible defaults for any unset setting.
func (c *Config) ApplyDefaults() {
	if c.Timeout <= 0 {
		c.Timeout = 3600
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 120
	}
	if c.Retries <= 0 {
		c.Retries = 3
	}
}

// Transferrer processes an embedded share payload, transferring its referenced
// files to a destination. Drivers register an implementation via Register.
//
// Process returns synchronously once the transfer has been scheduled; the actual
// copy runs in the background. The optional onComplete callback is invoked once
// the transfer has finished, with a nil error on success, allowing the caller to
// observe completion (e.g. to advance the share state). A malformed payload is
// reported as a synchronous error from Process and onComplete is not called.
type Transferrer interface {
	Process(ctx context.Context, payload, destination string, onComplete func(error)) error
}

// NewFunc builds a Transferrer from its driver configuration.
type NewFunc func(ctx context.Context, m map[string]any) (Transferrer, error)

// NewFuncs holds the registered embedded-transfer drivers.
var NewFuncs = map[string]NewFunc{}

// Register adds an embedded-transfer driver. Safe for use from package init.
func Register(name string, f NewFunc) {
	NewFuncs[name] = f
}

func init() {
	Register("webdav", New)
}

// driver is the built-in Transferrer: it downloads each file over HTTP and
// streams it to the configured WebDAV endpoint.
type driver struct {
	c          Config
	downloader *http.Client
}

// New builds the built-in WebDAV embedded-transfer driver.
func New(ctx context.Context, m map[string]any) (Transferrer, error) {
	var c Config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}
	cidrs, err := client.ParseFederationCIDRs(c.AllowedCIDRs)
	if err != nil {
		return nil, errors.Wrap(err, "embedded: invalid embedded_transfer_allowed_cidrs")
	}
	// The sender of the share chooses the URLs, so they and their redirects must
	// not reach internal services.
	downloader := client.NewPublicOnlyHTTPClient(client.TransportConfig{AllowedFederationCIDRs: cidrs})
	// It would limit the whole download, which has its own timeouts.
	downloader.Timeout = 0
	return &driver{c: c, downloader: downloader}, nil
}

// embeddedRetryBaseBackoff is the base per-file retry delay; it grows exponentially.
const embeddedRetryBaseBackoff = 2 * time.Second

// maxUnknownLength limits downloads that don't tell their length, as they need
// disk space on this server.
var maxUnknownLength int64 = 1 << 30

// Process parses the RO-Crate payload and streams its files to destination in the
// background, using the bearer token from ctx for WebDAV auth. It errors only on a
// malformed payload. When set, onComplete is invoked once the transfer finishes
// (immediately when there is nothing to transfer, otherwise from the background
// goroutine), with a nil error on success.
func (d *driver) Process(ctx context.Context, payload, destination string, onComplete func(error)) error {
	log := appctx.GetLogger(ctx)

	var c crate
	if err := json.Unmarshal([]byte(payload), &c); err != nil {
		return fmt.Errorf("unmarshal embedded payload: %w", err)
	}

	entries := crateEntries(log, c.Graph)
	if len(entries) == 0 {
		log.Debug().Str("destination", destination).Msg("embedded transfer: no transferable entries in payload")
		if onComplete != nil {
			onComplete(nil)
		}
		return nil
	}

	token, ok := appctx.ContextGetToken(ctx)
	if !ok {
		return errors.New("no token in context to authenticate the transfer with")
	}

	// Run detached so a large transfer doesn't block the accept request. The
	// captured token may expire mid-transfer, failing later files (best-effort).
	timeout := time.Duration(d.c.Timeout) * time.Second
	go func() {
		err := d.runTransfer(log, token, destination, entries, timeout)
		if onComplete != nil {
			onComplete(err)
		}
	}()

	return nil
}

func (d *driver) runTransfer(log *zerolog.Logger, token, destination string, entries []transferEntry, timeout time.Duration) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error().Interface("error", r).Bytes("stack", debug.Stack()).Msg("embedded transfer failed")
			err = fmt.Errorf("embedded transfer failed: %v", r)
		}
	}()

	return d.transferEntries(log, token, destination, entries, timeout)
}

// transferEntries streams each entry to the WebDAV destination. A file that keeps
// failing does not abort the rest of the dataset, but the transfer as a whole
// fails: it succeeds only once every file of the payload is at the destination.
func (d *driver) transferEntries(log *zerolog.Logger, token, destination string, entries []transferEntry, timeout time.Duration) error {
	// Preemptive auth, not gowebdav's default auto-auth: auto-auth buffers each
	// upload body in memory to replay on an auth challenge, blowing up RAM on
	// multi-GB files. We pass the bearer token via the interceptor below.
	dav := gowebdav.NewAuthClient(d.c.WebDAVURL, gowebdav.NewPreemptiveAuth(&gowebdav.BasicAuth{}))
	dav.SetTimeout(timeout)
	dav.SetInterceptor(func(method string, rq *http.Request) {
		rq.Header.Set("Authorization", "Bearer "+token)
		if method == http.MethodPut {
			rq.Header.Set("Content-Type", "application/octet-stream")
		}
	})

	if err := dav.Connect(); err != nil {
		log.Error().Err(err).Msg("embedded transfer: failed to connect to WebDAV")
		return err
	}

	if err := dav.MkdirAll(destination, 0755); err != nil {
		log.Error().Err(err).Str("destination", destination).Msg("embedded transfer: failed to create destination directory")
		return err
	}

	idleTimeout := time.Duration(d.c.IdleTimeout) * time.Second

	log.Debug().
		Str("dest_path", destination).
		Int("entries", len(entries)).
		Msg("Starting embedded share transfer")

	var transferred, failed int
	for _, e := range entries {
		// The sender chooses the name, so "../" must not lead out of destination.
		remotePath := path.Join(destination, path.Join("/", e.name))

		log.Debug().
			Str("src", e.srcURL).
			Str("remote", remotePath).
			Int64("size_hint", e.sizeHint).
			Str("encoding_format", e.encodingFormat).
			Msg("Streaming embedded file to WebDAV")

		if err := d.uploadEntryWithRetry(log, dav, e, remotePath, timeout, idleTimeout); err != nil {
			failed++
			log.Error().Err(err).
				Str("src", e.srcURL).
				Str("remote", remotePath).
				Msg("embedded transfer: skipping file after exhausting retries")
			continue
		}
		transferred++
	}

	log.Info().
		Str("destination", destination).
		Int("transferred", transferred).
		Int("failed", failed).
		Int("total", len(entries)).
		Msg("Finished embedded share transfer")

	if failed > 0 {
		return fmt.Errorf("%d of %d files failed to transfer to %s", failed, len(entries), destination)
	}

	return nil
}

// uploadEntryWithRetry transfers one entry, retrying up to Retries times with
// exponential backoff. It returns the last error if all attempts fail.
func (d *driver) uploadEntryWithRetry(log *zerolog.Logger, dav *gowebdav.Client, e transferEntry, remotePath string, timeout, idleTimeout time.Duration) error {
	var err error
	for attempt := 1; attempt <= d.c.Retries; attempt++ {
		fileCtx, cancel := context.WithTimeout(context.Background(), timeout)
		err = uploadURLToWebDAV(fileCtx, log, d.downloader, dav, e.srcURL, remotePath, e.sizeHint, idleTimeout)
		cancel()
		if err == nil || errors.Is(err, client.ErrPolicyViolation) {
			return err
		}

		if attempt < d.c.Retries {
			backoff := embeddedRetryBaseBackoff << (attempt - 1)
			// Honor a server-requested delay (e.g. HTTP 429 Retry-After).
			var re *retryableError
			if errors.As(err, &re) && re.retryAfter > backoff {
				backoff = min(re.retryAfter, timeout)
			}
			log.Warn().Err(err).
				Str("src", e.srcURL).
				Str("remote", remotePath).
				Int("attempt", attempt).
				Dur("backoff", backoff).
				Msg("embedded transfer: file failed, retrying")
			time.Sleep(backoff)
		}
	}
	return err
}

func uploadURLToWebDAV(ctx context.Context, log *zerolog.Logger, httpClient *http.Client, dav *gowebdav.Client, srcURL, remotePath string, sizeHint int64, idleTimeout time.Duration) error {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, srcURL, nil)
	if err != nil {
		return err
	}
	// The downloader only takes https, which most servers with http links have.
	if req.URL.Scheme == "http" {
		req.URL.Scheme = "https"
	}

	// Compressed answers have no length, so ask for the plain file.
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Never write a non-2xx body to the destination (e.g. Zenodo's JSON error
	// for 401/403/404/429) as if it were file data.
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		err := fmt.Errorf("GET %s failed: %s: %s", srcURL, resp.Status, string(body))
		if resp.StatusCode == http.StatusTooManyRequests {
			return &retryableError{err: err, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
		}
		return err
	}

	log.Debug().
		Str("remote", remotePath).
		Str("content_type", resp.Header.Get("Content-Type")).
		Str("content_disposition", resp.Header.Get("Content-Disposition")).
		Int64("content_length", resp.ContentLength).
		Msg("Embedded transfer: download response")

	var body io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" { // stored like this at some places
		if body, err = gzip.NewReader(resp.Body); err != nil {
			return err
		}
		resp.ContentLength = -1
	}

	pr := newProgressReader(body)
	stop := make(chan struct{})
	defer close(stop)
	go monitorTransfer(log, pr, remotePath, idleTimeout, cancel, stop)

	// A known length lets net/http enforce it and surface a truncated download
	// as an error (retried) instead of storing a short file.
	length := sizeHint
	if length <= 0 {
		length = resp.ContentLength
	}
	if length < 0 {
		// Reva's WebDAV needs the length, and gowebdav would read the whole file
		// into memory to get it.
		tmp, err := os.CreateTemp("", "reva-embedded-")
		if err != nil {
			return err
		}
		defer tmp.Close()
		// The open file stays usable, and nothing is left behind after a crash.
		if err := os.Remove(tmp.Name()); err != nil {
			return err
		}
		length, err = io.Copy(tmp, io.LimitReader(pr, maxUnknownLength+1))
		if err != nil {
			return err
		}
		if length > maxUnknownLength {
			return fmt.Errorf("GET %s: more than %d bytes, but no length", srcURL, maxUnknownLength)
		}
		pr.r = io.NewSectionReader(tmp, 0, length)
	}
	body = pr
	if length == 0 {
		// An empty body of another type is sent without a length.
		body = http.NoBody
	}
	return dav.WriteStreamWithLength(remotePath, body, length, 0644)
}

// progressReader counts bytes read and timestamps the last non-empty read, so the
// watchdog can log throughput and detect a stall. Safe for concurrent use.
type progressReader struct {
	r        io.Reader
	total    atomic.Int64
	lastData atomic.Int64 // unix nanos of the last read that returned data
}

func newProgressReader(r io.Reader) *progressReader {
	pr := &progressReader{r: r}
	pr.lastData.Store(time.Now().UnixNano())
	return pr
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	if n > 0 {
		pr.total.Add(int64(n))
		pr.lastData.Store(time.Now().UnixNano())
	}
	return n, err
}

// monitorTransfer periodically logs transfer progress and aborts the transfer
// (via cancel) if no data has flowed for idleTimeout. It exits when stop closes.
func monitorTransfer(log *zerolog.Logger, pr *progressReader, remotePath string, idleTimeout time.Duration, cancel context.CancelFunc, stop <-chan struct{}) {
	const interval = 15 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastTotal int64
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			total := pr.total.Load()
			rate := float64(total-lastTotal) / interval.Seconds() / (1024 * 1024)
			lastTotal = total
			idle := time.Since(time.Unix(0, pr.lastData.Load()))

			log.Debug().
				Str("remote", remotePath).
				Int64("bytes", total).
				Float64("mb_per_s", rate).
				Msg("Embedded transfer progress")

			if idle > idleTimeout {
				log.Warn().
					Str("remote", remotePath).
					Dur("idle", idle).
					Msg("embedded transfer: no data received, aborting attempt (will retry)")
				cancel()
				return
			}
		}
	}
}

// retryableError wraps an error whose operation should be retried, optionally
// after a server-suggested delay (e.g. from an HTTP 429 Retry-After header).
type retryableError struct {
	err        error
	retryAfter time.Duration
}

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

// parseRetryAfter interprets an HTTP Retry-After header, which may be either a
// number of seconds or an HTTP date. Returns 0 if absent or unparseable.
func parseRetryAfter(h string) time.Duration {
	if h == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
