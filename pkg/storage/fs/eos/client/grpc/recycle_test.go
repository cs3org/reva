package eosgrpc

import (
	"context"
	"strconv"
	"syscall"
	"testing"
	"time"

	erpc "github.com/cern-eos/go-eosgrpc"
	"github.com/cs3org/reva/v3/pkg/errtypes"
	eosclient "github.com/cs3org/reva/v3/pkg/storage/fs/eos/client"
	"google.golang.org/grpc"
)

// execClient keeps the request of Exec, and answers with resp.
type execClient struct {
	erpc.EosClient
	req  *erpc.NSRequest
	resp *erpc.NSResponse
}

func (c *execClient) Exec(ctx context.Context, in *erpc.NSRequest, opts ...grpc.CallOption) (*erpc.NSResponse, error) {
	c.req = in
	return c.resp, nil
}

func TestRestoreDeletedEntryReportsACollision(t *testing.T) {
	cl := &execClient{resp: &erpc.NSResponse{Recycle: &erpc.NSResponse_RecycleResponse{Code: int64(syscall.EEXIST)}}}
	c := &Client{opt: &Options{}, cl: cl}

	err := c.RestoreDeletedEntry(context.Background(), eosclient.Authorization{}, "1a2b3c", false)

	if _, ok := err.(errtypes.IsAlreadyExists); !ok {
		t.Errorf("got error %v, want AlreadyExists", err)
	}
	if cl.req.GetRecycle().GetRestore().GetForceOrigName() {
		t.Error("got a forced restore, want a normal one")
	}
}

func TestRestoreDeletedEntryReportsAnEOSError(t *testing.T) {
	cl := &execClient{resp: &erpc.NSResponse{Recycle: &erpc.NSResponse_RecycleResponse{Code: int64(syscall.EPERM), Msg: "error: not allowed"}}}
	c := &Client{opt: &Options{}, cl: cl}

	if err := c.RestoreDeletedEntry(context.Background(), eosclient.Authorization{}, "1a2b3c", false); err == nil {
		t.Error("got no error, want the error of EOS")
	}
}

func TestRestoreDeletedEntryForcesTheOriginalName(t *testing.T) {
	cl := &execClient{resp: &erpc.NSResponse{}}
	c := &Client{opt: &Options{}, cl: cl}

	if err := c.RestoreDeletedEntry(context.Background(), eosclient.Authorization{}, "1a2b3c", true); err != nil {
		t.Fatal(err)
	}
	if restore := cl.req.GetRecycle().GetRestore(); restore.GetKey() != "1a2b3c" || !restore.GetForceOrigName() {
		t.Errorf("got restore %v, want key 1a2b3c with ForceOrigName", restore)
	}
}

// purgeClient keeps the purges of Exec, and answers with the code of each date.
type purgeClient struct {
	erpc.EosClient
	purges []*erpc.RecycleProto_PurgeProto
	codes  map[string]int64
}

func (c *purgeClient) Exec(ctx context.Context, in *erpc.NSRequest, opts ...grpc.CallOption) (*erpc.NSResponse, error) {
	p := in.GetRecycle().GetPurge()
	c.purges = append(c.purges, p)
	return &erpc.NSResponse{Recycle: &erpc.NSResponse_RecycleResponse{Code: c.codes[p.GetDate()]}}, nil
}

func TestPurgeDeletedEntriesEmptiesTheBinByYear(t *testing.T) {
	year := time.Now().Year()
	lastYear := strconv.Itoa(year - 1)
	cl := &purgeClient{codes: map[string]int64{lastYear: int64(syscall.ENOENT)}}
	c := &Client{opt: &Options{}, cl: cl}

	if err := c.PurgeDeletedEntries(context.Background(), "rid1", eosclient.Authorization{}, nil); err != nil {
		t.Fatalf("got error %v, want none for a year with no deletes", err)
	}
	if len(cl.purges) != 2 {
		t.Fatalf("got %d purges, want 2", len(cl.purges))
	}
	for i, date := range []string{strconv.Itoa(year), lastYear} {
		p := cl.purges[i]
		if p.GetDate() != date || p.GetKey() != "" || p.GetType() != erpc.RecycleProto_RID || p.GetRecycleId() != "rid1" {
			t.Errorf("got purge %v, want date %s of recycle id rid1", p, date)
		}
	}
}

func TestPurgeDeletedEntriesReportsAnEOSError(t *testing.T) {
	cl := &purgeClient{codes: map[string]int64{"": int64(syscall.EPERM), strconv.Itoa(time.Now().Year()): int64(syscall.EPERM)}}
	c := &Client{opt: &Options{}, cl: cl}

	if err := c.PurgeDeletedEntries(context.Background(), "", eosclient.Authorization{}, nil); err == nil {
		t.Error("got no error for the bin, want the error of EOS")
	}
	if err := c.PurgeDeletedEntries(context.Background(), "", eosclient.Authorization{}, []string{"1a2b3c"}); err == nil {
		t.Error("got no error for the key, want the error of EOS")
	}
}
