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

package rjobs

import (
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/robfig/cron/v3"
)

// Schedule is a parsed periodic schedule. It only needs to answer one
// question: given the previous fire time, when is the next one due.
type Schedule struct {
	spec     string
	interval time.Duration
	cron     cron.Schedule
}

// well-known aliases. These cover the cadence of maintenance-style jobs.
// They count from the first registration, so a job that must run at a time
// of day uses a cron expression.
var aliases = map[string]time.Duration{
	"@hourly": time.Hour,
	"@daily":  24 * time.Hour,
	"@weekly": 7 * 24 * time.Hour,
}

// The cron descriptors (@daily, @midnight, ...) are left out, because @daily
// already means an interval here.
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ParseSchedule parses a schedule spec. The supported grammar is:
//
//	@every <duration>   e.g. "@every 5m", "@every 1h30m"
//	@hourly             every hour
//	@daily              every 24 hours
//	@weekly             every 7 days
//	<cron expression>   five fields, e.g. "5 0 * * *" (00:05 every day)
//
// <duration> is anything accepted by time.ParseDuration. A cron expression
// uses the local time of the host, unless it starts with CRON_TZ=<zone>.
func ParseSchedule(spec string) (Schedule, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return Schedule{}, errors.New("rjobs: empty schedule")
	}

	if d, ok := aliases[spec]; ok {
		return Schedule{spec: spec, interval: d}, nil
	}

	if rest, ok := strings.CutPrefix(spec, "@every "); ok {
		d, err := time.ParseDuration(strings.TrimSpace(rest))
		if err != nil {
			return Schedule{}, errors.Wrapf(err, "rjobs: invalid duration in schedule %q", spec)
		}
		if d <= 0 {
			return Schedule{}, errors.Errorf("rjobs: schedule interval must be positive, got %q", spec)
		}
		return Schedule{spec: spec, interval: d}, nil
	}

	// cron panics on a zone prefix without an expression after it.
	if (strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=")) && !strings.Contains(spec, " ") {
		return Schedule{}, errors.Errorf("rjobs: schedule %q has no cron expression", spec)
	}
	c, err := cronParser.Parse(spec)
	if err != nil {
		return Schedule{}, errors.Wrapf(err, "rjobs: unsupported schedule %q", spec)
	}
	// Refuse a date that never comes (e.g. 30 February), because cron then
	// gives the zero time and the scheduler loops forever to find a fire time
	// after now.
	if c.Next(time.Now()).IsZero() {
		return Schedule{}, errors.Errorf("rjobs: schedule %q never fires", spec)
	}
	return Schedule{spec: spec, cron: c}, nil
}

// Interval returns the interval of an interval spec, or zero for a cron
// expression.
func (s Schedule) Interval() time.Duration {
	return s.interval
}

// String returns the spec the schedule was parsed from.
func (s Schedule) String() string {
	return s.spec
}

// Next returns the next fire time after prev.
func (s Schedule) Next(prev time.Time) time.Time {
	if s.cron != nil {
		// Without CRON_TZ, cron uses the location of prev, not of the host.
		return s.cron.Next(prev.In(time.Local))
	}
	return prev.Add(s.interval)
}
