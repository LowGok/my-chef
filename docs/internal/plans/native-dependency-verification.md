---
status: draft
status_description: "Draft for independent review and an owner decision on merge enforcement."
issue: https://github.com/LowGok/my-chef/issues/21
goal: "GitHub Actions compiles the affected native platforms for dependency PRs without signing or publishing access."
covers:
  - .github/workflows/
  - README.md
  - scripts/mobile-compile.ts
  - scripts/mobile-hosted.ts
  - scripts/mobile-build.ts
  - scripts/mobile-delivery.ts
  - scripts/mobile-hosted.test.ts
  - scripts/native-dependency-check.ts
  - scripts/native-dependency-check.test.ts
  - mobile/
  - web/package.json
  - web/bun.lock
---

# Plan: Unsigned native checks for dependency PRs

## Context

### Owner summary

Delivery can pass a Gradle, Android library or Capacitor update without compiling the native app. Five of the ten open Renovate PRs change native inputs. The proposal adds a GitHub Actions check that compiles Android for Android changes, iOS Simulator for Swift package changes, and both when shared Capacitor inputs change. A web-only update such as Prettier uses no native build runner.

The jobs run on standard GitHub-hosted runners with a read-only token. Android compiles with signing disabled and enforces the checked-in dependency locks and verification metadata. iOS builds for the simulator with code signing disabled. Reviewers get the outcome for the exact PR commit. The jobs consume no signing or distribution credentials and publish no app binaries or releases.

The current inventory and the web-only Delivery baseline are verified. The new job routing and compilation are planned. The decision for the owner is whether a failed native check should be enforced by a GitHub merge rule or by the PR reviewer. An independent spec review and explicit acceptance precede implementation. Any repository setting change, additional hosted test PR, and merge carry their own approvals.

### Background

A reviewer can merge a dependency update that breaks the Android or iOS build and discover it only in the next native candidate. A manual checklist could ask reviewers to compile the affected platform each time. The existing native workflow admits specific feature PRs and labels, so the checklist would still depend on manual builds or changed workflow authorization. Automatic selection repeats the same check on each new dependency revision and avoids allocating native runners to unrelated updates. [Issue #21](https://github.com/LowGok/my-chef/issues/21) · [Native workflow admission](https://github.com/LowGok/my-chef/blob/8b39bb89fc4bb33cf06882b04e4f91aeb9387baf/.github/workflows/native-compile.yml#L3-L36)

On 7 December 2026, `gh pr view` confirmed these ten open Renovate PRs and their changed files. AppCompat and the Android Gradle Plugin have successful Delivery jobs and no Native verification compile job. The Prettier PR at `ab631000452bbf2590155fa29b42a90ade2ff2a7` had a successful Delivery run, including the web build, and the publication jobs were skipped. [Prettier Delivery run](https://github.com/LowGok/my-chef/actions/runs/47111188604)

| Proposed compile | Current PRs | Inputs |
| --- | --- | --- |
| Android | [#17](https://github.com/LowGok/my-chef/pull/17), [#19](https://github.com/LowGok/my-chef/pull/19), [#20](https://github.com/LowGok/my-chef/pull/20) | Gradle wrapper, AppCompat, Android Gradle Plugin |
| iOS Simulator | [#9](https://github.com/LowGok/my-chef/pull/9) | Capacitor Swift package and resolved revision |
| Android and iOS Simulator | [#12](https://github.com/LowGok/my-chef/pull/12) | Capacitor packages and Bun lockfiles |
| None | [#5](https://github.com/LowGok/my-chef/pull/5), [#6](https://github.com/LowGok/my-chef/pull/6), [#13](https://github.com/LowGok/my-chef/pull/13), [#16](https://github.com/LowGok/my-chef/pull/16), [#47](https://github.com/LowGok/my-chef/pull/47) | Container digests, Delivery's uv pin, Go module, web formatter |

## Scope

Add compile checks to dependency changes in same-repository PRs into public MyChef's `main`, including Renovate updates. Installed journeys, physical devices, the iPhone device SDK, signing and store distribution are outside this issue. Updating dependencies or repairing the locks on the listed PRs belongs to their own reviews. The existing label-triggered Native verification workflow continues to own installed and feature-specific checks.

## Design

### Select platforms from the PR change

Use the GitHub Actions `pull_request` event for opened, reopened and synchronized PRs into `main`. Admit only same-repository PRs in public `LowGok/my-chef` (repository ID `1454481532`). The preflight compares the event's base and head using Git's merge base and handles added, removed and renamed files. A small Linux job computes the platform list from the whole diff. An unknown base, missing input or unreadable relevant dependency metadata fails the job so it cannot produce a successful skip. Checkout and compile the immutable event head. Record the PR number and both commit IDs. GitHub does not start this event's checks for a PR with a merge conflict. [GitHub pull_request event](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request)

| Input change | Compile |
| --- | --- |
| Android Gradle build or settings files, wrapper, dependency catalogs, locks or verification metadata under `mobile/android/` | Android only |
| Swift package manifests and resolutions, CocoaPods inputs if present, or Xcode project build settings under `mobile/ios/` | iOS Simulator only |
| `mobile/package.json` or `mobile/bun.lock` | Both |
| The web manifest or Bun lock changes a `@capacitor/*` declaration or its resolved dependency graph | Both |
| Other changes alone, including Prettier in the web manifest and lock | No native compile |

Combine platform selections when a PR changes multiple inputs. Cancel superseded work for the same PR, and keep separate PRs independent. A retry checks the recorded revision. A reviewer uses the check on the current PR head when revisions differ.

### Reuse the compile path without release access

Use the same native build inputs and hosted compiler setup as the existing compile script. Add distinct admission for dependency runs and test the existing label behavior. Build the web assets from the locked inputs, copy them through Capacitor, and compile only the selected platform. Android uses a compile build with no signing configuration or release artifact. Its checked-in Gradle locks and verification metadata must pass strict resolution. Missing or stale metadata fails the check. The dependency path cannot generate replacements or fall back to bootstrap. The iOS Simulator build disables code signing and uses committed package resolution. A failed build stays failed even if another selected build passes. [Current compile plan](https://github.com/LowGok/my-chef/blob/8b39bb89fc4bb33cf06882b04e4f91aeb9387baf/scripts/mobile-compile.ts#L76-L119) · [Current native build plan](https://github.com/LowGok/my-chef/blob/8b39bb89fc4bb33cf06882b04e4f91aeb9387baf/scripts/mobile-hosted.ts#L60-L96)

The dependency workflow uses GitHub-hosted runners and explicit `contents: read`, with checkout credentials removed. It refers to no secrets or protected environment and grants no token scope for writes, packages, attestations or OIDC. It runs under `pull_request` only. Keep the platform, commit, compiler and check conclusion visible in Actions. Compiler output follows the existing sanitization path. The dependency workflow publishes no app artifacts. [GitHub workflow permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions)

### Rollout and evidence

Use existing public GitHub Actions. Standard GitHub-hosted runners for public repositories have no Actions compute charge. Repository access and the existing Actions configuration were verified read-only. The main branch returned no classic protection or active branch rules. Any server-side enforcement depends on the owner decision below and a separate approval for the exact setting after the required check is available. The dependency workflow adds no hosted account, paid runner or signing setup. A code revert removes the dependency checks. If a separate rule is adopted, removing or disabling that rule requires its own approval before rollback. [GitHub Actions billing](https://docs.github.com/en/billing/concepts/product-billing/github-actions)

Before requesting merge, record the workflow commit, PR head, run URL and job conclusions for a representative native dependency delta and a web-only delta on the candidate workflow. Use temporary same-repository PRs only under exact approval. Apply a verified dependency delta, such as the Swift package update from #9, to a verification branch containing the candidate. Validate a web-only delta such as the Prettier bump on the equivalent candidate workflow. A local fixture or a historic Delivery run cannot establish hosted behavior of the candidate. A runner outage or dependency failure leaves hosted evidence open for an exact retry. No device or store access is needed for either check.

## Acceptance Criteria

- [ ] AC-01: Android build dependency changes start only the Android compile, iOS build dependency changes start only the iOS Simulator compile, and shared Capacitor dependency changes start both.
- [ ] AC-02: A web-only dependency change starts no native compile job. A classification failure is visible as a failed check.
- [ ] AC-03: Every dependency compile uses the event's exact PR head, runs without signing credentials or publishing privileges, and checks the committed dependency resolution. A failed platform returns a failed check.
- [ ] AC-04: GitHub Actions shows a successful applicable compile for a representative native dependency delta and zero native build jobs for a representative web-only dependency delta on the candidate workflow.
- [ ] AC-05: The existing label-triggered compile and installed-verification checks retain their behavior.

## Test Plan

| Criterion | Proof |
| --- | --- |
| AC-01 | Bun tests run the platform selector against fixtures for the ten reviewed PRs and combined, renamed and deleted native inputs. Record the selected platforms and compare them with the expected matrix. |
| AC-02 | Exercise the Prettier delta, a web-only source delta, missing Git refs and malformed relevant lock input. Verify the skip allocates no native runner and errors stop before compilation. |
| AC-03 | Run event and compile-plan tests for the wrong repository, fork, wrong event, head mismatch, unsigned flags and strict lock behavior. Deliberately fail one selected platform and verify the check fails. Inspect the final workflow and job logs for token permissions, credential handling and source SHA. |
| AC-04 | Open the approved verification PRs or use an equivalent approved hosted replay. Compare each run's recorded workflow revision, head and conclusions with the expected native and web-only results. |
| AC-05 | Run the existing `scripts/mobile-hosted.test.ts`, `scripts/mobile-delivery.test.ts` and relevant tests in `scripts/test_native_verification.py`, and compare the existing workflow admission and installed step selection. |

## Tasks

None yet.

## Open Questions

### Q1: Should GitHub enforce the native dependency check before merge?

**Recommendation:** A. Use the check during review. It can start working as soon as the workflow lands, with no change to who can merge other PRs.

| Option | You get | It costs |
| --- | --- | --- |
| **A. Review check** | An exact-head compiler result that maintainers use when reviewing a dependency update. | A maintainer can still merge a PR despite a failed or missing check. |
| **B. Required check** | GitHub blocks merges when the stable dependency check fails or has no result. | A separate repository rules change affects main-targeting PRs, and an unavailable check can block merges. |

**Why this is yours:** This decides whether the repository's merge policy changes. Choosing B defines scope for the spec. The later setting change needs separate approval against the live configuration.

## Review Log

| Date | Review | Kind | Commit | Model | Isolation | Outcome |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-07 | R-1 | spec | `2f2786d5f109400017fd8d0a6ced21d7ade10cf1` | unknown | procedural | One blocking and four should-fix findings. Model identity was not attested. |

### R-1

FINDING: F-01
KIND: factual
SEVERITY: blocking
WHERE: Scope; Design, Select platforms from the PR change and Rollout and evidence; AC-03 and AC-04
EVIDENCE: The new selector and dependency compile admission will exist on the implementation branch. GitHub evaluates the pull request workflow on the merge ref, but the spec checks out the exact PR head. Existing dependency heads such as #19 at `43112feeca9442356488cbf9e5613c87c716e27f` predate these scripts. Their first check after rollout can therefore fail before compiling. The proposed verification PRs include the candidate scripts and do not exercise this case.
PROPOSAL: Specify how existing dependency PRs become eligible after rollout while preserving exact source provenance. Either define and test the refresh required before rebuilding an old head, or define which trusted revision supplies the verification tooling and test it against a dependency head that predates the workflow.

FINDING: F-02
KIND: factual
SEVERITY: should-fix
WHERE: Owner summary; Design, Reuse the compile path without release access; AC-03 and AC-04; Test Plan
EVIDENCE: The design promises Android compilation with signing disabled. `scripts/mobile-compile.ts:107-118` currently invokes `assembleDebug`, which Android signs with an automatically generated debug key by default. AC-03 checks for signing credentials and the plan checks flags, while AC-04 can be satisfied by an iOS-only hosted run. Both criteria can therefore pass without observing unsigned Android compilation.
PROPOSAL: Make unsigned behavior explicit in AC-03 and verify the actual Android build path. Observe unsigned output if the build emits an APK, or prove that a compile-only task completes without a signing task or generated keystore.

FINDING: F-03
KIND: factual
SEVERITY: should-fix
WHERE: Scope; Design, Select platforms from the PR change; AC-01; Test Plan
EVIDENCE: Scope covers same-repository dependency PRs into `main`. GitHub allows a PR to change its base branch without changing the head SHA. The listed `opened`, `reopened` and `synchronize` activities omit `edited`, leaving a retargeted PR able to enter scope without a fresh classification.
PROPOSAL: Define how retargeting to `main` triggers assessment and add a same-head retarget scenario to the test plan.

FINDING: F-04
KIND: factual
SEVERITY: should-fix
WHERE: Design, Select platforms from the PR change; AC-03; Test Plan
EVIDENCE: The spec requires cancellation of superseded work and permits retrying a recorded revision. GitHub's concurrency groups do not guarantee revision ordering. A late rerun of an old head in a per-PR cancellation group can cancel the current head's check.
PROPOSAL: Specify how a stale retry is prevented from cancelling or replacing the current head's result. Exercise that sequence alongside independent runs for two PRs.

FINDING: F-05
KIND: factual
SEVERITY: should-fix
WHERE: Design, Rollout and evidence; AC-04; Test Plan; Open Questions, Q1 option B
EVIDENCE: The pinned `conventions/delivery.md` uses one PR per feature. The spec leaves temporary PRs or an equivalent replay as possible sources of hosted evidence, but does not state when the single feature PR can be published in progress or what makes a separate verification delta evidence for the implementation under review. If option B is selected, GitHub can treat a conditionally skipped dependent job as successful for merge protection. AC-03's failed-platform check does not prove that the stable required check also fails.
PROPOSAL: Define the expected draft and hosted verification sequence, including the exact approval and commit links. If the owner selects a required check, specify and exercise its outcomes for classifier failure, selected compile failure and a legitimate web-only skip before requesting the rule change.

## Sources

- [GitHub Actions events](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request) documents the PR activity types, merge conflicts and event revisions.
- [GitHub Actions workflow syntax](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax) documents explicit token permissions, concurrency, and native path filter limits.
- [GitHub Actions billing](https://docs.github.com/en/billing/concepts/product-billing/github-actions) documents standard hosted runner pricing for public repositories.
- [Android app signing](https://developer.android.com/studio/publish/app-signing#debug-mode) describes the default debug keystore. Test that the dependency compile path omits it.
