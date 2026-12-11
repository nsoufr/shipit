# Six-phase example flow

The built-in flow provides the six phases and their embedded skills. This
editable repository example adds opt-in autopilots and GitHub watchers.

Copy the definition, watcher, optional merge helper, and skills into your
project's main worktree. Replace the production environment and smoke-status
context in the definition with the values your deployment and verification
systems actually publish.

```sh
# From the Shipit source checkout. Set TARGET to your registered worktree.
cp examples/six-phase/shipit.flow.json examples/six-phase/observe-github \
  examples/six-phase/merge-github "$TARGET/"
cp -R internal/skills/bundle/shipit-* "$TARGET/"
```

Run `shipit flow validate` from the target worktree. Read the definition, skills
and watcher before accepting the reported digest with `shipit flow accept`.
Then run `shipit skills sync`. Autopilots initially stay off. Watchers run only
while project execution is enabled. Set up `gh` and `jq` on the daemon's PATH.
The watcher uses the daemon user's GitHub access. It needs read access to the
linked PR, its deployments and commit statuses.

Create a card in any declared phase. For a third-party pull request, start a
card in QA and attach the PR URL.

```sh
shipit task create --title "Review change" --phase qa --pr-url https://github.com/OWNER/REPO/pull/123
```

- In Ship, the watcher observes the linked PR merge, then checks the latest
  deployment in the configured environment for that exact merge revision.
  A successful deployment moves the card to TAD. Merge and deployment are
  separate reports. The merge operation is interactive. The Ship skill asks
  the user to approve the current head. `merge-github URL HEAD` is an
  optional standalone example that uses GitHub's normal merge gates.
- In TAD, the watcher looks for the named commit status on the exact deployed
  revision. Configure the named status to be published by your independent
  post-deploy check. Missing or pending evidence leaves the card queued.
  The TAD skill can perform checks that need human context or interpretation.
- The scripts are examples for a GitHub deployment with a single environment
  and an independently published commit status. For multiple services,
  staged environments or a different provider, edit the flow and scripts to
  reflect their evidence requirements before accepting the repository flow.

GitHub reference links for [merge](https://cli.github.com/manual/gh_pr_merge),
[deployments](https://docs.github.com/en/rest/deployments/deployments),
[deployment statuses](https://docs.github.com/en/rest/deployments/statuses)
and [commit statuses](https://docs.github.com/en/rest/commits/statuses).
