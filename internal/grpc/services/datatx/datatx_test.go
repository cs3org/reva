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

package datatx

import (
	"bytes"
	"context"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	datatx "github.com/cs3org/go-cs3apis/cs3/tx/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	txdriver "github.com/cs3org/reva/v3/pkg/datatx"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

type transferDriver struct {
	txdriver.Manager
	txdriver.Repository
}

func (transferDriver) CreateTransfer(context.Context, string, string) (*datatx.TxInfo, error) {
	return &datatx.TxInfo{Id: &datatx.TxId{OpaqueId: "job-1"}}, nil
}

func (transferDriver) StoreTransfer(*txdriver.Transfer) error { return nil }

func TestCreateTransferLog(t *testing.T) {
	var logs bytes.Buffer
	logger := zerolog.New(&logs)
	ctx := appctx.ContextSetUser(appctx.WithLogger(t.Context(), &logger), &userpb.User{})
	s := service{txManager: transferDriver{}, storageDriver: transferDriver{}}
	_, err := s.CreateTransfer(ctx, &datatx.CreateTransferRequest{
		ShareId:       &ocm.ShareId{OpaqueId: "share-1"},
		DestTargetUri: "https://dest.example/path?token=test-value",
	})
	require.NoError(t, err)
	require.Contains(t, logs.String(), `"level":"debug"`)
	require.Contains(t, logs.String(), `"transfer_id":"job-1"`)
	require.Contains(t, logs.String(), `"share_id":"share-1"`)
	require.NotContains(t, logs.String(), "dest.example")
	require.NotContains(t, logs.String(), "test-value")
}
