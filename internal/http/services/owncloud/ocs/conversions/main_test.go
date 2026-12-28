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

package conversions

import "testing"

func TestTimestampToExpirationPreservesMinutes(t *testing.T) {
	stamp, err := ParseTimestamp("2030-03-17T14:37:12+0100")
	if err != nil {
		t.Fatal(err)
	}
	const want = "2030-03-17 13:37:12"
	if got := timestampToExpiration(stamp); got != want {
		t.Errorf("expiration = %q, want %q", got, want)
	}
}
