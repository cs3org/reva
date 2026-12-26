// Copyright 2018-2024 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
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

package ocmd

import (
	"strings"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
)

func TestTrimOCMScheme(t *testing.T) {
	cases := map[string]string{
		"host.docker":         "host.docker",
		"https://host.docker": "host.docker",
		"http://host.docker":  "host.docker",
		"":                    "",
	}
	for in, want := range cases {
		if got := TrimOCMScheme(in); got != want {
			t.Errorf("TrimOCMScheme(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOCMAddressRoundTrip(t *testing.T) {
	for _, opaque := range []string{"Marie", "Marie@peer:443", "Marie@Peer:443@peer:443", "Marie@https://peer:443", "e\u0301 ", strings.Repeat("界", 246)} {
		id := &userpb.UserId{OpaqueId: opaque, Idp: "Peer:443"}
		addr := FormatOCMUser(id)
		if addr != opaque+"@peer:443" {
			t.Errorf("address = %q for opaque ID %q", addr, opaque)
		}
		got, err := GetUserIdFromOCMAddress(addr)
		if err != nil || got.OpaqueId != opaque || got.Idp != "peer:443" {
			t.Errorf("%q: got %v, %v", addr, got, err)
		}
	}
}
