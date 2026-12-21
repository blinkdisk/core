package object

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/repo/content"
)

type reuseReader struct {
	lookupErr error
	deleted   bool
	reads     int
}

func (r *reuseReader) ContentInfo(_ context.Context, id content.ID) (content.Info, error) {
	return content.Info{ContentID: id, Deleted: r.deleted}, r.lookupErr
}

func (r *reuseReader) GetContent(context.Context, content.ID) ([]byte, error) {
	r.reads++
	return nil, errSomeError
}

func TestCanReuse(t *testing.T) {
	t.Parallel()

	id, err := content.IDFromHash("", make([]byte, 16))
	require.NoError(t, err)
	oid := DirectObjectID(id)

	for _, tc := range []struct {
		name    string
		reader  reuseReader
		want    bool
		wantErr error
	}{
		{"present", reuseReader{}, true, nil},
		{"missing", reuseReader{lookupErr: content.ErrContentNotFound}, false, nil},
		{"marked for deletion", reuseReader{deleted: true}, false, nil},
		{"lookup failed", reuseReader{lookupErr: errSomeError}, false, errSomeError},
		{"cancelled", reuseReader{lookupErr: context.Canceled}, false, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := CanReuse(t.Context(), &tc.reader, oid)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.want, got)
			require.Zero(t, tc.reader.reads, "the check must not download file data")
		})
	}

	r := &reuseReader{}
	canReuse, err := CanReuse(t.Context(), r, indirectObjectID(oid))
	require.ErrorIs(t, err, errSomeError, "errors reading the chunk list must be propagated")
	require.False(t, canReuse)
	require.Equal(t, 1, r.reads)
}
