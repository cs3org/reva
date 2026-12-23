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
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	ocmclient "github.com/cs3org/reva/v3/pkg/ocm/client"
)

// newLoopbackNotifier is an AsyncNotifier that may reach test servers.
func newLoopbackNotifier(t *testing.T) *AsyncNotifier {
	a := NewAsyncNotifier(ocmclient.TransportConfig{Timeout: 5 * time.Second, AllowLoopback: true}, newSigningKey(t))
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func TestAsyncNotifierIsPublicOnlyAndVerifiesTLS(t *testing.T) {
	p := newNotificationPeer(t)
	a := NewAsyncNotifier(ocmclient.TransportConfig{Timeout: 5 * time.Second, Insecure: true}, newSigningKey(t))
	if ocmclient.HTTPTransport(a.client.client.Transport).TLSClientConfig.InsecureSkipVerify {
		t.Error("TLS is not verified")
	}
	if err := a.NewNotification(t.Context(), p.host(), unshared(t)); err != nil {
		t.Fatal(err)
	}
	a.running.Wait()
	if len(p.requests) != 0 {
		t.Fatalf("private address reached: %v", p.requests)
	}
}

func TestNewNotificationSkipsStaleChange(t *testing.T) {
	p := newNotificationPeer(t)
	n := unshared(t)
	n.StillCurrent = func(context.Context) bool { return false }
	if err := loopbackClient().NewNotification(t.Context(), p.host(), n, newSigningKey(t)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"GET /.well-known/ocm"}; !slices.Equal(p.requests, want) {
		t.Fatalf("requests %v, want %v", p.requests, want)
	}
}

// The first of two permission changes hangs at the peer. The second must wait,
// or the peer could apply them in the wrong order.
func TestAsyncNotifierSendsOneAtATimePerShare(t *testing.T) {
	var running, most atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	n := unshared(t)
	n.StillCurrent = func(context.Context) bool {
		most.Store(max(most.Load(), running.Add(1)))
		started <- struct{}{}
		<-release
		running.Add(-1)
		return false
	}
	p := newNotificationPeer(t)
	a := newLoopbackNotifier(t)
	for range 2 {
		if err := a.NewNotification(t.Context(), p.host(), n); err != nil {
			t.Fatal(err)
		}
	}
	<-started
	select {
	case <-started:
		t.Error("two notifications about one share in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	a.running.Wait()
	if most.Load() != 1 || len(started) != 1 {
		t.Fatalf("%d at the same time, second sent: %v", most.Load(), len(started) == 1)
	}
}

func TestAsyncNotifierOutlivesTheCaller(t *testing.T) {
	p := newNotificationPeer(t)
	a := newLoopbackNotifier(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.NewNotification(ctx, p.host(), unshared(t)); err != nil {
		t.Fatal(err)
	}
	a.running.Wait()
	if !slices.Contains(p.requests, "POST /ocm/notifications") {
		t.Fatalf("not delivered: %v", p.requests)
	}
}

// A peer that never answers holds up neither another peer nor Close.
func TestAsyncNotifierBoundsAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := NewAsyncNotifier(ocmclient.TransportConfig{Timeout: time.Hour}, newSigningKey(t))
		defer a.Close()
		var running, most atomic.Int32
		reached := make(chan struct{}, 2)
		a.client.client.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "good.example.org" {
				reached <- struct{}{}
				return nil, errors.New("reached")
			}
			most.Store(max(most.Load(), running.Add(1)))
			defer running.Add(-1)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		send := func(domain, providerID string) {
			t.Helper()
			n := unshared(t)
			n.Notification.File.ProviderID = providerID
			if err := a.NewNotification(t.Context(), domain, n); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 * maxInFlightNotifications {
			send("dead.example.org", "42")
		}
		send("good.example.org", "1")
		<-reached
		for i := range 4 * maxInFlightNotifications {
			send("dead.example.org", strconv.Itoa(i))
		}
		// Time stands still here, so give them the chance to start.
		for range 10000 {
			runtime.Gosched()
		}
		start := time.Now()
		_ = a.Close()
		if waited := time.Since(start); waited != 0 {
			t.Errorf("Close waited %v for the peer", waited)
		}
		if most.Load() > maxInFlightNotifications {
			t.Errorf("%d at the same time", most.Load())
		}
		if err := a.NewNotification(t.Context(), "peer.example.org", unshared(t)); err == nil || !strings.Contains(err.Error(), "shutting down") {
			t.Fatalf("after Close: %v", err)
		}
	})
}
