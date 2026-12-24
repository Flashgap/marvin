# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [2.11.0]

### Added

- **`slack_notify_approval` feature**: sends the PR author a Slack DM each time a review approves their PR, with the
  reviewer's login and the PR's number, title and link. It works without `auto_approve` or `auto_merge`, and a DM
  that fails doesn't stop them. Opt-in per repository via `.marvin.yaml`'s `features`.

## [2.10.2]

### Fixed

- `/review-load` no longer fails with `operation_timeout` when its GitHub queries take more than the 3 seconds
  Slack waits for. Marvin now acknowledges the command at once and posts the table, or an error message, as a
  second ephemeral message.

## [2.10.1]

### Fixed

- After merging the lower PR of a stack, Marvin now runs its checks on the PR above it. GitHub
  rebases that PR and sends its `synchronize` event as Marvin, and Marvin ignored it, so the Merge
  label was later removed with no reason.
- `auto_assignee` assigns the PR author when the event comes from a bot, instead of the bot itself.

## [2.10.0]

### Added

- **`skip_busy_reviewers` feature**: `auto_review_assign` no longer requests a team member whose
  GitHub status is set to *Busy*, e.g. while on vacation. Statuses are read in one query for the
  organization owning the repository. A busy member already reviewing still counts; when too few
  members are left, Marvin comments on the PR as before, mentioning busy members were left out. If
  the statuses can't be read, nobody is skipped. Opt-in per repository via `.marvin.yaml`'s
  `features`.
- `/review-load` marks reviewers whose GitHub status is set to *Busy* with ⛔️.

## [2.9.1] — 2026-11-05

### Fixed

- `require_ai_review` now also accepts a check run on the PR's current HEAD, when its name is in the
  `ai_review.status_contexts` list and its conclusion is `success`. CodeRabbit now reports on GitHub
  through a `CodeRabbit` check run rather than a commit status, so a PR it finished reviewing without
  a comment was blocked until a new AI review. The commit status is still accepted.

## [2.9.0] — 2026-10-30

### Added

- **`path_labels` feature**: labels a PR with who it affects, so a PR list can be filtered by team. A
  `reviewers.rules` entry in `.marvin.yaml` can now set a `label`, added to every PR, drafts included,
  that changes a file matching its `path`. `reviewers.default_label` is added when no rule with a label
  matches. Labels are matched by exact name and must exist in the repository: Marvin comments on the
  PR when one doesn't. Labels are only ever added. Works with or without `auto_review_assign`; opt-in
  per repository via `.marvin.yaml`'s `features`.

### Changed

- A `reviewers.rules` entry can set a `label` without a `team`. `reviewers.default_team` is now used
  when no matching rule has a team, and a rule with neither a team nor a label makes `.marvin.yaml`
  invalid.

## [2.8.0] — 2026-10-29

### Added

- **Extra careful label**: a PR labelled *Extra careful 👀* needs one more approval than its base
  branch requires. `auto_review_assign` requests one more reviewer, also when the label is added to a
  PR already *Ready for review*; `auto_approve` waits for the extra approval before adding *Approved*;
  and `auto_merge` cancels the merge without it. Create the label from `labels.json`.

## [2.7.0] — 2026-10-20

### Changed

- **Daily standup reminder**: the DM now ends with a draft ready to copy and post. *Yesterday* is
  filled with the *Today* section of the member's last update, instead of quoting it above the
  template, and *Today* is a `- todo` line to replace. The *Blockers* line is gone.

## [2.6.0] — 2026-10-15

### Changed

- Review load, which `auto_review_assign` and `/review-load` rank reviewers by, no longer counts the
  files the `.gitattributes` files of the default branch mark `linguist-generated` or
  `linguist-vendored`: a reviewer of a protobuf PR was charged every line of its generated code. The
  `.marvin.yaml` poller reads them for every installed repository, so ranking never fetches them. If a
  poll can't read them all, the last ones read still apply; if none were ever read, every file counts.

## [2.5.0] — 2026-10-13

### Added

- **Task routes**: the `/marvin/_task/*` routes, called by a scheduler such as Cloud Scheduler, are now
  mounted. They only accept the OIDC tokens Google signs for `MARVIN_TASKS_SERVICE_ACCOUNT` with the
  `MARVIN_TASKS_AUDIENCE` audience. See the README's "Task routes" section.
- **Daily standup reminder**: `POST /marvin/_task/standup/remind`, called by a cron on standup days,
  DMs every member of the `MARVIN_STANDUP_CHANNEL_ID` channel who hasn't posted their standup there
  yet today (UTC), quoting the *Today:* section of their last update along with a
  *Yesterday / Today / Blockers* template. Requires the database. See the README's "Daily standup
  reminder" section for the Slack scopes and the Cloud Scheduler job.

## [2.4.0] — 2026-10-08

### Added

- **`/review-load` Slack slash command**: `/review-load [repository]` shows everyone reviewing an open PR
  of the repository, or of each installed repository when omitted, with the review load score
  `auto_review_assign` ranks reviewers by, lowest first, each with links to the PRs that make up their
  score. See the README's "Slack `/review-load` slash
  command" section for the Slack app configuration.

## [2.3.1] — 2026-10-08

### Fixed

- Review load used by `auto_review_assign` no longer counts comments. Any line comment creates a
  `COMMENTED` review, so a PR author replying in their own review threads, or someone commenting on a
  PR they weren't assigned to, was charged that PR's additions. Only pending review requests and
  `APPROVED`, `CHANGES_REQUESTED` and `DISMISSED` reviews count now. An assigned reviewer who only
  left comments stops counting once their review request is fulfilled.

## [2.3.0] — 2026-10-07

### Added

- **`sticky_stack_reviewers` feature**: on a stacked pull request, `auto_review_assign` now keeps the
  reviewers of the nearest layer of the stack (looking down first, then up, merged layers included)
  before falling back to review load, so each layer is reviewed by someone who already has the context
  of the ones around it. Only members of the PR's resolved team pool are carried over. Opt-in per
  repository via `.marvin.yaml`'s `features`.

## [2.2.0] — 2026-09-16

### Added

- Marvin now reads a pull request's merge state before requesting a merge. GitHub accepts a merge
  request before evaluating branch protections and rulesets, and reports a rejection through no
  webhook at all, so a PR blocked by an unresolved conversation or a missing approval used to keep
  the *Merge 🚀* label with nothing happening. Marvin now removes the label and comments with the
  requirements configured on the base branch. Merge conflicts, drafts, and branches that are out of
  date with their base are also caught before the merge is requested, each with its own explanatory
  comment.

## [2.0.0] — 2026-08-27

### ⚠ Breaking changes

- **Removed `MARVIN_REPOSITORIES` and `MARVIN_REVIEWERS_TEAMS` env vars.** Per-repository settings
  (which features are enabled, which team(s) review which paths) now live in a `.marvin.yaml` YAML
  file committed at the root of each monitored repository's default branch, instead of Marvin's
  own deployment env vars. **Every previously configured repository needs a `.marvin.yaml` added
  before upgrading, or Marvin goes silent (all features disabled) for that repository until one is
  added.** See the README's "Repository configuration (`.marvin.yaml`)" section.
- The `FindAndAssignReviewers` signature (internal `github.Service` interface) changed from a
  single `fromTeam string` to `fromTeams []string`, to support requesting reviewers from more than
  one team on a single PR.

### Added

- **Path-based reviewer teams**: `.marvin.yaml`'s `reviewers.rules` maps glob patterns (`**`
  supported, e.g. `go/**`, `py/**`) to GitHub teams. A PR requests reviewers from the union of
  every team whose pattern matches a changed file, with `reviewers.default_team` as a fallback —
  enabling per-team review ownership within a single monorepo.
- `.marvin.yaml` is always fetched from a repository's default branch, never from a PR's head, so a
  PR author cannot edit their own review rules inside the PR being reviewed.
- **Automatic config migration**: for a repository with no `.marvin.yaml` yet but a legacy
  `MARVIN_REPOSITORIES` entry, Marvin opens a one-time PR (branch `marvin/add-marvin-yaml-config`)
  proposing a `.marvin.yaml` generated from that legacy config. `MARVIN_REPOSITORIES` and
  `MARVIN_REVIEWERS_TEAMS` are kept as deprecated, optional env vars solely to seed this migration
  PR — they have no other effect and can be unset once every repo has been migrated.
- Per-repo `ai_review.reviewer_logins` / `ai_review.status_contexts` in `.marvin.yaml`, extending the
  org-wide `MARVIN_AI_REVIEWER_LOGINS` / `MARVIN_AI_REVIEW_STATUS_CONTEXTS` for that repository only.
- If a repository's `.marvin.yaml` fails to load (invalid YAML, or a GitHub API error), Marvin now
  keeps using the last known-good configuration instead of silently disabling itself, and comments
  on the pull request explaining what went wrong.

## [1.0.0] — 2026-03-24

### Added

- **`auto_merge`** — Squash-merges a PR when the *Merge 🚀* label is added and all checks pass. Commit title is taken from the PR title; commit body from the `## Description` bullet points.
- **`auto_review_assign`** — Requests reviewers from a configured team when the *Ready for review 👌* label is added, picking people by smallest current review load.
- **`auto_approve`** — Adds the *Approved* label once the required number of approvals is reached.
- **`auto_changes_required`** — Adds the *Changes required* label and notifies the PR author via Slack when changes are requested.
- **`auto_assignee`** — Assigns the PR opener as assignee when none is set.
- **`update_title`** — Corrects the PR title to the `ISSUE-ID: description` format and removes GitHub-generated branch noise.
- **`update_linear_link`** — Auto-fills the `## Fixed issues` section from the git branch name if it is empty.
- **`check_title`** — Validates that the PR title starts with a configured issue prefix (e.g. `ENG-123:`).
- **`check_description`** — Validates that the `## Description` section contains only bullet points.
- **`check_time_spent`** — Validates that the `## Time spent` section contains a valid float value.
- **`check_linear_link`** — Validates that a Linear issue URL is present and consistent with the title.
- **`check_linear_project`** — Validates that the linked Linear issue belongs to a project.
- **`check_changelog`** — Validates that `CHANGELOG.md` was updated and references the PR number.
- **`slack_notify`** — Sends a Slack DM to a reviewer when they are assigned.
- **`auto_cap_report`** — On merge, creates a Jira task from the Linear issue for capitalization reporting.
- Configurable Linear workspace slug (`LINEAR_WORKSPACE_SLUG`) and issue prefixes (`LINEAR_ISSUE_PREFIXES`).
- Docker image published to GitHub Container Registry (`ghcr.io/flashgap/marvin`).
