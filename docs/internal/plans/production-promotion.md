---
status: draft
status_description: "Draft for independent review and owner acceptance."
issue: https://github.com/LowGok/my-chef/issues/66
goal: "Promote an exact signed MyChef release into a separately admitted production environment with verified data recovery and rollback."
covers:
  - README.md
  - .github/workflows/
  - deploy/
  - cmd/mychef/
  - cmd/mychef-migrate/
  - internal/config/
  - scripts/
---

# Plan: MyChef production promotion

Define a production runtime separate from Development and Preview. Carry one exact signed release through closed staging, recovery verification, and an approved live promotion.

## Context

### Owner summary

Developers can continue merging validated changes and producing signed artifacts through canonical Delivery. A production rollout will select one verified artifact by digest and bind it to a target, a configuration revision, compatible data and migration inputs, and a rollback candidate. Development fixtures and Preview continue independently.

Before any rollout, rehearse the same install, migration, health, and restore procedure with disposable data in an isolated staging runtime. The production record must include the approved audience and the required website, legal, reviewer, and native dependencies for that release. A separate exact approval controls live promotion and any action on live data, routes, or stores.

### Background

Directly installing the newest image can bypass verification or couple a production restart to development activity. The [existing Delivery documentation](https://github.com/LowGok/my-chef/blob/dc85dd08e3d882c734974683a4100bf1491e0cb2/README.md#github-delivery) says a failed scan can leave an image in the registry and requires consumers to select the final verified digest. The [canonical Delivery run](https://github.com/LowGok/my-chef/actions/runs/50657781414) succeeded for the merged reviewer ingress. A private closed staging rehearsal verified that exact release and a compatible fallback using a disposable store and journal. It supplies evidence for the existing runtime and recovery path. It leaves separate production readiness work. An explicit promotion record around the current publisher and operator path avoids creating a second release pipeline.

## Scope

- A production-only deployment and promotion contract with exact source, image, target, configuration, migration, capacity, and recovery evidence.
- A repeatable closed staging rehearsal, a tested workflow for live preflight and rollback, and a separately approved first production promotion.
- Reconcile active reviewer and legal work as dependencies through their existing owners. Preserve Preview, beta, signup, and newsletter while staging or promoting.
- Development workflow is tracked in #65. Existing store accounts, signing identities, decisions about public availability, and provider or billing changes keep their separate approval paths.

## Design

- Record the originating canonical commit and successful Delivery run. Verify the signed image, its exact digest and attested identity, expected platform, and the final scan and provenance receipts before staging or promotion. Build and promote separate artifacts only when the exact scope requires it. A moving tag cannot select a release.
- Bind the production service to its own service identity, approved origin, configuration and credentials, independent primary and lifecycle journal, and recovery storage. No Development, Preview, or production writable directory is shared between those environments. Prove effective service permissions before any promotion. Protect capacity for the current host and existing services. Use existing infrastructure only after it passes the actual production admission. Bring a specific capacity, security, or availability gap back for a hosting decision.
- Rehearse on an isolated synthetic store. Stop admission or keep it closed, verify the existing state and compatible recovery points, use the candidate migration binary for explicit migration, and validate bounded health. On a first launch use the exact approved production data initialization. A decision to migrate existing live data names the source, write pause, verification and recovery separately. Never silently import Preview users.
- Serialize promotion through the existing operator path. Record the expected current release and the precise new digest, audience, serving revision, inverse and approvals before taking the write slot. If current state differs, reconcile from an authoritative read. After a partial step or lost acknowledgement, keep intake closed where needed, determine what took effect, and require a verified retry or reviewed rollback. A failed readiness probe stops the rollout before ordinary traffic admission.
- Verify rollback with a compatible signed fallback, a saved matching primary snapshot and the current lifecycle journal. Restore into an isolated location first and confirm old sessions and deleted synthetic accounts remain denied. Preserve unrelated routes and all existing service conditions when withdrawing reviewer or production admission. Revalidate restored origin, routing and service state before declaring rollback complete.
- The production operator records the exact live release, effective provider and retention facts, and required outside-network web/API and legal checks. Reviewer and store work retain their respective role and approval gates. A closed reviewer proof does not by itself qualify ordinary production users.

## Acceptance Criteria

- [ ] AC-01: An exact digest can be selected only from a successfully verified canonical Delivery run and is bound to the intended production target, configuration, and dependencies.
- [ ] AC-02: Isolated staging proves the intended runtime identity and storage separation, explicit migration, health, and recoverability while existing service baselines stay healthy.
- [ ] AC-03: The operator procedure refuses overlapping or stale promotion, reconciles an uncertain step, and restores a compatible signed fallback paired with the current lifecycle journal without reviving deleted data or sessions.
- [ ] AC-04: The first separately approved production release has an authoritative serving and route receipt, exact external checks, and any required website, legal, or store receipts recorded for the approved audience.

## Test Plan

| Criterion | Proof |
| --- | --- |
| AC-01 | Verify the actual canonical workflow and artifact receipts. Supply a fixture for a failed or incomplete Delivery, mutable tag, unverified digest, and wrong target. Observe refusal before staging or write admission. |
| AC-02 | Run the proposed install path on isolated synthetic data. Record separate effective identities and storage, mounts and capacity, explicit schema/migration steps, closed and healthy runtime probes, and preserved baseline service checks. |
| AC-03 | In the synthetic release rehearsal exercise a competing promotion, stale current state, and an ambiguous acknowledgement. Prove no repeated write without reconciliation. Restore a compatible signed fallback with a current authoritative journal and verify application state, deletion markers, old session denial, exact rollback configuration and baseline services. |
| AC-04 | With action-time approval, verify deployed source, digest, data initialization or migration, config, audience, origin and route state. Verify the applicable external browser and native journeys, legal URLs and approved provider or store readbacks at the exact serving revision. Record the observed results and inverse in the operator receipt. |

## Tasks

None yet. Plan tasks after the reviewed scope is accepted.

## Open Questions

None before review of the proposed promotion contract. Exact host selection, live data scope, audience, and the activation action must be settled for the release before production admission.

## Review Log

| Date | Review | Kind | Commit | Model | Isolation | Outcome |
| --- | --- | --- | --- | --- | --- |
| 2026-12-21 | R-1 | spec | `49153486c22b0fe7fe692672ebcc37787677d584` | unknown | procedural | One blocking and five should-fix findings. |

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

## Sources

- [Production work item](https://github.com/LowGok/my-chef/issues/66) tracks the production stage.
- [Canonical Delivery run](https://github.com/LowGok/my-chef/actions/runs/50657781414) records success for the merged reviewer ingress.
- [MyChef repository instructions](https://github.com/LowGok/my-chef/blob/dc85dd08e3d882c734974683a4100bf1491e0cb2/AGENTS.md) require explicit migrations and separate authorization for production migration or release.
- [Image delivery contract](https://github.com/LowGok/my-chef/blob/dc85dd08e3d882c734974683a4100bf1491e0cb2/README.md#github-delivery) defines the signed publication path and its final verification requirement.
