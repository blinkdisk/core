# Maintaining BlinkDisk Core

The base is [Kopia v0.23.1](https://github.com/kopia/kopia/releases/tag/v0.23.1)
(`72ec08fd8edb86c67ed27099bf1b955e1f308ffa`). Each commit after the tag contains
one part of BlinkDisk's desktop integration. Use `git log --reverse --oneline v0.23.1..HEAD`
to review the series and `git diff v0.23.1..HEAD` to see its combined effect.

Keep the upstream Go module path and source tree. The desktop uses the local HTTPS
API and supplies its own UI. `make install` builds the engine as `core` in Go's bin
directory. The upstream web UI is opt-in with the `htmlui` build tag. Electron
Builder expects the `dist/kopia_*` paths produced by `make ci-build`.

## Updating to another stable release

Start from the current BlinkDisk Core tip in a clean checkout. Check whether the
desktop submodule pins a different commit and account for any unpublished work
before proceeding. Review the upstream release notes for changes to repository
formats, providers, compression, maintenance and the local server.

Set `next` to the new stable tag and run these commands in the Core repository.

```sh
base=v0.23.1
previous=$(git rev-parse HEAD)
git fetch --no-tags https://github.com/kopia/kopia.git \
  "refs/tags/$base:refs/tags/$base" "refs/tags/${next:?set next to the new tag}:refs/tags/$next" &&
  git merge-base --is-ancestor "$base" "$previous" &&
  git tag "archive/core/$previous" "$previous" &&
  git switch -c "update/kopia-$next" "$previous" &&
  git rebase --onto "$next" "$base"
```

Resolve each conflict in the commit that owns the behavior. Drop a patch only
after verifying that upstream covers it. Update the base, commit ID and commands
in this file. Compare the two series with
`git range-diff "$base..$previous" "$next..HEAD"`. Check for new active workflows
or Dependabot configuration in `.github` before publishing. Upstream automation
is stored under `.github/kopia` so it cannot run in the fork.

## Verification

Use the Go toolchain from [go.mod](go.mod). In a linked checkout, set
`GOFLAGS=-buildvcs=false` if Go cannot discover the submodule's Git metadata.

```sh
go mod verify
go mod tidy -diff
go vet -tags testing ./...
go build -tags testing -o dist/testingaction ./tests/testingaction
TESTING_ACTION_EXE="$PWD/dist/testingaction" go test -tags testing -count=1 -timeout 20m ./...
go test -race -tags testing ./internal/server ./internal/vaultmaintenance ./internal/epoch \
  ./repo/blob/bdc ./repo/compression ./repo/maintenance ./snapshot/snapshotmaintenance
make ci-setup && make ci-build
```

Run the [desktop integration test](https://github.com/blinkdisk/blinkdisk/blob/main/DEVELOPMENT.md#core-integration-test)
with the candidate binary. Exercise CloudBlink using test storage. With disposable
vaults, create snapshots using the previous release, restore with the candidate,
run full maintenance and verify both old and new snapshots with a fresh cache.
Check rollback by reading the new snapshots with the previous BlinkDisk build.

Include Zstandard, LZ4 and repositories with the older `blinkdisk.*` metadata.
Upstream removed LZ4 in [#5296](https://github.com/kopia/kopia/pull/5296).
BlinkDisk keeps the deprecated codec and its original header for existing data
and policies. Stock Kopia v0.23.1 cannot read that data.

## Publishing

Publish the archive tag and the tested Core branch before updating `apps/core`
in the desktop repository. Keep every released submodule commit reachable from
a remote branch or tag. Test a fresh submodule checkout. If the default branch
needs moving, coordinate that change separately with the maintainers. Merging
the old fork history back in would bring the retired patches back into ancestry.
