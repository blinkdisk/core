package compression

import (
	"bufio"
	"io"

	"github.com/pierrec/lz4/v4"
	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/iocopy"
)

func init() {
	// BlinkDisk has existing snapshots and active policies that use this format.
	RegisterDeprecatedCompressor("lz4", lz4Compressor{})
}

type lz4Compressor struct{}

func (lz4Compressor) HeaderID() HeaderID {
	return headerLZ4Default
}

func (c lz4Compressor) Compress(output io.Writer, input io.Reader) error {
	if _, err := output.Write(compressionHeader(c.HeaderID())); err != nil {
		return errors.Wrap(err, "unable to write header")
	}

	w := lz4.NewWriter(output)
	if err := iocopy.JustCopy(w, input); err != nil {
		return errors.Wrap(err, "compression error")
	}

	return errors.Wrap(w.Close(), "compression close error")
}

func (c lz4Compressor) Decompress(output io.Writer, input io.Reader, withHeader bool) error {
	if withHeader {
		if err := verifyCompressionHeader(input, compressionHeader(c.HeaderID())); err != nil {
			return err
		}
	}

	// The decoder accepts an empty stream. Even an empty backup has an LZ4 frame.
	r := bufio.NewReader(input)
	if _, err := r.Peek(1); err != nil {
		return errors.Wrap(err, "missing LZ4 frame")
	}

	return errors.Wrap(iocopy.JustCopy(output, lz4.NewReader(r)), "decompression error")
}
