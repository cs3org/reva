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

//go:build linux

package json

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

func TestJSONStateNoticeRevokedOnUnacknowledgedSave(t *testing.T) {
	repo, cleanup := setup(t)
	defer cleanup()
	m := repo.(*mgr)
	ctx := share.WithStateNotice(t.Context())
	user, rs := receivedFixture(t, m)
	_, sibling := receivedFixture(t, m)
	update := func(state ocm.ShareState) (*share.ReceivedShareUpdate, error) {
		return m.UpdateReceivedShare(ctx, user, &ocm.ReceivedShare{Id: rs.Id, State: state}, mask("state"))
	}
	const accepted, rejected = ocm.ShareState_SHARE_STATE_ACCEPTED, ocm.ShareState_SHARE_STATE_REJECTED
	siblingReceipt, err := m.UpdateReceivedShare(ctx, user, &ocm.ReceivedShare{Id: sibling.Id, State: accepted}, mask("state"))
	if err != nil || siblingReceipt.ClaimStateNotice == nil {
		t.Fatalf("accepted sibling receipt = %v, err = %v", siblingReceipt, err)
	}
	siblingProof := siblingReceipt.ClaimStateNotice()
	if siblingProof == nil || !siblingProof.StillCurrent() {
		t.Fatal("sibling receipt did not grant a live proof")
	}
	defer siblingProof.Release()
	earlier, err := update(accepted)
	if err != nil || earlier.ClaimStateNotice == nil {
		t.Fatalf("accepted receipt = %v, err = %v", earlier, err)
	}
	targetProof := earlier.ClaimStateNotice()
	if targetProof == nil || !targetProof.StillCurrent() || !siblingProof.StillCurrent() {
		t.Fatal("acknowledged target update did not preserve both proofs")
	}
	defer targetProof.Release()
	path := m.c.File
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var baseline shareModel
	if err := json.Unmarshal(original, &baseline); err != nil {
		t.Fatal(err)
	}
	siblingID := sibling.Id.OpaqueId
	if !proto.Equal(baseline.ReceivedShares[siblingID], siblingReceipt.After) {
		t.Fatal("original snapshot is missing the accepted sibling")
	}
	backup, readFIFO := path+".original", path+".read"
	if err := unix.Mkfifo(readFIFO, 0600); err != nil {
		t.Fatal(err)
	}

	var restoreErr error
	func() {
		type updateResult struct {
			receipt *share.ReceivedShareUpdate
			err     error
		}
		done := make(chan updateResult, 1)
		deadline, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		var result updateResult
		joined, readOpened := true, false
		feed := -1
		openReadWriter := func(ctx context.Context) error {
			for {
				select {
				case result = <-done:
					joined = true
					return errors.Join(errors.New("update finished before read FIFO rendezvous"), result.err)
				case <-ctx.Done():
					return ctx.Err()
				default:
				}
				fd, err := unix.Open(readFIFO, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
				if err == nil {
					feed = fd
					readOpened = true
					return nil
				}
				if !errors.Is(err, unix.ENXIO) {
					return err
				}
				select {
				case <-tick.C:
				case <-ctx.Done():
				}
			}
		}
		collect := func(ctx context.Context) error {
			select {
			case result = <-done:
				joined = true
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		if err := os.Rename(path, backup); err != nil {
			t.Fatal(err)
		}
		defer func() {
			// Late opens use the regular file. A parked reader still needs readFIFO.
			restoreErr = os.Rename(backup, path)
			if restoreErr != nil {
				t.Errorf("restore repository file: %v", restoreErr)
			}
			cleanup, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			if !joined && !readOpened {
				_ = openReadWriter(cleanup)
			}
			if feed >= 0 {
				if err := unix.Close(feed); err != nil {
					t.Errorf("close read FIFO writer during cleanup: %v", err)
				}
			}
			if !joined {
				if err := collect(cleanup); err != nil {
					t.Errorf("join update during cleanup: %v", err)
				}
			}
		}()
		if err := os.Link(readFIFO, path); err != nil {
			t.Fatal(err)
		}
		joined = false
		go func() {
			receipt, err := update(rejected)
			done <- updateResult{receipt: receipt, err: err}
		}()
		if err := openReadWriter(deadline); err != nil {
			t.Fatalf("open read FIFO writer: %v", err)
		}

		// The open FIFO still supplies the snapshot. A directory at the
		// destination makes the final rename fail after the file is written.
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(path)
		if n, err := unix.Write(feed, original); err != nil || n != len(original) {
			t.Fatalf("release repository read: wrote %d of %d bytes, err = %v", n, len(original), err)
		}
		err = unix.Close(feed)
		feed = -1
		if err != nil {
			t.Fatalf("close read FIFO writer: %v", err)
		}
		if err := collect(deadline); err != nil {
			t.Fatalf("wait for update: %v", err)
		}
		var renameErr *os.LinkError
		if !errors.As(result.err, &renameErr) || renameErr.Op != "rename" || renameErr.New != path {
			t.Fatalf("save error = %v, want failed rename over %s", result.err, path)
		}
		if _, err := os.Stat(renameErr.Old); !os.IsNotExist(err) {
			t.Fatalf("temporary file after failed rename: %v", err)
		}
		attempted := m.model
		if got := attempted.ReceivedShares[rs.Id.OpaqueId].GetState(); got != rejected {
			t.Fatalf("attempted state = %v, want %v", got, rejected)
		}
		if !proto.Equal(attempted.ReceivedShares[siblingID], baseline.ReceivedShares[siblingID]) ||
			attempted.TransferGenerations[siblingID] != baseline.TransferGenerations[siblingID] {
			t.Fatal("attempted save changed the sibling row or generation")
		}
		if result.receipt != nil {
			t.Fatal("unacknowledged update returned a receipt")
		}
		if targetProof.StillCurrent() || siblingProof.StillCurrent() {
			t.Errorf("failed rename before restore left target current = %t, sibling current = %t",
				targetProof.StillCurrent(), siblingProof.StillCurrent())
		}
	}()

	if restoreErr != nil {
		return
	}
	ref := &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: rs.Id}}
	current, err := m.GetReceivedShare(ctx, user, ref)
	if err != nil || current.GetState() != accepted {
		t.Fatalf("restored state = %v, err = %v, want %v", current.GetState(), err, accepted)
	}
	if targetProof.StillCurrent() || siblingProof.StillCurrent() {
		t.Fatal("restoring the snapshot revived a retired proof")
	}
}
