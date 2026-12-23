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

package ocmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cs3org/reva/v3/internal/http/services/wellknown"
	"github.com/cs3org/reva/v3/pkg/ocm/httpsig"
)

// fakePeer serves the discovery and the keys of one OCM server and counts the requests.
type fakePeer struct {
	mu      sync.Mutex
	key     *httpsig.Key
	down    string // the path that answers 429
	fetches map[string]int
}

func (p *fakePeer) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *fakePeer) RoundTrip(r *http.Request) (*http.Response, error) {
	// Slow enough for all requests of one moment to wait for the same answer.
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(time.Second):
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fetches[r.URL.Path]++
	w := httptest.NewRecorder()
	switch {
	case r.URL.Path == p.down:
		w.WriteHeader(http.StatusTooManyRequests)
	case r.URL.Path == "/.well-known/ocm":
		_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{Capabilities: []string{"http-sig"}, JwksURI: "https://peer.example.org/jwks"})
	case r.URL.Path == "/jwks":
		jwks, _ := p.key.JWKS()
		_, _ = w.Write(jwks)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
	return w.Result(), nil
}

func TestPeerMetadataIsCached(t *testing.T) {
	oldKey, newKey := newSigningKey(t), newSigningKey(t)
	synctest.Test(t, func(t *testing.T) {
		peer := &fakePeer{key: oldKey, down: "/.well-known/ocm", fetches: map[string]int{}}
		c := &OCMClient{client: &http.Client{Transport: peer}}
		receive := func(ctx context.Context, key *httpsig.Key) error {
			body := []byte("{}")
			r := httptest.NewRequest(http.MethodPost, "https://here.example.org/ocm/notifications", bytes.NewReader(body))
			if err := key.Sign(r, body); err != nil {
				return err
			}
			disco, err := c.Discover(ctx, "peer.example.org")
			if err != nil {
				return err
			}
			return verifySignature(ctx, c, r, body, "https://here.example.org", true, disco)
		}
		check := func(step string, err error, ok bool, discoveries, keys int) {
			t.Helper()
			if (err == nil) != ok {
				t.Fatalf("%s: got error %v", step, err)
			}
			peer.set(func() {
				if d, k := peer.fetches["/.well-known/ocm"], peer.fetches["/jwks"]; d != discoveries || k != keys {
					t.Fatalf("%s: got %d discovery and %d key requests, want %d and %d", step, d, k, discoveries, keys)
				}
			})
		}

		check("no discovery", receive(t.Context(), oldKey), false, 1, 0)
		peer.set(func() { peer.down = "" })

		// Two requests give up while others wait for the same answer, last the one that fetches it.
		start := time.Now()
		var giveUp [2]context.CancelFunc
		gaveUp := make(chan error, 1)
		for i := range giveUp {
			var ctx context.Context
			ctx, giveUp[i] = context.WithCancel(t.Context())
			go func() { gaveUp <- receive(ctx, oldKey) }()
			synctest.Wait()
		}
		errs := make(chan error, 25)
		for range cap(errs) {
			go func() { errs <- receive(t.Context(), oldKey) }()
		}
		synctest.Wait()
		for _, i := range []int{1, 0} {
			giveUp[i]()
			if err := <-gaveUp; err == nil || time.Since(start) > 0 {
				t.Fatalf("the canceled request got %v after %v", err, time.Since(start))
			}
		}
		for range cap(errs) {
			check("many at once", <-errs, true, 2, 1)
		}

		peer.set(func() { peer.key = newKey })
		check("new key right after a fetch", receive(t.Context(), newKey), false, 2, 1)
		time.Sleep(metadataRefresh)
		check("new key", receive(t.Context(), newKey), true, 2, 2)
		check("removed key", receive(t.Context(), oldKey), false, 2, 2)
		time.Sleep(metadataTTL)
		peer.set(func() { peer.down = "/jwks" })
		check("no keys after the time to live", receive(t.Context(), newKey), false, 3, 3)
		peer.set(func() { peer.down = "" })
		check("keys again", receive(t.Context(), newKey), true, 3, 4)
	})
}

func TestMetadataCacheIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c metadataCache
		fetches := 0
		get := func(url, answer string) {
			_, _ = c.get(t.Context(), url, metadataTTL, func(context.Context) ([]byte, error) {
				fetches++
				return []byte(answer), nil
			})
			time.Sleep(time.Millisecond)
		}
		for i := range maxCachedMetadata + 1 {
			get(fmt.Sprint(i), "{}")
		}
		if len(c.entries) != 1 || fetches != maxCachedMetadata+1 {
			t.Fatalf("got %d entries after %d fetches", len(c.entries), fetches)
		}
		_, _ = c.get(t.Context(), "failed", metadataTTL, func(context.Context) ([]byte, error) { return []byte("{}"), errors.New("429") })
		get("page", "<html>")
		get("large", `"`+string(bytes.Repeat([]byte("a"), maxCachedSize))+`"`)
		for _, url := range []string{"failed", "page", "large"} {
			if _, ok := c.entries[url]; ok {
				t.Errorf("kept the %s answer", url)
			}
		}
	})
}

// Clients that drop their requests again and again do not hold up others.
func TestDroppedRequestsDoNotBlock(t *testing.T) {
	for range 10 { // who fetches next is up to the scheduler
		synctest.Test(t, func(t *testing.T) {
			var c metadataCache
			get := func(ctx context.Context) {
				_, _ = c.get(ctx, "url", metadataTTL, func(ctx context.Context) ([]byte, error) {
					select {
					case <-ctx.Done():
					case <-time.After(time.Second):
					}
					return nil, errors.New("no answer")
				})
			}
			start := time.Now()
			for i := range 5 {
				go func() {
					time.Sleep(time.Duration(i) * 150 * time.Millisecond)
					for time.Since(start) < time.Minute {
						ctx, cancel := context.WithTimeout(t.Context(), 900*time.Millisecond)
						get(ctx)
						cancel()
					}
				}()
			}
			time.Sleep(time.Second)
			get(t.Context())
			if waited := time.Since(start); waited > 5*time.Second {
				t.Errorf("done after %v", waited)
			}
			time.Sleep(time.Minute)
		})
	}
}
