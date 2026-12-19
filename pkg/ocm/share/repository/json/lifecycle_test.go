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

package json

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
)

func checkHandles(t *testing.T, file string, want int) {
	t.Helper()
	paths.Lock()
	defer paths.Unlock()
	p, present := paths.byFile[file]
	if want == 0 {
		if present {
			t.Error("path is still registered after last close")
		}
		return
	}
	if !present || p.handles != want {
		t.Fatalf("expected a registered path with %d handles", want)
	}
}

func TestJSONCanceledOpenDropsOnlyItsReference(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ocm.json")
	issuer := open(t, file)
	proof := claimDecline(t, issuer, storeRemote(t, issuer, "grant"))

	synctest.Test(t, func(t *testing.T) {
		issuer.Lock()
		defer issuer.Unlock()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			peer, err := New(ctx, map[string]any{"file": file})
			if peer != nil {
				t.Cleanup(func() { closeRepo(t, peer.(*mgr)) })
				t.Error("canceled open returned a repository")
			}
			done <- err
		}()
		synctest.Wait()
		checkHandles(t, file, 2)
		if issuer.gate.TryAcquire(0) {
			t.Fatal("no open waiting on the issuer's gate")
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("open error = %v, want cancellation", err)
			}
		default:
			t.Fatal("canceled open still waiting for the gate")
		}
		checkHandles(t, file, 1)
		if !proof.StillCurrent() {
			t.Fatal("cancellation retired a live proof")
		}
	})

	storeRemote(t, issuer, "after-cancel")
	if !proof.StillCurrent() {
		t.Fatal("issuer lost its proof after cancellation")
	}
	closeRepo(t, issuer)
	checkHandles(t, file, 0)
	if proof.StillCurrent() {
		t.Fatal("last close left a current proof")
	}
}

func TestJSONOpenQueuedBehindLastClose(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ocm.json")
	issuer := open(t, file)
	rs := storeRemote(t, issuer, "grant")
	proof := claimDecline(t, issuer, rs)
	synctest.Test(t, func(t *testing.T) {
		issuer.Lock()
		unlock := sync.OnceFunc(issuer.Unlock)
		defer unlock()
		closed := make(chan error, 1)
		go func() { closed <- issuer.Close() }()
		synctest.Wait()
		if issuer.gate.TryAcquire(0) {
			t.Fatal("close did not queue behind the active operation")
		}

		// The pending open owns a reference even though Close will get the gate first.
		var peer share.Repository
		opened := make(chan error, 1)
		go func() {
			var err error
			peer, err = New(t.Context(), map[string]any{"file": file})
			if peer != nil {
				t.Cleanup(func() { closeRepo(t, peer.(*mgr)) })
			}
			opened <- err
		}()
		synctest.Wait()
		checkHandles(t, file, 2)
		unlock()
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		if err := <-opened; err != nil {
			t.Fatal(err)
		}
		checkHandles(t, file, 1)
		if !proof.StillCurrent() {
			t.Fatal("close retired a proof while an open held a reference")
		}
		setState(t, peer, t.Context(), rs, ocm.ShareState_SHARE_STATE_PENDING)
		if proof.StillCurrent() {
			t.Fatal("new handle did not retire the old proof")
		}
	})
	checkHandles(t, file, 0)
}

func TestJSONPendingReceiptAtLastClose(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ocm.json")
	a, b := open(t, file), open(t, file)
	decline := func(id string) *share.ReceivedShareUpdate {
		t.Helper()
		rs := storeRemote(t, a, id)
		u := setState(t, a, share.WithStateNotice(t.Context()), rs, ocm.ShareState_SHARE_STATE_REJECTED)
		if !u.StateChanged() || u.ClaimStateNotice == nil {
			t.Fatal("no receipt for decline")
		}
		return u
	}
	control, pending, late := decline("control"), decline("pending"), decline("late")
	closeRepo(t, a)
	checkHandles(t, file, 1)
	proof := control.ClaimStateNotice()
	if proof == nil || !proof.StillCurrent() || control.ClaimStateNotice() != nil {
		t.Fatal("expected one live claim while a peer is open")
	}
	closeRepo(t, b)
	checkHandles(t, file, 0)
	if proof.StillCurrent() || pending.ClaimStateNotice() != nil {
		t.Fatal("last close left a claimed or pending receipt usable")
	}

	reopened := open(t, file)
	fresh := claimDecline(t, reopened, storeRemote(t, reopened, "fresh"))
	defer fresh.Release()
	proof.Release()
	if late.ClaimStateNotice() != nil || proof.StillCurrent() || !fresh.StillCurrent() {
		t.Fatal("reopen revived a receipt or a late release retired the new proof")
	}
}
