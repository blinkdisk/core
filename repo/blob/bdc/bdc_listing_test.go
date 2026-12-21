package bdc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/gather"
	"github.com/kopia/kopia/repo/blob"
)

func mockServer(t *testing.T, reply func(Request) Response) blob.Storage {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		for {
			var req Request
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			resp := reply(req)
			resp.ResponseID = req.RequestID
			if err := conn.WriteJSON(resp); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	s, err := New(t.Context(), &Options{URL: "ws" + strings.TrimPrefix(srv.URL, "http"), Token: "example"}, false)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close(context.Background()) })
	return s
}

func TestMaintenanceRequiresCompletePages(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second Response
		strict        bool
		fail          bool
		count         int
	}{
		{"old server allows regular reads", Response{Blobs: []BlobInfo{{Key: "xn0_a"}}}, Response{}, false, false, 1},
		{"old server cannot confirm maintenance", Response{}, Response{}, true, true, 0},
		{"ambiguous full page", Response{Blobs: make([]BlobInfo, 1000)}, Response{}, false, true, 0},
		{"exactly one verified full page", Response{ListingVersion: 2, Blobs: make([]BlobInfo, 1000)}, Response{}, true, false, 1000},
		{"complete", Response{ListingVersion: 2, Blobs: make([]BlobInfo, 1000), NextMarker: "vlt/xn0_a"}, Response{ListingVersion: 2, Blobs: []BlobInfo{{Key: "xn0_b"}}}, true, false, 1001},
		{"server changed during maintenance", Response{ListingVersion: 2, NextMarker: "vlt/xn0_a"}, Response{}, true, true, 0},
		{"repeated marker", Response{ListingVersion: 2, NextMarker: "vlt/xn0_a"}, Response{ListingVersion: 2, NextMarker: "vlt/xn0_a"}, true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mockServer(t, func(req Request) Response {
				if req.Marker == "" {
					return tc.first
				}
				if req.Marker != "vlt/xn0_a" {
					t.Errorf("wrong marker %q", req.Marker)
				}
				return tc.second
			})
			ctx := t.Context()
			if tc.strict {
				ctx = RequireCompleteListing(ctx)
			}
			all, err := blob.ListAllBlobs(ctx, s, "xn0_")
			if tc.fail {
				require.ErrorIs(t, err, ErrUnverifiedListing)
			} else {
				require.NoError(t, err)
				require.Len(t, all, tc.count)
			}
		})
	}
}

func TestFullStorageIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	st := mockServer(t, func(Request) Response {
		calls.Add(1)
		return Response{Error: "STORAGE_FULL"}
	})
	err := st.PutBlob(t.Context(), "claim", gather.FromSlice([]byte{1}), blob.PutOptions{})
	require.ErrorIs(t, err, blob.ErrStorageFull)
	require.EqualValues(t, 1, calls.Load())
}
