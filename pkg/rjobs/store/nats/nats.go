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

// Package nats implements the rjobs.Store on top of NATS JetStream. The work
// queue (Enqueue/Claim/Complete/Fail) is a JetStream stream with a durable
// pull consumer and explicit acks; the per-job next-fire state used by the
// scheduler lives in a JetStream key-value bucket, whose revision-based
// compare-and-set gives the atomic next-fire advance that guarantees a
// periodic job fires once even with more than one scheduler.
package nats

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/cs3org/reva/v3/pkg/errtypes"
	"github.com/cs3org/reva/v3/pkg/messagequeue"
	"github.com/cs3org/reva/v3/pkg/rjobs"
	"github.com/nats-io/nats.go"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
)

// fetchWait bounds a single Claim fetch. A quiet queue returns to the claim
// loop after this interval so it can re-check the outer context, rather than
// blocking on the server indefinitely.
const fetchWait = 5 * time.Second

// requestTimeout bounds a JetStream API request (used by the KV schedule
// operations, which take no context of their own). It is comfortably above
// transient NATS latency and below the default AckWait, so a slow schedule read
// does not trip the default 5s wait yet cannot stall a run's lease.
const requestTimeout = 15 * time.Second

// Options configures the NATS-backed store.
type Options struct {
	// Address is the NATS server address.
	Address string
	// Token is the authentication token, if any.
	Token string
	// Prefix namespaces the stream, consumer and KV bucket.
	Prefix string
	// AckWait is the visibility timeout: how long a claimed run may be in
	// flight before JetStream redelivers it. Defaults to one minute.
	AckWait time.Duration
	// Jobs is the set of jobs this process has registered and is willing to
	// run. The store subscribes only to these jobs, so a process never claims
	// a run for a job it does not have registered; such a run waits in the
	// stream for a process that does. Enqueue accepts any job name.
	Jobs []rjobs.QueueJob
}

// Consumer metadata keys. A runner tags the consumer of every job it registers
// with the job's name and kind, so any process can tell that the job is
// consumed somewhere (see OnDemandJobKnown). Old runners create consumers
// without metadata; those are read as on-demand.
const (
	metaJob  = "rjobs.job"
	metaKind = "rjobs.kind"

	kindOnDemand = "on_demand"
	kindLeader   = "leader"
)

type store struct {
	nc      *nats.Conn
	js      nats.JetStreamContext
	subs    map[string]*nats.Subscription // by job name
	kv      nats.KeyValue
	prefix  string
	ackWait time.Duration
	log     zerolog.Logger

	// ctrlSub is the core-NATS subscription for cancel broadcasts, if subscribed.
	ctrlSub *nats.Subscription

	// inflight tracks the NATS message backing each claimed run, so that
	// Complete and Fail can ack or nak the right message.
	mu       sync.Mutex
	inflight map[rjobs.RunID]*nats.Msg

	// scheduled holds the schedule of each periodic job this process has
	// registered.
	schedMu   sync.Mutex
	scheduled map[string]rjobs.Schedule
}

// scheduleState is what we keep per leader-scoped periodic job in the KV
// bucket, so the next-fire survives restarts and can be advanced atomically.
type scheduleState struct {
	Interval time.Duration `json:"interval"`
	// Spec is the schedule as configured. It is empty if an older version
	// wrote the entry.
	Spec string    `json:"spec,omitempty"`
	Next time.Time `json:"next"`
	// RunningSince, when set, marks that a run of this job is in flight, so the
	// scheduler does not enqueue another while it is still going. It is cleared
	// when the run finishes, and ignored once older than runningHold so a
	// crashed worker cannot block the schedule forever.
	RunningSince *time.Time `json:"running_since,omitempty"`
	// CancelRequested, when set, asks the worker running this job to stop the
	// current run. It is set only while a run is in flight and cleared when the
	// run ends, so it never carries over to a later run.
	CancelRequested *time.Time `json:"cancel_requested,omitempty"`
}

// runningHold bounds how long a RunningSince mark is trusted. A legitimate long
// run keeps its claim alive with heartbeats, but the schedule mark has no
// heartbeat of its own, so we cap it: after this long the job is allowed to be
// scheduled again even if the mark is still set (e.g. the marker crashed).
const runningHold = 24 * time.Hour

// New connects to NATS and sets up the stream, consumer and KV bucket.
func New(ctx context.Context, opts Options) (rjobs.Store, error) {
	if opts.Prefix == "" {
		opts.Prefix = "reva-jobs"
	}
	if opts.AckWait <= 0 {
		opts.AckWait = time.Minute
	}

	log := *zerolog.Ctx(ctx)

	nc, err := messagequeue.ConnectToNats(opts.Address, opts.Token, log)
	if err != nil {
		return nil, err
	}

	js, err := nc.JetStream(nats.MaxWait(requestTimeout))
	if err != nil {
		nc.Close()
		return nil, errors.Wrap(err, "rjobs: jetstream initialization failed")
	}

	s := &store{
		nc:        nc,
		js:        js,
		prefix:    opts.Prefix,
		ackWait:   opts.AckWait,
		log:       log,
		subs:      make(map[string]*nats.Subscription),
		inflight:  make(map[rjobs.RunID]*nats.Msg),
		scheduled: make(map[string]rjobs.Schedule),
	}

	if err := s.setup(opts.AckWait, opts.Jobs); err != nil {
		nc.Close()
		return nil, err
	}

	return s, nil
}

func (s *store) streamName() string      { return s.prefix + "-runs" }
func (s *store) subjectWildcard() string { return s.prefix + ".runs.*" }
func (s *store) bucketName() string      { return s.prefix + "-schedule" }

// controlSubject carries best-effort cancel broadcasts. It is plain core-NATS
// pub/sub, not JetStream: a signal reaches the processes connected right now,
// which is all the fast path needs; the durable cancel intent is the backstop.
func (s *store) controlSubject() string { return s.prefix + ".control.cancel" }

// subjectFor is the per-job work-queue subject. Runs for a job are published
// here and only consumers subscribed to this subject can claim them.
func (s *store) subjectFor(job string) string {
	return s.prefix + ".runs." + subjectToken(job)
}

// consumerFor is the per-job durable consumer name. It is stable and shared by
// every process that has the job registered, so those processes act as
// competing consumers for that job.
func (s *store) consumerFor(job string) string {
	return s.prefix + "-worker-" + subjectToken(job)
}

func (s *store) setup(ackWait time.Duration, jobs []rjobs.QueueJob) error {
	// One work-queue stream captures every per-job subject. WorkQueuePolicy
	// deletes a message once it is acked, so each run is delivered once.
	if _, err := s.js.AddStream(&nats.StreamConfig{
		Name:      s.streamName(),
		Subjects:  []string{s.subjectWildcard()},
		Retention: nats.WorkQueuePolicy,
	}); err != nil {
		return errors.Wrap(err, "rjobs: runs stream creation failed")
	}

	// Subscribe only to the jobs this process has registered: one durable,
	// subject-filtered consumer per job. A run for a job not in this set is
	// never delivered here; it waits in the stream for a process that has it.
	// UpdateConsumer creates the consumer or updates it in place, so the
	// metadata also lands on a consumer created by an older runner.
	for _, qj := range jobs {
		job := qj.Name
		kind := kindOnDemand
		if qj.Leader {
			kind = kindLeader
		}
		if _, err := s.js.UpdateConsumer(s.streamName(), &nats.ConsumerConfig{
			Durable:       s.consumerFor(job),
			FilterSubject: s.subjectFor(job),
			AckPolicy:     nats.AckExplicitPolicy,
			AckWait:       ackWait,
			MaxAckPending: -1,
			Metadata:      map[string]string{metaJob: job, metaKind: kind},
		}); err != nil {
			return errors.Wrapf(err, "rjobs: consumer creation failed for job %q", job)
		}
		sub, err := s.js.PullSubscribe(s.subjectFor(job), s.consumerFor(job), nats.Bind(s.streamName(), s.consumerFor(job)))
		if err != nil {
			return errors.Wrapf(err, "rjobs: pull subscription failed for job %q", job)
		}
		s.subs[job] = sub
	}

	kv, err := s.js.CreateKeyValue(&nats.KeyValueConfig{Bucket: s.bucketName()})
	if err != nil {
		return errors.Wrap(err, "rjobs: schedule bucket creation failed")
	}
	s.kv = kv

	return nil
}

// subjectToken encodes a job name into a single NATS subject token. Job names
// may contain dots (e.g. "example.pingpong") and other characters that are not
// valid in a subject token, so replace anything outside [A-Za-z0-9_] with '_'.
func subjectToken(job string) string {
	b := make([]byte, 0, len(job))
	for i := 0; i < len(job); i++ {
		c := job[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_':
			b = append(b, c)
		default:
			b = append(b, '_')
		}
	}
	return string(b)
}

// OnDemandJobKnown reports whether some runner created the consumer of job as
// an on-demand job. The job name is compared too, since different names can
// share one consumer token (e.g. "copy.x" and "copy_x"). A consumer without
// metadata was created by an older runner and counts as on-demand.
func (s *store) OnDemandJobKnown(ctx context.Context, job string) (bool, error) {
	info, err := s.js.ConsumerInfo(s.streamName(), s.consumerFor(job), nats.Context(ctx))
	if err != nil {
		if errors.Is(err, nats.ErrConsumerNotFound) {
			return false, nil
		}
		return false, errors.Wrap(err, "rjobs: reading consumer info failed")
	}
	md := info.Config.Metadata
	if md[metaJob] == "" {
		return true, nil
	}
	return md[metaJob] == job && md[metaKind] == kindOnDemand, nil
}

// ForgetJob deletes the consumer of a job that no runner registers anymore. It
// refuses while the job still has runs in the stream, so none is lost.
func (s *store) ForgetJob(ctx context.Context, job string) error {
	info, err := s.js.ConsumerInfo(s.streamName(), s.consumerFor(job), nats.Context(ctx))
	if err != nil {
		if errors.Is(err, nats.ErrConsumerNotFound) {
			return errtypes.NotFound(fmt.Sprintf("no consumer for job %q", job))
		}
		return errors.Wrap(err, "rjobs: reading consumer info failed")
	}
	if md := info.Config.Metadata; md[metaJob] != "" && md[metaJob] != job {
		return errtypes.BadRequest(fmt.Sprintf("the consumer of job %q belongs to job %q", job, md[metaJob]))
	}
	if pending := info.NumPending + uint64(info.NumAckPending); pending > 0 {
		return errtypes.Conflict(fmt.Sprintf("job %q still has %d pending runs", job, pending))
	}
	if err := s.js.DeleteConsumer(s.streamName(), s.consumerFor(job), nats.Context(ctx)); err != nil {
		return errors.Wrap(err, "rjobs: deleting consumer failed")
	}
	return nil
}

func (s *store) track(id rjobs.RunID, msg *nats.Msg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inflight[id] = msg
}

func (s *store) untrack(id rjobs.RunID) (*nats.Msg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	msg, ok := s.inflight[id]
	if ok {
		delete(s.inflight, id)
	}
	return msg, ok
}

func (s *store) Enqueue(ctx context.Context, run rjobs.Run) (rjobs.RunID, error) {
	if run.ID == "" {
		run.ID = rjobs.RunID(nats.NewInbox())
	}
	if run.Attempt == 0 {
		run.Attempt = 1
	}
	if run.EnqueuedAt.IsZero() {
		run.EnqueuedAt = time.Now()
	}

	payload, err := json.Marshal(run)
	if err != nil {
		return "", errors.Wrap(err, "rjobs: marshalling run failed")
	}

	if _, err := s.js.Publish(s.subjectFor(run.Job), payload, nats.Context(ctx)); err != nil {
		return "", errors.Wrap(err, "rjobs: publishing run failed")
	}
	return run.ID, nil
}

func (s *store) Claim(ctx context.Context, jobs []string) (rjobs.Run, error) {
	var subs []*nats.Subscription
	for _, job := range jobs {
		if sub, ok := s.subs[job]; ok {
			subs = append(subs, sub)
		}
	}
	if len(subs) == 0 {
		// no registered jobs: nothing to claim, block until shutdown.
		<-ctx.Done()
		return rjobs.Run{}, ctx.Err()
	}

	// Poll each per-job subscription in turn, from a random one, so a busy job
	// cannot keep the others waiting. The per-subscription fetch wait is spread
	// so a full no-work cycle takes about fetchWait regardless of how many jobs
	// are registered.
	perSubWait := max(fetchWait/time.Duration(len(subs)), 100*time.Millisecond)

	for {
		if err := ctx.Err(); err != nil {
			return rjobs.Run{}, err
		}

		start := rand.IntN(len(subs))
		for k := range subs {
			sub := subs[(start+k)%len(subs)]
			if err := ctx.Err(); err != nil {
				return rjobs.Run{}, err
			}

			fetchCtx, cancel := context.WithTimeout(ctx, perSubWait)
			msgs, err := sub.Fetch(1, nats.Context(fetchCtx))
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return rjobs.Run{}, ctx.Err()
				}
				if errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
					continue // no work on this job right now, try the next
				}
				return rjobs.Run{}, errors.Wrap(err, "rjobs: fetching run failed")
			}
			if len(msgs) == 0 {
				continue
			}

			msg := msgs[0]
			var run rjobs.Run
			if err := json.Unmarshal(msg.Data, &run); err != nil {
				// a run we cannot decode is poison; drop it so it does not
				// block the queue, and keep going.
				s.log.Error().Err(err).Msg("rjobs: dropping undecodable run")
				_ = msg.Term()
				continue
			}

			// the attempt counts the deliveries of the message, so a job can
			// escalate its own backoff.
			if meta, err := msg.Metadata(); err == nil {
				run.Attempt = int(meta.NumDelivered)
			}

			s.track(run.ID, msg)
			return run, nil
		}
	}
}

func (s *store) Complete(ctx context.Context, id rjobs.RunID) error {
	msg, ok := s.untrack(id)
	if !ok {
		return errors.Errorf("rjobs: no in-flight run %q to complete", id)
	}
	if err := msg.AckSync(nats.Context(ctx)); err != nil {
		return errors.Wrap(err, "rjobs: acking run failed")
	}
	return nil
}

func (s *store) Fail(ctx context.Context, id rjobs.RunID, retryAfter time.Duration) error {
	msg, ok := s.untrack(id)
	if !ok {
		return errors.Errorf("rjobs: no in-flight run %q to fail", id)
	}
	// NakWithDelay redelivers the run after retryAfter, preserving the
	// at-least-once contract.
	if err := msg.NakWithDelay(retryAfter); err != nil {
		return errors.Wrap(err, "rjobs: nak-ing run failed")
	}
	return nil
}

func (s *store) Heartbeat(ctx context.Context, id rjobs.RunID) error {
	s.mu.Lock()
	msg, ok := s.inflight[id]
	s.mu.Unlock()
	if !ok {
		return errors.Errorf("rjobs: no in-flight run %q to heartbeat", id)
	}
	// InProgress resets the AckWait timer so JetStream does not redeliver a run
	// that is still being worked on.
	if err := msg.InProgress(nats.Context(ctx)); err != nil {
		return errors.Wrap(err, "rjobs: heartbeat failed")
	}
	return nil
}

func (s *store) HeartbeatInterval() time.Duration {
	// beat well within the visibility timeout so the lease never lapses.
	return s.ackWait / 2
}

func (s *store) RegisterScheduled(ctx context.Context, job string, schedule rjobs.Schedule, next time.Time, force bool) error {
	// Record the name so DueScheduled reads only the jobs this process owns,
	// instead of scanning the whole bucket.
	s.schedMu.Lock()
	s.scheduled[job] = schedule
	s.schedMu.Unlock()

	// Older versions only use Interval to find the next run, and they loop
	// forever if it is 0. Thus, for a cron schedule, we store the time between
	// two runs, so that these versions keep working during an upgrade.
	interval := schedule.Interval()
	if interval == 0 {
		first := schedule.Next(next)
		interval = schedule.Next(first).Sub(first)
	}

	entry, err := s.kv.Get(job)
	switch {
	case err == nil:
		// An entry exists. Keep it as-is on a restart so the cadence is not
		// reset, UNLESS the configured schedule changed or the caller forces
		// the next-fire: then adopt the new schedule and the given next-fire so
		// a schedule change in config, or a job asking to run at every start,
		// takes effect.
		var cur scheduleState
		if uerr := json.Unmarshal(entry.Value(), &cur); uerr != nil {
			return errors.Wrap(uerr, "rjobs: reading schedule state failed")
		}
		// An entry without a spec comes from an older version and has only an
		// interval, so keep its cadence if the interval is the same.
		same := cur.Spec == schedule.String() ||
			(cur.Spec == "" && schedule.Interval() > 0 && cur.Interval == schedule.Interval())
		if same && !force {
			return nil
		}
		st := scheduleState{Interval: interval, Spec: schedule.String(), Next: next}
		data, merr := json.Marshal(st)
		if merr != nil {
			return errors.Wrap(merr, "rjobs: marshalling schedule state failed")
		}
		if _, uerr := s.kv.Update(job, data, entry.Revision()); uerr != nil {
			// another process updated it first; its write wins, which is fine.
			return nil
		}
		return nil
	case errors.Is(err, nats.ErrKeyNotFound):
		// fall through to create below.
	default:
		return errors.Wrap(err, "rjobs: reading schedule state failed")
	}

	st := scheduleState{Interval: interval, Spec: schedule.String(), Next: next}
	data, err := json.Marshal(st)
	if err != nil {
		return errors.Wrap(err, "rjobs: marshalling schedule state failed")
	}
	if _, err := s.kv.Create(job, data); err != nil {
		// a concurrent scheduler created it first, which is fine.
		if errors.Is(err, nats.ErrKeyExists) {
			return nil
		}
		return errors.Wrap(err, "rjobs: creating schedule state failed")
	}
	return nil
}

func (s *store) DueScheduled(ctx context.Context, now time.Time) ([]rjobs.ScheduledRun, error) {
	s.schedMu.Lock()
	schedules := maps.Clone(s.scheduled)
	s.schedMu.Unlock()

	var due []rjobs.ScheduledRun
	for job, sched := range schedules {
		entry, err := s.kv.Get(job)
		if err != nil {
			if errors.Is(err, nats.ErrKeyNotFound) {
				continue
			}
			return nil, errors.Wrap(err, "rjobs: reading schedule state failed")
		}

		var st scheduleState
		if err := json.Unmarshal(entry.Value(), &st); err != nil {
			s.log.Error().Err(err).Str("job", job).Msg("rjobs: dropping undecodable schedule state")
			continue
		}
		if st.Next.After(now) {
			continue
		}

		// Skip a job whose previous run is still in flight, so a run that takes
		// longer than its interval does not pile up. We still advance its
		// next-fire past now so the schedule does not accumulate due ticks; the
		// run resumes firing once it is cleared.
		running := st.RunningSince != nil && now.Sub(*st.RunningSince) < runningHold

		// Advance to the next fire after now. The Update is conditioned on the
		// revision we just read, so if another scheduler advances it first our
		// update fails and we skip the job: it fires exactly once.
		// Advance with the persisted schedule: another replica can have
		// registered a different one, and its cadence must win.
		if st.Spec != sched.String() {
			if st.Spec == "" {
				sched, err = rjobs.ParseSchedule("@every " + st.Interval.String())
			} else {
				sched, err = rjobs.ParseSchedule(st.Spec)
			}
			if err != nil {
				s.log.Error().Err(err).Str("job", job).Msg("rjobs: skipping undecodable schedule state")
				continue
			}
		}
		next := sched.Next(st.Next)
		for !next.After(now) {
			next = sched.Next(next)
		}
		st.Next = next
		data, err := json.Marshal(st)
		if err != nil {
			return nil, errors.Wrap(err, "rjobs: marshalling schedule state failed")
		}
		if _, err := s.kv.Update(job, data, entry.Revision()); err != nil {
			// lost the race to another scheduler; that scheduler owns this
			// tick.
			continue
		}
		if running {
			s.log.Debug().Str("job", job).Msg("rjobs: skipping schedule, previous run still in flight")
			continue
		}
		due = append(due, rjobs.ScheduledRun{Job: job, Next: next})
	}
	return due, nil
}

func (s *store) MarkScheduledRunning(ctx context.Context, job string) error {
	return s.setRunningSince(job, true)
}

func (s *store) TryMarkScheduledRunning(ctx context.Context, job string) (bool, error) {
	entry, err := s.kv.Get(job)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return false, errors.Errorf("rjobs: no schedule registered for job %q", job)
		}
		return false, errors.Wrap(err, "rjobs: reading schedule state failed")
	}
	var st scheduleState
	if err := json.Unmarshal(entry.Value(), &st); err != nil {
		return false, errors.Wrap(err, "rjobs: reading schedule state failed")
	}
	// Already running, and the mark is still fresh: do not start a second run.
	if st.RunningSince != nil && time.Since(*st.RunningSince) < runningHold {
		return false, nil
	}
	now := time.Now()
	st.RunningSince = &now
	data, err := json.Marshal(st)
	if err != nil {
		return false, errors.Wrap(err, "rjobs: marshalling schedule state failed")
	}
	// Conditioned on the revision we read, so a concurrent trigger or scheduler
	// cannot also acquire the gate: the loser's update fails and it backs off.
	if _, err := s.kv.Update(job, data, entry.Revision()); err != nil {
		return false, nil
	}
	return true, nil
}

func (s *store) ClearScheduledRunning(ctx context.Context, job string) error {
	return s.setRunningSince(job, false)
}

// RequestCancelScheduled records a cancel intent for a job's in-flight run. It
// only marks when a run is actually running, so the intent can never carry over
// to a future scheduled run; ClearScheduledRunning clears it when the run ends.
func (s *store) RequestCancelScheduled(ctx context.Context, job string) (bool, error) {
	entry, err := s.kv.Get(job)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return false, nil
		}
		return false, errors.Wrap(err, "rjobs: reading schedule state failed")
	}
	var st scheduleState
	if err := json.Unmarshal(entry.Value(), &st); err != nil {
		return false, errors.Wrap(err, "rjobs: reading schedule state failed")
	}
	if st.RunningSince == nil {
		return false, nil // nothing in flight to cancel.
	}
	now := time.Now()
	st.CancelRequested = &now
	data, err := json.Marshal(st)
	if err != nil {
		return false, errors.Wrap(err, "rjobs: marshalling schedule state failed")
	}
	if _, err := s.kv.Update(job, data, entry.Revision()); err != nil {
		// lost the race to another writer; report not-cancelled so the caller can
		// retry rather than assume it took effect.
		return false, nil
	}
	return true, nil
}

// ScheduledCancelRequested reports whether a cancel is pending for a job's
// in-flight run.
func (s *store) ScheduledCancelRequested(ctx context.Context, job string) (bool, error) {
	entry, err := s.kv.Get(job)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return false, nil
		}
		return false, errors.Wrap(err, "rjobs: reading schedule state failed")
	}
	var st scheduleState
	if err := json.Unmarshal(entry.Value(), &st); err != nil {
		return false, errors.Wrap(err, "rjobs: reading schedule state failed")
	}
	return st.CancelRequested != nil, nil
}

// setRunningSince sets or clears the RunningSince mark on a job's schedule
// entry, conditioned on the revision so it composes with the scheduler.
func (s *store) setRunningSince(job string, running bool) error {
	entry, err := s.kv.Get(job)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return nil // no schedule entry (e.g. not a leader job); nothing to mark.
		}
		return errors.Wrap(err, "rjobs: reading schedule state failed")
	}
	var st scheduleState
	if err := json.Unmarshal(entry.Value(), &st); err != nil {
		return errors.Wrap(err, "rjobs: reading schedule state failed")
	}
	if running {
		now := time.Now()
		st.RunningSince = &now
	} else {
		st.RunningSince = nil
		// a finished run clears any cancel intent, so it cannot leak into the
		// job's next scheduled run.
		st.CancelRequested = nil
	}
	data, err := json.Marshal(st)
	if err != nil {
		return errors.Wrap(err, "rjobs: marshalling schedule state failed")
	}
	if _, err := s.kv.Update(job, data, entry.Revision()); err != nil {
		// another writer updated it first; the mark is best-effort, so this is
		// not fatal.
		return nil
	}
	return nil
}

// PublishCancel broadcasts a cancel signal to every subscribed process.
func (s *store) PublishCancel(ctx context.Context, sig rjobs.CancelSignal) error {
	data, err := json.Marshal(sig)
	if err != nil {
		return errors.Wrap(err, "rjobs: marshalling cancel signal failed")
	}
	if err := s.nc.Publish(s.controlSubject(), data); err != nil {
		return errors.Wrap(err, "rjobs: publishing cancel signal failed")
	}
	return nil
}

// SubscribeCancel delivers every cancel broadcast in the cluster to handler.
func (s *store) SubscribeCancel(ctx context.Context, handler func(rjobs.CancelSignal)) error {
	sub, err := s.nc.Subscribe(s.controlSubject(), func(msg *nats.Msg) {
		var sig rjobs.CancelSignal
		if err := json.Unmarshal(msg.Data, &sig); err != nil {
			s.log.Error().Err(err).Msg("rjobs: dropping undecodable cancel signal")
			return
		}
		handler(sig)
	})
	if err != nil {
		return errors.Wrap(err, "rjobs: subscribing to cancel signals failed")
	}
	s.ctrlSub = sub
	return nil
}

func (s *store) Close(ctx context.Context) error {
	if s.ctrlSub != nil {
		_ = s.ctrlSub.Drain()
	}
	for _, sub := range s.subs {
		_ = sub.Drain()
	}
	return s.nc.Drain()
}
