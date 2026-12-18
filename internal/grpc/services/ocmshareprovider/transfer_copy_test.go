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

package ocmshareprovider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/cs3org/reva/v3/pkg/appctx"
	"github.com/cs3org/reva/v3/pkg/ocm/embedded"
	"github.com/cs3org/reva/v3/pkg/share/manager/sql/model"
	"golang.org/x/net/webdav"
)

type transferTransport func(*http.Request) (*http.Response, error)

func (f transferTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Both clients in the production driver use the default transport. Keep
// this test serial and serve the source and WebDAV requests without sockets.
func TestEmbeddedCopyPastDeadline(t *testing.T) {
	h := newTransferFixture(t)
	const content = "one nonempty embedded file\n"
	var reads, writes, starts atomic.Int32
	dir := t.TempDir()
	dav := &webdav.Handler{FileSystem: webdav.Dir(dir), LockSystem: webdav.NewMemLS()}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = transferTransport(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		w := httptest.NewRecorder()
		switch r.URL.Host {
		case "source.example":
			if r.Method != "GET" || r.URL.Path != "/input" {
				return nil, errors.New("unexpected source request")
			}
			reads.Add(1)
			_, _ = w.WriteString(content)
		case "dest.example":
			if r.Method == "PUT" {
				writes.Add(1)
			}
			dav.ServeHTTP(w, r)
		default:
			return nil, errors.New("unexpected destination")
		}
		return w.Result(), nil
	})
	payload := fmt.Sprintf(`{"@graph":[{"@id":"f","@type":"File","url":"https://source.example/input","name":"output.txt","contentSize":"%d"}]}`, len(content))
	res := h.db.Exec("UPDATE ocm_received_share_protocols SET payload=? WHERE ocm_received_share_id=? AND payload IS NOT NULL", payload, h.id.OpaqueId)
	if res.Error != nil || res.RowsAffected != 1 {
		t.Fatalf("payload: %v, rows %d", res.Error, res.RowsAffected)
	}
	driver, err := embedded.New(h.ctx, map[string]any{"webdav_url": "https://dest.example", "embedded_transfer_retries": 1, "embedded_transfer_timeout": 5})
	if err != nil {
		t.Fatal(err)
	}
	actual := make(chan error, 1)
	h.svc.transferrer = recordingDriver{driver, &starts, actual}
	h.svc.transfers.writeTimeout = 100 * time.Millisecond
	first := make(chan struct{})
	probe := &completionProbe{Repository: h.svc.repo, before: func(ctx context.Context, n int32) error {
		if n == 1 {
			<-ctx.Done()
			close(first)
			return ctx.Err()
		}
		return nil
	}}
	h.svc.repo = probe
	ctx, cancel := context.WithCancel(appctx.ContextSetToken(h.ctx, "test-only"))
	defer cancel()
	if st := h.accept(ctx, h.id); st.Code != rpc.Code_CODE_OK {
		t.Fatal(st)
	}
	cancel()
	if err := transferWait(t, actual); err != nil {
		t.Fatal(err)
	}
	transferWait(t, first)
	if err := h.svc.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "dest", "output.txt"))
	row := h.row(t)
	if err != nil || string(data) != content || starts.Load() != 1 || reads.Load() != 1 || writes.Load() != 1 || probe.writes.Load() != 2 ||
		row.State != model.OcmShareStateAccepted || row.TransferAttempt != nil || row.TransferGeneration != 1 || h.notices.Load() != 1 {
		t.Fatalf("err=%v bytes=%d starts=%d GET=%d PUT=%d metadata=%d state=%v notices=%d", err, len(data), starts.Load(), reads.Load(), writes.Load(), probe.writes.Load(), row.State, h.notices.Load())
	}
	t.Logf("bytes=%d starts=1 GET=1 PUT=1 metadata attempts=2 acceptance handoffs=1", len(data))
}

type recordingDriver struct {
	driver embedded.Transferrer
	starts *atomic.Int32
	actual chan error
}

func (d recordingDriver) Process(ctx context.Context, payload, dest string, done func(error)) error {
	d.starts.Add(1)
	return d.driver.Process(ctx, payload, dest, func(err error) {
		d.actual <- err
		done(err)
		done(err)
	})
}
