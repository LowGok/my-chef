---
status: draft
status_description: "Being written; not yet reviewed."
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

Keep the current receiver serving the website until a signed application can take over both account and newsletter requests. One process at a time may write to the account database and its deletion journal. During a switch, close admission and drain writes before changing processes. Require a working recovery copy that includes the latest customer activity.

The [isolated test with fake mail](https://github.com/LowGok/my-chef/issues/67#issuecomment-8111469559) passed for confirmed, withdrawn and pending readers. The signed recovery apps failed their readiness checks on the upgraded copy. The private correction could serve that copy. The full app still refuses collection in production mode. These observations leave release qualification open. See [the recovery report](https://github.com/LowGok/my-chef/issues/64#issuecomment-8111227850) and the executable guard at cmd/mychef/newsletter_runtime.go:17.

This draft awaits independent review. Acceptance would cover the runtime correction and disposable checks. The production operator still needs the checks in #66 before switching traffic.

### Background

A handover that drops consent history can restore unwanted mail. Keeping the standalone receiver on its original files protects today's service, but a second independent store would let the same address make conflicting decisions. The shared store with one writer preserves customer identity and lets the app honour old withdrawal links. The promotion plan requires that proof before ordinary signup (docs/internal/plans/production-promotion.md:61).

At 4210840 the application opens its lifecycle journal at cmd/mychef/main.go:164. The store already offers a conditional check for an existing binding (internal/store/newsletter_identity.go:258). Account deletion starts tracking every user before it reads the account incarnation (internal/store/account_delete.go:154,167). The dedicated receiver has its own readiness calculation (cmd/mychef/newsletter_serve.go:77). The full app supplies a constant negative compatibility result (cmd/mychef/newsletter_runtime.go:17-18). The isolated failure and proposed checks are tracked in [#67](https://github.com/LowGok/my-chef/issues/67).

## Scope

Include startup on the existing paired stores, subscriber promotion, account deletion, email changes, subscription requests, withdrawal, role handover and recovery qualification. Keep current privacy defaults, confirmation and withdrawal link lifetimes, sender purposes and retention settings. Exclude live migrations, campaign sends, new providers, analytics enrolment, push, billing, Preview changes, listing changes and traffic activation.

## Design

Verify the stored identity binding before starting workers. Use ConfigureNewsletterIdentityIfBound with the configured rate key in the ordinary application. Reject missing or mismatched authority on a bound store. Leave unbound stores alone. Only an explicit migration can initialise the namespace (internal/store/newsletter_identity.go:258).

After authenticating a deletion under the account lock, compare the account incarnation with the separate lifecycle journal before removing the user. Preserve normal retirement for known identities. An app-only account with no newsletter history receives the normal deletion receipt. Reject a missing record when the account carries prior newsletter ownership, a mismatched incarnation or a journal read error. Avoid reacquiring the primary connection inside its own transaction (internal/store/account_delete.go:154-167 and internal/store/newsletter_identity_journal.go:248).

Preserve the current account and subscription when a verified reader registers. Keep identity compatibility closed when the binding, journal reconciliation or application compatibility check fails. Evaluate these at startup and when readiness is queried. Require the existing delivery, worker, operations, origin, credential and retention checks. A collection pause must still permit legitimate withdrawals. Keep the fixture restriction on loopback with fake mail (internal/config/newsletter.go:62-68,123-138). The existing receiver has separate role checks (cmd/mychef/newsletter_serve.go:75-81).

For a planned switch, protect both current files after draining admission. Check the version and the identity namespace before granting the next process exclusive access. Reopen only after verifying account login and website proof actions. After any accepted write, use the latest protected pair for recovery. If no compatible signed app serves it, keep admission closed and repair forward. A receiver may recover only its own routes after proving compatibility with that same pair. See docs/internal/plans/production-promotion.md:38,61.

## Acceptance Criteria

- [ ] AC-01: A correctly bound pair starts twice. A mismatched key, missing required authority or competing writer prevents admission. A fresh unbound store stays unbound.
- [ ] AC-02: Confirmed, pending and withdrawn readers keep their account identity, consent history, locale and analytics choice through verified signup, login and restart. An old email proof cannot control a replacement account.
- [ ] AC-03: An authenticated customer can delete an ordinary or promoted account exactly once. Invalid sessions and ambiguous ownership leave the user and consent intact. Deleted sessions stay denied after restart.
- [ ] AC-04: The full application accepts eligible subscriptions only with all production prerequisites satisfied. Pausing subscription requests preserves withdrawal. Replays and stale confirmation cannot reverse withdrawal.
- [ ] AC-05: Exclusive handover and signed recovery preserve all committed account, shopping and newsletter decisions. Neither recovery nor a restart opens public admission on its own.

## Test Plan

| Criterion | Proof |
| --- | --- |
| AC-01 | Exercise absent, matching, incorrect and missing keys against disposable migrated pairs. Start a competing writer for each file and check that all workers stay closed on refusal. |
| AC-02 | Register each contact class with fake delivery. Compare both journals and preferences, repeat signup, rotate browser and mobile API sessions, change the email, reuse the old address and replay old links. |
| AC-03 | Reproduce app-only deletion on the baseline. Test promoted and app-only deletion, wrong session, orphaned history, wrong incarnation, failed journal reads and interrupted retirement. Count receipts and verify unrelated users and old tokens after restart. |
| AC-04 | Exercise the production readiness calculation without external delivery. Remove each prerequisite individually. In the closed fixture submit a new address at every start, verify both proof types and pending status, pause capture, repeat withdrawal and reject stale confirmation and invalid callers. |
| AC-05 | Rehearse the exact signed candidate and fallback on disposable pairs. Restart with both locks, drain, copy the current pair, restore separately, exercise password reset, deleted-user denial, browser and mobile writes and an outstanding withdrawal. Reject stale or torn inputs and prove the source did not change. |

## Tasks

None yet; written once the document is planned.

## Open Questions

None.

## Review Log

| Date | Review | Kind | Commit | Model | Isolation | Outcome |
| --- | --- | --- | --- | --- | --- | --- |

| 2026-12-27 | R-1 | spec | `37795ebbf08eb7338c23d3126e07dcc94b265a34` | unknown | procedural | Two blocking and two should-fix findings. Model identity unattested. |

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

## Sources

- [Active subscription trial](https://github.com/LowGok/my-chef/issues/67#issuecomment-8111469559) describes the temporary fixture run across restarts.
- [Account continuity issue](https://github.com/LowGok/my-chef/issues/67) records customer impact and scope.
- [Recovery receipt](https://github.com/LowGok/my-chef/issues/64#issuecomment-8111227850) records which versions reached readiness on the upgraded synthetic pair.
