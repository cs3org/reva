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

func TestOCMUser(t *testing.T) {
	for _, tc := range []struct{ address, opaque, host string }{
		{"marie@cernbox2.docker", "marie", "cernbox2.docker"},
		{"alex@peer@peer", "alex@peer", "peer"},
		{"alex@peer@peer@peer", "alex@peer@peer", "peer"},
		{"Alex@Else@PEER:8443", "Alex@Else", "peer:8443"},
		{"alex@https://peer@peer", "alex@https://peer", "peer"},
		{"alex@https://Issuer@https://PEER:8443", "alex@https://Issuer", "peer:8443"},
		{"id@http://host.docker", "id", "host.docker"},
	} {
		id, err := GetUserIdFromOCMAddress(tc.address)
		if err != nil || id.GetOpaqueId() != tc.opaque || id.GetIdp() != tc.host {
			t.Errorf("parse %q = %v, %v", tc.address, id, err)
		} else if got := FormatOCMUser(id); got != tc.opaque+"@"+tc.host {
			t.Errorf("format %q = %q", tc.address, got)
		}
	}
	for _, addr := range []string{"no-at-sign", "@peer", "a@", "a@peer/path", "a@https://", "a@https://http://peer"} {
		if _, err := GetUserIdFromOCMAddress(addr); err == nil {
			t.Errorf("accepted %q", addr)
		}
	}
}

func TestCanonicalizeRemoteUserID(t *testing.T) {
	id := &userpb.UserId{OpaqueId: "Alex@https://Peer:8443", Idp: "https://PEER:8443"}
	if got := FormatOCMUser(id); got != "Alex@https://Peer:8443@peer:8443" {
		t.Errorf("formatted user = %q", got)
	}
	if err := CanonicalizeRemoteUserID(id); err != nil {
		t.Fatal(err)
	}
	if id.OpaqueId != "Alex@https://Peer:8443" || id.Idp != "peer:8443" {
		t.Errorf("canonicalized user = %v", id)
	}
}

func TestInvalidOCMUser(t *testing.T) {
	for _, id := range []*userpb.UserId{
		nil,
		{OpaqueId: "alex"},
		{Idp: "peer"},
		{OpaqueId: "alex", Idp: "other@peer"},
		{OpaqueId: " @https://PEER@peer", Idp: "peer"},
		{OpaqueId: "\xff", Idp: "peer"},
	} {
		if CanonicalizeRemoteUserID(id) == nil || FormatOCMUser(id) != "" {
			t.Errorf("accepted invalid user %v", id)
		}
	}
}
