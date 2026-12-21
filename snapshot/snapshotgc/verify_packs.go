package snapshotgc

import (
	"context"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/object"
)

// VerifyReferencesAndPacks also checks that the packs named by the index
// exist in storage. Use this for handoffs and recovery, where an index
// entry alone cannot establish that a failed restore was repaired.
func VerifyReferencesAndPacks(ctx context.Context, dr repo.DirectRepository) error {
	packs, err := blob.ReadBlobMap(ctx, dr.BlobReader())
	if err != nil {
		return errors.Wrap(err, "listing packs for verification")
	}
	return VerifyReferences(ctx, packVerifier{dr, packs})
}

type packVerifier struct {
	repo.DirectRepository
	packs map[blob.ID]blob.Metadata
}

func (v packVerifier) VerifyObject(ctx context.Context, oid object.ID) ([]content.ID, error) {
	ids, err := v.DirectRepository.VerifyObject(ctx, oid)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		info, err := v.ContentInfo(ctx, id)
		if err != nil {
			return nil, err
		}
		end := int64(info.PackOffset) + int64(info.PackedLength)
		if md, ok := v.packs[info.PackBlobID]; ok && md.Length >= end {
			continue
		}
		// A backup can finish after the listing. Check storage directly
		// before treating a newly published pack as missing.
		md, err := v.BlobReader().GetMetadata(ctx, info.PackBlobID)
		if err != nil {
			return nil, errors.Wrap(err, "checking referenced pack")
		}
		if md.Length < end {
			return nil, errors.Wrap(content.ErrContentNotFound, "referenced data extends past end of pack")
		}
	}
	return ids, nil
}
