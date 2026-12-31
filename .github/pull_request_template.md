## Description

<!-- Provide a brief description of the changes in this PR -->

## Type of Change

<!-- Mark the relevant option with an "x" -->

- [ ] Bug fix (non-breaking change which fixes an issue)
- [ ] New feature (non-breaking change which adds functionality)
- [ ] Breaking change (fix or feature that would cause existing functionality to not work as expected)
- [ ] Documentation update
- [ ] Performance improvement
- [ ] Code refactoring
- [ ] Test improvements
- [ ] Build/CI changes

## Related Issues

<!-- Link to related issues using #issue_number -->

Fixes #
Relates to #

## Motivation and Context

<!-- Why is this change required? What problem does it solve? -->

## Changes Made

<!-- Describe the changes made in this PR -->

-
-
-

## Testing

<!-- Describe the tests you ran to verify your changes -->

### Test Coverage

- [ ] Unit tests added/updated
- [ ] Integration tests added/updated
- [ ] All existing tests pass
- [ ] Test coverage maintained or improved

### Test Commands

```bash
# Commands run to test changes
go test ./...
go test -race ./...
```

### Manual Testing

<!-- Describe any manual testing performed -->

- [ ] Tested on Linux
- [ ] Tested on macOS
- [ ] Tested on Windows
- [ ] Tested with real AWS S3

## Performance Impact

<!-- If applicable, describe any performance impact -->

- [ ] No performance impact
- [ ] Performance improved
- [ ] Performance may be affected (explain below)

**Performance Notes:**


## Breaking Changes

<!-- If this introduces breaking changes, describe them and the migration path -->

- [ ] No breaking changes
- [ ] Breaking changes (describe below)

**Breaking Change Details:**


**Migration Guide:**


## Upgrading note

<!--
One row per change a user can notice: a new refusal, a new exit code, output
that moves between stdout and stderr, a changed column or default, a new IAM
permission. Say what changed and what the reader does about it ("Nothing" is
a valid answer). Don't edit docs/start/upgrading.md in this PR: the maintainer
folds these rows into it. Write "None" if nothing is visible to users.
-->

| Change | What to do |
|--------|------------|
|        |            |

### Check once

<!--
Does this fix leave wrong data that earlier releases already stored in place:
objects in S3, a manifest, a budget record, or files a restore wrote? If so,
add one row per case: the releases that could have left it, how a user finds
it (a `verify --deep`, a listing, a `head-object`, a restore compared with the
source), and what to do. The maintainer folds these rows into "Check your
existing data once" in docs/start/upgrading.md. Write "None" if the fix
repairs everything, or nothing earlier was wrong.
-->

| If you uploaded before | Check | Fix |
|------------------------|-------|-----|
|                        |       |     |

## Screenshots/Logs

<!-- If applicable, add screenshots or log output to demonstrate changes -->

```
# Paste relevant output here
```

## Checklist

<!-- Mark completed items with an "x" -->

### Code Quality

- [ ] My code follows the project's style guidelines
- [ ] I have performed a self-review of my code
- [ ] I have commented my code, particularly in hard-to-understand areas
- [ ] My changes generate no new warnings or errors
- [ ] I have run `golangci-lint run` and `golangci-lint run --build-tags integration,e2e` (or `make lint`) and fixed all issues

### Documentation

- [ ] I have updated the documentation accordingly
- [ ] I have filled in the Upgrading note above (or written "None")
- [ ] I have filled in Check once above for wrong data earlier releases left in place (or written "None")
- [ ] Each new refusal or error has a row in `docs/reference/troubleshooting.md`
- [ ] A change that can leave data stranded (in S3, in a local store, or unrestorable) has a scenario in `docs/reference/recovery.md`
- [ ] A command whose exit code changes (say, `1` or `2` where it exited `0`) has an entry in the release's "Changed in" box in `docs/reference/exit-codes.md`
- [ ] Each new guarantee (a refusal, a check, a figure the budget books) has a row in `docs/project/verification.md` citing the test that proves it, as `` `test:Name` ``
- [ ] After any cobra command, flag or help-text change, I ran `bash docs/scripts/gen-cli.sh` and committed `docs/gen/cli`
- [ ] I have updated the CHANGELOG.md (if applicable)
- [ ] I have added/updated code comments
- [ ] I have updated relevant README files

### Testing

- [ ] I have added tests that prove my fix is effective or that my feature works
- [ ] New and existing unit tests pass locally with my changes
- [ ] I have run tests with the race detector (`go test -race`)
- [ ] I have verified no goroutine leaks

### Git Hygiene

- [ ] My commits are atomic and have descriptive messages
- [ ] I have rebased onto the latest main branch
- [ ] My branch has no merge conflicts with main
- [ ] I have cleaned up any debugging code or print statements

### Security

- [ ] My changes don't introduce security vulnerabilities
- [ ] I have not committed sensitive information (credentials, keys, etc.)
- [ ] I have run security scanning tools (if applicable)

## Additional Notes

<!-- Add any additional notes, concerns, or questions for reviewers -->

## Reviewer Guidance

<!-- Provide specific guidance for reviewers -->

**Areas needing particular attention:**
-

**Questions for reviewers:**
-

---

<!--
Thank you for your contribution! 🎉

Once you've filled out this template:
1. Ensure all checkboxes relevant to your PR are marked
2. Request review from appropriate team members
3. Respond to any feedback promptly
4. Keep the PR updated as the main branch evolves
-->
