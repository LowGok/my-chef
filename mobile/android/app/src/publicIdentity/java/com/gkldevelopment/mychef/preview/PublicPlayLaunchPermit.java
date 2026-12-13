package com.gkldevelopment.mychef.preview;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.Objects;
import java.util.concurrent.TimeUnit;
import java.util.function.BooleanSupplier;
import java.util.function.LongSupplier;
import java.util.regex.Pattern;

/** Serializes the final native decision against sign-out, expiry and duplicate replies. */
final class PublicPlayLaunchPermit {
    private static final int MAX_GRANT_MILLIS = 5000;
    private static final Pattern UUID = Pattern.compile("[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}");
    private static final Pattern ACCOUNT = Pattern.compile("[0-9a-f]{32}");
    private static final Pattern DIGEST = Pattern.compile("[0-9a-f]{64}");
    private static final Pattern SKU = Pattern.compile("[a-zA-Z0-9_.-]{1,256}");
    private static final char[] HEX = "0123456789abcdef".toCharArray();

    enum Environment { SANDBOX, PRODUCTION }
    enum State { AWAITING_AUTHORITY, POSSIBLY_INVOKED, REFUSED }
    enum Result { PENDING, STORE_CALLED, REFUSED }

    record Purchase(String attempt, String binding, String account, String installation, String scope,
                    Environment environment, String product, String basePlan, String interval) {
        Purchase {
            if (!matches(UUID, attempt) || !matches(UUID, binding) || !matches(ACCOUNT, account) ||
                    !matches(DIGEST, installation) || !matches(DIGEST, scope) || environment == null ||
                    !matches(SKU, product) || !matches(SKU, basePlan) ||
                    !("monthly".equals(interval) || "annual".equals(interval))) {
                throw new IllegalArgumentException("Invalid Play checkout context");
            }
        }
    }

    record Grant(Purchase purchase, String permit, int millis) {}
    record Marker(String attempt, String digest, State state) {}

    // Implementations report success only after durable commit. All writes are
    // exclusive for one attempt, including across bridge instances or processes.
    interface Journal {
        boolean insert(Marker marker) throws IOException;
        boolean replace(Marker expected, Marker marker) throws IOException;
        Marker find(String attempt) throws IOException;
    }

    static final class Request {
        private final Purchase purchase;
        private final long started;
        private final Marker awaiting;

        private Request(Purchase purchase, long started, Marker awaiting) {
            this.purchase = purchase;
            this.started = started;
            this.awaiting = awaiting;
        }
    }

    private record Refusal(Grant grant, Marker marker) {}

    private final Journal journal;
    private final LongSupplier monotonic;
    private Request active;
    private Refusal refusal;
    private long accountEpoch;
    private int accountTransitions;

    PublicPlayLaunchPermit(Journal journal, LongSupplier monotonic) {
        this.journal = Objects.requireNonNull(journal);
        this.monotonic = Objects.requireNonNull(monotonic);
    }

    // Call immediately before the final authorization request, after all quote,
    // account and installation checks. A lost reply leaves the attempt pending.
    synchronized Request begin(Purchase purchase) throws IOException {
        if (active != null) throw new IOException("Play checkout already pending");
        Marker awaiting = marker(purchase, "", State.AWAITING_AUTHORITY);
        if (!journal.insert(awaiting)) throw new IOException("Play checkout already pending");
        long started = monotonic.getAsLong();
        if (started < 0) throw new IOException("Play checkout clock unavailable");
        active = new Request(purchase, started, awaiting);
        return active;
    }

    synchronized long checkoutEpoch() {
        if (accountTransitions != 0) throw new IllegalStateException("Play account is changing");
        return accountEpoch;
    }

    synchronized boolean currentAccount(long epoch) {
        return accountTransitions == 0 && accountEpoch == epoch;
    }

    synchronized Runnable beginAccountTransition() {
        accountTransitions++;
        invalidate();
        return new Runnable() {
            private boolean finished;

            @Override public void run() {
                synchronized (PublicPlayLaunchPermit.this) {
                    if (finished) return;
                    finished = true;
                    accountTransitions--;
                    invalidate();
                }
            }
        };
    }

    synchronized void invalidate() {
        accountEpoch++;
        active = null;
        refusal = null;
    }

    // Call on the same thread that will invoke BillingClient, with a current
    // native account and foreground check. Do not fetch anything in this callback.
    synchronized Result finish(Request request, Grant grant, BooleanSupplier current, Runnable launch) {
        if (request == null || request != active) return Result.PENDING;
        active = null;
        refusal = null;
        if (grant == null || !request.purchase.equals(grant.purchase()) ||
                !matches(DIGEST, grant.permit()) || grant.millis() <= 0 ||
                grant.millis() > MAX_GRANT_MILLIS) return Result.PENDING;
        try {
            if (!canInvoke(request, grant, current)) {
                Marker refused = marker(request.purchase, grant.permit(), State.REFUSED);
                if (!journal.replace(request.awaiting, refused)) return Result.PENDING;
                refusal = new Refusal(grant, refused);
                return Result.REFUSED;
            }
            Marker invoked = marker(request.purchase, grant.permit(), State.POSSIBLY_INVOKED);
            if (!journal.replace(request.awaiting, invoked) || !canInvoke(request, grant, current)) return Result.PENDING;
            launch.run();
            return Result.STORE_CALLED;
        } catch (IOException | RuntimeException failure) {
            return Result.PENDING;
        }
    }

    // This local evidence is only a prerequisite for the separate signed,
    // server-challenged refusal. It never frees a store attempt on its own.
    synchronized boolean locallyRefused(Grant grant) {
        if (refusal == null || !refusal.grant().equals(grant)) return false;
        try {
            Marker persisted = journal.find(refusal.marker().attempt());
            return refusal.marker().equals(persisted);
        } catch (IOException failure) {
            return false;
        }
    }

    private boolean canInvoke(Request request, Grant grant, BooleanSupplier current) {
        if (!current.getAsBoolean()) return false;
        long now = monotonic.getAsLong();
        return now >= request.started && now - request.started < TimeUnit.MILLISECONDS.toNanos(grant.millis());
    }

    private static boolean matches(Pattern pattern, String value) {
        return value != null && pattern.matcher(value).matches();
    }

    private static Marker marker(Purchase purchase, String permit, State state) {
        // Each field's validated alphabet excludes spaces, so the separator is
        // unambiguous. Persist an exact binding, never the clear account or key.
        StringBuilder binding = new StringBuilder("mychef/play-permit/v1");
        for (String field : new String[]{purchase.attempt(), purchase.binding(), purchase.account(), purchase.installation(),
                purchase.scope(), purchase.environment().name(), purchase.product(), purchase.basePlan(), purchase.interval(),
                permit, state.name()}) {
            binding.append(' ').append(field);
        }
        try {
            byte[] digest = MessageDigest.getInstance("SHA-256").digest(binding.toString().getBytes(StandardCharsets.US_ASCII));
            char[] hex = new char[digest.length * 2];
            for (int i = 0; i < digest.length; i++) {
                hex[i * 2] = HEX[(digest[i] & 0xff) >>> 4];
                hex[i * 2 + 1] = HEX[digest[i] & 0x0f];
            }
            return new Marker(purchase.attempt(), new String(hex), state);
        } catch (NoSuchAlgorithmException impossible) {
            throw new IllegalStateException("Play checkout digest unavailable", impossible);
        }
    }
}
