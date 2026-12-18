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

package sql

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
)

func recoveryProjection(t *testing.T, m *mgr, id uint) *receivedProjection {
	t.Helper()
	got, err := readReceivedProjection(m.db, id)
	if err != nil || got == nil || len(got.protocols) == 0 {
		t.Fatalf("missing projection for %d: %v", id, err)
	}
	return got
}

func TestReopenedTransferHasNoOutcome(t *testing.T) {
	const worker = "REVA_TEST_RESERVE_AND_EXIT"
	ctx, user := ownerContext(t, "marie")
	if os.Getenv(worker) == "1" {
		cfg := map[string]any{"db_engine": "sqlite", "db_name": "ocm.sqlite"}
		m := openOCMManager(t, cfg)
		rs := storeReceived(t, m, ctx, user, "unfinished")
		start, err := m.StartReceivedShareTransfer(ctx, user, &ocm.ReceivedShare{Id: rs.Id}, stateMask())
		if err != nil || start.Generation != 1 {
			t.Fatalf("reserve: %v", err)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := ocmTestConfig(t, "sqlite")
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestReopenedTransferHasNoOutcome$")
	cmd.Dir = filepath.Dir(cfg["db_name"].(string))
	cmd.Env = append(os.Environ(), worker+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("worker: %v %s", err, out)
	}
	m := openOCMManager(t, cfg)
	id := rowOf(t, m.db, "unfinished")
	setRow(t, m.db, id, map[string]any{"mtime": time.Unix(1, 0).Unix()})
	current := recoveryProjection(t, m, id)
	if current.row.State != model.OcmShareStateTransferring || current.row.TransferGeneration != 1 || current.row.TransferAttempt == nil {
		t.Fatal("no durable reservation")
	}
	req, err := reloadReceived(m.db, id)
	if err != nil {
		t.Fatal(err)
	}
	req.State = ocm.ShareState_SHARE_STATE_ACCEPTED
	if got, err := m.StartReceivedShareTransfer(ctx, user, req, stateMask()); got != nil || !errors.Is(err, share.ErrTransferInProgress) {
		t.Fatalf("second start: %v", err)
	}
	if !current.equal(recoveryProjection(t, m, id)) {
		t.Fatal("reopen changed reservation")
	}
	req.State = ocm.ShareState_SHARE_STATE_PENDING
	u, err := m.UpdateReceivedShare(ctx, user, req, stateMask())
	if err != nil || !u.StateChanged() || u.After.State != req.State {
		t.Fatalf("reopened reservation reset: %v, error %v", u, err)
	}
	checkRestartAfterReset(t, m, ctx, user, req.Id, current)
}

func TestTransferCompletionAcknowledgment(t *testing.T) {
	for _, tc := range []struct {
		name          string
		apply, unread bool
		observed      share.CommitObservation
	}{
		{"rolled back", false, false, share.CommitObservedPrevious},
		{"durable", true, false, share.CommitObservedRequested},
		{"durable unread", true, true, share.CommitObservedUnread},
		{"rollback unread", false, true, share.CommitObservedUnread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ocmTestConfig(t, "sqlite")
			ctx, user := ownerContext(t, "marie")
			m, observer := openOCMManager(t, cfg), openOCMManager(t, cfg)
			rs := storeReceived(t, m, ctx, user, "unknown-completion")
			id := receivedRow(t, m, rs.Id.OpaqueId).ID
			start, err := m.StartReceivedShareTransfer(ctx, user, &ocm.ReceivedShare{Id: rs.Id}, stateMask())
			if err != nil {
				t.Fatal(err)
			}
			running := recoveryProjection(t, observer, id)
			fault := &commitFault{apply: tc.apply, failRead: tc.unread}
			withCommitFault(t, m, fault)
			fault.armed.Store(true)
			const done = ocm.ShareState_SHARE_STATE_ACCEPTED
			got, err := m.CompleteReceivedShareTransfer(ctx, user, rs.Id, start.TransferAttempt, done)
			var unknown *share.CommitUnknownError
			if got != nil || !errors.As(err, &unknown) || unknown.Observed != tc.observed || fault.commits.Load() != 1 {
				t.Fatalf("lost acknowledgment: %v", err)
			}
			actual := recoveryProjection(t, observer, id)
			if tc.apply {
				if actual.row.State != model.OcmShareStateAccepted || actual.row.TransferAttempt != nil {
					t.Fatal("completion not durable")
				}
			} else if !running.equal(actual) {
				t.Fatal("rollback modified running attempt")
			}
			if tc.unread {
				if unknown.Recheck == nil {
					t.Fatal("missing read-only commit check")
				}
				if _, err := unknown.Recheck(ctx); err == nil {
					t.Fatal("storage still unreadable")
				}
				fault.failRead = false
				want := share.CommitObservedPrevious
				if tc.apply {
					want = share.CommitObservedRequested
				}
				if got, err := unknown.Recheck(ctx); err != nil || got != want || fault.writes.Load() != 0 {
					t.Fatalf("recheck: %q, err=%v, writes=%d", got, err, fault.writes.Load())
				}
				setRow(t, observer.db, id, map[string]any{"alias": "another writer"})
				if got, err := unknown.Recheck(ctx); err != nil || got != share.CommitObservedOther || fault.writes.Load() != 0 {
					t.Fatalf("different projection: %q, err=%v, writes=%d", got, err, fault.writes.Load())
				}
				return
			}
			if tc.observed == share.CommitObservedPrevious {
				receipt, err := observer.CompleteReceivedShareTransfer(ctx, user, rs.Id, start.TransferAttempt, done)
				if err != nil || !receipt.StateChanged() {
					t.Fatalf("conditional retry: %v", err)
				}
			}
			after := recoveryProjection(t, observer, id)
			running.row.State = model.OcmShareStateAccepted
			running.row.TransferAttempt = nil
			running.row.Mtime = after.row.Mtime
			if !after.equal(running) {
				t.Fatal("retry changed identity, protocols, or generation")
			}
		})
	}
}

func TestSQLCompletionRequiresOriginalAttempt(t *testing.T) {
	forEachDialectConfig(t, func(t *testing.T, cfg map[string]any) {
		m, observer := openOCMManager(t, cfg), openOCMManager(t, cfg)
		ctx, user := ownerContext(t, "marie")
		rs := storeReceived(t, m, ctx, user, "guarded-completion")
		start, err := m.StartReceivedShareTransfer(ctx, user, &ocm.ReceivedShare{Id: rs.Id}, stateMask())
		if err != nil {
			t.Fatal(err)
		}
		id := receivedRow(t, m, rs.Id.OpaqueId).ID
		setRow(t, observer.db, id, map[string]any{"hidden": true, "alias": "other-writer"})
		running := recoveryProjection(t, observer, id)
		if start.AttemptID == "" || running.row.TransferAttempt == nil || *running.row.TransferAttempt != start.AttemptID || running.row.TransferGeneration != start.Generation {
			t.Fatal("start identity does not match stored reservation")
		}
		_, other := ownerContext(t, "other")
		got, err := m.CompleteReceivedShareTransfer(ctx, other, rs.Id, start.TransferAttempt, ocm.ShareState_SHARE_STATE_ACCEPTED)
		if got != nil || !errors.Is(err, share.ErrShareNotFound) || !running.equal(recoveryProjection(t, observer, id)) {
			t.Fatalf("different recipient: %v", err)
		}
		for _, attempt := range []share.TransferAttempt{
			{}, {Generation: start.Generation}, {Generation: start.Generation, AttemptID: "f5d01a3d-1135-4e15-8c36-d444e21c76fc"},
			{Generation: start.Generation + 1, AttemptID: start.AttemptID},
		} {
			got, err := m.CompleteReceivedShareTransfer(ctx, user, rs.Id, attempt, ocm.ShareState_SHARE_STATE_ACCEPTED)
			if err != nil || got == nil || got.StateChanged() || !running.equal(recoveryProjection(t, observer, id)) {
				t.Fatalf("invalid identity completed attempt: %v", err)
			}
		}
		completed, err := m.CompleteReceivedShareTransfer(ctx, user, rs.Id, start.TransferAttempt, ocm.ShareState_SHARE_STATE_ACCEPTED)
		if err != nil || !completed.StateChanged() {
			t.Fatalf("valid completion: %v", err)
		}
		actual := recoveryProjection(t, observer, id)
		running.row.State = model.OcmShareStateAccepted
		running.row.TransferAttempt = nil
		running.row.Mtime = actual.row.Mtime
		if !actual.equal(running) {
			t.Fatal("completion changed unrelated fields")
		}
	})
}
