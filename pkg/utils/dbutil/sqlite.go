// Copyright 2018-2025 CERN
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

package dbutil

import (
	"net/url"
	"sort"
	"strings"
)

// mattnPragmas maps the go-sqlite3 DSN options that the pure-Go driver ignores
// to the pragma they set. The pure-Go driver reads only _pragma, _time_format,
// _txlock and vfs, so a db_name written for go-sqlite3 would silently lose
// these settings after the driver swap.
var mattnPragmas = map[string]string{
	"_busy_timeout":             "busy_timeout",
	"_timeout":                  "busy_timeout",
	"_foreign_keys":             "foreign_keys",
	"_fk":                       "foreign_keys",
	"_journal_mode":             "journal_mode",
	"_journal":                  "journal_mode",
	"_query_only":               "query_only",
	"_synchronous":              "synchronous",
	"_sync":                     "synchronous",
	"_cache_size":               "cache_size",
	"_locking_mode":             "locking_mode",
	"_auto_vacuum":              "auto_vacuum",
	"_case_sensitive_like":      "case_sensitive_like",
	"_defer_foreign_keys":       "defer_foreign_keys",
	"_ignore_check_constraints": "ignore_check_constraints",
	"_recursive_triggers":       "recursive_triggers",
	"_secure_delete":            "secure_delete",
	"_writable_schema":          "writable_schema",
}

// SQLiteDSN rewrites the go-sqlite3 options in a SQLite db_name as the _pragma
// parameters the pure-Go driver understands. A db_name without such options is
// returned unchanged, so native parameters (mode, cache, vfs, _txlock,
// _time_format) keep their exact spelling.
func SQLiteDSN(name string) string {
	i := strings.IndexByte(name, '?')
	if i < 0 {
		return name
	}
	q, err := url.ParseQuery(name[i+1:])
	if err != nil {
		return name
	}
	var pragmas []string
	changed := false
	for k, vs := range q {
		pragma, ok := mattnPragmas[k]
		if !ok {
			continue
		}
		changed = true
		for _, v := range vs {
			pragmas = append(pragmas, pragma+"("+v+")")
		}
		q.Del(k)
	}
	if !changed {
		return name
	}
	sort.Strings(pragmas)
	q["_pragma"] = append(q["_pragma"], pragmas...)
	return name[:i] + "?" + q.Encode()
}
