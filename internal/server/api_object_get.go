package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/snapshotgc"
)

// ServeContent doesn't return read errors. Keep storage failures separate
// from a disconnected client, a rejected range or an ordinary end of file.
type objectDownload struct {
	io.ReadSeeker
	err error
}

func (d *objectDownload) Read(p []byte) (int, error) {
	n, err := d.ReadSeeker.Read(p)
	d.remember(err)
	return n, err
}

func (d *objectDownload) Seek(offset int64, whence int) (int64, error) {
	n, err := d.ReadSeeker.Seek(offset, whence)
	d.remember(err)
	return n, err
}

func (d *objectDownload) remember(err error) {
	if err != nil && !errors.Is(err, io.EOF) && !snapshotgc.IsMissingReference(d.err) {
		d.err = err
	}
}

func handleObjectGet(ctx context.Context, rc requestContext) {
	oidstr := rc.muxVar("objectID")

	if !requireUIUser(ctx, rc) {
		http.Error(rc.w, "access denied", http.StatusForbidden)
		return
	}

	oid, err := object.ParseID(oidstr)
	if err != nil {
		http.Error(rc.w, "invalid object id", http.StatusBadRequest)
		return
	}

	obj, err := rc.rep.OpenObject(ctx, oid)
	if err != nil {
		// The desktop sets fname for an explicit file or symlink restore.
		// A bare lookup of an unknown ID isn't proof of a broken snapshot.
		missing := errors.Is(err, object.ErrObjectNotFound)
		if !missing || rc.queryParam("fname") != "" {
			rc.reportRestoreError(err, snapshotgc.IsMissingReference(err))
		}
		if missing {
			http.Error(rc.w, "object not found", http.StatusNotFound)
		} else {
			http.Error(rc.w, "unable to open object", http.StatusInternalServerError)
		}
		return
	}
	defer obj.Close() //nolint:errcheck

	if snapshotfs.IsDirectoryID(oid) {
		rc.w.Header().Set("Content-Type", "application/json")
	}

	fname := oid.String()
	if p := rc.queryParam("fname"); p != "" {
		fname = p
		rc.w.Header().Set("Content-Disposition", "attachment; filename=\""+p+"\"")
	}

	mtime := clock.Now()

	if p := rc.queryParam("mtime"); p != "" {
		if m, err := time.Parse(time.RFC3339Nano, p); err == nil {
			mtime = m
		}
	}

	download := &objectDownload{ReadSeeker: obj}
	http.ServeContent(rc.w, rc.req, fname, mtime, download)
	if download.err != nil {
		rc.reportRestoreError(download.err, snapshotgc.IsMissingReference(download.err))
	}
}
