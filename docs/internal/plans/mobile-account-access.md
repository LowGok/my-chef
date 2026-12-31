---
status: in-progress
status_description: "The local account journeys pass on both mobile models. Signed installations and recovery still need verification."
branch: feat/mobile-account-access
issue: https://github.com/LowGok/my-chef/issues/69
goal: "Customers can confirm their address, return to their own account and get help on both public mobile apps."
covers:
  - web/src/
  - web/tests/
  - mobile/android/app/src/main/java/com/gkldevelopment/mychef/preview/NativeAppIdentity.java
  - internal/http/
  - internal/auth/
  - scripts/
  - mobile/android/app/src/appIdentity/AndroidManifest.xml
  - mobile/ios/App/App.xcodeproj/
  - mobile/ios/App/App/
---

# Plan: Customer account access on the public mobile apps

## Context

### Owner summary

Someone who installs MyChef should be able to finish creating an account and find their saved shopping list after they sign in again. Today a customer who has to confirm an older email address can tap a resend button that the phone refuses. Profile can offer actions with the same problem. Contact support opens a reserved address.

Use the existing account service and its email checks. People with an older unconfirmed address return to the app from their email and choose whether to confirm. On Android and iPhone, offer each action only where the app can finish it. Give customers a working link to Support, keep deletion and sign-out available, and keep anyone waiting for confirmation out of private screens. A support conversation cannot establish who owns an address.

The server programs from release 0.23.10 passed isolated sign-in and recovery checks with simulated clients in an older runtime. The store builds still need to complete the same journeys. This plan leaves Preview, reviewer access, newsletter choices, pricing and notifications alone. It adds no provider or subscription. Acceptance approves this design for the implementation loop. Production traffic, submission and release each retain their existing gates.

### Background

Every time an affected customer returns they reach the same screen. Retrying cannot create a missing operation. A Support link can explain recovery, but it cannot take the place of the customer's confirmation. The number of customers with this older account state is unknown. A single shared account screen paired with two route tests keeps the change small.

Signup and password recovery currently use browser handlers. The mobile account handlers start sessions and accept sign-in, refresh and sign-out (internal/http/public_ordinary_routes.go:123-161). Android listens for the app-opening path (mobile/android/app/src/appIdentity/AndroidManifest.xml:33). The mailers use three other paths (internal/auth/registration.go:346, internal/auth/recovery.go:16 and internal/auth/email_verification.go:118).

The server can return a restricted session without a profile (internal/http/native.go:124-151). The app then renders the verification screen (web/src/App.tsx:958). The screen requests a resend (web/src/EmailVerification.tsx:190). The public clients have explicit method and path lists (mobile/ios/App/App/NativeRuntime.swift:181-198 and mobile/android/app/src/main/java/com/gkldevelopment/mychef/preview/NativeAppIdentity.java:52-86). Support currently points to a reserved domain (web/src/Account.tsx:573).

### The two server entry points

On 28 December, public checks for /app/signup, /app/verify-email and /app/reset-password returned 404. The public website listed only /app/open in its Apple association. That matches the exact link in docs/internal/plans/native-app-identifiers.md:77-79. Existing installations cannot receive the proposed new confirmation path through that association.

The ordinary API serves customer sessions. Its browser routes include registration and password recovery (internal/http/public_ordinary_routes.go:109-131). Its dedicated listener has no general website fallback (internal/http/public_reviewer_edge.go:83-86). The signed web program already serves four specific account forms with storage disabled for those pages and no referrer (internal/http/api.go:183-193). A release needs the exact pages and their assets alongside the customer API. Sending every request to the API left the email links broken in rehearsal. Sending all traffic to the general web listener could expose unrelated functions.

In a closed test of 0.23.10, Chromium loaded signup and reset pages from the packaged web program and sent customer requests to the ordinary API. Both actions succeeded with a synthetic inbox. Reused links failed. The old password and session failed after reset and the new password opened the profile. A separate disposable account awaiting confirmation could sign out but could not request or complete confirmation on the ordinary browser or either mobile protocol. These tests used the signed server and migration programs with the older runtime. They do not establish device installation, actual customer counts, production mail or edge admission.

## Scope

Cover ordinary public iOS and Android signup, verification, login, reset, restart, sign-out, deletion and the account controls reached from these screens. Keep the existing browser and Preview journeys, reviewer restrictions and customer service boundaries. Exclude a new identity provider, changes to billing, territory selection, push and store publication.

## Design

Select the customer experience from the installed public identity and the current server decision (web/src/native-platform.ts:185-211). A missing or closed policy pauses access. A reviewer permit opens only its restricted form. On policy withdrawal, clear the old view and require fresh admission before opening a profile. Preserve any protected offline work under its original account.

New signup already verifies ownership before creating the account (internal/auth/registration.go:434). Offer Create account and Forgot password from the ordinary login form. For both operations open the existing customer form in the system browser at the approved public app origin. Keep the customer on that origin through the signup or reset form and email delivery. A tap from the mailbox opens the matching hosted form at /app/signup or /app/reset-password on that origin. Keep browser cookies and app credentials separate. The website must be serving the customer forms before either button appears in a build submitted for review. A holding page fails this condition. Once the service accepts the proof, offer the existing /app/open link and a manual return to the installed app. Obtain a fresh native session by signing in with the resulting password. Do not copy browser sessions or proofs into the app. If the completion response is lost, check by signing in before requesting another proof. Keep the existing expiry and replay checks. Password recovery requires an already verified address (internal/auth/recovery.go:209,321). A returning customer whose session requires verification needs a separate way to prove ownership.

Reuse the existing authenticated confirmation service (internal/http/email_verification.go:55-84). Bind any required native resend to the current restricted account. Accept no caller-selected destination. Use the existing retry limits, proof expiry and consumption checks. When someone signs in with an older unconfirmed address, the email link reopens the installed app for confirmation. Add only authenticated POST operations for email/verification/resend and email/verification/confirm in the ordinary customer namespace to the service and both native clients. Verify the current public identity and the live restricted account for each attempt. Keep the existing confirmation transaction and revoke its old sessions (internal/auth/email_verification.go:175-194). Match the HTTPS origin and exact /app/verify-email path in the public Android intent filter, iOS associated links and website associations. Leave other deep links alone. Route the proof only to the matching pending account after admission. On a cold start restore the original restricted session first. If it is gone, require that customer to sign in again. Reject ambiguous, malformed, redirected and cross-account links. Require explicit confirmation before consuming the proof. Opening or inspecting an email never confirms it by itself.

An interrupted confirmation can leave the old session invalid even if the customer never saw the success page. Discard local credentials, ask the customer to authenticate again and read current verification status. Keep the old login denied. If the client cannot open a link, offer a fresh attempt and help without granting admission. Do not infer identity from an email typed into a client. Keep proof values, credentials and session material out of external Support links and telemetry. Recover after process death by reading current server state. On failure, leave the account restricted and offer retry or sign-out. After confirmation require fresh server evidence before showing personal data.

Match the public account screen to the intersection of server, iOS and Android capabilities. Profile must preserve help, privacy, access to account-copy assistance, deletion and sign-out. Avoid requests for unsupported saved recipes, saved weeks, analytics settings and address changes. Keep the existing consent choice effective. Use the fixed HTTPS Support destination through the external link handler, with a copyable public address if opening fails. Browser and Preview keep their existing capabilities. Withdraw a failed candidate through the existing admission control. Before reopening, prove retained purchases and customer writes belong to the correct account under #66.

## Acceptance Criteria

- [ ] AC-01: On both public apps a new customer can finish signup, sign in, close the app and reopen their own saved shopping list. With admission missing, paused or restricted to reviewers the same customer cannot enter through a different sign-in path.
- [ ] AC-02: An existing customer who needs verification can complete a fresh email challenge, retry after an interruption or sign out. A stale, replayed or different account's link cannot unlock a profile. A verified customer can reset the password and sign in with the replacement. An unverified customer cannot request an effective reset. A customer who loses the final reply can return by signing in again without reusing the proof.
- [ ] AC-03: A customer can reach Support, privacy, account-copy help, deletion and sign-out. Every offered account action works on both clients. Entering Profile or the verification screen makes no unsupported requests. Preview and browser account controls retain their existing behaviour.
- [ ] AC-04: After a restart or recovery, the customer sees the committed changes from both phones. Withdrawing admission immediately closes Profile, including after a restart. Another customer cannot read or transmit the prior customer's unsent Shopping edit. Only the original customer can recover it after fresh admission. An expired session cannot reopen the account. A deleted customer cannot sign back in through a restored copy. Release admission stays closed if the second signed version cannot serve the same journey.

## Test Plan

| Criterion | Proof |
| --- | --- |
| AC-01 | Exercise the packaged client on iOS and Android with absent, paused, reviewer and ordinary status. From the actual packaged app, request signup and open the email delivered to a disposable inbox. Exercise both cold and warm starts, the return link, manual return, website handling and a cancelled attempt. Requiring a pasted test token fails the check. Save a shopping edit and restart. Read the original account and edit. Deny cross-lane session reuse. |
| AC-02 | Start restricted and request two messages. Open the delivered confirmation on each app from cold and warm states. Try the wrong owner, obsolete link, expiry and replay. Open a fresh link on each platform and cancel. Check that the app sent no confirmation request and the account remains restricted. Reopen that same link and tap Confirm. Only that tap may consume the proof. In a separate run interrupt the app immediately after the server commits confirmation. Require fresh login and verify the owner once. Sign out while waiting. From each app request password reset for verified, unverified and unknown mailboxes with the same public response. Only the verified customer gets reset mail. Follow the delivered reset, deny expired and reused links, reject the old password and accept the new one. Help alone never unlocks the profile. |
| AC-03 | Capture the methods and paths issued by the rendered customer screens. Replay them in the Android and iOS route evaluators and the service. Refuse unsupported actions locally. Check the Support destination and external-open failure. Exercise deletion, privacy and sign-out, then repeat browser and Preview regression tests. |
| AC-04 | Withdraw admission with Profile visible and an unsent Shopping edit. Verify that Profile closes immediately while the app is running. Restart with admission still closed and check that private content stays hidden. Restore admission, sign in as a different customer and check both the screen and outgoing writes. Restore access to the original owner and verify their edit. Use #66 to restore separate protected copies with each of two signed releases. Check both writes, deletion history, old access and refresh denial, correct Profile after sign-in and an unchanged source pair. Require the exact signed store candidates to repeat the journey on approved automated installations. |

## Tasks

- [x] T1 `web/tests/`, `scripts/` - Reproduce refused public requests and the broken Support destination on both modeled clients. Capture the ordinary and restricted states through restart, withdrawal and a change of customer (AC-01, AC-02, AC-03)
  - Evidence: `cd web && node node_modules/@playwright/test/cli.js test tests/mobile-account-access.spec.ts --workers=1` against the built bundle with the container fixture flags. All four initial runs found the invalid Support address and calls for analytics, saved weeks and favourites. The diagnostic model then reproduced these failures on Android and iOS, including refused verification resend on both restricted accounts. Four cases passed through restart, policy withdrawal and a different login. These are modeled clients. Packaged checks and the fixes remain open.
- [x] T2 `internal/http/`, `internal/auth/` - Check the existing confirmation and recovery paths against restricted account fixtures, including actual mail delivery to a fixture, lost replies, password replacement, expired and replayed links. Reproduce the missing return from email on the two packaged clients (AC-02)
  - Evidence: `go test ./internal/http ./internal/auth -run 'TestRestrictedMobile|TestPublicMobileVerification|TestNative(EmailVerification|Recovery)|TestRecovery(RequestQueues|Completion)|TestExistingEmailVerification|TestPublicOrdinaryEnrollment' -count=1 -v` passed. The two POSTs failed the initial reachability check. The baseline records both denials. The outbound worker delivered a confirmation to the isolated inbox. The tests covered replay, replacement, expiry, a lost confirmation reply, revoked sessions and recovery.
  - The delivered path was `/app/verify-email`. On 29 December 2026, `curl -fsS https://mychef.dev/.well-known/apple-app-site-association` showed only `/app/open` for the public iOS identity. The Android association at `/.well-known/assetlinks.json` excluded every other path. The archived Android version 5 bundle's base manifest also listed only `/app/open`. Both operating systems therefore lack an associated return for that email. This checks link eligibility. Installed launches remain open under T4.
- [x] T3 `web/src/`, `mobile/ios/App/App.xcodeproj/`, `mobile/android/app/src/appIdentity/AndroidManifest.xml`, `mobile/ios/App/App/AppDelegate.swift`, `mobile/android/app/src/main/java/com/gkldevelopment/mychef/preview/NativeAppIdentity.java`, `mobile/ios/App/App/NativeRuntime.swift`, `internal/http/`, `internal/auth/` - Connect browser enrolment and reset to both apps, restrict confirmation to the authenticated customer and align Profile with the supported actions. Keep the two transports in agreement and run the restricted account suite (AC-01, AC-02, AC-03)
  - Evidence: The focused Go commands from T2 passed 24 cases. A different account, a revoked session and a replay could not use the confirmation. The new ordinary routes accept only authenticated POST requests from the restricted account. `bun test scripts/native-app-links.test.ts scripts/native-identity.test.ts` passed 23 checks, including the JVM route evaluator and the Swift source contract.
  - In web, `bun test src` passed 116 tests. TypeScript and the production bundle built. Playwright ran all eight mobile account cases against the rebuilt service. Both models lost verification on return from Mail before the fix. Both now restore access before the customer chooses whether to confirm. Reviewer-only admission ignores the link. Signup and reset now guide the customer to sign in after a dropped reply. Neither form submits twice.
  - The combined account suite timed out once waiting for Profile in the unsaved recipe check. All three native identity cases passed on a new database. The two opt-in failure probes stayed disabled. Installed devices, production mail, published associations and the signed recovery pair still need T4.
- [x] T5 `web/tests/mobile-account-access.spec.ts`, `web/tests/support/native.ts` - Reproduce a customer still seeing private data after the service refuses access in the foreground. Expect a policy check before the next timer or wake. Check both platforms and a refused request that leaves admission valid (AC-04)
  - Evidence: `cd web && node node_modules/@playwright/test/cli.js test tests/mobile-account-access.spec.ts --workers=1` failed in all four customer cases. Both models kept private content visible after Shopping refused access. Neither checked admission on Profile refusal while the original permit was still valid. No restart or background event drove those checks.
- [x] T6 `web/src/native-platform.ts`, `web/src/native-app-identity.ts`, `web/src/native-platform.test.ts` - Recheck the current public admission when ordinary access is refused. Pass T5, ignore obsolete replies and preserve the original customer's pending Shopping edit through withdrawal and re-entry (AC-04)
  - Evidence: On the T5 commit, `bun test src/native-platform.test.ts -t "missing customer session"` resolved the obsolete request instead of rejecting it. It now rejects that reply, reads the current policy and leaves the next request local. `bun test src` passed 117 tests. TypeScript and the release web build passed.
  - With the isolated server running, `node node_modules/@playwright/test/cli.js test tests/mobile-account-access.spec.ts tests/native-app-identity.spec.ts --workers=1` passed 11 tests. A current decision preserved access after an unrelated refusal. A withdrawn one hid private data on the first denied read without a wake event. A run with the local HTTP service disabled had missed the three hosted pages. The rebuilt fixture served all three.
  - On two OS models backed by the local service, the original owner alone recovered a pending Shopping edit after withdrawal, restart and a different login. This covers the reaction to a refused request. A device receiving no response still relies on the existing status poll. Signed installations and recovery remain open under T4.
- [x] T7 `web/tests/mobile-account-access.spec.ts`, `web/src/native-platform.ts`, `web/src/NativeIdentityBoundary.tsx` - Close the account on a confirmed withdrawal during Shopping and check the session again when the same admission revision returns (AC-04)
  - On ffd7b14, the closed listener's 404 left Profile accessible past the 2.4 second limit. After the transport fix, reopening without a restart still failed to show sign-in after the session expired.
  - In the isolated web fixture, `bun run build` and `bun test src` passed (117 tests). `node node_modules/@playwright/test/cli.js test tests/mobile-account-access.spec.ts tests/native-app-identity.spec.ts --workers=1` passed all 11 cases. Both OS models returned to sign-in without reloading. The second account could not recover the first account's draft. Installed evidence remains open in T4.
- [x] T8 `internal/http/`, `web/src/native-app-identity.ts`, `web/src/NativeIdentityBoundary.tsx`, `web/tests/` - Close an idle foreground Profile on withdrawal and hide it if the admission response stalls (AC-04)
  - Before the change the HTTP probe returned before withdrawal and the Android model saw no pending foreground request. The operator now wakes requests after the policy commit. The app closes an idle Profile when the decision arrives. If the connection stalls, the five-second deadline hides the view pending a fresh decision.
  - The ordinary and reviewer ingress tests passed. The isolated web build, 117 unit tests and all ten mobile account journeys passed. Android and iOS models covered idle withdrawal, a stalled response and a refused customer read. T4 still requires signed installations and service recovery.
- [x] T9 `web/tests/`, `web/src/NativeIdentityBoundary.tsx` - Require a fresh customer session after a stalled watch even if the same policy revision returns (AC-04)
  - On 2847b2e, Android timed out waiting for sign-in after the watch stalled and the revision returned. The boundary now discards the old view once the check ends without permission. A check still in flight preserves the editor.
  - The web build, 117 unit tests and 15 Playwright cases passed. Both OS models required a new sign-in after the stall and session expiry. The offline restart and storage failure cases passed. These models leave signed installation and service recovery to T4.
- [x] T10 `internal/http/` - Keep the current customer watch available to four phones sharing an address for a full minute and keep a separate ceiling on watch attempts (AC-04)
  - The earlier policy sent HTTP 429 on request 61. The ingress fixture ran four parallel customers through twenty watches each on the same address. It uses a stale revision to exercise a minute of request counts without a minute of sleeps. All 80 succeeded. Watch 181 returned 429 and the immediate check still worked. Ordinary and reviewer HTTP suites passed.
- [ ] T4 `scripts/`, `docs/internal/plans/mobile-account-access.md` - Exercise both signed mobile builds through signup, reset and active withdrawal. Run the signed recovery checks with #66. Record build and platform coverage and leave any unmet condition open (AC-04)

## Open Questions

None.

## Review Log

| Date | Review | Kind | Commit | Model | Isolation | Outcome |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-28 | R-1 | spec | `cb2a7c99850172df5d09c1963706ad2bbca74bcd` | unknown | procedural | Applied F-01 to F-04 in the revised draft. The reviewer model was unattested. |
| 2026-12-29 | R-2 | spec | `6a66a998be895f4580199452fda6ca1b93c2fae2` | unknown | procedural | Applied F-01 and F-02 to the cancellation and Profile tests. Reviewer model identity unattested. |
| 2026-12-29 | R-3 | spec | `1be6ee2345fe8c37e16346f19b325932951afeec` | unknown | procedural | No findings. Reviewer model identity unattested. |
| 2026-12-29 | R-3 | spec | `1be6ee2345fe8c37e16346f19b325932951afeec` | n/a | n/a | accepted by owner |

### R-1

FINDING: F-01
KIND: factual
SEVERITY: should-fix
WHERE: Context / Background, Design, Acceptance Criteria AC-01 and AC-02, Test Plan AC-01 and AC-02, Tasks T1 to T3, Open Questions Q1
EVIDENCE: internal/http/public_ordinary_routes.go:123-161 registers signup and password recovery on the browser mux only. The native mux lacks those operations and both verification operations. internal/http/email_verification.go:55-84 covers resend and the start of confirmation. internal/auth/email_verification.go:22-39,175-194 requires a live session and returns a replacement session after deleting the old ones. mobile/android/app/src/appIdentity/AndroidManifest.xml:33 registers only /app/open, while internal/auth/email_verification.go:111-115 sends /app/verify-email. The draft asks to keep the existing signup and reset flows and names only native resend. A route evaluator and a test that injects a proof directly can pass while a customer tapping the email still cannot finish.
PROPOSAL: Specify how each public app starts signup and reset, receives each real email link, completes the proof and obtains a fresh native session. Cover the chosen handoff paths and test from the delivered email through cold and warm starts on both packaged clients, including interruption after the server commits confirmation.

FINDING: F-02
KIND: factual
SEVERITY: should-fix
WHERE: Scope, Design, Acceptance Criteria AC-02, Test Plan AC-02, Tasks T2 and T3
EVIDENCE: internal/auth/recovery.go:209,321 checks for a verified address. AC-02 requires that restriction to survive the change, but its proof exercises verification links and sign-out only. No row requests or completes a password reset. The tests could pass with a broken reset screen or with a reset issued to an unverified address.
PROPOSAL: Exercise reset from both packaged apps with verified and restricted fixtures. Check delivery only to the verified mailbox, successful password replacement, denial of expired and replayed proofs, and sign-in with the new password.

FINDING: F-03
KIND: factual
SEVERITY: should-fix
WHERE: Design, Acceptance Criteria AC-01 and AC-04, Test Plan AC-01 and AC-04
EVIDENCE: Design requires clearing the old view on policy withdrawal and preserving protected offline work under its original account. web/src/native-platform.ts:196-211 cancels an outstanding login transfer when admission changes, and lines 248-266 check the owner during storage preparation. AC-01 starts with each admission state separately. AC-04 restores committed writes. Neither exercises withdrawal while a profile is visible or a local Shopping edit is pending.
PROPOSAL: Withdraw admission during an active session with an unsent edit, restart, and attempt to enter with a different account. Require the previous view to close, the edit to remain private, and the original owner to recover it after fresh admission.

FINDING: F-04
KIND: factual
SEVERITY: nit
WHERE: Frontmatter covers, Tasks T4
EVIDENCE: docs/internal/plans/mobile-account-access.md:14 lists the feature document itself under covers. The pinned conventions/feature-documents.md says “the document itself is never covered.”
PROPOSAL: Remove the plan from covers. T4 can still record evidence in the plan.

### R-2

FINDING: F-01
KIND: factual
SEVERITY: should-fix
WHERE: Design, Acceptance Criteria AC-02, Test Plan AC-02, Tasks T2 and T3
EVIDENCE: The revision requires explicit confirmation and says “Opening or inspecting an email never confirms it by itself.” The AC-02 row says “Cancel before confirmation and interrupt immediately after commit” but never checks the account or proof after cancellation. A client that posts the proof on link arrival, shows a confirmation prompt afterwards and discards the reply on cancellation could pass the fresh-login check. internal/auth/email_verification.go:175-194 marks the address verified, consumes the proof and deletes the old sessions in that transaction.
PROPOSAL: On each packaged client, open a fresh link, cancel and verify that no confirmation request was sent and the account remains restricted. Reopen the same link and prove that only an explicit confirmation consumes it.

FINDING: F-02
KIND: factual
SEVERITY: should-fix
WHERE: Design, Acceptance Criteria AC-04, Test Plan AC-04, Tasks T1 and T4
EVIDENCE: The revised AC-04 says “Withdrawing admission immediately closes Profile, including after a restart.” Its test proceeds from withdrawal directly to restart and another customer's sign-in. A client that leaves the first customer's Profile visible until the process exits, then clears it on startup, can pass every stated observation.
PROPOSAL: Check that Profile disappears while the app is still running when admission is withdrawn. Restart while admission remains closed and verify that private content stays hidden before restoring admission for the account-switch test.

### R-3

NO FINDINGS

## Sources

- [MyChef Support](https://mychef.dev/support/): The customer support destination opened in the release browser on 28 December 2026.
