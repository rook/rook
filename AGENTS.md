# AGENTS.md

Guidance for AI coding agents working in this repository.

This file is a map, not a rulebook. The contributor documentation is the authority, and everything
below points into it rather than restating it, so that the two cannot disagree.

Read the [AI guidelines](Documentation/Contributing/ai-guidelines.md) first. Rook does not accept
contributions that lack human oversight.

## Where the rules live

Read the relevant section of the
[developer guide](Documentation/Contributing/development-flow.md) before making a change:

| To find out how to | Read |
| ------------------ | ---- |
| build, test, and lint, and what CI enforces | [Checks that gate a pull request](Documentation/Contributing/development-flow.md#checks-that-gate-a-pull-request) |
| change anything under `pkg/apis` | [Generated Code and CRDs](Documentation/Contributing/development-flow.md#generated-code-and-crds) |
| write a commit message | [Commit structure](Documentation/Contributing/development-flow.md#commit-structure) |
| fill in the pull request checklist | [the pull request template](.github/PULL_REQUEST_TEMPLATE.md), which says what each item claims |
| write tests | [Assertions](Documentation/Contributing/rook-test-framework.md#assertions) |
| handle a leak guard finding that fails an integration test | [Handling a finding](Documentation/Contributing/rook-test-framework.md#handling-a-finding) |
| change or debug the leak guard itself | [the leakguard package documentation](tests/framework/leakguard/doc.go) |
| review or audit Rook for security, or judge whether a defect is a vulnerability | [Access Control and Security Boundaries for Rook Resources](design/ceph/access-control.md), which says who is an administrator, which boundaries Rook defends and how least privilege applies. [SECURITY.md](SECURITY.md) says how to report one |

Two of these are easy to miss. Building or testing with a bare `go` command does not necessarily
match what CI runs, so use `make`. Changing a godoc comment under `pkg/apis` counts as changing the
API, because those comments become the CRD descriptions.

## Regardless of what else is read

* Sign off every commit with `git commit -s`. A bot enforces the DCO.
* Open pull requests against `master`, from a branch in a fork. Rebase onto upstream; never merge
    upstream into a branch.
* If you do not have write access, keep no more than three pull requests open at once; the
    repository enforces this. It does not apply to contributors with write access. Ask a maintainer
    if you have a genuine need to exceed it.
* Opening a pull request non-interactively, such as by passing a body to `gh pr create`, skips the
    template that GitHub would otherwise supply. Read
    [the template](.github/PULL_REQUEST_TEMPLATE.md) and fill in its checklist regardless.
* Leave `PendingReleaseNotes.md` unchanged unless the change targets the next minor release *only*
    (not backported) and is a breaking change or a notable new feature. Most PRs are backported and
    must not update it; if unsure, do not touch the file. See the note at the top of that file.
* Disclose in the pull request description how AI tools assisted with the change.
* Commit messages and review comments are the contributor's own reasoning to explain and own. Do
    not submit raw model output as either.
* Discuss significant changes in an issue before writing code. Large AI-generated pull requests
    without prior design discussion will be rejected.
