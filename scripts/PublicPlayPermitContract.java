package com.gkldevelopment.mychef.preview;

import java.io.IOException;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.Map;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;

final class PublicPlayPermitContract {
    private static final String ATTEMPT = "12345678-9abc-4def-8123-456789abcdef";
    private static final String BINDING = "06344234-1abc-4194-9532-455858ab267c";
    private static final String GRANT = "a".repeat(64);

    private static final class Fixture implements PublicPlayLaunchPermit.Journal {
        final AtomicLong time = new AtomicLong(100);
        final ArrayList<String> order = new ArrayList<>();
        final Map<String, PublicPlayLaunchPermit.Marker> rows = new HashMap<>();
        boolean diskFailed;
        boolean commitUnknown;
        long writeCost;

        @Override public boolean insert(PublicPlayLaunchPermit.Marker value) {
            order.add("request");
            return rows.putIfAbsent(value.attempt(), value) == null;
        }

        @Override public boolean replace(PublicPlayLaunchPermit.Marker expected, PublicPlayLaunchPermit.Marker value)
                throws IOException {
            order.add("persist");
            time.addAndGet(writeCost);
            if (diskFailed) throw new IOException("fixture disk unavailable");
            boolean updated = rows.replace(expected.attempt(), expected, value);
            if (commitUnknown) throw new IOException("fixture lost commit result");
            return updated;
        }

        @Override public PublicPlayLaunchPermit.Marker find(String attempt) {
            return rows.get(attempt);
        }

        PublicPlayLaunchPermit newBridge() { return new PublicPlayLaunchPermit(this, time::get); }
    }

    private static PublicPlayLaunchPermit.Purchase purchase(String account, String installation, String scope) {
        return new PublicPlayLaunchPermit.Purchase(ATTEMPT, BINDING, account, installation, scope,
            PublicPlayLaunchPermit.Environment.PRODUCTION, "premium", "monthly", "monthly");
    }

    private static final PublicPlayLaunchPermit.Purchase PURCHASE = purchase("b".repeat(32), "c".repeat(64), "d".repeat(64));

    private static PublicPlayLaunchPermit.Grant grant(PublicPlayLaunchPermit.Purchase purchase, int millis) {
        return new PublicPlayLaunchPermit.Grant(purchase, GRANT, millis);
    }

    private static final PublicPlayLaunchPermit.Grant VALID = grant(PURCHASE, 5000);

    private static void check(boolean valid, String why) {
        if (!valid) throw new AssertionError(why);
    }

    private static void unexpected() { throw new AssertionError("Unexpected call to Play Billing"); }

    private static void cannotBegin(PublicPlayLaunchPermit bridge) throws Exception {
        try {
            bridge.begin(PURCHASE);
        } catch (IOException expected) {
            return;
        }
        throw new AssertionError("An uncertain or spent attempt was reissued");
    }

    private static void invoke() throws Exception {
        Fixture f = new Fixture();
        var bridge = f.newBridge();
        var request = bridge.begin(PURCHASE);
        check("b2ac3cfd9fea5ed35d9d456c073e63ef59bc0e6d90cac762fb8c78c862d8dac4".equals(f.rows.get(ATTEMPT).digest()),
            "The awaiting marker changed its on-disk fingerprint");
        cannotBegin(bridge);
        check(bridge.finish(request, VALID, () -> true, () -> f.order.add("invoke")) == PublicPlayLaunchPermit.Result.STORE_CALLED,
            "The exact live permit failed");
        check(f.order.equals(java.util.List.of("request", "persist", "invoke")), "The store ran before durable recording");
        check(f.rows.get(ATTEMPT).state() == PublicPlayLaunchPermit.State.POSSIBLY_INVOKED, "Missing invocation record");
        check("1f2f5d984bea68c9550074128ad7a5f48f73d0408ba74f8360a640c9c3bfb71c".equals(f.rows.get(ATTEMPT).digest()),
            "The invocation marker changed its on-disk fingerprint");
        check(bridge.finish(request, VALID, () -> true, PublicPlayPermitContract::unexpected) == PublicPlayLaunchPermit.Result.PENDING,
            "Duplicate completion did not retain pending state");
        check(!bridge.locallyRefused(VALID), "Invocation was treated as a refusal");
        cannotBegin(bridge);
        var restarted = f.newBridge();
        cannotBegin(restarted);
        check(!restarted.locallyRefused(VALID), "A restart invented a refusal");
    }

    private static void refusal() throws Exception {
        Fixture f = new Fixture();
        var bridge = f.newBridge();
        var request = bridge.begin(PURCHASE);
        f.time.addAndGet(TimeUnit.SECONDS.toNanos(5));
        check(bridge.finish(request, VALID, () -> true, PublicPlayPermitContract::unexpected) == PublicPlayLaunchPermit.Result.REFUSED,
            "Exact cutoff at five seconds failed to refuse");
        check(f.rows.get(ATTEMPT).state() == PublicPlayLaunchPermit.State.REFUSED, "Refusal was not committed");
        check(bridge.locallyRefused(VALID), "A matching durable local refusal was lost");
        check(!bridge.locallyRefused(grant(purchase("e".repeat(32), "c".repeat(64), "d".repeat(64)), 5000)),
            "A distinct owner could reuse the refusal");
        check(!bridge.locallyRefused(new PublicPlayLaunchPermit.Grant(PURCHASE, "9".repeat(64), 5000)),
            "A distinct permit could reuse the refusal");
        var restarted = f.newBridge();
        check(!restarted.locallyRefused(VALID), "A restarted bridge could prove refusal");
        bridge.invalidate();
        check(!bridge.locallyRefused(VALID), "Previous session kept refusal authority");
        cannotBegin(restarted);
    }

    private static void expiredDuringDiskWrite() throws Exception {
        Fixture f = new Fixture();
        f.writeCost = TimeUnit.SECONDS.toNanos(5);
        var bridge = f.newBridge();
        var request = bridge.begin(PURCHASE);
        check(bridge.finish(request, VALID, () -> true, PublicPlayPermitContract::unexpected) == PublicPlayLaunchPermit.Result.PENDING,
            "Expiry after the marker was treated as safe");
        check(f.rows.get(ATTEMPT).state() == PublicPlayLaunchPermit.State.POSSIBLY_INVOKED,
            "The possibly-invoked state was erased after expiry");
        check(!bridge.locallyRefused(VALID), "A post-marker abort produced a refusal");
        cannotBegin(bridge);
    }

    private static void malformedOrLost() throws Exception {
        for (var reply : new PublicPlayLaunchPermit.Grant[] {
            null, grant(PURCHASE, 5001), grant(PURCHASE, 0), grant(PURCHASE, -1),
            grant(purchase("e".repeat(32), "c".repeat(64), "d".repeat(64)), 5000),
            grant(purchase("b".repeat(32), "e".repeat(64), "d".repeat(64)), 5000),
            grant(purchase("b".repeat(32), "c".repeat(64), "e".repeat(64)), 5000)
        }) {
            Fixture f = new Fixture();
            var bridge = f.newBridge();
            var request = bridge.begin(PURCHASE);
            check(bridge.finish(request, reply, () -> true, PublicPlayPermitContract::unexpected) == PublicPlayLaunchPermit.Result.PENDING,
                "Invalid or missing reply produced authority");
            check(!bridge.locallyRefused(VALID), "Invalid or missing reply yielded proof");
            check(f.order.equals(java.util.List.of("request")), "An unmatched reply advanced receipt state");
            cannotBegin(f.newBridge());
            cannotBegin(bridge);
        }
    }

    private static void diskFailure() throws Exception {
        for (boolean known : new boolean[]{true, false}) {
            Fixture f = new Fixture();
            var bridge = f.newBridge();
            var request = bridge.begin(PURCHASE);
            f.diskFailed = known;
            f.commitUnknown = !known;
            check(bridge.finish(request, VALID, () -> !known, PublicPlayPermitContract::unexpected) == PublicPlayLaunchPermit.Result.PENDING,
                "An uncertain disk write yielded authority");
            check(!bridge.locallyRefused(VALID), "An uncertain refusal was considered valid");
            cannotBegin(bridge);
        }
    }

    private static void signOutAndLostResult() throws Exception {
        Fixture f = new Fixture();
        var bridge = f.newBridge();
        var request = bridge.begin(PURCHASE);
        bridge.invalidate();
        check(bridge.finish(request, VALID, () -> true, PublicPlayPermitContract::unexpected) == PublicPlayLaunchPermit.Result.PENDING,
            "A response after sign-out issued authority");
        check(f.order.equals(java.util.List.of("request")), "A signed-out operation advanced durable state");
        cannotBegin(bridge);

        f = new Fixture();
        bridge = f.newBridge();
        request = bridge.begin(PURCHASE);
        check(bridge.finish(request, VALID, () -> true, () -> { throw new IllegalStateException("fixture SDK result lost"); })
            == PublicPlayLaunchPermit.Result.PENDING, "Uncertain store result reopened checkout");
        check(f.rows.get(ATTEMPT).state() == PublicPlayLaunchPermit.State.POSSIBLY_INVOKED,
            "Uncertain store result erased marker");
    }

    private static void cannotStartDuringTransition(PublicPlayLaunchPermit bridge) {
        try {
            bridge.checkoutEpoch();
        } catch (IllegalStateException expected) {
            return;
        }
        throw new AssertionError("Checkout started while ordinary account authority was changing");
    }

    private static void accountTransitionFence() throws Exception {
        Fixture fixture = new Fixture();
        var bridge = fixture.newBridge();

        Runnable login = bridge.beginAccountTransition();
        cannotStartDuringTransition(bridge);
        Runnable refresh = bridge.beginAccountTransition();
        login.run();
        login.run();
        cannotStartDuringTransition(bridge);
        refresh.run();

        long originalAccount = bridge.checkoutEpoch();
        var attempt = bridge.begin(PURCHASE);
        check(bridge.currentAccount(originalAccount), "The current account could not start checkout");

        // Play authorization can arrive before an already-started logout
        // completes and its queued main-thread callback can run after logout.
        Runnable logout = bridge.beginAccountTransition();
        cannotStartDuringTransition(bridge);
        logout.run();
        check(!bridge.currentAccount(originalAccount), "A completed logout restored previous checkout authority");
        check(bridge.finish(attempt, VALID, () -> bridge.currentAccount(originalAccount), PublicPlayPermitContract::unexpected)
            == PublicPlayLaunchPermit.Result.PENDING, "A pre-logout permit reached BillingClient");
        check(fixture.rows.get(ATTEMPT).state() == PublicPlayLaunchPermit.State.AWAITING_AUTHORITY,
            "The original authorization marker did not remain pending");
        check(bridge.currentAccount(bridge.checkoutEpoch()), "The completed transition blocked subsequent checkout");
    }

    public static void main(String[] args) throws Exception {
        invoke();
        refusal();
        expiredDuringDiskWrite();
        malformedOrLost();
        diskFailure();
        signOutAndLostResult();
        accountTransitionFence();
    }
}
