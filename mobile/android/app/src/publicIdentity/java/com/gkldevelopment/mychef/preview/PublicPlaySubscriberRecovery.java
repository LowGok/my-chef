package com.gkldevelopment.mychef.preview;

import android.content.Context;
import com.android.billingclient.api.AcknowledgePurchaseParams;
import com.android.billingclient.api.BillingClient;
import com.android.billingclient.api.BillingClientStateListener;
import com.android.billingclient.api.BillingResult;
import com.android.billingclient.api.PendingPurchasesParams;
import com.android.billingclient.api.Purchase;
import com.android.billingclient.api.QueryPurchasesParams;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Comparator;
import java.util.HashSet;
import java.util.List;
import java.util.Set;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import okhttp3.Call;
import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;
import okhttp3.ResponseBody;
import org.json.JSONObject;
import okio.BufferedSource;

/** Recovers an owned Play subscription without opening a purchase flow. */
final class PublicPlaySubscriberRecovery implements AutoCloseable {
    private static final String RESTORE = "https://mychef.dev/api/native/app/v1/subscription/restore";
    private static final int MAX_RESPONSE = 4096;
    private static final int MAX_VERIFICATIONS = 4;
    private static final int MAX_TOKEN = 2048;
    private final Context context;
    private final OkHttpClient http;
    private final ExecutorService worker = Executors.newSingleThreadExecutor();
    private boolean busy;
    private boolean closed;
    private Call network;

    PublicPlaySubscriberRecovery(Context context, OkHttpClient http) {
        this.context = context.getApplicationContext();
        this.http = http;
    }

    synchronized CompletableFuture<Boolean> restore(String email, String password) {
        if (closed || busy || email == null || email.trim().isEmpty() || email.length() > 254 ||
            password == null || password.isEmpty() || password.length() > 256)
            throw new IllegalStateException("Play restore unavailable");
        var result = new CompletableFuture<Boolean>();
        busy = true;
        worker.execute(() -> {
            boolean restored = false;
            Exception failure = null;
            try {
                restored = restoreOwned(email, password);
            } catch (Exception error) {
                failure = error;
            } finally {
                synchronized (this) { busy = false; }
            }
            if (failure == null) result.complete(restored);
            else result.completeExceptionally(new IOException("Play restore unavailable"));
        });
        return result;
    }

    @Override public synchronized void close() {
        closed = true;
        if (network != null) network.cancel();
        worker.shutdownNow();
    }

    private boolean restoreOwned(String email, String password) throws Exception {
        synchronized (this) {
            if (closed) throw new IOException("Play restore closed");
        }
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(45);
        BillingClient billing = BillingClient.newBuilder(context)
            .setListener((result, purchases) -> { })
            .enablePendingPurchases(PendingPurchasesParams.newBuilder().enableOneTimeProducts().build())
            .build();
        try {
            var connected = new CompletableFuture<BillingResult>();
            billing.startConnection(new BillingClientStateListener() {
                @Override public void onBillingSetupFinished(BillingResult result) { connected.complete(result); }
                @Override public void onBillingServiceDisconnected() {
                    connected.completeExceptionally(new IOException("Play connection closed"));
                }
            });
            requireOK(await(connected, deadline));
            var owned = new CompletableFuture<List<Purchase>>();
            billing.queryPurchasesAsync(QueryPurchasesParams.newBuilder()
                .setProductType(BillingClient.ProductType.SUBS).build(), (result, purchases) -> {
                    if (result.getResponseCode() == BillingClient.BillingResponseCode.OK) owned.complete(purchases);
                    else owned.completeExceptionally(new IOException("Play query unavailable"));
                });
            return recover(await(owned, deadline), token -> verify(email, password, token, deadline), token -> {
                var acknowledged = new CompletableFuture<BillingResult>();
                synchronized (this) {
                    if (closed || deadline <= System.nanoTime()) throw new IOException("Play restore unavailable");
                    billing.acknowledgePurchase(AcknowledgePurchaseParams.newBuilder().setPurchaseToken(token).build(), acknowledged::complete);
                }
                return await(acknowledged, deadline).getResponseCode() == BillingClient.BillingResponseCode.OK;
            });
        } finally {
            billing.endConnection();
        }
    }

    private static <T> T await(CompletableFuture<T> result, long deadline) throws Exception {
        return result.get(deadline - System.nanoTime(), TimeUnit.NANOSECONDS);
    }

    private static void requireOK(BillingResult result) throws IOException {
        if (result.getResponseCode() != BillingClient.BillingResponseCode.OK) throw new IOException("Play unavailable");
    }

    interface Verify { Confirmation run(String token) throws Exception; }
    interface Acknowledge { boolean run(String token) throws Exception; }

    static boolean recover(List<Purchase> purchases, Verify verify, Acknowledge acknowledge) throws Exception {
        var ordered = new ArrayList<>(purchases);
        Collections.sort(ordered, Comparator.comparingLong(Purchase::getPurchaseTime).reversed());
        Set<String> attempted = new HashSet<>();
        for (Purchase purchase : ordered) {
            if (purchase.getPurchaseState() != Purchase.PurchaseState.PURCHASED || purchase.isSuspended()) continue;
            String token = purchase.getPurchaseToken();
            if (token.length() > MAX_TOKEN || !token.matches("[A-Za-z0-9._-]+") ||
                ".".equals(token) || "..".equals(token) || !attempted.add(token)) continue;
            if (attempted.size() > MAX_VERIFICATIONS) break;
            Confirmation confirmation = verify.run(token);
            if (confirmation == null || (!confirmation.committed && !confirmation.serverScheduled)) continue;
            if (!confirmation.serverScheduled && !purchase.isAcknowledged() &&
                !acknowledge.run(token) && confirmation.activePlay)
                throw new IOException("Play acknowledgment unavailable");
            if (confirmation.activePlay) return true;
        }
        return false;
    }

    static final class Confirmation {
        final boolean committed;
        final boolean serverScheduled;
        final boolean activePlay;

        private Confirmation(boolean committed, boolean serverScheduled, boolean activePlay) {
            this.committed = committed;
            this.serverScheduled = serverScheduled;
            this.activePlay = activePlay;
        }

        static Confirmation parse(JSONObject response) {
            JSONObject subscription = response.optJSONObject("subscription");
            boolean committed = Boolean.TRUE.equals(response.opt("completeStoreTransaction"));
            boolean serverScheduled = Boolean.TRUE.equals(response.opt("serverCompletionScheduled"));
            boolean activePlay = subscription != null && "play".equals(subscription.opt("store")) &&
                ("monthly".equals(subscription.opt("interval")) || "annual".equals(subscription.opt("interval"))) &&
                subscription.opt("paidThrough") instanceof String && !subscription.optString("paidThrough").isEmpty();
            return new Confirmation(committed, serverScheduled, activePlay);
        }
    }

    private Confirmation verify(String email, String password, String token, long deadline) throws Exception {
        byte[] body = new JSONObject().put("email", email).put("password", password)
            .put("store", "play").put("reference", token).toString().getBytes(StandardCharsets.UTF_8);
        if (body.length > MAX_RESPONSE || deadline <= System.nanoTime()) throw new IOException("Play restore unavailable");
        Request request = new Request.Builder().url(RESTORE).header("Accept", "application/json")
            .header("Cache-Control", "no-store").post(RequestBody.create(body, MediaType.get("application/json"))).build();
        Call operation = http.newCall(request);
        operation.timeout().deadlineNanoTime(deadline);
        synchronized (this) {
            if (closed) throw new IOException("Play restore closed");
            network = operation;
        }
        try (Response response = operation.execute()) {
            if (!RESTORE.equals(response.request().url().toString())) throw new IOException("Invalid restore origin");
            if (response.code() == 404) return null;
            ResponseBody payload = response.body();
            if (response.code() != 200 || payload == null || payload.contentLength() > MAX_RESPONSE ||
                payload.contentType() == null || !"application/json".equals(payload.contentType().type() + "/" + payload.contentType().subtype()))
                throw new IOException("Invalid restore response");
            BufferedSource source = payload.source();
            if (source.request(MAX_RESPONSE + 1)) throw new IOException("Invalid restore response size");
            return Confirmation.parse(new JSONObject(source.readUtf8()));
        } finally {
            synchronized (this) { network = null; }
        }
    }
}
