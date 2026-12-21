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

import "testing"

func TestSQLiteDSN(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "labels.db", "labels.db"},
		{"busy timeout", "labels.db?_busy_timeout=12000", "labels.db?_pragma=busy_timeout%2812000%29"},
		{"foreign keys and journal", "labels.db?_foreign_keys=on&_journal_mode=WAL", "labels.db?_pragma=foreign_keys%28on%29&_pragma=journal_mode%28WAL%29"},
		{"short aliases", "labels.db?_fk=on&_journal=WAL", "labels.db?_pragma=foreign_keys%28on%29&_pragma=journal_mode%28WAL%29"},
		{"query only", "labels.db?_query_only=1", "labels.db?_pragma=query_only%281%29"},
		{"existing pragma kept", "labels.db?_pragma=foreign_keys(1)&_busy_timeout=5000", "labels.db?_pragma=foreign_keys%281%29&_pragma=busy_timeout%285000%29"},
		{"native options unchanged", "file::memory:?cache=shared&_txlock=immediate", "file::memory:?cache=shared&_txlock=immediate"},
		{"memory mode unchanged", "labels.db?mode=memory", "labels.db?mode=memory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SQLiteDSN(tt.in); got != tt.want {
				t.Errorf("SQLiteDSN(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
