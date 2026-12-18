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

package ocmproviderauthorizer

import (
	"bytes"
	"context"
	"errors"
	"testing"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/provider"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

type failingAuthorizer struct {
	provider.Authorizer
	err error
}

func (a failingAuthorizer) GetInfoByDomain(context.Context, string) (*ocmprovider.ProviderInfo, error) {
	return nil, a.err
}

func TestGetInfoByDomainRedactsPeerError(t *testing.T) {
	var logs bytes.Buffer
	logger := zerolog.New(&logs)
	ctx := appctx.WithLogger(t.Context(), &logger)
	peerErr := errors.New("peer discovery transport failure")
	s := service{pa: failingAuthorizer{err: peerErr}}

	res, err := s.GetInfoByDomain(ctx, &ocmprovider.GetInfoByDomainRequest{Domain: "peer.example"})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
	require.Equal(t, "error getting provider info", res.GetStatus().GetMessage())
	require.Contains(t, logs.String(), peerErr.Error())
}
