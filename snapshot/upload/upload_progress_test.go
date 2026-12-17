package upload

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCountingUploadProgressConcurrentReset(t *testing.T) {
	var p CountingUploadProgress
	var wg sync.WaitGroup

	wg.Go(func() {
		for range 100 {
			_ = p.Snapshot()
		}
	})

	for range 100 {
		p.StartedDirectory("source")
		p.HashedBytes(1)
		p.UploadStarted()
	}

	wg.Wait()
	require.Equal(t, Counters{}, p.Snapshot())
}
