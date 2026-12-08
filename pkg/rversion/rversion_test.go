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

package rversion

import "testing"

func TestSemver(t *testing.T) {
	tests := map[string][3]int{
		"3.16.0":               {3, 16, 0},
		"v3.16.0":              {3, 16, 0},
		"v3.16.0-8-gadefca885": {3, 16, 0},
		"":                     {3, 0, 0},
		"adefca885":            {3, 0, 0},
		"v3.16":                {3, 0, 0},
	}
	for in, want := range tests {
		Version = in
		major, minor, micro := Semver()
		if got := [3]int{major, minor, micro}; got != want {
			t.Errorf("Semver() with Version %q = %v, want %v", in, got, want)
		}
	}
	Version = ""
}
