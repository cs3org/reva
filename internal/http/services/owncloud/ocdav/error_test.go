// Copyright 2018-2024 CERN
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

package ocdav

import (
	"net/http"
	"net/http/httptest"
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/rs/zerolog"
)

func TestHandleErrorStatus(t *testing.T) {
	tests := []struct {
		name string
		code rpc.Code
		want int
	}{
		{"not found", rpc.Code_CODE_NOT_FOUND, http.StatusNotFound},
		{"permission denied", rpc.Code_CODE_PERMISSION_DENIED, http.StatusForbidden},
		{"failed precondition", rpc.Code_CODE_FAILED_PRECONDITION, http.StatusConflict},
		{"already exists", rpc.Code_CODE_ALREADY_EXISTS, http.StatusConflict},
		{"unmapped", rpc.Code_CODE_INTERNAL, http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := zerolog.Nop()
			rec := httptest.NewRecorder()

			HandleErrorStatus(&log, rec, &rpc.Status{Code: tt.code})

			if rec.Code != tt.want {
				t.Errorf("got status %d, want %d", rec.Code, tt.want)
			}
		})
	}
}
