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

package eos

import (
	"testing"

	eosclient "github.com/cs3org/reva/v3/pkg/storage/fs/eos/client"
)

func TestReconcileDereferencedSymlink(t *testing.T) {
	tests := map[string]struct {
		requested string
		fi        *eosclient.FileInfo
		wantIsDir bool
		wantFile  string
		wantTgt   string
	}{
		"dereferenced symlink to a directory": {
			requested: "/eos/user/l/lopresti/symlink",
			fi: &eosclient.FileInfo{
				IsDir: true,
				File:  "/eos/user/l/lopresti/Corner cases",
				Inode: 123,
			},
			wantIsDir: false,
			wantFile:  "/eos/user/l/lopresti/symlink",
			wantTgt:   "/eos/user/l/lopresti/Corner cases",
		},
		"plain directory, path matches": {
			requested: "/eos/user/l/lopresti/folder",
			fi: &eosclient.FileInfo{
				IsDir: true,
				File:  "/eos/user/l/lopresti/folder",
			},
			wantIsDir: true,
			wantFile:  "/eos/user/l/lopresti/folder",
		},
		"plain file, never a candidate": {
			requested: "/eos/user/l/lopresti/file.txt",
			fi: &eosclient.FileInfo{
				IsDir: false,
				File:  "/eos/user/l/lopresti/file.txt",
			},
			wantIsDir: false,
			wantFile:  "/eos/user/l/lopresti/file.txt",
		},
		"symlink to a file, already reported correctly": {
			requested: "/eos/user/l/lopresti/link.txt",
			fi: &eosclient.FileInfo{
				IsDir:      false,
				File:       "/eos/user/l/lopresti/link.txt",
				LinkTarget: "target.txt",
			},
			wantIsDir: false,
			wantFile:  "/eos/user/l/lopresti/link.txt",
			wantTgt:   "target.txt",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := reconcileDereferencedSymlink(tt.requested, tt.fi)
			if got.File != tt.wantFile {
				t.Errorf("File = %q, want %q", got.File, tt.wantFile)
			}
			if got.LinkTarget != tt.wantTgt {
				t.Errorf("LinkTarget = %q, want %q", got.LinkTarget, tt.wantTgt)
			}
			if got.IsDir != tt.wantIsDir {
				t.Errorf("IsDir = %v, want %v", got.IsDir, tt.wantIsDir)
			}
		})
	}
}
