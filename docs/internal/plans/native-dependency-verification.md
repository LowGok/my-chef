---
status: in-progress
status_description: "Implementation in progress on the native dependency check branch."
issue: https://github.com/LowGok/my-chef/issues/21
branch: ci/native-dependency-verification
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
  - scripts/native-dependency-unsigned.init.gradle
  - scripts/native-dependency-check.test.ts
  - mobile/
  - web/package.json
  - web/bun.lock
---

# Plan: Unsigned native checks for dependency PRs

## Context

### Owner summary

Delivery can pass a Gradle, Android library or Capacitor update without compiling the native app. Five of the ten open Renovate PRs change native inputs. The proposal adds a GitHub Actions check for Renovate PRs and owner PRs that explicitly opt in. It compiles Android for Android changes, iOS Simulator for Swift package changes, and both when shared Capacitor inputs change, including the Capacitor dependency graph under `web/`. A web-only update such as Prettier uses no native build runner.

The jobs run on standard GitHub-hosted runners with a read-only token. Android compiles with signing disabled and enforces the checked-in dependency locks and verification metadata. iOS builds for the simulator with code signing disabled. Reviewers get the outcome for GitHub’s merge candidate, with the exact base, head and compiled commit recorded. Existing branches can use the check on their next qualifying PR event after rollout. The jobs consume no signing or distribution credentials and publish no app binaries or releases.

The current inventory and the web-only Delivery baseline are verified. The new job routing and compilation are planned. Maintainers use the check result when deciding whether to merge a dependency update. Repository rules are outside the scope of issue #21. An independent spec review and explicit acceptance precede implementation. Publishing the feature draft for hosted proof and merging it are separate approvals.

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

Add compile checks to selected same-repository dependency PRs into public MyChef's `main`. Renovate dependency PRs qualify automatically. An owner-authored dependency PR or the authorized feature draft can opt in explicitly. Installed journeys, physical devices, the iPhone device SDK, signing and store distribution are outside this issue. Updating dependencies or repairing the locks on the listed PRs belongs to their own reviews. The existing label-triggered Native verification workflow continues to own installed and feature-specific checks.

## Design

### Select platforms from the PR change

Use the GitHub Actions `pull_request` event for opened, reopened, synchronized and retargeted PRs into `main`. An edit of the title or body alone starts no compile. Admit only same-repository PRs in public `LowGok/my-chef` (repository ID `1454481532`). A PR qualifies when its author is the Renovate bot (account ID `29139614`) and its head branch starts with `renovate/`, or the author is `LowGok` (account ID `96194378`) and its title starts with `[native-deps] `. Set the title prefix before opening an opted-in PR. If it is added later, it applies at the next qualifying event. Evaluate the original PR author on every event. The existing native feature PRs #44 and #37 are outside this admission rule, even when they change Gradle or Xcode inputs. A small Linux job compares the merge candidate with its first parent and computes the platform list from the whole diff, including additions, removals and both sides of renames. Check out the event’s immutable GitHub merge commit. Require exactly two parents and verify that the second parent equals the event head. The first parent is the compiled base. Use the event’s named base branch to admit the run. The PR payload’s advertised base SHA is useful for diagnostics and can lag the compiled base. The classifier and compile commands come from the merge checkout so an existing dependency branch can use the tools from main. Record the PR number, the compiled base and head, and the merge SHA. Missing or inconsistent commits and unreadable relevant dependency metadata fail the check. GitHub does not start this event's checks for a PR with a merge conflict. [GitHub pull_request event](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request)

| Input change | Compile |
| --- | --- |
| Android Gradle build or settings files, wrapper, dependency catalogs, locks or verification metadata under `mobile/android/` | Android only |
| Swift package manifests and resolutions, CocoaPods inputs if present, or Xcode project build settings under `mobile/ios/` | iOS Simulator only |
| `mobile/package.json` or `mobile/bun.lock` | Both |
| The web manifest or Bun lock changes a `@capacitor/*` declaration or its resolved dependency graph | Both |
| Other changes alone, including Prettier in the web manifest and lock | No native compile |

Combine platform selections when a PR changes multiple inputs. Limit duplicate runs for the same PR and merge candidate. Distinct PRs and candidates use distinct concurrency groups. A retry uses the recorded merge SHA or fails if GitHub can no longer supply it. An old retry cannot cancel the current candidate. A reviewer matches the recorded head and compiled base against the current PR head and main tip before using a result.

On 7 December 2026, the GitHub pull and commit APIs returned current main as the first parent for #9, #12, #16, #17, #19 and #20. The second parent matched each PR head. Four of those PRs advertised an older base SHA. Comparing each merge commit with its first parent yielded the same paths as the corresponding PR file list. [Example merge candidate for #19](https://github.com/LowGok/my-chef/commit/2b2c8470ed015ecd3617d73e5216aff567d6b74e)

The public GitHub PR API reports Renovate as author of #9 and `LowGok` as author of the two active native feature PRs. Neither native feature PR has the opt-in prefix. The web manifest declares `@capacitor/core`, and the Bun lockfile records its resolved `tslib` dependency. These inputs affect both native packages because the compile path builds and copies the shared web bundle. [Renovate example](https://github.com/LowGok/my-chef/pull/9) · [Native identity PR](https://github.com/LowGok/my-chef/pull/44) · [Native subscription PR](https://github.com/LowGok/my-chef/pull/37) · [Web lockfile](https://github.com/LowGok/my-chef/blob/8b39bb89fc4bb33cf06882b04e4f91aeb9387baf/web/bun.lock#L30)

### Reuse the compile path without release access

Use the same native build inputs and hosted compiler setup as the existing compile script. Add distinct admission for dependency runs and test the existing label behavior. Build the web assets from the locked inputs, copy them through Capacitor, and compile only the selected platform. Android uses a compile path with no configured signing key or release artifact. Verify that the actual hosted task runs without signing. If it produces an APK, confirm that it contains no Android signature and was built without creating a debug keystore. Its checked-in Gradle locks and verification metadata must pass strict resolution. Missing or stale metadata fails the check. The dependency path cannot generate replacements or fall back to bootstrap. The iOS Simulator build disables code signing and uses committed package resolution. A failed build stays failed even if another selected build passes. [Current compile plan](https://github.com/LowGok/my-chef/blob/8b39bb89fc4bb33cf06882b04e4f91aeb9387baf/scripts/mobile-compile.ts#L76-L119) · [Current native build plan](https://github.com/LowGok/my-chef/blob/8b39bb89fc4bb33cf06882b04e4f91aeb9387baf/scripts/mobile-hosted.ts#L60-L96)

The dependency workflow uses GitHub-hosted runners and explicit `contents: read`, with checkout credentials removed. It refers to no secrets or protected environment and grants no token scope for writes, packages, attestations or OIDC. It runs under `pull_request` only. Keep the platform, commit, compiler and check conclusion visible in Actions. Compiler output follows the existing sanitization path. The dependency workflow publishes no app artifacts. [GitHub workflow permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions)

### Rollout and evidence

Use existing public GitHub Actions. Standard GitHub-hosted runners for public repositories have no Actions compute charge. Repository access and the existing Actions configuration were verified read-only. Require a successful result for every applicable platform during dependency PR review. The branch inspection returned no classic protection or active main rules. This issue changes the workflow and reviewer procedure. It adds no hosted account, paid runner or signing setup. A code revert removes the dependency checks. [GitHub Actions billing](https://docs.github.com/en/billing/concepts/product-billing/github-actions)

Existing dependency PRs become eligible on their next qualifying event after the workflow reaches main. Opening this feature PR does not retrigger those branches. Run the synthetic Git case with the verification tooling on the base only, and check one eligible existing dependency PR after rollout. Refresh a bot PR only with authorization for that PR.

After the first implementation review, obtain approval to publish the one feature PR as a draft with the `[native-deps] ` title prefix and the hosted criterion open. On the draft only, exercise temporary, separately committed inputs against the reviewed workflow. Use the Prettier delta from #16 for the web-only case, a native dependency delta such as the Swift package update from #9, and a dependency-input fixture that exercises unsigned Android compilation against the committed locks. Remove the draft title prefix and revert the test deltas by commit before requesting final review. For each run, record the workflow and compiler script tree, the base, head and merge SHAs, run URL, platform conclusions and signing proof. Confirm that the final candidate has the same verification code and differs from the probes only by their identified input deltas and feature documentation. Use the same PR for final Delivery CI. A runner outage or dependency failure leaves hosted evidence open for an exact retry. The proof uses hosted runners and requires no device or store access.

## Acceptance Criteria

- [ ] AC-01: For eligible dependency PRs, Android build dependency changes start only the Android compile, iOS build dependency changes start only the iOS Simulator compile, and shared Capacitor dependency changes start both. Feature PRs outside dependency admission start no dependency compile job.
      Evidence: Independent review R-6 returned met.
- [ ] AC-02: A dependency change confined to the web that leaves native dependency inputs intact starts no native compile job. A classification failure is visible as a failed check.
      Evidence: Independent review R-6 returned met.
- [ ] AC-03: Every dependency compile uses the event’s verified base, head and merge commit, runs without signing credentials or publishing privileges, and checks the committed dependency resolution. Both platforms build with signing disabled. A failed platform returns a failed check.
      Evidence: Independent review R-6 returned not verified, pending hosted evidence.
- [ ] AC-04: GitHub Actions shows the correct platform for a representative native dependency update, an unsigned Android compile with committed locks, and zero native build jobs for a representative web-only dependency update on the candidate workflow.
      Evidence: Independent review R-6 returned not verified, pending hosted evidence.
- [x] AC-05: The existing label-triggered compile and installed-verification checks retain their behavior.
      Evidence: The existing label, reminder and installed fixture tests passed in both the author run and independent R-4 review. Existing Native verification YAML and installed-verification script have no change from the claim.

## Test Plan

| Criterion | Proof |
| --- | --- |
| AC-01 | Bun tests run the platform selector against fixtures for the ten reviewed PRs and combined, renamed and deleted native inputs. Record the selected platforms and compare them with the expected matrix. Verify that a web-only change to the Capacitor declaration and a separate lock-only change to its resolved dependency graph each select both platforms. Test the Renovate and owner opt-in event payloads, and use #37 and #44 as ineligible source fixtures with native dependency paths changed. Verify that retargeting the same eligible head into main schedules assessment while a title edit does not. |
| AC-02 | Exercise the Prettier delta, a web-only source delta, unrelated web lock changes, missing Git refs and malformed relevant lock input. Verify the skip allocates no native runner and errors stop before compilation. |
| AC-03 | Run event and compile-plan tests for the wrong repository, fork, wrong event, parent mismatch, unsigned settings and strict lock behavior. Exercise a stale retry alongside a newer revision and a separate PR. Test an existing-head fixture where only the compiled base supplies the tools and the PR advertises an older base SHA. Deliberately fail one selected platform and verify the check fails. Inspect hosted logs and the compiled output or task graph for token scope, verified source and absence of signing. |
| AC-04 | On the approved feature draft PR, run the web-only, native dependency and Android signing probes as separate revisions. Verify that Actions reports the stipulated job allocation and successful compiles. Match the workflow and compiler code to the implementation revision, verify removal of probe inputs, and record final-head Delivery. |
| AC-05 | Run the existing `scripts/mobile-hosted.test.ts`, `scripts/mobile-delivery.test.ts` and relevant tests in `scripts/test_native_verification.py`, and compare the existing workflow admission and installed step selection. |

## Tasks

- [x] T1 `scripts/native-dependency-check.ts`, `scripts/mobile-hosted.test.ts` - prove and implement dependency event admission, merge commit identity and all platform selection cases with Bun and synthetic Git fixtures (AC-01, AC-02, AC-03).
      Evidence: `bun test scripts/mobile-hosted.test.ts` failed on the missing selector before implementation. The selector and existing native source tests then passed 18 checks, including dependency paths, web lock graphs, eligibility and two-parent Git proof. The project type-check command shape and strict selector check passed. Hosted build evidence remains open.
- [x] T2 `scripts/mobile-compile.ts`, `scripts/native-dependency-check.ts`, `.github/workflows/native-dependency-compile.yml`, `scripts/mobile-hosted.test.ts`, `mobile/android/app/build.gradle` - prove and wire GitHub's read-only, strict, unsigned dependency build path, with revisions isolated and the existing label and installed checks retained (AC-01, AC-02, AC-03, AC-05).
      Evidence: `bun test scripts/mobile-hosted.test.ts` failed on the missing dependency compiler before implementation. Then 28 Bun tests, 13 installed-verification fixture tests and the scoped strict TypeScript check passed. The CLI test saw a failed merge identity check exit nonzero without changing its prior output. Workflow token scope, merge refs, concurrency keys and unsigned command requirements passed static tests. Hosted compiler and runner allocation evidence remains open.
- [x] T3 `README.md` - document and verify the maintainer's workflow admission, platform selection, current result and failure procedure (AC-01, AC-02, AC-03).
      Evidence: Checked the README workflow link against the actual tracked workflow, and checked the owner opt-in, platform selection, current merge receipt and strict-lock failure instructions against the T1 and T2 fixtures.
- [x] T4 `scripts/native-dependency-check.ts`, `scripts/mobile-hosted.test.ts` - reproduce and repair custom Android catalog selection and the Bun optional peer graph behavior, then run the native test fixtures (AC-01, AC-02).
      Evidence: The custom Gradle catalog and absent Bun optional-peer cases initially failed. After the fixes, all 30 Bun and 13 Python native fixtures passed. Strict TypeScript checks passed. The optional-peer case also detects a change to an installed peer.
- [x] T6 `scripts/mobile-compile.ts`, `scripts/mobile-hosted.test.ts` - reproduce the hosted Android Java guard failure and support the observed Java patch for dependency compilation while preserving the original labelled check (AC-03, AC-05).
      Evidence: Draft #49 run 48026805425 verified merge 569dccf and an Android-only route, then supplied Temurin 21.0.13.1 where the compiler required 21.0.13. The targeted fixture failed first. Then 31 Bun tests, 13 Python fixtures and scoped strict TypeScript passed. The labelled lane still checks the original version. Hosted Android proof is pending.
- [x] T7 `scripts/native-dependency-unsigned.init.gradle`, `scripts/mobile-compile.ts`, `scripts/mobile-hosted.test.ts` - isolate the Android signing change from the app build definition and require proof of the init hook (AC-01, AC-02, AC-03, AC-04, AC-05).
      Evidence: The old app Gradle delta selected Android for both the web-only and Swift-only fixtures. Successful-looking output without the hook also passed the old verifier. WSL Gradle 9.3.1 and AGP 9.1.1 emitted the hook marker during strict unsigned source compilation, and a dry-run request to package the app was refused. An ordinary configuration-only run kept the default debug signing assignment. The new verifier rejected missing, wrong and repeated hook markers from the successful compile log. All 39 Bun native tests and 25 Python verification tests passed. Hosted evidence for the revised candidate remains open.
- [ ] T5 `.github/workflows/native-dependency-compile.yml` - on the separately approved draft, observe the web-only skip and both unsigned platform probes, including a failing Android resolution run, then record final-head Delivery (AC-03, AC-04).

## Open Questions

None.

## Review Log

| Date | Review | Kind | Commit | Model | Isolation | Outcome |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-07 | R-1 | spec | `2f2786d5f109400017fd8d0a6ced21d7ade10cf1` | unknown | procedural | One blocking and four should-fix findings. Model identity was not attested. |
| 2026-12-07 | R-2 | spec | `1288547f17fd505ed1b3bf8b406c72829349cbed` | unknown | procedural | Two should-fix findings. Model identity was not attested. |
| 2026-12-07 | R-3 | spec | `de720564ddda5dae624e14298dd625b8f48a0736` | unknown | procedural | No findings. Model identity was not attested. |
| 2026-12-07 | R-3 | spec | `de720564ddda5dae624e14298dd625b8f48a0736` | n/a | n/a | accepted by owner |
| 2026-12-07 | R-4 | implementation | `d2ae39dee790985a969d1a73d4069d01503ef678` | unknown | procedural | Two selector findings and hosted proof pending. Model identity was not attested. |
| 2026-12-07 | R-5 | implementation | `3e64d4faeba624a5f920bd6af54ba8c4ceae05ce` | unknown | procedural | Three criteria met. Hosted proof pending on two. Model identity was not attested. |
| 2026-12-09 | R-6 | implementation | `1d159db3cdca00dab2ed22e5bbe19411fc40aafb` | unknown | procedural | Three criteria met. Hosted proof pending on two. Model identity was not attested. |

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

### R-2

FINDING: F-01
KIND: factual
SEVERITY: should-fix
WHERE: Owner summary, Scope, Design (Select platforms from the PR change), AC-01, Test Plan
EVIDENCE: Issue #21 requests checks on selected dependency PRs. At lines 48 and 54–62, every same-repository PR is eligible and the Gradle and Xcode paths select jobs. The open feature PRs #44 and #37 both change `mobile/android/app/build.gradle` and `mobile/ios/App/App.xcodeproj/project.pbxproj`, which would select both platforms on a qualifying event alongside their existing feature checks. The current fixtures cover dependency PRs and would miss that overlap.
PROPOSAL: Specify which PRs may enter the dependency lane and how the authorized feature-draft probes enter it. Test that the existing feature PRs cannot pick up a second compile through their changed paths alone.

FINDING: F-02
KIND: factual
SEVERITY: should-fix
WHERE: Owner summary, Design (Select platforms from the PR change), AC-01, AC-02, Test Plan
EVIDENCE: The table at lines 60–62 selects both platforms for a Capacitor dependency change under `web/`, while AC-02 says a web-only dependency change starts no native compile. `web/package.json:15` declares `@capacitor/core`, and `web/bun.lock:30` records its dependency on `tslib`. The #12 fixture also changes `mobile/`, so it could pass even if the classifier ignored the web Capacitor graph. The Prettier fixture exercises only the skip.
PROPOSAL: Define the web-only skip in terms of native dependency inputs. Test a PR that changes only the web `@capacitor/core` declaration and one that changes only its resolved dependency graph, with both platforms expected in each case.

### R-3

NO FINDINGS

### R-4

CRITERION: AC-01 For eligible dependency PRs, Android build dependency changes start only the Android compile, iOS build dependency changes start only the iOS Simulator compile, and shared Capacitor dependency changes start both. Feature PRs outside dependency admission start no dependency compile job.
VERDICT: not met
EVIDENCE: `bun test scripts/mobile-build.test.ts scripts/mobile-java.test.ts scripts/mobile-hosted.test.ts scripts/mobile-delivery.test.ts` passed 28 tests at the target. A direct Bun call with only `mobile/android/gradle/dependencies.toml` returned an empty platform list. A Gradle version catalog imported from that path would miss its Android check.

CRITERION: AC-02 A dependency change confined to the web that leaves native dependency inputs intact starts no native compile job. A classification failure is visible as a failed check.
VERDICT: not met
EVIDENCE: The existing Bun fixtures passed the ordinary Prettier skip and verified that an incorrect merge parent exits nonzero. A direct Bun fixture that updated only Prettier threw `Missing required package in the Capacitor lock graph` because the unchanged Capacitor entry declared an absent optional peer using Bun's `optionalPeers` field. The checked-in `web/bun.lock` already uses that field.

CRITERION: AC-03 Every dependency compile uses the event’s verified base, head and merge commit, runs without signing credentials or publishing privileges, and checks the committed dependency resolution. Both platforms build with signing disabled. A failed platform returns a failed check.
VERDICT: not verified
EVIDENCE: The Bun tests and scoped strict TypeScript check passed at the target. I verified the two-parent Git proof, candidate-scoped concurrency key, read-only workflow token, credential-free checkout, strict Gradle command, and signing-disabled Xcode command. I observed no hosted Gradle or Xcode execution and no hosted selected-platform failure.

CRITERION: AC-04 GitHub Actions shows the correct platform for a representative native dependency update, an unsigned Android compile with committed locks, and zero native build jobs for a representative web-only dependency update on the candidate workflow.
VERDICT: not verified
EVIDENCE: The hosted proof requires the three draft PR revisions in the accepted test plan. I observed no Actions runs for those revisions. The local selector and workflow tests do not establish hosted runner allocation or successful native compilation.

CRITERION: AC-05 The existing label-triggered compile and installed-verification checks retain their behavior.
VERDICT: met
EVIDENCE: At the target, the existing owner-label, reminder, compile-plan and workflow-admission Bun tests passed. `PYTHONPATH=scripts python3 -m unittest -v test_native_verification.NativeVerificationTest` passed all 13 fixtures. The existing workflow and installed-verification script had no diff from the public claim. This proof covers the existing source and fixtures.

FINDING: F-01
KIND: factual
SEVERITY: should-fix
WHERE: `scripts/native-dependency-check.ts:142-145`
EVIDENCE: The accepted design includes Android dependency catalogs. `dependencyPlatforms(["mobile/android/gradle/dependencies.toml"])` returned `[]`. Gradle permits catalogs imported from custom filenames and locations. [Gradle version catalogs](https://docs.gradle.org/current/userguide/version_catalogs.html#importing_a_catalog_from_a_file)
PROPOSAL: Include supported custom catalog paths in Android selection, and add a single-file catalog update fixture that expects only Android.

FINDING: F-02
KIND: factual
SEVERITY: should-fix
WHERE: `scripts/native-dependency-check.ts:122-128`
EVIDENCE: The selector checks `peerDependenciesMeta`, but Bun writes optional peer names in `optionalPeers`. A direct fixture with an unchanged Capacitor graph, one absent optional peer and a Prettier-only update threw `Missing required package in the Capacitor lock graph`. [Bun lockfile metadata](https://bun.sh/docs/pm/package-extensions#lockfile)
PROPOSAL: Interpret Bun's `optionalPeers` array when traversing peer dependencies. Test that an absent optional peer permits the web-only skip and that a change to an installed optional peer still selects both platforms.

### R-5

CRITERION: AC-01 For eligible dependency PRs, Android build dependency changes start only the Android compile, iOS build dependency changes start only the iOS Simulator compile, and shared Capacitor dependency changes start both. Feature PRs outside dependency admission start no dependency compile job.
VERDICT: met
EVIDENCE: `bun test scripts/mobile-build.test.ts scripts/mobile-java.test.ts scripts/mobile-hosted.test.ts scripts/mobile-delivery.test.ts` passed 30 tests at the target. The fixtures covered the ten dependency PRs, Android-only selection for the custom catalog, both platforms for an installed Capacitor optional-peer update, and dependency admission rejecting the feature PR fixtures. The workflow consumes the selector's array directly as its compile matrix. This is local routing evidence.

CRITERION: AC-02 A dependency change confined to the web that leaves native dependency inputs intact starts no native compile job. A classification failure is visible as a failed check.
VERDICT: met
EVIDENCE: I ran the exact candidate CLI against a disposable Git merge fixture using the two public Prettier #16 files at `ab631000452bbf2590155fa29b42a90ade2ff2a7`. It returned `platforms=[]`, which the workflow excludes from the compile job. The Bun tests also passed the absent optional-peer and unrelated web-lock cases, rejected malformed metadata, and observed an incorrect merge parent exiting nonzero. The selector step has no failure override.

CRITERION: AC-03 Every dependency compile uses the event’s verified base, head and merge commit, runs without signing credentials or publishing privileges, and checks the committed dependency resolution. Both platforms build with signing disabled. A failed platform returns a failed check.
VERDICT: not verified
EVIDENCE: The Bun tests and scoped strict TypeScript check passed. I inspected the two-parent Git proof, candidate-scoped concurrency key, read-only workflow token, credential-free checkout, strict Gradle command, and signing-disabled Xcode command. I observed no hosted Gradle or Xcode execution and no hosted selected-platform failure.

CRITERION: AC-04 GitHub Actions shows the correct platform for a representative native dependency update, an unsigned Android compile with committed locks, and zero native build jobs for a representative web-only dependency update on the candidate workflow.
VERDICT: not verified
EVIDENCE: The accepted test plan calls for three hosted draft PR revisions. I observed no Actions runs for those revisions. The local Prettier fixture establishes selector behavior and leaves hosted runner allocation and successful native compilation unverified.

CRITERION: AC-05 The existing label-triggered compile and installed-verification checks retain their behavior.
VERDICT: met
EVIDENCE: The existing owner-label, reminder, compile-plan and workflow-admission Bun tests passed at the target. `PYTHONPATH=scripts python3 -m unittest -v test_native_verification.NativeVerificationTest` passed all 13 fixtures. The existing workflow and installed-verification script had no diff from the public claim.

### R-6

CRITERION: AC-01 For eligible dependency PRs, Android build dependency changes start only the Android compile, iOS build dependency changes start only the iOS Simulator compile, and shared Capacitor dependency changes start both. Feature PRs outside dependency admission start no dependency compile job.
VERDICT: met
EVIDENCE: All 31 Bun tests passed at the target, including Android, iOS, shared Capacitor, custom catalog and feature-PR exclusion cases. The workflow consumes the selector's array directly as the compile matrix. The historical draft logs confirm Android-only and iOS-only selection. The target changes the Java version guard and leaves the selector and workflow unchanged.

CRITERION: AC-02 A dependency change confined to the web that leaves native dependency inputs intact starts no native compile job. A classification failure is visible as a failed check.
VERDICT: met
EVIDENCE: I inspected draft #49 run 48026147269. The selector recorded an empty platform array for the Prettier probe, and the compile job was skipped. At the target, the Bun fixtures passed the absent optional-peer and unrelated web-lock cases, rejected malformed metadata, and observed an incorrect merge parent exiting nonzero. The selector has no failure override.

CRITERION: AC-03 Every dependency compile uses the event’s verified base, head and merge commit, runs without signing credentials or publishing privileges, and checks the committed dependency resolution. Both platforms build with signing disabled. A failed platform returns a failed check.
VERDICT: not verified
EVIDENCE: The scoped strict TypeScript check passed. I ran the existing Temurin JDK and confirmed that its real 21.0.13.1 output is admitted only by the dependency lane. The Android command requires strict Gradle verification and sets the unsigned property. I verified the checkout identity checks, read-only token, and disabled checkout credential persistence. The prior iOS log reports successful unsigned compilation with locked resolution. The earlier Android probe failed at Java admission, before Gradle. I observed no hosted Android compile or failing Gradle resolution probe at the repaired candidate.

CRITERION: AC-04 GitHub Actions shows the correct platform for a representative native dependency update, an unsigned Android compile with committed locks, and zero native build jobs for a representative web-only dependency update on the candidate workflow.
VERDICT: not verified
EVIDENCE: Earlier draft receipts show a skipped native compile for the Prettier probe, an unsigned iOS Simulator success for the Swift dependency probe, and Android-only selection for the Android probe. The Android job stopped at the old Java guard. The public draft head was still `5b35417e6362d7426ee8b0e47d43c2505ffe02ae` when I checked. The probe input changes are absent from the repaired candidate. A hosted Android success and final-head Delivery remain unverified.

CRITERION: AC-05 The existing label-triggered compile and installed-verification checks retain their behavior.
VERDICT: met
EVIDENCE: All 13 focused Python native-verification tests passed. The existing owner-label, reminder and installed-plan Bun fixtures passed. The labelled workflow and installed-verification script have no diff from the public claim. The actual JDK check and version fixtures confirm that the labelled lane still accepts 21.0.13 and rejects 21.0.13.1.

## Sources

- [GitHub Actions events](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request) documents the PR activity types, merge conflicts and event revisions.
- [GitHub Actions workflow syntax](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax) documents explicit token permissions, concurrency, and native path filter limits.
- [GitHub Actions billing](https://docs.github.com/en/billing/concepts/product-billing/github-actions) documents standard hosted runner pricing for public repositories.
- [Android app signing](https://developer.android.com/studio/publish/app-signing#debug-mode) describes the default debug keystore. Test that the dependency compile path omits it.
