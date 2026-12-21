package bdc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/gather"
	"github.com/kopia/kopia/repo/blob"
)

func TestCloudBlinkZeroOffsetAndSize(t *testing.T) {
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			assert.Equal(t, "bytes=0-1", r.Header.Get("Range"))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("ab"))
		case http.MethodPut:
			assert.EqualValues(t, 0, r.ContentLength)
			assert.Empty(t, r.TransferEncoding)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	t.Cleanup(objects.Close)

	// CloudBlink needs these values to sign the same range and length sent over HTTP.
	var zero int64
	st := mockServer(t, func(req Request) Response {
		switch req.Type {
		case msgTypeGetBlob:
			assert.Equal(t, &zero, req.Offset)
			assert.EqualValues(t, 2, req.Length)
			assert.Nil(t, req.Size)
		case msgTypePutBlob:
			assert.Equal(t, &zero, req.Size)
			assert.Nil(t, req.Offset)
		default:
			t.Errorf("unexpected request %s", req.Type)
		}

		return Response{URL: objects.URL}
	})

	var data gather.WriteBuffer
	defer data.Close()

	require.NoError(t, st.GetBlob(t.Context(), "sample", 0, 2, &data))
	require.Equal(t, []byte("ab"), data.ToByteSlice())
	require.NoError(t, st.PutBlob(t.Context(), "empty", gather.FromSlice(nil), blob.PutOptions{}))
}
