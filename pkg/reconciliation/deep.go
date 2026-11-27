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

package reconciliation

import (
	"cmp"
	"context"
	"iter"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpcv1beta1 "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	collaborationv1beta1 "github.com/cs3org/go-cs3apis/cs3/sharing/collaboration/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	rstatus "github.com/cs3org/reva/v3/pkg/rgrpc/status"
	"github.com/cs3org/reva/v3/pkg/rjobs"
	"github.com/cs3org/reva/v3/pkg/service"
	"github.com/cs3org/reva/v3/pkg/sharehierarchy"
	"github.com/cs3org/reva/v3/pkg/spaces"
	"github.com/cs3org/reva/v3/pkg/utils"
	"github.com/google/uuid"
	"github.com/mitchellh/mapstructure"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
)

const DeepJobName = "reconciliation.deep"

const (
	EventDeepStart     = DeepJobName + ".start"
	EventDeepChange    = DeepJobName + ".change"
	EventDeepSkipSpace = DeepJobName + ".skipspace"
	EventDeepFail      = DeepJobName + ".fail"
	EventDeepEnd       = DeepJobName + ".end"
)

type DeepJob struct {
	ShareStore ShareStore
	// Gateway is resolved through the service registry per run when nil.
	Gateway gateway.GatewayAPIClient
	// Auth returns ctx carrying the token the run calls the gateway with.
	Auth func(ctx context.Context) (context.Context, error)
	// StorageProviderControlChannel returns the control channel of the storage
	// provider that holds the resources of a storage id. The dump and the writes
	// per node are not in the CS3 API, so the job cannot use the gateway for them.
	StorageProviderControlChannel func(ctx context.Context, storageID string) (ReconcileMethods, error)
	// ListSpaces gives the id of every space on the storage, also the spaces
	// that hold no share. A run over every space reads it.
	ListSpaces func(ctx context.Context) iter.Seq2[string, error]
	// Project returns the project space with the given space id, or
	// errtypes.NotFound when the space is not a project.
	Project     func(ctx context.Context, spaceID string) (*provider.StorageSpace, error)
	AllowedACLs []*ACLEntry
	PathACLs    []*PathACL
	Log         *zerolog.Logger
	DryRun      bool
}

// PathACL holds the entries of one node, at the same path below the root of
// every space of SpaceTypes. No SpaceTypes means every space.
type PathACL struct {
	Path          string
	SpaceTypes    []spaces.SpaceType
	MandatoryACLs []*ACLEntry
	AllowedACLs   []*ACLEntry
}

type ChangeSet []*Change

type Change struct {
	Path   string
	Action ActionKind
	ACL    *ACLEntry
}

type RunParameters struct {
	SpaceID       string
	SpaceType     spaces.SpaceType
	OptionalACLs  []*ACLEntry
	MandatoryACLs []*ACLEntry
	PathACLs      []*PathACL
}

type ShareWithPath struct {
	*collaborationv1beta1.Share
	Path string
	ACL  *ACLEntry
}

func (s *ShareWithPath) toTreeNode() *ACLNode {
	return &ACLNode{
		Path:          s.Path,
		MandatoryACLs: []*ACLEntry{s.ACL},
	}
}

type DeepConfig struct {
	Config `mapstructure:",squash"`
	// AllowedACLs are "user:<name>:<level>" or "group:<name>:<level>", with a
	// level of R, RW or D. See ParseAllowedACL.
	AllowedACLs []string        `mapstructure:"allowed_acls"`
	PathACLs    []PathACLConfig `mapstructure:"path_acls"`
}

// PathACLConfig is a PathACL as it is configured. Path is relative to the
// space root, space types are "personal" or "project", and the entries have
// the format of ParseAllowedACL.
type PathACLConfig struct {
	Path       string   `mapstructure:"path"`
	SpaceTypes []string `mapstructure:"space_types"`
	Mandatory  []string `mapstructure:"mandatory"`
	Allowed    []string `mapstructure:"allowed"`
}

func ParsePathACL(c PathACLConfig) (*PathACL, error) {
	p := path.Clean(c.Path)
	if c.Path == "" || path.IsAbs(p) || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return nil, errors.Errorf("reconciliation: path acl %q is not a path below the space root", c.Path)
	}
	if len(c.Mandatory)+len(c.Allowed) == 0 {
		return nil, errors.Errorf("reconciliation: path acl %q has no entries", c.Path)
	}
	r := &PathACL{Path: p}
	for _, t := range c.SpaceTypes {
		st := spaces.SpaceType(t)
		if st != spaces.SpaceTypeHome && st != spaces.SpaceTypeProject {
			return nil, errors.Errorf("reconciliation: path acl %q has space type %q, want %q or %q", c.Path, t, spaces.SpaceTypeHome, spaces.SpaceTypeProject)
		}
		r.SpaceTypes = append(r.SpaceTypes, st)
	}
	for _, s := range c.Mandatory {
		e, err := ParseAllowedACL(s)
		if err != nil {
			return nil, err
		}
		r.MandatoryACLs = append(r.MandatoryACLs, e)
	}
	for _, s := range c.Allowed {
		e, err := ParseAllowedACL(s)
		if err != nil {
			return nil, err
		}
		r.AllowedACLs = append(r.AllowedACLs, e)
	}
	return r, nil
}

func ParseAllowedACL(s string) (*ACLEntry, error) {
	kind, rest, _ := strings.Cut(s, ":")
	qualifier, level, ok := strings.Cut(rest, ":")
	if !ok || qualifier == "" {
		return nil, errors.Errorf("reconciliation: acl %q is not <user|group>:<name>:<level>", s)
	}
	e := &ACLEntry{Qualifier: qualifier}
	switch kind {
	case "user":
		e.Type = provider.GranteeType_GRANTEE_TYPE_USER
	case "group":
		e.Type = provider.GranteeType_GRANTEE_TYPE_GROUP
	default:
		return nil, errors.Errorf("reconciliation: acl %q has type %q, want user or group", s, kind)
	}
	for _, l := range []sharehierarchy.PermLevel{sharehierarchy.PermRead, sharehierarchy.PermRW, sharehierarchy.PermDeny} {
		if l.String() == level {
			e.Permissions = l
			return e, nil
		}
	}
	return nil, errors.Errorf("reconciliation: acl %q has level %q, want R, RW or D", s, level)
}

type uidCache map[string]string

func (c uidCache) uid(ctx context.Context, gw gateway.GatewayAPIClient, id *userpb.UserId) (string, error) {
	if uid, ok := c[id.GetOpaqueId()]; ok {
		return uid, nil
	}
	res, err := gw.GetUser(ctx, &userpb.GetUserRequest{UserId: id, SkipFetchingUserGroups: true})
	if err != nil {
		return "", errors.Wrapf(err, "reconciliation: resolving user %q", id.GetOpaqueId())
	}
	if code := res.GetStatus().GetCode(); code != rpcv1beta1.Code_CODE_OK {
		return "", errors.Errorf("reconciliation: resolving user %q: %s: %s", id.GetOpaqueId(), code, res.GetStatus().GetMessage())
	}
	// a user without a uid would give an entry that matches no node, and the
	// run would then delete the entry the user really has.
	if res.GetUser().GetUidNumber() == 0 {
		return "", errors.Errorf("reconciliation: user %q has no uid", id.GetOpaqueId())
	}
	uid := strconv.FormatInt(res.GetUser().GetUidNumber(), 10)
	c[id.GetOpaqueId()] = uid
	return uid, nil
}

// DeepReport summarises a run.
type DeepReport struct {
	// RunID identifies the run. Every log line it wrote carries it under "run".
	RunID string
	// SpaceID is the space the run was limited to, empty for a full run.
	SpaceID string
	// Spaces is the number of spaces that were compared.
	Spaces  int
	Added   int
	Updated int
	Deleted int
	// SkippedSpaces lists the spaces nothing was applied to, because they
	// could not be compared or because a share appeared while the run was
	// comparing them.
	SkippedSpaces []string
	// Failed is the number of spaces where applying the changes stopped at a
	// failure. The changes after that one are not on the storage.
	Failed int
	DryRun bool
}

// Run reconciles every space that ListSpaces gives, one space at a time. A space
// that cannot be compared is logged and skipped, and the run goes on with the
// next one. A cancelled run stops at the next space and gives back the
// cancellation, with the report of what it did get through.
func (j *DeepJob) Run(ctx context.Context) (DeepReport, error) {
	return j.run(ctx, "", rjobs.NopReporter{})
}

// RunSpace is Run over a single space.
func (j *DeepJob) RunSpace(ctx context.Context, spaceID string) (DeepReport, error) {
	if spaceID == "" {
		return DeepReport{}, errors.New("reconciliation: no space given")
	}
	return j.run(ctx, spaceID, rjobs.NopReporter{})
}

// run does the work of both, over every space when spaceID is empty.
func (j *DeepJob) run(ctx context.Context, spaceID string, rep rjobs.Reporter) (DeepReport, error) {
	base := j.Log
	if base == nil {
		base = appctx.GetLogger(ctx)
	}
	runID := uuid.New().String()
	log := base.With().Str("job", DeepJobName).Str("run", runID).Logger()

	if j.Auth != nil {
		var err error
		if ctx, err = j.Auth(ctx); err != nil {
			return DeepReport{}, err
		}
	}

	// after Auth, so the resolved client is used with a context carrying the
	// job's token.
	gw, err := j.gateway(ctx)
	if err != nil {
		return DeepReport{}, err
	}

	uids := uidCache{}
	allowed, err := resolveEntries(ctx, gw, uids, j.AllowedACLs)
	if err != nil {
		return DeepReport{}, errors.Wrap(err, "reconciliation: resolving the allowed acls")
	}
	pathACLs := make([]*PathACL, 0, len(j.PathACLs))
	for _, r := range j.PathACLs {
		resolved := *r
		if resolved.MandatoryACLs, err = resolveEntries(ctx, gw, uids, r.MandatoryACLs); err != nil {
			return DeepReport{}, errors.Wrapf(err, "reconciliation: resolving the acls of path %q", r.Path)
		}
		if resolved.AllowedACLs, err = resolveEntries(ctx, gw, uids, r.AllowedACLs); err != nil {
			return DeepReport{}, errors.Wrapf(err, "reconciliation: resolving the acls of path %q", r.Path)
		}
		pathACLs = append(pathACLs, &resolved)
	}

	spaceIDs := func(yield func(string, error) bool) { yield(spaceID, nil) }
	if spaceID == "" {
		if j.ListSpaces == nil {
			return DeepReport{}, errors.New("reconciliation: no space given and no way to list the spaces")
		}
		spaceIDs = j.ListSpaces(ctx)
	}

	log.Info().
		Str("event", EventDeepStart).
		Bool("dry_run", j.DryRun).
		Msg("reconciliation: run started")

	report := DeepReport{RunID: runID, SpaceID: spaceID, DryRun: j.DryRun}
	// the total is not known before the listing ends, so the progress has none.
	// a space that could not be compared is seen, but not done.
	var seen, done, total int
	spaceRep := &spaceReporter{rep: rep, report: &report, all: spaceID == ""}
	if spaceID != "" {
		total = 1
	}
	var stopped error
	for space, err := range spaceIDs {
		if err != nil {
			stopped = errors.Wrap(err, "reconciliation: listing the spaces")
			break
		}
		if stopped = ctx.Err(); stopped != nil {
			break
		}
		report.progress(rep, done, total)
		seen++
		spaceRep.space = space

		spaceLog := log.With().Str("space", space).Logger()
		failure, err := j.reconcileSpace(ctx, &spaceLog, &report, gw, uids, allowed, pathACLs, space, spaceRep)
		if err == nil {
			done++
			spaceRep.done = done
		} else {
			report.SkippedSpaces = append(report.SkippedSpaces, space)
		}
		// one space means nothing else to carry on with, so the failure is the
		// run's rather than an empty success.
		if spaceID != "" {
			// the space is reconciled every day, so there is no need for automatic retries
			stopped = rjobs.Permanent(cmp.Or(err, failure))
			break
		}
		if err == nil {
			continue
		}
		spaceLog.Error().Err(err).
			Str("event", EventDeepSkipSpace).
			Bool("dry_run", j.DryRun).
			Msg("reconciliation: space could not be compared, left untouched")
	}
	report.progress(rep, done, seen)

	end, msg := log.Info(), "reconciliation: run finished"
	if stopped != nil {
		end, msg = log.Error().Err(stopped), "reconciliation: run aborted"
	}
	end.
		Str("event", EventDeepEnd).
		Bool("dry_run", j.DryRun).
		Int("spaces", report.Spaces).
		Int("added", report.Added).
		Int("updated", report.Updated).
		Int("deleted", report.Deleted).
		Int("skipped_spaces", len(report.SkippedSpaces)).
		Int("failed", report.Failed).
		Msg(msg)

	return report, stopped
}

// if err is set, nothing was written, so the space is skipped.
// if failure is set, only part of the changes were written, so the space has failed.
func (j *DeepJob) reconcileSpace(ctx context.Context, log *zerolog.Logger, report *DeepReport, gw gateway.GatewayAPIClient, uids uidCache, allowed []*ACLEntry, pathACLs []*PathACL, spaceID string, rep rjobs.Reporter) (failure, err error) {
	root, err := spaces.DecodeSpaceID(spaceID)
	if err != nil {
		return nil, errors.Wrapf(err, "reconciliation: decoding space %q", spaceID)
	}

	statRes, err := gw.Stat(ctx, &provider.StatRequest{Ref: &provider.Reference{Path: root}})
	if err != nil {
		return nil, errors.Wrapf(err, "reconciliation: stat of the space root %s", root)
	}
	if code := statRes.GetStatus().GetCode(); code != rpcv1beta1.Code_CODE_OK {
		return nil, errors.Errorf("reconciliation: stat of the space root %s: %s: %s", root, code, statRes.GetStatus().GetMessage())
	}

	controlChannel, err := j.StorageProviderControlChannel(ctx, statRes.GetInfo().GetId().GetStorageId())
	if err != nil {
		return nil, err
	}

	p := RunParameters{SpaceID: spaceID, SpaceType: spaces.SpaceTypeProject, OptionalACLs: allowed, PathACLs: pathACLs}
	project, err := j.Project(ctx, spaceID)
	if _, ok := err.(errtypes.IsNotFound); ok {
		// the catalogue holds the active projects only. Reconciled as a home, an
		// archived project would lose the entries of its roles.
		if statRes.GetInfo().GetSpace().GetSpaceType() == spaces.SpaceTypeProject.AsString() {
			log.Info().
				Str("event", EventDeepSkipSpace).
				Msg("reconciliation: the project is not active, space left untouched")
			return nil, nil
		}
		p.SpaceType = spaces.SpaceTypeHome
		uid, err := uids.uid(ctx, gw, statRes.GetInfo().GetOwner())
		if err != nil {
			return nil, err
		}
		p.MandatoryACLs = append(p.MandatoryACLs, &ACLEntry{
			Type:        provider.GranteeType_GRANTEE_TYPE_USER,
			Qualifier:   uid,
			Permissions: sharehierarchy.PermRW,
		})
	} else if err != nil {
		return nil, errors.Wrapf(err, "reconciliation: looking up the project of space %q", spaceID)
	} else {
		for _, role := range project.GetRoles() {
			entries, err := roleToAcls(ctx, gw, uids, role)
			if err != nil {
				return nil, err
			}
			p.MandatoryACLs = append(p.MandatoryACLs, entries...)
		}
	}

	cs, seen, err := j.runAnalysis(ctx, gw, uids, p, controlChannel, rep)
	if err != nil {
		return nil, err
	}
	report.Spaces++

	if j.DryRun || len(cs) == 0 {
		j.writeJournal(log, report, cs, nil)
		return nil, nil
	}

	// It is possible a user has created a share after we started the run.
	// That would mean that this new share's ACL is missing from our tree,
	// and we would delete this valid ACLs even though it's a valid share.
	// Therefore, we check if there have been any new shares and abort if so.
	fresh, err := spaceHasFreshShares(ctx, j.ShareStore, spaceID, seen)
	if err != nil {
		return nil, err
	}
	if fresh {
		report.SkippedSpaces = append(report.SkippedSpaces, spaceID)
		log.Warn().
			Str("event", EventDeepSkipSpace).
			Int("changes", len(cs)).
			Msg("reconciliation: a share was created while the run was comparing, space left untouched")
		return nil, nil
	}

	// Analysis happened without errors, so we can apply the changes and write to a journal
	n, failure := j.applyChangeSet(ctx, controlChannel, cs, rep)
	j.writeJournal(log, report, cs[:n], failure)
	return failure, nil
}

// runAnalysis also returns the ids of the shares it compared, so the caller
// can tell a share created after the listing.
func (j *DeepJob) runAnalysis(ctx context.Context, gw gateway.GatewayAPIClient, uids uidCache, p RunParameters, storage ReconcileMethods, rep rjobs.Reporter) (ChangeSet, map[string]struct{}, error) {
	path, err := spaces.DecodeSpaceID(p.SpaceID)
	if err != nil {
		return nil, nil, err
	}

	// First, construct a tree which contains the "ideal" state
	// For this, we:
	// 1. Get all the shares in the space
	// 2. Resolve all their paths
	// 3. Sort them (this makes the tree insertion much faster)
	// 4. Construct the tree
	shares, err := j.ShareStore.ListShares(ctx, []*collaborationv1beta1.Filter{
		{
			Type: collaborationv1beta1.Filter_TYPE_SPACE_ID,
			Term: &collaborationv1beta1.Filter_SpaceId{
				SpaceId: p.SpaceID,
			},
		},
	})
	if err != nil {
		return nil, nil, err
	}

	// Resolve the paths
	seen := make(map[string]struct{}, len(shares))
	now := time.Now()
	var sharesWithPaths = make([]*ShareWithPath, 0, len(shares))
	for i, s := range shares {
		rep.Report(rjobs.Progress{Phase: "shares", Done: int64(i), Total: int64(len(shares)), Unit: "shares"})
		seen[s.GetId().GetOpaqueId()] = struct{}{}
		// an expired share has no entry, as in the gateway: the expired job
		// removes it, and we must not put it back.
		if isExpired(s, now) {
			continue
		}
		sp, err := getPath(ctx, gw, s.ResourceId)
		if _, ok := err.(errtypes.IsNotFound); ok {
			// the resource is gone, so it's safe to skip it
			continue
		} else if err != nil {
			return nil, nil, errors.Wrapf(err, "reconciliation: resolving the path of share %q", s.GetId().GetOpaqueId())
		}
		e, err := shareToACL(ctx, gw, uids, s)
		if err != nil {
			return nil, nil, err
		}
		if e != nil {
			sharesWithPaths = append(sharesWithPaths, &ShareWithPath{
				Share: s,
				Path:  sp,
				ACL:   e,
			})
		}
	}

	// Sort the shares,
	slices.SortFunc(sharesWithPaths, func(a, b *ShareWithPath) int {
		return cmp.Compare(a.Path, b.Path)
	})

	// Finally, construct the tree. The space root goes first: its entries are
	// set recursively, so every node of the space needs them.
	tree := NewACLTree()
	if p.SpaceType == spaces.SpaceTypeProject {
		tree.RoleACLs = p.MandatoryACLs
	}
	tree.Insert(&ACLNode{
		Path:          path,
		MandatoryACLs: p.MandatoryACLs,
		AllowedACLs:   p.OptionalACLs,
	})
	for _, r := range p.PathACLs {
		if len(r.SpaceTypes) > 0 && !slices.Contains(r.SpaceTypes, p.SpaceType) {
			continue
		}
		tree.Insert(&ACLNode{
			Path:          path + "/" + r.Path,
			MandatoryACLs: r.MandatoryACLs,
			AllowedACLs:   r.AllowedACLs,
		})
		tree.PathACLs = append(tree.PathACLs, r.MandatoryACLs...)
	}
	for _, s := range sharesWithPaths {
		tree.Insert(s.toTreeNode())
	}

	// Now that we have the ideal state, we need to get the
	// actual state of the namespace into something parsable.
	// We start by taking a dump of the namespace, and then we
	// parse this entry-by-entry
	// Now we do the diff and get the resulting ChangeSet
	// the provider sends the first node only when the scan has ended, so the
	// dump step has no count. The scan gives no total either.
	rep.Report(rjobs.Progress{Phase: "dump", Unit: "nodes"})
	dump := storage.DumpNamespace(ctx, path)
	counted := func(yield func(NSDumpInfo, error) bool) {
		var n int
		for e, err := range dump {
			if n++; n%10000 == 0 {
				rep.Report(rjobs.Progress{Phase: "compare", Done: int64(n), Unit: "nodes"})
			}
			if !yield(e, err) {
				return
			}
		}
	}
	changeSet, err := compare(tree, counted)
	if err != nil {
		return nil, nil, err
	}

	return changeSet, seen, nil
}

func (j *DeepJob) applyChangeSet(ctx context.Context, storage ReconcileMethods, cs ChangeSet, rep rjobs.Reporter) (int, error) {
	for i, c := range cs {
		rep.Report(rjobs.Progress{Phase: "apply", Done: int64(i), Total: int64(len(cs)), Unit: "changes"})
		var err error
		switch c.Action {
		case ActionAdd, ActionUpdate:
			err = storage.AddNodeACL(ctx, c.Path, *c.ACL)
		case ActionDelete:
			err = storage.RemoveNodeACL(ctx, c.Path, *c.ACL)
		default:
			return i, errors.Errorf("unknown action %s", c.Action)
		}
		if err != nil {
			return i, errors.Wrapf(err, "failed to %s %s:%s:%s on %s", c.Action, c.ACL.Type, c.ACL.Qualifier, c.ACL.Permissions, c.Path)
		}
	}

	return len(cs), nil
}

func (j *DeepJob) writeJournal(log *zerolog.Logger, report *DeepReport, cs ChangeSet, applyErr error) {
	for _, c := range cs {
		switch c.Action {
		case ActionAdd:
			report.Added++
		case ActionUpdate:
			report.Updated++
		case ActionDelete:
			report.Deleted++
		}
		log.Info().
			Str("event", EventDeepChange).
			Str("action", c.Action.String()).
			Str("path", c.Path).
			Str("type", c.ACL.Type.String()).
			Str("qualifier", c.ACL.Qualifier).
			Str("permissions", c.ACL.Permissions.String()).
			Bool("dry_run", j.DryRun).
			Msg("reconciliation: acl change")
	}

	if applyErr != nil {
		report.Failed++
		// We stop at the first failure, so the changes that come after the one
		// named here are not on the storage
		log.Error().Err(applyErr).
			Str("event", EventDeepFail).
			Msg("reconciliation: applying the change set failed")
	}
}

// progress reports the run, with the totals so far.
func (r *DeepReport) progress(rep rjobs.Reporter, done, total int) {
	rep.Report(rjobs.Progress{Phase: "reconcile", Done: int64(done), Total: int64(total), Unit: "spaces", Details: r.details()})
}

// spaceReporter adds the counts of the run to the progress inside a space.
// One space takes hours, so for a run on one space that progress is the main
// line. Over all spaces, the main line is the count of spaces, and the progress
// inside the current space goes in the details.
type spaceReporter struct {
	rep    rjobs.Reporter
	report *DeepReport
	all    bool
	space  string
	done   int
}

func (r *spaceReporter) Report(p rjobs.Progress) {
	d := r.report.details()
	if !r.all {
		p.Details = d
		r.rep.Report(p)
		return
	}
	d["space"], d["space_phase"], d["space_done"], d["space_total"], d["space_unit"] = r.space, p.Phase, int(p.Done), int(p.Total), p.Unit
	r.rep.Report(rjobs.Progress{Phase: "reconcile", Done: int64(r.done), Unit: "spaces", Details: d})
}

func (r *DeepReport) details() rjobs.Params {
	return rjobs.Params{
		"added":          r.Added,
		"updated":        r.Updated,
		"deleted":        r.Deleted,
		"skipped_spaces": len(r.SkippedSpaces),
		"failed":         r.Failed,
	}
}

// gateway returns the injected client when set, otherwise the one the service
// registry resolves right now.
func (j *DeepJob) gateway(ctx context.Context) (gateway.GatewayAPIClient, error) {
	if j.Gateway != nil {
		return j.Gateway, nil
	}
	return service.Gateway(ctx)
}

func getPath(ctx context.Context, gw gateway.GatewayAPIClient, rid *provider.ResourceId) (string, error) {
	res, err := gw.Stat(ctx, &provider.StatRequest{Ref: &provider.Reference{ResourceId: rid}})
	if err != nil {
		return "", err
	}
	if res.GetStatus().GetCode() != rpcv1beta1.Code_CODE_OK {
		return "", rstatus.NewErrtypeFromStatus(res.GetStatus())
	}
	return res.GetInfo().GetPath(), nil
}

func roleToAcls(ctx context.Context, gw gateway.GatewayAPIClient, uids uidCache, role *provider.SpaceRole) ([]*ACLEntry, error) {
	entries := []*ACLEntry{}
	for _, r := range role.Recipients {
		e, err := granteeToACL(ctx, gw, uids, r, role.PermissionSet)
		if err != nil {
			return nil, err
		}
		// if a project returns a role without any recipient,
		// e.g. because the readers e-group is not set,
		// we should skip generating an ACL entry for that
		if e == nil {
			continue
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// compare gives no change set for a dump that fails part way: the entries
// after the failure are not compared, so it would be incomplete.
func compare(tree *ACLTree, entries iter.Seq2[NSDumpInfo, error]) (ChangeSet, error) {
	changeSet := ChangeSet{}
	for e, err := range entries {
		if err != nil {
			return nil, err
		}
		changeSet = append(changeSet, compareEntry(tree, e)...)
	}
	return changeSet, nil
}

func compareEntry(tree *ACLTree, entry NSDumpInfo) ChangeSet {
	mandatory, allowed, ok := tree.Find(cmp.Or(entry.VersionOf, entry.Path))
	if !ok {
		return nil
	}

	switch {
	case entry.Type == provider.ResourceType_RESOURCE_TYPE_FILE:
		// EOS gives a file the access of its folder, so the entries of the
		// folder are not on the file. Only a share of the file itself must be.
		folderMandatory, folderAllowed, _ := tree.Find(path.Dir(entry.Path))
		mandatory = slices.DeleteFunc(slices.Clone(mandatory), func(e *ACLEntry) bool {
			return aclSetContains(folderMandatory, e)
		})
		allowed = slices.Concat(allowed, folderMandatory, folderAllowed)
	case entry.VersionOf != "":
		// A version folder in a project does not need the entries of the roles,
		// and must not hold the mandatory entries of the path rules.
		mandatory = slices.DeleteFunc(slices.Clone(mandatory), func(e *ACLEntry) bool {
			return aclSetContains(tree.RoleACLs, e) || aclSetContains(tree.PathACLs, e)
		})
		allowed = slices.DeleteFunc(slices.Concat(allowed, tree.RoleACLs), func(e *ACLEntry) bool {
			return aclSetContains(tree.PathACLs, e)
		})
	}

	return calculateChangeSet(mandatory, allowed, entry.ACLs, entry.Path)
}

func calculateChangeSet(mandatory, optional, actual []*ACLEntry, p string) ChangeSet {
	changeSet := ChangeSet{}

	// First calculate missing entries on `actual`
	for _, e := range mandatory {
		if aclSetContains(actual, e) {
			continue
		}
		action := ActionAdd
		if slices.ContainsFunc(actual, func(c *ACLEntry) bool { return c.Type == e.Type && c.Qualifier == e.Qualifier }) {
			action = ActionUpdate
		}
		changeSet = append(changeSet, &Change{
			Path:   p,
			Action: action,
			ACL:    e,
		})
	}

	// Then calculate which entries should not be there
	for _, e := range actual {
		if aclSetContains(mandatory, e) || aclSetContains(optional, e) {
			continue
		}
		if slices.ContainsFunc(mandatory, func(c *ACLEntry) bool { return c.Type == e.Type && c.Qualifier == e.Qualifier }) {
			// We've already added an `update` entry above
			continue
		}
		changeSet = append(changeSet, &Change{
			Path:   p,
			Action: ActionDelete,
			ACL:    e,
		})
	}

	return changeSet
}

// We cannot use slices.Contains, because we want to compare
// the actual values, not the pointers
func aclSetContains(set []*ACLEntry, entry *ACLEntry) bool {
	return slices.ContainsFunc(set, func(c *ACLEntry) bool {
		return *c == *entry
	})
}

// shareToACL returns nil for a share whose access the storage does not keep in
// its ACLs, and for a grantee without an id.
func shareToACL(ctx context.Context, gw gateway.GatewayAPIClient, uids uidCache, s *collaborationv1beta1.Share) (*ACLEntry, error) {
	return granteeToACL(ctx, gw, uids, s.GetGrantee(), s.GetPermissions().GetPermissions())
}

func granteeToACL(ctx context.Context, gw gateway.GatewayAPIClient, uids uidCache, g *provider.Grantee, perms *provider.ResourcePermissions) (*ACLEntry, error) {
	e := &ACLEntry{Type: g.GetType(), Permissions: sharehierarchy.PermLevelFromCS3(perms)}
	switch g.GetType() {
	case provider.GranteeType_GRANTEE_TYPE_GROUP:
		if g.GetGroupId().GetOpaqueId() == "" {
			return nil, nil
		}
		e.Qualifier = g.GetGroupId().GetOpaqueId()
	case provider.GranteeType_GRANTEE_TYPE_USER:
		if utils.IsExternalUserId(g.GetUserId()) || g.GetUserId().GetOpaqueId() == "" {
			return nil, nil
		}
		uid, err := uids.uid(ctx, gw, g.GetUserId())
		if err != nil {
			return nil, err
		}
		e.Qualifier = uid
	default:
		return nil, nil
	}
	return e, nil
}

// resolveEntries returns the passed `ACLEntry`s, but by uid instead of by username
func resolveEntries(ctx context.Context, gw gateway.GatewayAPIClient, uids uidCache, entries []*ACLEntry) ([]*ACLEntry, error) {
	out := make([]*ACLEntry, 0, len(entries))
	for _, e := range entries {
		if e.Type != provider.GranteeType_GRANTEE_TYPE_USER {
			out = append(out, e)
			continue
		}
		uid, err := uids.uid(ctx, gw, &userpb.UserId{OpaqueId: e.Qualifier})
		if err != nil {
			return nil, err
		}
		resolved := *e
		resolved.Qualifier = uid
		out = append(out, &resolved)
	}
	return out, nil
}

type OnDemandDeepJobParams struct {
	SpaceID string `mapstructure:"space"`
}

// OnDemand has the shape of rjobs.NewJob, so it is what gets registered with
// rjobs.RegisterOnDemand. The job is already built, so the configuration
// section the runner passes is not read.
func (j *DeepJob) OnDemand(context.Context, map[string]any) (rjobs.Job, error) {
	return &deepRun{job: j}, nil
}

type deepRun struct {
	job *DeepJob
}

// Run performs one run and returns its totals as the run's result.
func (r *deepRun) Run(ctx context.Context, p rjobs.Params) (rjobs.Params, error) {
	return r.RunWithProgress(ctx, p, rjobs.NopReporter{})
}

// RunWithProgress is Run, reporting how far the run has got.
func (r *deepRun) RunWithProgress(ctx context.Context, p rjobs.Params, rep rjobs.Reporter) (rjobs.Params, error) {
	var params OnDemandDeepJobParams
	// a parameter that is not read is an error: a mistyped "space" would
	// otherwise silently widen the run from one space to every space.
	dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result:      &params,
		ErrorUnused: true,
	})
	if err != nil {
		return nil, errors.Wrap(err, "reconciliation: building the parameter decoder")
	}
	if err := dec.Decode(map[string]any(p)); err != nil {
		return nil, errors.Wrap(err, "reconciliation: decoding the deep parameters")
	}

	report, err := r.job.run(ctx, params.SpaceID, rep)
	if err != nil {
		return nil, err
	}
	return rjobs.Params{
		"run":     report.RunID,
		"space":   report.SpaceID,
		"dry_run": report.DryRun,
		"spaces":  report.Spaces,
		"added":   report.Added,
		"updated": report.Updated,
		"deleted": report.Deleted,
		// the spaces left for the next run, named so that a run can be retried on
		// exactly the ones it held back.
		"skipped_spaces": report.SkippedSpaces,
		"failed":         report.Failed,
	}, nil
}
