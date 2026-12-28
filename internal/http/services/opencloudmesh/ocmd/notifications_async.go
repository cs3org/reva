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
	"errors"
	"hash/fnv"
	"sync"

	"github.com/cs3org/reva/v3/pkg/ocm/client"
	"github.com/cs3org/reva/v3/pkg/ocm/httpsig"
)

// maxInFlightNotifications limits the notifications that run at the same time,
// so that a large change for a slow peer does not pile up connections.
const maxInFlightNotifications = 64

// Notifier sends a notification in the background.
type Notifier interface {
	NewNotification(ctx context.Context, domain string, n *OutgoingNotification) error
	Close() error
}

// AsyncNotifier sends notifications in the background, so that a slow peer
// does not delay the caller. The service that owns it must Close it.
type AsyncNotifier struct {
	client  *OCMClient
	key     *httpsig.Key
	mu      sync.Mutex // orders new notifications and Close
	closing context.Context
	cancel  context.CancelFunc
	running sync.WaitGroup
	// Notifications about one share are sent one after the other. Otherwise an
	// older permission change can arrive after a newer one, and the peer keeps it.
	// The number of locks is also the limit of what runs at the same time.
	shares [maxInFlightNotifications]sync.Mutex
}

// NewAsyncNotifier returns a notifier that signs with key. It only connects to
// public addresses and the private ranges in cfg, and always verifies TLS.
// If a proxy from the environment is used, its address is checked, not that of the peer.
func NewAsyncNotifier(cfg client.TransportConfig, key *httpsig.Key) *AsyncNotifier {
	cfg.Insecure = false
	closing, cancel := context.WithCancel(context.Background())
	return &AsyncNotifier{
		client:  NewPublicOnlyClientWithConfig(cfg),
		key:     key,
		closing: closing,
		cancel:  cancel,
	}
}

// NewNotification sends n in the background, after waiting for its turn. A
// failed delivery is only logged. The end of ctx does not stop it, because the
// change that n reports is already stored. An error means that n is not sent at
// all.
func (a *AsyncNotifier) NewNotification(ctx context.Context, domain string, n *OutgoingNotification) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing.Err() != nil {
		return errors.New("the service is shutting down")
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(a.closing, cancel)
	a.running.Add(1)
	go func() {
		defer func() {
			stop()
			cancel()
			a.running.Done()
		}()
		share := a.shareLock(domain, n)
		share.Lock()
		defer share.Unlock()
		_ = a.client.NewNotification(ctx, domain, n, a.key)
	}()
	return nil
}

func (a *AsyncNotifier) shareLock(domain string, n *OutgoingNotification) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(domain))
	if f := n.Notification.File; f != nil {
		_, _ = h.Write([]byte("/" + f.ProviderID))
	}
	return &a.shares[h.Sum32()%uint32(len(a.shares))]
}

// Close cancels the running notifications and waits for them.
func (a *AsyncNotifier) Close() error {
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	a.running.Wait()
	return nil
}
