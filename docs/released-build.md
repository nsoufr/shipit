# Released Build execution

> Historical reference. It describes records written by Shipit before project
> flows. No published release has this behavior or its setup commands.
> For current setup and actions, see [project flows](flows.md) and the
> [six-phase example](../examples/six-phase/README.md).

A local project starts paused. Enable execution after configuring its native
Build route and its GitHub publication binding. The project key is the
canonical repository's Shipit project ID. A linked checkout selects the same
project.

```json
{
  "version": 1,
  "roles": {"build": {"harness": "codex", "model": ""}},
  "projects": {
    "<shipit-project-id>": {
      "build_scm": {
        "repository": {"owner": "example", "name": "repository", "id": 123},
        "base_branch": "main",
        "author_id": 456,
        "token_env": "SHIPIT_BUILD_TOKEN_EXAMPLE"
      }
    }
  }
}
```

Use the stable GitHub repository and authenticated user IDs. The daemon
reads the credential from the named environment variable. Supply a
GitHub user token with repository read access, permission to push to the
owned branch, and permission to write draft pull requests. The daemon
verifies the authenticated actor and repository and uses the corresponding
public GitHub HTTPS endpoints. The SCM binding is project-specific. The
harness and optional explicit model can also be overridden per project.

The release decision pins the original report, task plan, graph, source
commit, linked PR revision, and pinned parent plan for a split child. The
daemon starts a detached worktree at the exact source. Native Codex runs in
workspace-write and native Claude Code in acceptEdits. Their native policies
remain in effect. A linked Git worktree and those CLI policies do not
constitute a separate OS user or process isolation boundary.

The model leaves the files and a bounded report. Shipit verifies the path
set, materializes the commit independently, and pushes only a per-run branch
with an expected-absent lease. A Repair decision for an existing verified
draft authorizes that exact previous head on the existing owned branch. Its
commit must preserve the prior head as parent and the approved source as an
ancestor. GitHub rules continue to apply. A contributor branch or a prior
publication with unresolved identity is held for review.

Git push, draft publication, and the local QA queue transition each have
durable evidence. The task artifacts include a Build publication receipt with
the exact candidate, recorded remote observations, and their provenance. Recovery reads the existing branch and publication journal
without rerunning the model or repeating an uncertain write. An observed draft
can establish its current exact head. A lost creation response leaves its
creation-time head unknown. A ready Build run that published a new draft
records when Shipit committed that receipt with the outcome. Incomplete or failed attempts retain their
available evidence and require a human decision. A process without verified
termination retains its capacity claim and workspace.
