---
status: draft
status_description: "Draft for independent review and owner acceptance."
issue: https://github.com/LowGok/my-chef/issues/66
goal: "Promote an exact signed MyChef release into a separately admitted production environment with verified data recovery and rollback."
covers:
  - README.md
  - Dockerfile
  - .dockerignore
  - go.mod
  - go.sum
  - .github/workflows/
  - web/
  - deploy/
  - cmd/mychef/
  - cmd/mychef-migrate/
  - internal/config/
  - internal/store/
  - scripts/
---

# Plan: MyChef production promotion

Define a production runtime separate from Development and Preview. Carry one exact signed release through closed staging, recovery verification, and an approved live promotion.

## Context

### Owner summary

Developers can continue merging validated changes and producing signed artifacts through canonical Delivery. A production rollout will select one verified artifact by digest and bind it to a target, a configuration revision, compatible data and migration inputs, and a rollback candidate. Development fixtures and Preview continue independently.

Before rollout, rehearse install, migration, admission, restart and recovery with disposable data. Keep traffic closed if the exact restart gate fails. Once production accepts writes, recovery must preserve those writes. Keep the affected lane closed for repair when safe rollback cannot be proved. The production record must include the approved audience and required website, reviewer, newsletter, legal and native dependencies. A separate exact approval controls live promotion and any action on live data, routes, or stores.

### Background

Directly installing the newest image can bypass verification or couple a production restart to development activity. The [existing Delivery documentation](https://github.com/LowGok/my-chef/blob/dc85dd08e3d882c734974683a4100bf1491e0cb2/README.md#github-delivery) says a failed scan can leave an image in the registry and requires consumers to select the final verified digest. The [canonical Delivery run](https://github.com/LowGok/my-chef/actions/runs/50657781414) succeeded for the merged reviewer ingress. A private closed staging rehearsal verified that exact release and a compatible fallback using a disposable store and journal. It supplies evidence for the existing runtime and recovery path. It leaves separate production readiness work. An explicit promotion record around the current publisher and operator path avoids creating a second release pipeline.

## Scope

- A production-only deployment and promotion contract with exact source, image, target, configuration, migration, capacity, and recovery evidence.
- A repeatable closed staging rehearsal, a tested workflow for live preflight and rollback, and a separately approved first production promotion.
- Reconcile active reviewer and legal work as dependencies through their existing owners. Preserve Preview, beta, signup, and newsletter while staging or promoting.
- Development workflow is tracked in #65. Existing store accounts, signing identities, decisions about public availability, and provider or billing changes keep their separate approval paths.

## Design

- Record the originating canonical commit and successful Delivery run. Require that run's final `container-release` artifact. Verify the signed image, exact source and digest bindings, attested identity, expected platform, and final scan and provenance receipts before staging or promotion. A successful CI run that skipped publication, receipt from another run, or moving tag cannot select a release.
- Bind the production service to its own service identity, approved origin, configuration and credentials, independent primary and lifecycle journal, and recovery storage. No Development, Preview, or production writable directory is shared between those environments. Prove effective service permissions before any promotion. Protect capacity for the current host and existing services. Use existing infrastructure only after it passes the actual production admission. Bring a specific capacity, security, or availability gap back for a hosting decision.
- Rehearse on an isolated synthetic store. Keep admission closed, verify existing state and compatible recovery points, use the selected migration binary, and verify process health. Ordinary admission starts closed on each restart. The production operator binds exact signed release, current instance, config, storage and scoped route evidence before reopening under explicit applicable approval through the existing guarded operator path. Verify a real scoped journey after reopening. Process readiness is a separate check. On a first launch use the exact approved data initialization. Migrating live data requires its own identified source, write pause, approval and recovery. Preview records are outside this migration.
- Serialize promotion through the existing operator path. Record the expected current release and the precise new digest, audience, serving revision, inverse and approvals before taking the write slot. If current state differs, reconcile from an authoritative read. After a partial step or lost acknowledgement, keep intake closed where needed, determine what took effect, and require a verified retry or reviewed rollback. A failed readiness probe stops the rollout before ordinary traffic admission.
- Rehearse a compatible signed fallback against an isolated, protected copy of a consistent primary and lifecycle journal. The restore process may mutate its trial journal copy. The authoritative pair stays outside the trial's effective permissions. Verify neither authoritative store changed, and reject stale trial evidence if the paired recovery inputs change before cutover.
- The pre-promotion snapshot is eligible only while the candidate has accepted no durable writes. A successful user change after that boundary must survive a demonstrated recovery or fallback based on current consistent data. If a compatible recovery cannot preserve those writes and deletion history, fence admission, retain the authoritative pair, and request approval to repair forward. Permit withdrawal and service or route rollback alone never justify restoring stale data. Revalidate actual origin, route, compatible store, and user-visible service state before declaring recovery complete.
- Before ordinary admission, compare the exact route and permit layout with active App Review. Reviewer and ordinary permits on a single listener cannot be open together. Preserve any active App Review through an independently verified layout with isolated writer authority, or require an exact owner-approved handover when reviewer access can end. If App Review remains active, recheck its real reviewer journey after changing ordinary admission.
- For any rollout admitting ordinary signup, the newsletter owner must verify the namespace and an approved transition that preserves existing subscriber identity and allowed proof actions. Keep exclusive ownership of each writable state pair. Prove the existing-subscriber signup and proof behavior in a synthetic rehearsal. Keep signup closed when this dependency is unresolved.
- Record the exact live release, effective provider and retention facts, and required outside-network web/API and legal checks. Reviewer and store actions retain their role and approval gates. Closed reviewer evidence supports staging.

## Acceptance Criteria

- [ ] AC-01: Only the exact digest in the verified final artifact from a successful canonical publish run can be selected. It is bound to the intended production target, configuration, and dependencies.
- [ ] AC-02: Isolated staging proves identity, separation, migration, backup verification and restart with explicit reopening. Existing service baselines stay healthy.
- [ ] AC-03: The operator procedure refuses overlapping or stale promotion and reconciles an uncertain step. A trial restore changes only its protected copies. Recovery preserves durable writes, deletion history and old-session denial, or keeps the affected lane closed pending an approved forward repair.
- [ ] AC-04: The first separately approved production release has authoritative serving and route receipts, verified external journeys, and the required reviewer, newsletter, website, legal and store evidence for the approved audience.

## Test Plan

| Criterion | Proof |
| --- | --- |
| AC-01 | Verify the actual canonical job and final `container-release` artifact. Reject a green run with skipped publication, failed or incomplete verification, a receipt with another run's commit or digest, a mutable tag, and wrong target before staging or write admission. |
| AC-02 | Rehearse install on isolated synthetic data. Record effective identity, mounts, capacity, explicit migration, closed and ready probes, and intact baselines. Restart to closed admission, verify release and instance evidence, explicitly reopen under test authorization, and verify sign-in and a scoped write. |
| AC-03 | Exercise competing promotion, stale inputs and ambiguous acknowledgement. Verify a copied pair is used and the authoritative stores stay byte-identical while closed. Change the authoritative journal and require a fresh verification cycle. Commit a synthetic Shopping write after the pre-promotion snapshot, then prove it survives compatible recovery or observe admission staying closed for forward repair without discarding the write. Verify deletion markers, old-session denial and exact route inverse. |
| AC-04 | With action-time approval verify deployed source, digest, data initialization or migration, config, audience, origin and route state. Check ordinary browser and native journeys, all applicable legal URLs and provider or store readbacks. Verify App Review stays accessible from outside the host if its window is active. For ordinary signup, verify the reviewed namespace, single writer, and synthetic same-ID signup and proof actions before the corresponding live gate. Recheck real user-facing authority after any authorized restart or reopening. |

## Tasks

None yet. Plan tasks after the reviewed scope is accepted.

## Open Questions

Exact host selection, live data scope, audience, activation and any reopening authority must be settled for the release before production admission. An unresolved reviewer handover or newsletter namespace transition holds the applicable production gate.

## Review Log

| Date | Review | Kind | Commit | Model | Isolation | Outcome |
| --- | --- | --- | --- | --- | --- |
| 2026-12-21 | R-1 | spec | `49153486c22b0fe7fe692672ebcc37787677d584` | unknown | procedural | One blocking and five should-fix findings. |
| 2026-12-21 | R-2 | spec | `ea9151ff047b4391a8bd03d742f859c68f7e93fa` | unknown | procedural | One blocking and three should-fix findings. |

### R-1

FINDING: F-01
KIND: factual
SEVERITY: blocking
WHERE: Owner summary, Design, AC-03, Test Plan AC-03
EVIDENCE: The draft uses a saved primary snapshot and the current lifecycle journal for rollback, including after a partial rollout. Shopping writes persist in the primary database at `internal/store/shopping.go:110-115` and `:264-274`. Restore starts with the snapshot and reconciles selected lifecycle state at `internal/store/backup.go:205-265`. The AC-03 rehearsal can pass while dropping Shopping changes committed after the snapshot.
PROPOSAL: Limit pre-promotion snapshot rollback to the period before the candidate accepts durable writes. After that point, require a demonstrated rollback that preserves those writes or keep admission closed and repair forward. Rehearse a write after the snapshot and verify it survives recovery.

FINDING: F-02
KIND: factual
SEVERITY: should-fix
WHERE: Design, AC-02, AC-03, Test Plan AC-02 and AC-03
EVIDENCE: The draft says to restore into an isolated location first while supplying the current lifecycle journal. `internal/store/backup.go:212-248` opens the supplied journal writable and reconciles intents and deletions. `internal/store/lifecycle_journal.go:619-635` can commit a prepared deletion during reconciliation. Isolating the output primary alone leaves the authoritative journal exposed to a trial restore.
PROPOSAL: Require isolated restore verification to use a protected, consistent copy of the authoritative journal and its paired inputs. Verify that the trial leaves both live stores unchanged and that journal drift invalidates the trial before an authorized cutover.

FINDING: F-03
KIND: factual
SEVERITY: should-fix
WHERE: Scope, Design, AC-04, Test Plan AC-04, Open Questions
EVIDENCE: `internal/http/public_reviewer_control.go:78-83` and `:121-131` make reviewer and ordinary permits mutually exclusive on one listener. The draft keeps App Review under its existing owner while leaving the production route arrangement open. AC-04 can pass an ordinary journey after displacing the reviewer route needed by an active store submission.
PROPOSAL: Require a verified route and permit layout that preserves active App Review, or an exact owner-approved handover when reviewer access can end. Add an external check of the reviewer journey and its route after enabling ordinary admission whenever App Review remains active.

FINDING: F-04
KIND: factual
SEVERITY: should-fix
WHERE: Design, AC-02, AC-03, AC-04, Test Plan AC-02 through AC-04
EVIDENCE: `cmd/mychef/main.go:176-179` closes ordinary admission on every startup, and `internal/store/public_native_identity.go:226-238` retires the prior permit. `/readyz` checks schema and email readiness at `internal/http/api.go:583-595`. A release can pass the launch check and leave users unable to sign in after a routine restart even though the service reports ready.
PROPOSAL: Define who can restore admission after restart, which release and instance evidence they must revalidate, and which approval covers reopening. Exercise a restart during rehearsal and verify the external journey after an authorized reopening.

FINDING: F-05
KIND: factual
SEVERITY: should-fix
WHERE: Scope, Design, AC-04, Test Plan AC-04, Open Questions
EVIDENCE: The draft allows fresh production initialization and requires preserving newsletter behavior. `docs/internal/plans/newsletter-production-runtime.md:35` and `:85-91` reserve its namespace for same-ID public signup. `cmd/mychef/main.go:148-175` and `cmd/mychef/newsletter_serve.go:99-125` take exclusive locks on both stores. Leaving newsletter on its existing pair while admitting signup against a fresh pair can pass a generic signup check and break the same-ID contract.
PROPOSAL: For any release that admits ordinary signup, require the newsletter owner to confirm the applicable namespace and an approved transition that preserves subscriber IDs and proof actions. Rehearse signup for an existing synthetic subscriber and confirm that the selected topology never contends for a writable store.

FINDING: F-06
KIND: factual
SEVERITY: should-fix
WHERE: `covers`, Design, AC-01, Test Plan AC-01
EVIDENCE: `.github/workflows/delivery.yml:280-301` builds the image from the root context and `:313-343` verifies and records the published digest. `scripts/container_release.py:145-150` permits a green run with publication skipped. The draft omits the root image build inputs and the `internal/store/` recovery implementation from `covers`. Its test row does not explicitly reject a green run that produced no release or a receipt whose commit or digest belongs to another run.
PROPOSAL: Add the applicable image build and store recovery paths to `covers`. Require the actual final `container-release` artifact from the successful canonical run and test both skipped publication and a mismatched receipt.

### R-2

FINDING: F-01
KIND: factual
SEVERITY: blocking
WHERE: Owner summary, Design, AC-03, Test Plan AC-03
EVIDENCE: R-2 makes the pre-promotion snapshot eligible until the candidate accepts a durable write. A prior release or background worker can still commit after that snapshot. Closing ordinary admission leaves startup reconciliation and lifecycle workers able to write, as shown at `cmd/mychef/main.go:176-194` and `:373-399`. The new AC-03 proof checks only a candidate Shopping write and can pass while a prior release's committed change is lost.
PROPOSAL: Fence and drain all writers for the snapshot cut and verify that neither store advanced before stale-snapshot rollback. Rehearse a write from the prior release after an earlier snapshot and require the operator to preserve it or refuse the rollback.

FINDING: F-02
KIND: factual
SEVERITY: should-fix
WHERE: Scope, Design, AC-03, Test Plan AC-03
EVIDENCE: R-2 requires rehearsing a compatible signed fallback in Design, but AC-03 and its proof can pass by leaving admission closed for forward repair. No separate proof requires that the exact signed fallback actually starts and serves a verified journey from a recovered pair when rollback is safe. The issue's requested signed rollback can therefore remain undemonstrated.
PROPOSAL: Require a successful signed-fallback rehearsal as a separate outcome, with a recovered pair and a scoped journey. Keep the fail-closed forward-repair case as a second scenario for post-admission writes.

FINDING: F-03
KIND: factual
SEVERITY: should-fix
WHERE: Design, AC-02, Test Plan AC-02
EVIDENCE: R-2 requires explicit staging admission and a scoped write, but it does not bind that rehearsal to fixture providers. `AGENTS.md:12-15` requires disposable SQLite and fake providers for tests. The main runtime starts its mail worker at `cmd/mychef/main.go:319-326` and can start a push worker at `:407-425` independently of ordinary admission. A synthetic primary and a closed route do not establish that the rehearsal avoids live provider effects.
PROPOSAL: Require isolated staging to use synthetic identities, fixture providers and no production write credentials. Record those effective bindings before the process starts and verify any production provider facts separately under their applicable approvals.

FINDING: F-04
KIND: factual
SEVERITY: should-fix
WHERE: `covers`, Design, AC-01, AC-02, AC-03, AC-04
EVIDENCE: R-2 adds root build inputs and `internal/store/`, but `Dockerfile:16-24` also builds from `migrations/` and `cmd/mychef-import-worker/`. The public admission gate in `internal/http/public_reviewer_control.go:123-133` is central to the revised restart and App Review criteria and remains outside `covers`. The pinned feature-document convention requires paths whose changes can affect the feature.
PROPOSAL: Add the production image inputs and the implementation paths that control migrations, admission and session recovery to `covers`.

## Sources

- [Production work item](https://github.com/LowGok/my-chef/issues/66) tracks the production stage.
- [Canonical Delivery run](https://github.com/LowGok/my-chef/actions/runs/50657781414) records success for the merged reviewer ingress.
- [MyChef repository instructions](https://github.com/LowGok/my-chef/blob/dc85dd08e3d882c734974683a4100bf1491e0cb2/AGENTS.md) require explicit migrations and separate authorization for production migration or release.
- [Image delivery contract](https://github.com/LowGok/my-chef/blob/dc85dd08e3d882c734974683a4100bf1491e0cb2/README.md#github-delivery) defines the signed publication path and its final verification requirement.
