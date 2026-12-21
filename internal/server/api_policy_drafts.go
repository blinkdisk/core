package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/ospath"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
)

var errDraftConflict = errors.New("location already has a backup or draft")

func draftConflictError() *apiError {
	return requestError(serverapi.ErrorDraftConflict, errDraftConflict.Error())
}

func rejectPendingDraft(ctx context.Context, rep repo.Repository, target snapshot.SourceInfo) error {
	pending, err := policy.IsDraftOnly(ctx, rep, target)
	if err != nil {
		return err
	}
	if pending {
		return errDraftConflict
	}

	return nil
}

func draftTarget(rc requestContext) (snapshot.SourceInfo, *apiError) {
	q, err := url.ParseQuery(rc.req.URL.RawQuery)
	if err != nil || len(q) != 3 || len(q["host"]) != 1 || len(q["userName"]) != 1 || len(q["path"]) != 1 {
		return snapshot.SourceInfo{}, requestError(serverapi.ErrorMalformedRequest, "expected a single draft target")
	}

	target := snapshot.SourceInfo{Host: q.Get("host"), UserName: q.Get("userName"), Path: q.Get("path")}
	if target.Host == "" || target.UserName == "" || target.Path == "" {
		return snapshot.SourceInfo{}, requestError(serverapi.ErrorMalformedRequest, "invalid draft target")
	}

	return target, nil
}

func handleDraftGet(ctx context.Context, rc requestContext) (any, *apiError) {
	target, apiErr := draftTarget(rc)
	if apiErr != nil {
		return nil, apiErr
	}

	draft, err := policy.FindDraft(ctx, rc.rep, target)
	if err != nil {
		return nil, internalServerError(err)
	}

	p, err := draft.Load(ctx, rc.rep)
	if errors.Is(err, policy.ErrPolicyNotFound) {
		return nil, notFoundError("draft not found")
	}
	if err != nil {
		return nil, internalServerError(err)
	}

	return p, nil
}

func handleDraftWrite(ctx context.Context, rc requestContext) (any, *apiError) {
	return writeDraft(ctx, rc, false)
}

func handleDraftActivate(ctx context.Context, rc requestContext) (any, *apiError) {
	return writeDraft(ctx, rc, true)
}

func writeDraft(ctx context.Context, rc requestContext, activate bool) (any, *apiError) {
	if _, ok := rc.rep.(repo.RepositoryWriter); !ok || rc.rep.ClientOptions().ReadOnly {
		return nil, repositoryNotWritableError()
	}

	target, apiErr := draftTarget(rc)
	if apiErr != nil {
		return nil, apiErr
	}

	create := !activate && rc.req.Method == http.MethodPost
	if activate || create {
		opts := rc.rep.ClientOptions()
		if target.Host != opts.Hostname || target.UserName != opts.Username {
			return nil, accessDeniedError()
		}
		if !ospath.IsAbs(target.Path) {
			return nil, requestError(serverapi.ErrorMalformedRequest, "expected an absolute source path")
		}
	}

	var p *policy.Policy
	if rc.req.Method != http.MethodDelete {
		if err := json.Unmarshal(rc.body, &p); err != nil || p == nil {
			return nil, requestError(serverapi.ErrorMalformedRequest, "missing or invalid draft policy")
		}
		// Pauses belong to active sources. Inherited pauses still apply after activation.
		p.Paused = false
	}

	if err := rc.rep.Refresh(ctx); err != nil {
		return nil, internalServerError(err)
	}

	err := repo.WriteSession(ctx, rc.rep, repo.WriteSessionOptions{Purpose: "PolicyDraft"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		draft, err := policy.FindDraft(ctx, w, target)
		if err != nil {
			return err
		}
		if rc.req.Method == http.MethodDelete {
			return draft.Remove(ctx, w)
		}
		if create && draft.Exists() {
			return errDraftConflict
		}
		if !create && !draft.Exists() {
			return policy.ErrPolicyNotFound
		}

		active, err := policy.HasBackupSource(ctx, w, target)
		if err != nil {
			return err
		}
		if active {
			return errDraftConflict
		}
		if !activate {
			return policy.SaveDraft(ctx, w, target, p, draft)
		}

		// Only the explicit Add action can register a draft's path. Save the
		// final form (including unsaved exclusions) and discard the draft together.
		if _, err := os.Lstat(target.Path); err != nil {
			return err
		}
		if err := policy.SetPolicy(ctx, w, target, p); err != nil {
			return err
		}

		return draft.Remove(ctx, w)
	})
	switch {
	case errors.Is(err, errDraftConflict):
		return nil, draftConflictError()
	case errors.Is(err, policy.ErrPolicyNotFound):
		return nil, notFoundError("draft not found")
	case errors.Is(err, os.ErrNotExist):
		return nil, requestError(serverapi.ErrorPathNotFound, "path does not exist")
	case errors.Is(err, os.ErrPermission):
		return nil, accessDeniedError()
	case err != nil:
		return nil, internalServerError(err)
	}

	if activate {
		rc.srv.getOrCreateSourceManager(ctx, target)
		rc.srv.refreshScheduler("draft activated")
	}

	return &serverapi.Empty{}, nil
}
