---
status: complete
status_description: "Local handover checks and independent review passed. Production still requires two signed releases to serve the restored customer journeys under #66."
branch: feat/account-continuity
issue: https://github.com/LowGok/my-chef/issues/67
goal: "Customers can sign up, sign in and delete accounts while existing and new subscribers retain control over their email choices during production handover."
covers:
  - cmd/mychef/
  - internal/auth/
  - internal/config/newsletter.go
  - internal/http/newsletter.go
  - internal/newsletter/
  - internal/store/
  - docs/internal/plans/newsletter-production-runtime.md
  - docs/internal/plans/production-promotion.md
---

# Plan: Account continuity during production handover

A reader who creates an account keeps the same subscription decision. A customer who never requested the newsletter can still delete their account.

## Context

### Owner summary

Keep the current receiver serving the website until a signed app can take over registration and newsletter requests. One process at a time may write to the account database and its deletion journal. A planned restart on both intact files preserves valid withdrawal links. A backup restore discards old confirmation links and returns confirmed subscriptions to pending. A reader must confirm again before receiving mail. Preserve withdrawals and erasures in either case (internal/store/account_restore.go:155-164,183-186,288-292). A valid, unused withdrawal link for an unchanged mailbox can still stop mail on a restored pair with a current ownership journal.

The [isolated signup test](https://github.com/LowGok/my-chef/issues/67#issuecomment-8111469559) used fake mail. The private candidate at b5fab2c served a restored test pair. The two signed apps from [the recovery report](https://github.com/LowGok/my-chef/issues/64#issuecomment-8111227850) still failed readiness on that pair. Production handover remains closed.

GitHub signs the release only from main (.github/workflows/delivery.yml:186-191,302-314). Test the exact feature commit before merge. After merge, repeat the journeys with both signed apps under #66 before admitting customers. This revision awaits independent review and owner acceptance.

### Background

A handover that drops consent history can restore unwanted mail. Keeping the standalone receiver on its original files protects today's service, but a second independent store would let the same address make conflicting decisions. An intact pair with one writer lets the app honour valid withdrawal links for the same owner. The promotion plan requires that proof before ordinary signup (docs/internal/plans/production-promotion.md:61).

At 4210840 the application opens its lifecycle journal at cmd/mychef/main.go:164. The store already offers a conditional check for an existing binding (internal/store/newsletter_identity.go:258). Account deletion starts tracking every user before it reads the account incarnation (internal/store/account_delete.go:154,167). The dedicated receiver has its own readiness calculation (cmd/mychef/newsletter_serve.go:77). The full app supplies a constant negative compatibility result (cmd/mychef/newsletter_runtime.go:17-18). The isolated failure and proposed checks are tracked in [#67](https://github.com/LowGok/my-chef/issues/67).

## Scope

Include startup on the existing paired stores, subscriber promotion, account deletion, email changes, subscription requests, withdrawal, role handover and recovery qualification. Keep current privacy defaults, confirmation and withdrawal link lifetimes, sender purposes and retention settings. Exclude live migrations, campaign sends, new providers, analytics enrolment, push, billing, Preview changes, listing changes and traffic activation.

## Design

Verify the stored identity binding before starting workers. Use ConfigureNewsletterIdentityIfBound with the configured rate key in the ordinary application. Reject missing or mismatched authority on a bound store. Leave unbound stores alone. Only an explicit migration can initialise the namespace (internal/store/newsletter_identity.go:258).

Authenticate deletion under the account lock. Before removing a known user, run validateNewsletterIdentityPostState with the existing primary transaction and the separate journal record. Require the current account incarnation, identity class, ownership epoch for an app account and matching consent. Refuse missing evidence for a former subscriber, conflicting records or read failures before any purge. An ordinary account with no ownership epoch, no subscription and no newsletter record or outstanding subscriber proof may still obtain a deletion receipt. Preserve newsletter-only erasure under its own authority. The validator uses the caller’s transaction and compares both classes (internal/store/newsletter_identity_journal.go:366-435 and internal/store/newsletter_lifecycle.go:92).

On verified signup, preserve the contact ID and subscription. On a verified email change to a contact address, retain the signed-in account and retire the destination placeholder. Transfer the destination decision, locale, source and consent version with a new revision. Invalidate prior links from both addresses. An address with no subscription grants no email permission (internal/auth/newsletter_email_change_test.go:13-74,94).

Use the full application’s real readiness callbacks at startup and on requests. Verify the store binding, identity reconciliation, worker health, delivery readiness, service authentication, consent settings and approved retention. Keep compatibility closed if a check fails. Preserve withdrawal when capture is paused. Exercise enabled mode through the application with an isolated delivery transport. Fixture mode alone skips compatibility (internal/config/newsletter.go:62-68,123-138 and cmd/mychef/main.go:460-465).

For a planned switch, drain writes and keep both current files together under exclusive control. Check their version, namespace and admission state before starting the next writer. On this intact pair, old but valid withdrawal links must still work. A receiver may recover only its own routes on a compatible current pair. See docs/internal/plans/production-promotion.md:38,61.

Use a separate unpublished copy for a backup restore. Reconcile it against the authoritative current journal. Turn confirmed subscriptions into pending decisions, preserve withdrawals and erasures, discard queued sends and invalidate confirmation links from the snapshot. Keep valid unspent withdrawal authority for the same owner. Replayed withdrawals remain harmless. Keep admission closed if any acknowledged writes are missing, the pair is inconsistent, or no signed runtime can serve it. See internal/store/backup.go:261 and internal/store/account_restore.go:155-164,183-186,288-304.

For this handover, the invalidation rule in docs/internal/plans/newsletter-production-runtime.md:91 applies to prior confirmation, queued mail and obsolete authority. For a bound restore, preserve only an existing, unspent, unexpired withdrawal for the same current mailbox and account incarnation at the journal revision. Require matching key version and address tag for a bound proof. A legacy mailbox proof must resolve to that same current owner. No restore grants permission to send. A consumed link can acknowledge an earlier withdrawal without changing a later choice. Follow internal/store/account_restore.go:288-350 and internal/newsletter/minimisation_restore_test.go:479-503.

Before merge, build the exact feature commit and record its digest. Rehearse on isolated disposable pairs with fake delivery. Exercise the candidate as its own replacement across a clean restart and restore. Record the results of testing the available signed versions separately. A failed fallback leaves recovery open. A passing local build provides no authority to switch writers.

After canonical Delivery signs the merged source, #66 must verify the exact candidate and a distinct signed fallback on independent protected copies. Repeat the AC-05 journeys and check both stores against the committed writes. Record the source, image digests, Delivery runs, readiness and customer results for each. If either fails, keep admission closed and retain the current writer. Require separate rollout approval (docs/internal/plans/production-promotion.md:38,59 and .github/workflows/delivery.yml:302-343).

## Acceptance Criteria

- [x] AC-01: A correctly bound pair starts twice. A mismatched key, missing required authority or competing writer prevents admission. A fresh unbound store stays unbound.
  Evidence: TestAccountContinuityStartup and TestAccountContinuityHandover started the matched pairs twice. Missing or changed keys, foreign journals and competing writers stopped startup. The fresh store stayed unbound.
- [x] AC-02: Confirmed, pending and withdrawn readers keep their account identity, existing consent record, retained locale and analytics choice through verified signup, login and restart. An old email proof cannot control a replacement account. Verified email changes preserve the signed-in user and the destination consent decision. Old proofs from both owners lose authority.
  Evidence: The migrated signup and email-change tests in internal/auth passed for pending, confirmed and withdrawn readers. They reopened both stores, compared retained choices and denied old proofs. The isolated clients exercised browser sessions and both native protocols.
- [x] AC-03: An authenticated customer can delete an ordinary or promoted account exactly once. Invalid sessions and ambiguous ownership leave the user and consent intact. Deleted sessions stay denied after restart. A same-incarnation class or ownership epoch mismatch leaves both journals and the account unchanged.
  Evidence: The bound deletion tests in internal/store passed for ordinary and promoted users, inconsistent authority and interrupted commits. TestAccountContinuityHandover rejected both mixed pairs. TestPublicOrdinaryAccountProfileAndDeletion exercised the browser and native routes. The isolated customer probe denied a deleted login after recovery.
- [x] AC-04: The full application accepts eligible subscriptions only with all production prerequisites satisfied. Pausing subscription requests preserves withdrawal. Replays and stale confirmation cannot reverse withdrawal.
  Evidence: TestOrdinaryNewsletterCapture passed with the full readiness callbacks and an HTTP 202 response. Each missing prerequisite denied capture. TestOrdinaryNewsletterPauseKeepsWithdrawalUsable preserved withdrawal and denied stale confirmation.
- [x] AC-05: An exclusive transfer of the intact current pair preserves committed decisions and valid withdrawal rights. Backup restore requires fresh confirmation before sending, honours withdrawals and erasures and rejects old confirmation links. Both paths keep admission closed until account and shopping writes are accounted for.
  Evidence: TestNewsletterPairWithdrawalAcrossRestartAndRestore and the bound and unbound restore suites passed. The local customer probe checked the recovered password, denied deleted and expired sessions, and found the committed web and mobile shopping writes. The signed release checks in #66 remain open.

## Test Plan

| Criterion | Proof |
| --- | --- |
| AC-01 | Exercise absent, matching, incorrect and missing keys against disposable migrated pairs. Start a competing writer for each file and check that all workers stay closed on refusal. |
| AC-02 | Register each contact class with fake delivery. Compare both journals and preferences, repeat signup and rotate browser and mobile API sessions. On the migrated pair run TestNewsletterDestinationEmailChangePreservesAccountAndConsent in both orders for pending, confirmed and withdrawn destinations. Restart, check one surviving customer, unchanged destination choice and refusal of old proofs for both addresses. Exercise an address without consent and reuse the old address. |
| AC-03 | Reproduce app-only deletion on the baseline. Test app-only and promoted users, wrong sessions, orphaned history, wrong incarnation and journal read failure. Remove the journal entry while keeping an app subscription and require refusal without a deletion receipt. Hold incarnation fixed while independently changing class and ownership epoch. Verify the user, subscription, old session and receipt count stay unchanged on refusal. Interrupt before and after primary commit, reconcile twice and check one deletion receipt, unrelated users and denied deleted sessions after restart. |
| AC-04 | In enabled mode on a bound synthetic pair with outbound mail blocked and a local delivery double, call the ordinary app readiness endpoint and actual subscribe handler. Require ready and HTTP 202 from the authenticated request (internal/http/newsletter.go:48-73). Break the binding and each other prerequisite separately. Require refusal and zero queued subscriptions. In the fixture verify new pending contacts and both proof types after each start, paused collection, repeated withdrawal, stale confirmation and invalid callers. |
| AC-05 | Before merge, rehearse the exact local build on separate disposable pairs and record the available signed recovery results. Before live admission, repeat every check below with the signed candidate and distinct signed fallback under #66. With exclusive locks, restart intact and exercise an outstanding withdrawal. For unbound data run TestRestoreNewsletterRequiresFreshConfirmationAndKeepsAppAccount and TestRestoreNewsletterResetFailureDoesNotPublish. For a bound restore run TestMinimisationRestorePreservesKnownOutstandingWithdrawal and TestMinimisationRestoreCurrentWithdrawalOverridesEveryOlderCopy. Use pending and confirmed contacts and require withdrawal to change each restored subscription to unsubscribed. Reject expired, substituted and mismatched proofs, verify no consent revival, fresh confirmation, no automatic sends and retained erasure. Check both recovery paths for password reset, committed web and mobile shopping writes, stale or torn inputs and byte-identical sources. |

## Tasks

- [x] T1 `cmd/mychef/account_continuity_test.go` - Reproduce refused startup on the migrated pair. Check two starts, no automatic binding, key rejection and competing locks before workers run (AC-01)
- [x] T2 `cmd/mychef/main.go` - Verify the existing binding before opening the journal and starting workers. Pass T1 and the standalone receiver readiness tests (AC-01)
- [x] T3 `internal/store/account_delete_test.go`, `internal/store/newsletter_lifecycle_test.go` - Reproduce refusal of app-only deletion and false acceptance of conflicting ownership. Check class, ownership epoch, incarnation, residual subscription, missing authority, normal erasure and interruption on each side of commit (AC-03)
- [x] T4 `internal/store/account_delete.go` - Resolve ownership before the purge in the existing account transaction. Keep app-only and promoted deletion available when records agree. Pass T3, including duplicate reconciliation and revoked sessions (AC-03)
- [x] T5 `internal/auth/newsletter_signup_test.go`, `internal/auth/newsletter_email_change_test.go` - Exercise pending, confirmed and withdrawn readers on a migrated pair. Compare account IDs, destination choices and proof replay in both confirmation orders after restart, including a destination without prior consent (AC-02)
- [x] T6 `cmd/mychef/newsletter_runtime_test.go`, `internal/http/newsletter_test.go` - Reproduce refusal under enabled settings with a bound disposable pair, local delivery and the ordinary app callbacks. Verify each missing prerequisite, paused capture and continued withdrawal (AC-04)
- [x] T7 `cmd/mychef/main.go`, `cmd/mychef/newsletter_runtime.go` - Tie full-app readiness and request admission to the verified binding and current operational checks. Pass T6 with no fixture exemption in enabled mode and no change to receiver isolation (AC-01, AC-04)
- [x] T8 `internal/newsletter/minimisation_restore_test.go`, `internal/newsletter/restore_test.go`, `internal/store/backup_test.go` - Exercise the intact pair and restored backup separately. Require current withdrawals, fresh confirmation, committed deletion and no queued dispatch. Reject stale, substituted and torn inputs (AC-05)
- [x] T9 `cmd/mychef/account_continuity_test.go`, `docs/internal/plans/account-continuity.md` - Exercise the web and both native protocols across signup, session rotation, restart, password recovery, shopping changes, deletion and paused handover. Test the local candidate on disposable copies and record any failed signed recovery attempts. Keep the signed rehearsal open under #66 (AC-01, AC-02, AC-03, AC-04, AC-05)
  Evidence: Run `go test -count=1 -run ^TestAccountContinuityHandover$ ./cmd/mychef` and `python3 scripts/rewrite.py test`. With the baseline startup implementation restored through a Go overlay, TestAccountContinuityHandover timed out on the first migrated start. The feature passed both valid restarts and refused both crossed journals. The isolated API journeys exercised signup, password recovery, browser and mobile session rotation, shopping writes, deletion and a closed restart. The signed applications failed the recovery probe before admission. The isolated receiver resumed collection after the app stopped. The local tests cover iOS and Android API calls. Physical installs remain outside this check. All Go packages, 25 Python cases, TypeScript and lint passed. The default Bun run timed out on API generation at five seconds. The same 184 cases passed with the local HTTPS fixture and a 30-second test timeout. No project timeout changed.

- [x] T10 `docs/internal/plans/account-continuity.md` - Record the tested commit, binary digest and separate restart and restore results. Identify the outstanding signed journeys for #66 and verify that neither a receiver nor an unsigned app qualifies for production recovery (AC-05)
  Evidence: Local executable from `b5fab2c06ce698be1741da2def334c6c9f3bab02`, SHA-256 `39d343a83530baa07c6ab8292b1bbcb94d1b85de1af30d0366118a2d7d344c5f`. The isolated intact handover kept the subscriber ID, original withdrawal authority and customer writes across two starts. The signed receivers resumed their own routes under exclusive control. On a separate restored copy the local candidate admitted the recovered customer, preserved browser, iOS and Android shopping writes and denied the deleted login. The source pair stayed byte-identical. Both signed apps (0.23.5 and 0.23.9) failed readiness on that restore. The local binary has no Delivery signature. Under #66, require distinct verified images and repeat the customer and consent journeys on both paths before opening admission. A receiver covers newsletter traffic only. Run `go test ./cmd/mychef ./internal/auth ./internal/http ./internal/store ./internal/newsletter` for the local regressions.

## Open Questions

None.


## Review Log

| Date | Review | Kind | Commit | Model | Isolation | Outcome |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-27 | R-1 | spec | `37795ebbf08eb7338c23d3126e07dcc94b265a34` | unknown | procedural | Two blocking and two should-fix findings. Model identity unattested. |
| 2026-12-27 | R-2 | spec | `f43b07ca443bd91941957dd1cb982c906f378ce1` | unknown | procedural | One should-fix finding on bound withdrawal. Model identity unattested. |
| 2026-12-27 | R-3 | spec | `4e6ad95c27160c0fde5a95b921d93e64c864cbda` | unknown | procedural | No findings. Reviewer model identity unattested. |
| 2026-12-27 | R-3 | spec | `4e6ad95c27160c0fde5a95b921d93e64c864cbda` | n/a | n/a | accepted by owner |
| 2026-12-27 | R-4 | spec | `084a1e37861eb2a89de1c40d86a0b42bcc291138` | unknown | procedural | No findings. Reviewer model identity unattested. |
| 2026-12-28 | R-4 | spec | `084a1e37861eb2a89de1c40d86a0b42bcc291138` | n/a | n/a | accepted by owner |
| 2026-12-28 | R-5 | implementation | `cb62805fbb87c9710c17c3e61193ceaa05fe46b7` | unknown | procedural | All five criteria met on disposable stores. The signed release rehearsal remains open under #66. |

### R-1

FINDING: F-01
KIND: factual
SEVERITY: blocking
WHERE: Owner summary, Design (planned switch), AC-05, Test Plan AC-05
EVIDENCE: The plan requires recovery to preserve all committed newsletter decisions and asks the operator to restore a copy and exercise an outstanding withdrawal. internal/store/backup.go:261 calls RestoreNewsletterIdentities on a bound restore. docs/internal/plans/newsletter-production-runtime.md:91 requires restored consent to become pending and old links to fail. The plan gives no way to distinguish a current pair transferred intact from a backup restored under those rules.
PROPOSAL: Specify separate checks for an intact current pair and a backup restore. Exercise the outstanding withdrawal on the intact pair, then verify pending consent, invalid old links and preserved erasure on restore. Keep admission closed if the recovery path cannot preserve required writes.
FINDING: F-02
KIND: factual
SEVERITY: blocking
WHERE: Design (account deletion), AC-03, Test Plan AC-03
EVIDENCE: The deletion rule compares the incarnation and rejects missing history, but a matching incarnation can still have a different ownership epoch or identity class. internal/store/newsletter_identity_transaction.go:191-202 retires a known identity after the user disappears and skips an unknown app user. internal/store/newsletter_identity_journal.go:26 stores the ownership epoch separately. The test row covers a wrong incarnation but omits a same-incarnation ownership mismatch.
PROPOSAL: Require the journal class and ownership epoch to match the promoted account before removing it. Test a mismatched epoch and a contact record on the same incarnation, checking that the account, consent and deletion receipt count stay unchanged.
FINDING: F-03
KIND: factual
SEVERITY: should-fix
WHERE: Scope, Design (subscriber promotion), AC-02, Test Plan AC-02
EVIDENCE: The plan includes email changes but tests only changing the email and replaying old links. internal/auth/email_change.go:335-364 takes a different path when the proposed address already belongs to a newsletter contact. internal/auth/newsletter_email_change_test.go:13-74 checks that the signed-in account survives and both sets of prior proofs lose authority. The proposed test could pass while this path fails on the bound pair.
PROPOSAL: Specify which account and subscription survive a verified change to an existing contact address. Exercise that path on the migrated pair for pending, confirmed and withdrawn destinations, then verify account identity, consent and both sets of old proofs after restart.
FINDING: F-04
KIND: factual
SEVERITY: should-fix
WHERE: Design (startup and readiness), AC-04, Test Plan AC-04
EVIDENCE: internal/config/newsletter.go:123-138 lets fixture mode bypass identity compatibility. cmd/mychef/main.go:460-465 supplies the actual production callbacks. The test plan checks the production calculation alone and sends requests only in fixture mode, so it could pass with a constant negative compatibility result still wired into the production application at cmd/mychef/newsletter_runtime.go:17-18.
PROPOSAL: Exercise the ordinary application's actual readiness callbacks with enabled settings, a bound synthetic pair and isolated delivery. Require a positive result through the subscription handler and a refusal after compatibility fails, keeping external delivery disabled.

### R-2

FINDING: F-01
KIND: factual
SEVERITY: should-fix
WHERE: Owner summary, Design (backup restore), AC-05, Test Plan AC-05
EVIDENCE: The revision requires a valid withdrawal after restore, but both named tests create their own stores without binding newsletter identity (internal/newsletter/restore_test.go:47-69,95-114). The second test consumes the withdrawal before backup recovery, requires every restored decision to be pending and accepts ErrProof on replay (internal/newsletter/restore_test.go:142,167-178). Neither test proves a current link can withdraw after the bound restore. The existing bound test at internal/newsletter/minimisation_restore_test.go:479-503 requires the link to change the restored state to unsubscribed. The earlier runtime plan at docs/internal/plans/newsletter-production-runtime.md:91 says all old links remain invalid.
PROPOSAL: Add TestMinimisationRestorePreservesKnownOutstandingWithdrawal and TestMinimisationRestoreCurrentWithdrawalOverridesEveryOlderCopy to the bound recovery checks. State which withdrawal links survive the reset and reconcile the earlier runtime plan's blanket invalidation rule.

### R-3

NO FINDINGS

### R-4

NO FINDINGS

### R-5

TARGET: cb62805fbb87c9710c17c3e61193ceaa05fe46b7
CRITERION: AC-01 A correctly bound pair starts twice. A mismatched key, missing required authority or competing writer prevents admission. A fresh unbound store stays unbound.
VERDICT: met
EVIDENCE: At cb62805, go test -count=1 -run 'AccountContinuity|OrdinaryNewsletterCapture' ./cmd/mychef passed with loopback access. The executable started twice on the matched stores, refused missing and changed keys, either locked file and both crossed journals, and left fresh storage unbound.
CRITERION: AC-02 Confirmed, pending and withdrawn readers keep their account identity, existing consent record, retained locale and analytics choice through verified signup, login and restart. An old email proof cannot control a replacement account. Verified email changes preserve the signed-in user and the destination consent decision. Old proofs from both owners lose authority.
VERDICT: met
EVIDENCE: At cb62805, the Newsletter tests in internal/auth passed. Bound signup and destination changes reopened both stores, checked login, identity and consent for all three states and both proof orders, and rejected obsolete proofs. Separate tests covered analytics on and off, deleted contacts and address reuse.
CRITERION: AC-03 An authenticated customer can delete an ordinary or promoted account exactly once. Invalid sessions and ambiguous ownership leave the user and consent intact. Deleted sessions stay denied after restart. A same-incarnation class or ownership epoch mismatch leaves both journals and the account unchanged.
VERDICT: met
EVIDENCE: At cb62805, the BoundNamespace, BoundAccount, Newsletter and PublicOrdinaryAccount tests passed in internal/store, internal/auth and internal/http. They covered ordinary and promoted deletion, invalid sessions, mismatched class and epoch, refusal without a receipt and repeated reconciliation across interrupted commits. The isolated recovery receipt recorded a successful customer probe after restart and restore.
CRITERION: AC-04 The full application accepts eligible subscriptions only with all production prerequisites satisfied. Pausing subscription requests preserves withdrawal. Replays and stale confirmation cannot reverse withdrawal.
VERDICT: met
EVIDENCE: At cb62805, TestOrdinaryNewsletterCapture passed with enabled settings and isolated delivery. The handler returned 202 and queued one request on the compatible pair. Each failed prerequisite returned 503 without adding a request. TestOrdinaryNewsletterPauseKeepsWithdrawalUsable passed in internal/http, including replay and stale confirmation.
CRITERION: AC-05 An exclusive transfer of the intact current pair preserves committed decisions and valid withdrawal rights. Backup restore requires fresh confirmation before sending, honours withdrawals and erasures and rejects old confirmation links. Both paths keep admission closed until account and shopping writes are accounted for.
VERDICT: met
EVIDENCE: At cb62805, the AccountContinuity, Newsletter and MinimisationRestore tests passed for exclusive startup, foreign and partial copies, intact withdrawal, restored consent reset, erasure and stale confirmation. I checked the separate isolated restart and restore receipts for b5fab2c and verified that only tests and the plan changed afterward. The customer probes passed on both paths and the source pair stayed unchanged. Both signed apps failed restored readiness. Production admission remains closed under #66.

## Sources

- [Active subscription trial](https://github.com/LowGok/my-chef/issues/67#issuecomment-8111469559) describes the temporary fixture run across restarts.
- [Account continuity issue](https://github.com/LowGok/my-chef/issues/67) records customer impact and scope.
- [Recovery receipt](https://github.com/LowGok/my-chef/issues/64#issuecomment-8111227850) records which versions reached readiness on the upgraded synthetic pair.
