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

package ocmshareprovider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/share"
	"google.golang.org/protobuf/proto"
)

// A missing callback or a long storage outage must not allow an unbounded
// number of reservations to accumulate in this process.
const maxTransferWork = 128

// ErrTransferDrainIncomplete means that shutdown is still running. A later Close can join it.
var ErrTransferDrainIncomplete = errors.New("ocmshareprovider: incomplete transfer drain")

type transferDrain struct {
	mu                              sync.Mutex
	work                            sync.WaitGroup
	dispatches, callbacks, metadata int
	closed                          chan struct{}
	closeErr                        error
	writeTimeout, drainTimeout      time.Duration
}

func (d *transferDrain) admit() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed != nil {
		return errors.New("embedded transfers are closing")
	}
	if d.dispatches+d.callbacks+d.metadata >= maxTransferWork {
		return errors.New("embedded transfer capacity exhausted")
	}
	d.dispatches++
	d.work.Add(1)
	return nil
}

func (d *transferDrain) finish(count *int) {
	d.mu.Lock()
	*count--
	d.mu.Unlock()
	d.work.Done()
}

// Close stops admission before waiting. A timeout only ends this caller's
// wait. Late callbacks still need both the notifier and the repository.
func (s *service) Close() error {
	d := &s.transfers
	d.mu.Lock()
	if d.closed == nil {
		d.closed = make(chan struct{})
		go func() {
			d.work.Wait()
			var notifyErr, repoErr error
			if c, ok := s.notifier.(io.Closer); ok {
				notifyErr = c.Close()
			}
			if c, ok := s.repo.(io.Closer); ok {
				repoErr = c.Close()
			}
			d.closeErr = errors.Join(notifyErr, repoErr)
			close(d.closed)
		}()
	}
	closed := d.closed
	d.mu.Unlock()
	select {
	case <-closed:
		return d.closeErr
	case <-time.After(cmp.Or(d.drainTimeout, 30*time.Second)):
		d.mu.Lock()
		err := fmt.Errorf("%w: dispatches=%d callbacks=%d metadata=%d", ErrTransferDrainIncomplete, d.dispatches, d.callbacks, d.metadata)
		d.mu.Unlock()
		appctx.GetLogger(context.Background()).Error().Err(err).Msg("waiting for embedded transfers to finish")
		return err
	}
}

// Process may call back before returning, or refuse without a callback.
// Hold a separate reference while the dispatch is still counted.
func (s *service) transferCallback(ctx context.Context, user *userpb.User, start *share.TransferStart) func(error) {
	user = proto.Clone(user).(*userpb.User)
	job := transferJob{
		service: s,
		ctx:     appctx.ContextSetUser(context.WithoutCancel(ctx), user),
		user:    user,
		id:      proto.Clone(start.Share.GetId()).(*ocm.ShareId),
		attempt: start.TransferAttempt,
		budget:  cmp.Or(s.transfers.writeTimeout, 10*time.Second),
	}
	d := &s.transfers
	d.mu.Lock()
	d.callbacks++
	d.work.Add(1)
	d.mu.Unlock()
	var reported atomic.Bool
	return func(result error) {
		if !reported.CompareAndSwap(false, true) {
			return
		}
		d.mu.Lock()
		d.callbacks--
		d.metadata++
		d.mu.Unlock()

		// A storage driver can return after its deadline. Keep the worker
		// tracked, but bound how long the dispatch or callback waits for it.
		first, release := context.WithTimeout(job.ctx, job.budget)
		go job.finish(first, release, result)
		<-first.Done()
	}
}

type transferJob struct {
	service *service
	ctx     context.Context
	user    *userpb.User
	id      *ocm.ShareId
	attempt share.TransferAttempt
	budget  time.Duration
}

func (job transferJob) finish(first context.Context, release context.CancelFunc, result error) {
	d := &job.service.transfers
	defer d.finish(&d.metadata)
	defer release()
	log := appctx.GetLogger(job.ctx).With().Str("share_id", job.id.GetOpaqueId()).Logger()
	defer func() {
		if r := recover(); r != nil {
			log.Error().Interface("error", r).Uint64("transfer_generation", job.attempt.Generation).Msg("failure while ending an embedded transfer")
		}
	}()
	state := ocm.ShareState_SHARE_STATE_ACCEPTED
	if result != nil {
		log.Error().Err(result).Msg("embedded transfer failed, rejecting share")
		state = ocm.ShareState_SHARE_STATE_REJECTED
	}
	if err := job.save(first, state); err != nil {
		release()
		job.reconcile(state, err)
	}
}

func (job transferJob) save(ctx context.Context, state ocm.ShareState) error {
	if state == ocm.ShareState_SHARE_STATE_ACCEPTED {
		ctx = share.WithStateNotice(ctx)
	}
	update, err := job.service.repo.CompleteReceivedShareTransfer(ctx, job.user, job.id, job.attempt, state)
	if err == nil && state == ocm.ShareState_SHARE_STATE_ACCEPTED && update.StateChanged() && update.After.GetState() == state {
		job.service.notifyReceivedState(job.ctx, update, false)
	}
	return err
}

// A lost commit acknowledgment is not a receipt. Only observing the exact
// previous projection permits another conditional write. Never replay the copy.
func (job transferJob) reconcile(state ocm.ShareState, err error) {
	log := appctx.GetLogger(job.ctx).With().Str("share_id", job.id.GetOpaqueId()).Uint64("transfer_generation", job.attempt.Generation).Logger()
	for delay := 100 * time.Millisecond; err != nil; delay = min(2*delay, 30*time.Second) {
		if job.attempt.AttemptID == "" || errors.Is(err, share.ErrShareNotFound) {
			log.Error().Err(err).Msg("cannot complete embedded transfer")
			return
		}
		var unknown *share.CommitUnknownError
		if errors.Is(err, share.ErrCommitUnknown) {
			if !errors.As(err, &unknown) || !canReconcile(unknown) {
				log.Error().Err(err).Msg("embedded transfer commit not acknowledged, leaving share untouched")
				return
			}
		}
		log.Warn().Err(err).Dur("delay", delay).Msg("embedded transfer metadata pending")
		time.Sleep(delay)
		if unknown != nil && unknown.Observed == share.CommitObservedUnread {
			read, cancel := context.WithTimeout(job.ctx, job.budget)
			observed, readErr := unknown.Recheck(read)
			cancel()
			if readErr != nil || observed == share.CommitObservedUnread {
				continue
			}
			if observed != share.CommitObservedPrevious {
				log.Warn().Str("observed", string(observed)).Msg("embedded transfer not retried after commit check")
				return
			}
		}
		retry, cancel := context.WithTimeout(job.ctx, job.budget)
		err = job.save(retry, state)
		cancel()
	}
}

func canReconcile(err *share.CommitUnknownError) bool {
	return err.Observed == share.CommitObservedPrevious ||
		(err.Observed == share.CommitObservedUnread && err.Recheck != nil)
}
