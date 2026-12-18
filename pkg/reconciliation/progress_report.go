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

import "github.com/cs3org/reva/v3/pkg/rjobs"

// nestProgress makes done/total/unit the main line of p, and keeps the
// progress p had in the details, under prefix. p must have details.
func nestProgress(p rjobs.Progress, prefix string, done, total int, unit string) rjobs.Progress {
	p.Details[prefix+"_done"], p.Details[prefix+"_total"], p.Details[prefix+"_unit"] = int(p.Done), int(p.Total), p.Unit
	p.Done, p.Total, p.Unit = int64(done), int64(total), unit
	return p
}

func (r *ExpiredReport) progress(rep rjobs.Reporter, done int) {
	rep.Report(rjobs.Progress{Phase: "remove", Done: int64(done), Total: int64(r.Expired), Unit: "shares", Details: r.details()})
}

func (r *ExpiredReport) details() rjobs.Params {
	return rjobs.Params{
		"removed": len(r.Removed),
		"failed":  r.Failed,
	}
}

// progress reports the items checked so far, with the totals of the report.
func (r *OrphanReport) progress(rep rjobs.Reporter, batchDone, batchTotal, listed int) {
	d := r.details()
	// with more than one batch, the items listed so far are not all the items.
	if r.batches > 1 {
		d["checked"] = r.Checked
		p := rjobs.Progress{Phase: "check", Done: int64(batchDone), Total: int64(batchTotal), Unit: "items", Details: d}
		rep.Report(nestProgress(p, "batch", r.batchesDone, r.batches, "batches"))
		return
	}
	rep.Report(rjobs.Progress{Phase: "check", Done: int64(r.Checked), Total: int64(listed), Unit: "items", Details: d})
}

func (r *OrphanReport) details() rjobs.Params {
	return rjobs.Params{
		"orphaned": len(r.Orphaned),
		"skipped":  r.Skipped,
		"blocked":  r.Blocked,
		"failed":   r.Failed,
	}
}

// progress reports the run in phase, with the totals so far.
func (r *ShallowReport) progress(rep rjobs.Reporter, phase string, done, total int, unit string) {
	p := rjobs.Progress{Phase: phase, Done: int64(done), Total: int64(total), Unit: unit, Details: r.details()}
	// with more than one batch, the counts of one batch say little about the run.
	if r.totalNrOfBatches > 1 {
		p = nestProgress(p, "batch", r.batchesDone, r.totalNrOfBatches, "batches")
	}
	rep.Report(p)
}

func (r *ShallowReport) details() rjobs.Params {
	return rjobs.Params{
		"checked":        r.Checked,
		"expired":        r.Expired,
		"covered":        r.Covered,
		"conflicting":    r.Conflicting,
		"written":        len(r.Written),
		"removed":        len(r.Removed),
		"skipped":        r.Skipped,
		"skipped_spaces": len(r.SkippedSpaces),
		"failed":         r.Failed,
		"batch":          r.batch,
		"batches":        r.totalNrOfBatches,
	}
}

// progress reports the run, with the totals so far.
func (r *DeepReport) progress(rep rjobs.Reporter, done, total int) {
	rep.Report(rjobs.Progress{Phase: "reconcile", Done: int64(done), Total: int64(total), Unit: "spaces", Details: r.details()})
}

func (r *DeepReport) details() rjobs.Params {
	return rjobs.Params{
		"added":          r.Added,
		"updated":        r.Updated,
		"deleted":        r.Deleted,
		"skipped_spaces": len(r.SkippedSpaces),
		"skipped_nodes":  r.SkippedNodes,
		"failed":         r.Failed,
	}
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
	p.Details = r.report.details()
	if r.all {
		p.Details["space"], p.Details["space_phase"] = r.space, p.Phase
		p = nestProgress(p, "space", r.done, 0, "spaces")
		p.Phase = "reconcile"
	}
	r.rep.Report(p)
}
