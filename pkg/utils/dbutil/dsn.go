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
	"fmt"
	"strings"
)

// PostgresDSN builds a libpq keyword/value string with every value escaped.
// The values used to be interpolated with Sprintf, so a password that starts
// with a single quote, contains a space or a backslash produced a malformed or
// misparsed DSN. Keeping the keyword form also keeps a unix-socket host such as
// /var/run/postgresql working.
func PostgresDSN(host string, port int, user, password, dbname string) string {
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
		quoteDSNValue(host), port, quoteDSNValue(user), quoteDSNValue(password), quoteDSNValue(dbname))
}

// quoteDSNValue applies the libpq conninfo quoting rules: a value that is empty
// or contains a space, a single quote or a backslash is single-quoted, with the
// quote and the backslash escaped inside the quotes.
func quoteDSNValue(v string) string {
	if v == "" {
		return "''"
	}
	if !strings.ContainsAny(v, " '\\\t\n\r") {
		return v
	}
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `'`, `\'`)
	return "'" + v + "'"
}
