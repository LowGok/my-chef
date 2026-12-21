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

## Sources

- [Production work item](https://github.com/LowGok/my-chef/issues/66) tracks the production stage.
- [Canonical Delivery run](https://github.com/LowGok/my-chef/actions/runs/50657781414) records success for the merged reviewer ingress.
- [MyChef repository instructions](https://github.com/LowGok/my-chef/blob/dc85dd08e3d882c734974683a4100bf1491e0cb2/AGENTS.md) require explicit migrations and separate authorization for production migration or release.
- [Image delivery contract](https://github.com/LowGok/my-chef/blob/dc85dd08e3d882c734974683a4100bf1491e0cb2/README.md#github-delivery) defines the signed publication path and its final verification requirement.
