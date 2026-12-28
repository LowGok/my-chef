---
status: draft
status_description: "Draft for customer access on the public store builds. Device and recovery checks are pending."
issue: https://github.com/LowGok/my-chef/issues/69
goal: "Customers can confirm their address, return to their own account and get help on both public mobile apps."
covers:
  - web/src/
  - web/tests/
  - mobile/android/app/src/main/java/com/gkldevelopment/mychef/preview/NativeAppIdentity.java
  - mobile/ios/App/App/NativeRuntime.swift
  - internal/http/
  - internal/auth/
  - scripts/
  - docs/internal/plans/mobile-account-access.md
---

# Plan: Customer account access on the public mobile apps

## Context

### Owner summary

Someone who installs MyChef should be able to finish creating an account and find their saved shopping list after they sign in again. Today a customer who has to confirm an older email address can tap a resend button that the phone refuses. Profile can offer actions with the same problem. Contact support opens a reserved address.

Use the existing account service and its email checks. On Android and iPhone, offer each action only where the app can finish it. Give customers a working link to Support, keep deletion and sign-out available, and keep anyone waiting for confirmation out of private screens. A support conversation cannot establish who owns an address.

The server programs from release 0.23.10 passed isolated sign-in and recovery checks with simulated clients in an older runtime. The store builds still need to complete the same journeys. This plan leaves Preview, reviewer access, newsletter choices, pricing and notifications alone. It adds no provider or subscription. Acceptance approves this design for the implementation loop. Production traffic, submission and release each retain their existing gates.

### Background

Every time an affected customer returns they reach the same screen. Retrying cannot create a missing operation. A Support link can explain recovery, but it cannot take the place of the customer's confirmation. The number of customers with this older account state is unknown. A single shared account screen paired with two route tests keeps the change small.

The server can return a restricted session without a profile (internal/http/native.go:124-151). The app then renders the verification screen (web/src/App.tsx:958). The screen requests a resend (web/src/EmailVerification.tsx:190). The public clients have explicit method and path lists (mobile/ios/App/App/NativeRuntime.swift:181-198 and mobile/android/app/src/main/java/com/gkldevelopment/mychef/preview/NativeAppIdentity.java:52-86). Support currently points to a reserved domain (web/src/Account.tsx:573).

## Scope

Cover ordinary public iOS and Android signup, verification, login, reset, restart, sign-out, deletion and the account controls reached from these screens. Keep the existing browser and Preview journeys, reviewer restrictions and customer service boundaries. Exclude a new identity provider, changes to billing, territory selection, push and store publication.

## Design

Select the customer experience from the installed public identity and the current server decision (web/src/native-platform.ts:185-211). A missing or closed policy pauses access. A reviewer permit opens only its restricted form. On policy withdrawal, clear the old view and require fresh admission before opening a profile. Preserve any protected offline work under its original account.

New signup already verifies ownership before creating the account (internal/auth/registration.go:434). Keep the existing signup and reset proof flows, including their expiry and replay checks. Password recovery requires an already verified address (internal/auth/recovery.go:209,321). A returning customer whose session requires verification needs a separate way to prove ownership.

Reuse the existing authenticated confirmation service (internal/http/email_verification.go:55-84). Bind any required native resend to the current restricted account. Accept no caller-selected destination. Use the existing retry limits, proof expiry and consumption checks. Only admit the exact method and operation that the customer flow requires on both platforms. Keep proof values, credentials and session material out of external Support links and telemetry. Recover after process death by reading current server state. On failure, leave the account restricted and offer retry or sign-out. After confirmation require fresh server evidence before showing personal data.

Match the public account screen to the intersection of server, iOS and Android capabilities. Profile must preserve help, privacy, access to account-copy assistance, deletion and sign-out. Avoid requests for unsupported saved recipes, saved weeks, analytics settings and address changes. Keep the existing consent choice effective. Use the fixed HTTPS Support destination through the external link handler, with a copyable public address if opening fails. Browser and Preview keep their existing capabilities. Withdraw a failed candidate through the existing admission control. Before reopening, prove retained purchases and customer writes belong to the correct account under #66.

## Acceptance Criteria

- [ ] AC-01: On both public apps a new customer can finish signup, sign in, close the app and reopen their own saved shopping list. With admission missing, paused or restricted to reviewers the same customer cannot enter through a different sign-in path.
- [ ] AC-02: An existing customer who needs verification can complete a fresh email challenge, retry after an interruption or sign out. A stale, replayed or different account's link cannot unlock a profile. Password recovery continues to require a verified address.
- [ ] AC-03: A customer can reach Support, privacy, account-copy help, deletion and sign-out. Every offered account action works on both clients. Entering Profile or the verification screen makes no unsupported requests. Preview and browser account controls retain their existing behaviour.
- [ ] AC-04: After a restart or recovery, the customer sees the committed changes from both phones. An expired session cannot reopen the account. A deleted customer cannot sign back in through a restored copy. Release admission stays closed if the second signed version cannot serve the same journey.

## Test Plan

| Criterion | Proof |
| --- | --- |
| AC-01 | Exercise the packaged client on iOS and Android with absent, paused, reviewer and ordinary status. Create a synthetic account, complete confirmation once, save a shopping edit and restart. Read the original account and edit. Deny cross-lane session reuse. |
| AC-02 | Start a restricted session, request a confirmation twice, interrupt the app, then submit wrong, expired, replaced and fresh proofs. Only the current owner succeeds once. Repeat on each native transport and exercise sign-out while pending. Prove help alone never unlocks the profile. |
| AC-03 | Capture the methods and paths issued by the rendered customer screens. Replay them in the Android and iOS route evaluators and the service. Refuse unsupported actions locally. Check the Support destination and external-open failure. Exercise deletion, privacy and sign-out, then repeat browser and Preview regression tests. |
| AC-04 | Use #66 to restore separate protected copies with each of two signed releases. Check both writes, deletion history, old access and refresh denial, correct Profile after sign-in and an unchanged source pair. Require the exact signed store candidates to repeat the journey on approved automated installations. |

## Tasks

- [ ] T1 `web/tests/`, `scripts/` - Reproduce refused public requests and the broken Support destination on both modeled clients. Capture the ordinary and restricted states through restart (AC-01, AC-02, AC-03)
- [ ] T2 `internal/http/`, `internal/auth/` - Check the existing confirmation and recovery paths against restricted account fixtures, including expired and replayed links. Add coverage for the missing mobile journey before changing admission (AC-02)
- [ ] T3 `web/src/`, `mobile/android/app/src/main/java/com/gkldevelopment/mychef/preview/NativeAppIdentity.java`, `mobile/ios/App/App/NativeRuntime.swift`, `internal/http/`, `internal/auth/` - Align account actions and proof delivery with the tested contract. Keep the two transports in agreement and run the restricted account suite (AC-01, AC-02, AC-03)
- [ ] T4 `scripts/`, `docs/internal/plans/mobile-account-access.md` - Run the signed mobile and recovery checks with #66. Record build and platform coverage and leave any unmet condition open (AC-04)

## Open Questions

### Q1: How should a customer who has to verify an older address finish that step?

**Recommendation:** A. Keep the existing authenticated resend and require proof of ownership before admitting the customer.

| Option | You get | It costs |
| --- | --- | --- |
| **A. Confirmation from the app** | The customer requests a new link without leaving the signed-in session. | Both mobile clients and the server need to agree on the operation. |
| **B. Confirmation on the website** | A smaller mobile change if the existing browser can complete the whole journey. | The customer signs in a second time and must return to the app. The website must prove this works before release. |

**Why this is yours:** This changes where a returning customer must sign in. The draft above describes A. Both choices keep access restricted until the server confirms the mailbox.

## Review Log

| Date | Review | Kind | Commit | Model | Isolation | Outcome |
| --- | --- | --- | --- | --- | --- | --- |

## Sources

- [MyChef Support](https://mychef.dev/support/): The customer support destination opened in the release browser on 28 December 2026.
