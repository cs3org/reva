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
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	metadataTTL = time.Minute
	// metadataRefresh is how often a signature that fails can make us fetch the keys again.
	metadataRefresh   = 10 * time.Second
	maxCachedMetadata = 128
	maxCachedSize     = 64 << 10
)

// errAbandoned means that the request that did the fetch has ended. The ones that
// waited for its answer try again.
var errAbandoned = errors.New("fetch abandoned")

// metadataCache keeps what other OCM servers publish, so that many requests at
// once do not run into their rate limits. The zero value is ready to use.
type metadataCache struct {
	mu      sync.Mutex
	entries map[string]cachedMetadata
	flight  singleflight.Group
}

type cachedMetadata struct {
	data    []byte
	fetched time.Time
}

// get returns what url answered if that is younger than maxAge, else it calls
// fetch. Requests for the same url at once share one fetch.
func (c *metadataCache) get(ctx context.Context, url string, maxAge time.Duration, fetch func(context.Context) ([]byte, error)) ([]byte, error) {
	if data, ok := c.fresh(url, maxAge); ok {
		return data, nil
	}
	// Clients that drop their requests must not hold this one up, so it only waits twice.
	for range 2 {
		ch := c.flight.DoChan(url, func() (any, error) {
			if data, ok := c.fresh(url, maxAge); ok {
				return data, nil
			}
			data, err := fetch(ctx)
			if err != nil && ctx.Err() != nil {
				err = errAbandoned
			}
			if err == nil && len(data) <= maxCachedSize && json.Valid(data) {
				c.store(url, data)
			}
			return data, err
		})
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-ch:
			if res.Err != errAbandoned {
				return res.Val.([]byte), res.Err
			}
		}
	}
	return fetch(ctx)
}

func (c *metadataCache) fresh(url string, maxAge time.Duration) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[url]
	return e.data, ok && time.Since(e.fetched) < maxAge
}

func (c *metadataCache) store(url string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || len(c.entries) >= maxCachedMetadata {
		c.entries = map[string]cachedMetadata{}
	}
	c.entries[url] = cachedMetadata{data: data, fetched: time.Now()}
}
