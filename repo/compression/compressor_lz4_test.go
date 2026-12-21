package compression

import (
	"bytes"
	"encoding/hex"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLegacyBlinkDiskLZ4(t *testing.T) {
	// Captured with BlinkDisk Core 455a13e1, including Kopia's 4-byte compression header.
	frame, err := hex.DecodeString("0000140004224d186470b937000000ff0b426c696e6b4469736b206c656761637920736e617073686f740a1a00ffffffffffff47006606e06761637920736e617073686f740a00000000da2bf818")
	require.NoError(t, err)
	want := bytes.Repeat([]byte("BlinkDisk legacy snapshot\n"), 64)

	var out bytes.Buffer
	require.NoError(t, DecompressByHeader(&out, bytes.NewReader(frame)))
	require.Equal(t, want, out.Bytes())

	out.Reset()
	require.NoError(t, ByName["lz4"].Decompress(&out, bytes.NewReader(frame), true))
	require.Equal(t, want, out.Bytes())
	require.True(t, IsSupported("lz4"))
	require.True(t, IsDeprecated["lz4"])

	for size := range len(frame) {
		require.Error(t, DecompressByHeader(io.Discard, bytes.NewReader(frame[:size])), "truncated at byte %d", size)
	}

	frame[len(frame)-1] ^= 1
	require.Error(t, DecompressByHeader(io.Discard, bytes.NewReader(frame)))
}
