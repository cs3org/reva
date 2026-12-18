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
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
)

// The ocmshareprovider and ocmincoming services each call New for the same
// file in one process. These tests use two such handles.

func open(t *testing.T, file string) *mgr {
	t.Helper()
	repo, err := New(t.Context(), map[string]any{"file": file})
	if err != nil {
		t.Fatal(err)
	}
	m := repo.(*mgr)
	t.Cleanup(func() { closeRepo(t, m) })
	return m
}

func closeRepo(t *testing.T, m *mgr) {
	t.Helper()
	c, ok := any(m).(io.Closer)
	if !ok {
		t.Fatal("the JSON repository has no Close")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

func storeRemote(t *testing.T, m share.Repository, remoteID string) *ocm.ReceivedShare {
	t.Helper()
	rs, err := m.StoreReceivedShare(context.Background(), &ocm.ReceivedShare{
		RemoteShareId: remoteID,
		Name:          "doc",
		Grantee:       testGrantee(),
		Owner:         &userpb.UserId{OpaqueId: "alice", Idp: "provider.example.org"},
		Creator:       &userpb.UserId{OpaqueId: "alice", Idp: "provider.example.org"},
		State:         ocm.ShareState_SHARE_STATE_PENDING,
		ShareType:     ocm.ShareType_SHARE_TYPE_USER,
	})
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func setState(t *testing.T, m share.Repository, ctx context.Context, rs *ocm.ReceivedShare, state ocm.ShareState) *share.ReceivedShareUpdate {
	t.Helper()
	user := &userpb.User{Id: testGrantee().GetUserId()}
	update, err := m.UpdateReceivedShare(ctx, user, &ocm.ReceivedShare{Id: rs.Id, State: state}, mask("state"))
	if err != nil {
		t.Fatal(err)
	}
	return update
}

func claimDecline(t *testing.T, m share.Repository, rs *ocm.ReceivedShare) *share.StateNotice {
	t.Helper()
	update := setState(t, m, share.WithStateNotice(context.Background()), rs, ocm.ShareState_SHARE_STATE_REJECTED)
	if update.ClaimStateNotice == nil {
		t.Fatal("decline gave no state notice receipt")
	}
	proof := update.ClaimStateNotice()
	if proof == nil || !proof.StillCurrent() {
		t.Fatal("decline did not give a live proof")
	}
	return proof
}

func remoteIDsOnDisk(t *testing.T, file string) map[string]bool {
	t.Helper()
	d, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var model shareModel
	if err := json.Unmarshal(d, &model); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, rs := range model.ReceivedShares {
		ids[rs.GetRemoteShareId()] = true
	}
	return ids
}

func TestJSONHandlesOfOneFileShareStateNotices(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "ocm.json")
	t.Chdir(dir)
	for _, spelling := range []string{file, dir + "/sub/../ocm.json", "ocm.json", "./ocm.json"} {
		t.Run(spelling, func(t *testing.T) {
			issuer := open(t, file)
			other := open(t, spelling)
			rs := storeRemote(t, issuer, "grant-"+filepath.Base(t.Name()))
			proof := claimDecline(t, issuer, rs)

			// New rows from the other handle do not change this grant.
			storeRemote(t, other, "unrelated-"+filepath.Base(t.Name()))
			if !proof.StillCurrent() {
				t.Fatal("unrelated ingress retired the proof")
			}
			// The other handle resets the grant. The issuer does not read the file.
			setState(t, other, context.Background(), rs, ocm.ShareState_SHARE_STATE_PENDING)
			if proof.StillCurrent() {
				t.Fatal("a reset by another handle left the proof current")
			}
			// Going back to the original state does not revive the old proof.
			setState(t, other, context.Background(), rs, ocm.ShareState_SHARE_STATE_REJECTED)
			if proof.StillCurrent() {
				t.Fatal("the old proof came back")
			}
			proof.Release()
		})
	}
}

func TestJSONHandlesOfOneFileSerializeWholeWrites(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ocm.json")
	a, b := open(t, file), open(t, file)

	synctest.Test(t, func(t *testing.T) {
		a.Lock()
		unlock := sync.OnceFunc(a.Unlock)
		defer unlock()
		if err := a.load(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := b.StoreReceivedShare(t.Context(), &ocm.ReceivedShare{
				RemoteShareId: "from-b", Name: "doc", Grantee: testGrantee(),
				Creator: &userpb.UserId{OpaqueId: "alice", Idp: "provider.example.org"},
			})
			done <- err
		}()
		synctest.Wait()
		// A zero-weight request can fail only if another writer is queued.
		if a.gate.TryAcquire(0) {
			t.Error("second writer did not queue behind the first snapshot")
		}
		a.model.ReceivedShares["from-a"] = &ocm.ReceivedShare{
			Id: &ocm.ShareId{OpaqueId: "from-a"}, RemoteShareId: "from-a", Grantee: testGrantee(),
			Creator: &userpb.UserId{OpaqueId: "alice", Idp: "provider.example.org"},
		}
		if err := a.save(); err != nil {
			t.Fatal(err)
		}
		unlock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})

	closeRepo(t, a)
	closeRepo(t, b)
	checkHandles(t, file, 0)
	ids := remoteIDsOnDisk(t, file)
	if len(ids) != 2 || !ids["from-a"] || !ids["from-b"] {
		t.Fatalf("rows on disk: %v", ids)
	}
	reopened := open(t, file)
	rows, err := reopened.ListReceivedShares(t.Context(), &userpb.User{Id: testGrantee().GetUserId()}, nil)
	if err != nil || len(rows) != 2 {
		t.Fatalf("reopened rows = %v, err = %v", rows, err)
	}
	for _, row := range rows {
		delete(ids, row.GetRemoteShareId())
	}
	if len(ids) != 0 {
		t.Fatalf("missing after reopen: %v", ids)
	}
}

func TestJSONConcurrentOpenOfMissingFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ocm.json")
	const n = 8
	handles := make([]*mgr, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			repo, err := New(context.Background(), map[string]any{"file": file})
			if err != nil {
				t.Error(err)
				return
			}
			handles[i] = repo.(*mgr)
			t.Cleanup(func() { closeRepo(t, handles[i]) })
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	rs := storeRemote(t, handles[0], "first")
	proof := claimDecline(t, handles[0], rs)
	setState(t, handles[n-1], context.Background(), rs, ocm.ShareState_SHARE_STATE_PENDING)
	if proof.StillCurrent() {
		t.Fatal("handles opened together are not coordinated")
	}
	if ids := remoteIDsOnDisk(t, file); !ids["first"] {
		t.Fatalf("rows on disk: %v", ids)
	}
}

func TestJSONIndependentFilesDoNotWait(t *testing.T) {
	dir := t.TempDir()
	held := open(t, filepath.Join(dir, "one.json"))
	if err := held.gate.Acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	defer held.gate.Release(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		repo, err := New(context.Background(), map[string]any{"file": filepath.Join(dir, "two.json")})
		if err == nil {
			t.Cleanup(func() { closeRepo(t, repo.(*mgr)) })
			_, err = repo.StoreReceivedShare(context.Background(), &ocm.ReceivedShare{
				RemoteShareId: "independent", Name: "doc", Grantee: testGrantee(),
				Creator: &userpb.UserId{OpaqueId: "alice", Idp: "provider.example.org"},
			})
		}
		if err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a held file blocked another file")
	}
}

// Each open by a peer reads the file. The issuer does not read it again, so
// the open itself must retire proofs that the file no longer supports.
func TestJSONPeerOpenChecksProofs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(t *testing.T, file string)
		opens   bool
		current bool
	}{
		{"valid file", func(*testing.T, string) {}, true, true},
		{"corrupt file", func(t *testing.T, file string) {
			if err := os.WriteFile(file, []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}, false, false},
		{"missing file", func(t *testing.T, file string) {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "ocm.json")
			issuer := open(t, file)
			rs := storeRemote(t, issuer, "grant")
			proof := claimDecline(t, issuer, rs)
			good, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}

			tc.change(t, file)
			peer, err := New(t.Context(), map[string]any{"file": file})
			if peer != nil {
				t.Cleanup(func() { closeRepo(t, peer.(*mgr)) })
			}
			if (err == nil) != tc.opens {
				t.Fatalf("peer open err = %v, want success %v", err, tc.opens)
			}
			if proof.StillCurrent() != tc.current {
				t.Fatalf("after the peer open the proof is current = %v, want %v", !tc.current, tc.current)
			}

			// Putting the file back does not revive the proof, and the retry is coordinated.
			if err := os.WriteFile(file, good, 0600); err != nil {
				t.Fatal(err)
			}
			retry := open(t, file)
			if proof.StillCurrent() != tc.current {
				t.Fatal("restoring the file changed the proof")
			}
			fresh := claimDecline(t, issuer, storeRemote(t, issuer, "after-"+tc.name))
			setState(t, retry, context.Background(), rs, ocm.ShareState_SHARE_STATE_PENDING)
			if proof.StillCurrent() {
				t.Fatal("a reset by the retry handle left the old proof current")
			}
			if !fresh.StillCurrent() {
				t.Fatal("a reset of another row retired an unrelated proof")
			}
		})
	}
}

func TestJSONCloseKeepsPeerAndLastCloseRetires(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ocm.json")
	a, b := open(t, file), open(t, file)
	rs := storeRemote(t, a, "grant")
	proof := claimDecline(t, a, rs)

	closeRepo(t, b)
	closeRepo(t, b)
	if _, err := b.ListReceivedShares(context.Background(), &userpb.User{Id: testGrantee().GetUserId()}, nil); err == nil {
		t.Fatal("a closed handle still works")
	}
	if !proof.StillCurrent() {
		t.Fatal("closing a peer retired a live proof")
	}
	c := open(t, file)
	storeRemote(t, c, "after-close")
	if !proof.StillCurrent() {
		t.Fatal("an unrelated write by a new handle retired the proof")
	}

	closeRepo(t, a)
	closeRepo(t, c)
	checkHandles(t, file, 0)
	if proof.StillCurrent() {
		t.Fatal("the last close left a proof current")
	}
	reopened := open(t, file)
	ids := remoteIDsOnDisk(t, file)
	if !ids["grant"] || !ids["after-close"] {
		t.Fatalf("rows on disk after reopen: %v", ids)
	}
	fresh := claimDecline(t, reopened, storeRemote(t, reopened, "new-grant"))
	if proof.StillCurrent() || !fresh.StillCurrent() {
		t.Fatal("reopen revived an old proof or gave no new one")
	}
	fresh.Release()
}

func TestJSONProofBudgetIsSharedByHandles(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ocm.json")
	a, b := open(t, file), open(t, file)
	var proofs []*share.StateNotice
	for i := range 64 {
		m := a
		if i%2 == 1 {
			m = b
		}
		proofs = append(proofs, claimDecline(t, m, storeRemote(t, m, "budget-"+strconv.Itoa(i))))
	}
	over := setState(t, a, share.WithStateNotice(context.Background()), storeRemote(t, a, "over"), ocm.ShareState_SHARE_STATE_REJECTED)
	if over.ClaimStateNotice == nil || over.ClaimStateNotice() != nil {
		t.Fatal("a 65th proof was given across two handles")
	}
	// An abandoned, released slot is reused by the other handle.
	proofs[0].Release()
	reused := claimDecline(t, b, storeRemote(t, b, "reused"))
	for _, p := range proofs[1:] {
		if !p.StillCurrent() {
			t.Fatal("slot reuse retired another proof")
		}
	}
	if !reused.StillCurrent() {
		t.Fatal("the reused slot gave no live proof")
	}
}
