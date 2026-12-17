package com.gkldevelopment.mychef.preview;

import android.app.Activity;
import android.content.Context;
import android.util.Base64;
import com.android.billingclient.api.BillingClient;
import com.android.billingclient.api.BillingClientStateListener;
import com.android.billingclient.api.GetBillingConfigParams;
import com.android.billingclient.api.BillingFlowParams;
import com.android.billingclient.api.BillingResult;
import com.android.billingclient.api.PendingPurchasesParams;
import com.android.billingclient.api.ProductDetails;
import com.android.billingclient.api.QueryProductDetailsParams;
import com.google.android.gms.tasks.Tasks;
import com.google.android.play.core.integrity.IntegrityManagerFactory;
import com.google.android.play.core.integrity.StandardIntegrityManager.PrepareIntegrityTokenRequest;
import com.google.android.play.core.integrity.StandardIntegrityManager.StandardIntegrityTokenRequest;
import java.io.IOException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.function.BooleanSupplier;
import org.json.JSONObject;

/** A public purchase is pending until the server verifies Play's transaction. */
final class PublicPlayPurchase implements AutoCloseable {
    private static final String PENDING = "pending";
    private static final String REFUSED = "refused";
    private static final long FLOW_SECONDS = 60;
    private final Context context;
    private final PublicPlayInstallation installation;
    private final PublicPlayLaunchPermit permit;
    private final ExecutorService worker = Executors.newSingleThreadExecutor();
    private CompletableFuture<String> active;
    private boolean closed;

    PublicPlayPurchase(Context context, PublicPlayInstallation installation) {
        this.context = context.getApplicationContext();
        this.installation = installation;
        permit = PublicPlayPermitJournal.create(this.context, "public-app");
    }

    synchronized CompletableFuture<String> purchase(Activity activity, String bearer, String interval, int shownPriceMicros) {
        if (closed || active != null || activity == null || bearer == null || !bearer.matches("[a-f0-9]{64}") ||
            !("monthly".equals(interval) || "annual".equals(interval)) ||
            shownPriceMicros < 10_000 || shownPriceMicros % 10_000 != 0) throw new IllegalStateException("Play checkout unavailable");
        long generation = permit.checkoutEpoch();
        var result = new CompletableFuture<String>();
        active = result;
        worker.execute(() -> {
            try {
                run(activity, bearer, interval, shownPriceMicros, generation, result);
            } catch (Exception ignored) {
                // Provider and transport exceptions can contain purchase material.
                result.completeExceptionally(new IOException("Play checkout unavailable"));
            } finally {
                synchronized (this) { active = null; }
            }
        });
        return result;
    }

    synchronized Runnable beginAccountTransition() {
        Runnable finish = permit.beginAccountTransition();
        installation.cancelNetwork();
        return finish;
    }

    @Override public synchronized void close() {
        closed = true;
        permit.invalidate();
        installation.cancelNetwork();
        if (active != null) active.completeExceptionally(new IOException("Play checkout unavailable"));
        worker.shutdownNow();
    }

    private synchronized boolean current(long generation) { return !closed && permit.currentAccount(generation); }

    private void run(Activity activity, String bearer, String interval, int shownPriceMicros, long generation, CompletableFuture<String> result) throws Exception {
        String slot = installation.ensure(bearer).get(40, TimeUnit.SECONDS);
        if (!current(generation)) throw new IOException("Play account changed");
        String originalKey = PublicPlayInstallation.keyId(slot);
        JSONObject prepared = installation.post("prepare", bearer, new JSONObject().put("interval", interval), false);
        Quote quote = Quote.parse(prepared, interval, slot, originalKey, shownPriceMicros);
        var updates = new CompletableFuture<Void>();
        BillingClient billing = BillingClient.newBuilder(context)
            .setListener((response, purchases) -> updates.complete(null))
            .enablePendingPurchases(PendingPurchasesParams.newBuilder().enableOneTimeProducts().build())
            .build();
        try {
            connect(billing);
            requireBelgianStorefront(billing);
            BillingFlowParams params = billingParams(billing, quote);
            if (!current(generation)) throw new IOException("Play account changed");
            var manager = IntegrityManagerFactory.createStandard(context);
            var integrity = Tasks.await(manager.prepareIntegrityToken(PrepareIntegrityTokenRequest.builder()
                .setCloudProjectNumber(quote.projectNumber).build()), FLOW_SECONDS, TimeUnit.SECONDS);
            String token = Tasks.await(integrity.request(StandardIntegrityTokenRequest.builder()
                .setRequestHash(quote.requestHash).build()), FLOW_SECONDS, TimeUnit.SECONDS).token();
            if (token == null || !token.matches("[^ \\t\\r\\n]{1,16384}")) throw new IOException("Invalid Play integrity token");
            String signature = PublicPlayInstallation.sign(slot, originalKey, quote.proofDigest);
            var body = new JSONObject().put("attemptId", quote.purchase.attempt()).put("requestHash", quote.requestHash)
                .put("integrityToken", token).put("signature", signature);
            PublicPlayLaunchPermit.Request request;
            synchronized (this) {
                if (!current(generation)) throw new IOException("Play account changed");
                request = permit.begin(quote.purchase);
            }
            // Every failure after this point leaves the attempt pending unless
            // the original running process can prove refusal to the server.
            boolean storeInvoked = false;
            try {
                JSONObject granted = installation.post("launch", bearer, body, false);
                Object rawDuration = granted.opt("millis");
                if (granted.length() != 2 || !(rawDuration instanceof Integer)) throw new IOException("Invalid Play permit");
                var grant = new PublicPlayLaunchPermit.Grant(quote.purchase, text(granted, "permit"), (Integer) rawDuration);
                var decision = new CompletableFuture<PublicPlayLaunchPermit.Result>();
                activity.runOnUiThread(() -> {
                    synchronized (this) {
                        BooleanSupplier activeForeground = () -> current(generation) && !activity.isFinishing() &&
                            !activity.isDestroyed() && activity.hasWindowFocus() && billing.isReady();
                        decision.complete(permit.finish(request, grant, activeForeground, () -> billing.launchBillingFlow(activity, params)));
                    }
                });
                var outcome = decision.get(5, TimeUnit.SECONDS);
                storeInvoked = outcome == PublicPlayLaunchPermit.Result.STORE_CALLED;
                if (outcome == PublicPlayLaunchPermit.Result.REFUSED && refuse(generation, bearer, slot, originalKey, grant)) {
                    result.complete(REFUSED);
                } else {
                    result.complete(PENDING);
                }
            } catch (Exception ignored) {
                result.complete(PENDING);
            } finally {
                permit.invalidate();
            }
            if (storeInvoked) {
                // The callback does not grant entitlement. Server notification
                // and restore continue to reconcile independently of this Activity.
                try { updates.get(3, TimeUnit.MINUTES); } catch (Exception ignored) { }
            }
        } finally {
            billing.endConnection();
        }
    }

    private boolean refuse(long generation, String bearer, String slot, String originalKey, PublicPlayLaunchPermit.Grant grant) throws Exception {
        if (!current(generation) || !permit.locallyRefused(grant)) return false;
        var identity = new JSONObject().put("attemptId", grant.purchase().attempt()).put("permit", grant.permit());
        var challenge = installation.post("refusal/challenge", bearer, identity, false);
        String nonce = text(challenge, "challenge");
        if (challenge.length() != 2 || !PublicPlayEnrollment.digest(nonce) || !current(generation) || !permit.locallyRefused(grant))
            return false;
        String proof = PublicPlayInstallation.sign(slot, originalKey, text(challenge, "proofDigest"));
        if (!current(generation) || !permit.locallyRefused(grant)) return false;
        return installation.post("refusal", bearer, identity.put("challenge", nonce).put("signature", proof), true) != null;
    }

    private static void connect(BillingClient billing) throws Exception {
        var connected = new CompletableFuture<BillingResult>();
        billing.startConnection(new BillingClientStateListener() {
            @Override public void onBillingSetupFinished(BillingResult result) { connected.complete(result); }
            @Override public void onBillingServiceDisconnected() {
                connected.completeExceptionally(new IOException("Play Billing disconnected"));
            }
        });
        if (!success(connected.get(FLOW_SECONDS, TimeUnit.SECONDS))) throw new IOException("Play Billing unavailable");
    }

    private static void requireBelgianStorefront(BillingClient billing) throws Exception {
        var storefront = new CompletableFuture<String>();
        billing.getBillingConfigAsync(GetBillingConfigParams.newBuilder().build(), (status, config) -> {
            if (success(status) && config != null) storefront.complete(config.getCountryCode());
            else storefront.completeExceptionally(new IOException("Play storefront unavailable"));
        });
        if (!"BE".equals(storefront.get(FLOW_SECONDS, TimeUnit.SECONDS))) throw new IOException("Play offer unavailable");
    }

    private static BillingFlowParams billingParams(BillingClient billing, Quote quote) throws Exception {
        var queried = new CompletableFuture<java.util.List<ProductDetails>>();
        var purchase = quote.purchase;
        var product = QueryProductDetailsParams.Product.newBuilder().setProductId(purchase.product())
            .setProductType(BillingClient.ProductType.SUBS).build();
        billing.queryProductDetailsAsync(QueryProductDetailsParams.newBuilder()
            .setProductList(Collections.singletonList(product)).build(), (status, details) -> {
                if (success(status) && details != null) queried.complete(details.getProductDetailsList());
                else queried.completeExceptionally(new IOException("Play offer unavailable"));
            });
        var products = queried.get(FLOW_SECONDS, TimeUnit.SECONDS);
        if (products.size() != 1 || !purchase.product().equals(products.get(0).getProductId())) throw new IOException("Play product changed");
        ProductDetails details = products.get(0);
        var matches = new ArrayList<String>();
        if (details.getSubscriptionOfferDetails() != null) {
            for (var offer : details.getSubscriptionOfferDetails()) {
                if (!purchase.basePlan().equals(offer.getBasePlanId()) || offer.getOfferId() != null ||
                    offer.getInstallmentPlanDetails() != null || offer.getPricingPhases().getPricingPhaseList().size() != 1) continue;
                var phase = offer.getPricingPhases().getPricingPhaseList().get(0);
                if (quote.matches(phase.getPriceCurrencyCode(), phase.getPriceAmountMicros(), phase.getBillingPeriod(),
                    phase.getRecurrenceMode(), phase.getBillingCycleCount()) && !offer.getOfferToken().isEmpty()) matches.add(offer.getOfferToken());
            }
        }
        if (matches.size() != 1) throw new IOException("Approved Play terms are unavailable");
        return BillingFlowParams.newBuilder().setObfuscatedAccountId(purchase.binding())
            .setProductDetailsParamsList(Collections.singletonList(BillingFlowParams.ProductDetailsParams.newBuilder()
                .setProductDetails(details).setOfferToken(matches.get(0)).build())).build();
    }

    private static boolean success(BillingResult result) {
        return result.getResponseCode() == BillingClient.BillingResponseCode.OK;
    }

    private static String text(JSONObject value, String field) throws IOException {
        Object found = value.opt(field);
        if (!(found instanceof String)) throw new IOException("Invalid Play checkout reply");
        return (String) found;
    }

    private static String hexDigest(String digest) throws IOException {
        if (!PublicPlayEnrollment.digest(digest)) throw new IOException("Invalid Play digest");
        byte[] bytes = Base64.decode(digest, Base64.NO_PADDING | Base64.NO_WRAP | Base64.URL_SAFE);
        StringBuilder text = new StringBuilder(64);
        for (byte value : bytes) {
            text.append(Character.forDigit((value & 0xff) >>> 4, 16));
            text.append(Character.forDigit(value & 0xf, 16));
        }
        return text.toString();
    }

    static final class Quote {
        final PublicPlayLaunchPermit.Purchase purchase;
        final String requestHash, proofDigest;
        final long projectNumber, priceMicros;
        private Quote(PublicPlayLaunchPermit.Purchase purchase, String requestHash, String proofDigest, long projectNumber, long priceMicros) {
            this.purchase = purchase;
            this.requestHash = requestHash;
            this.proofDigest = proofDigest;
            this.projectNumber = projectNumber;
            this.priceMicros = priceMicros;
        }

        static Quote parse(JSONObject prepared, String interval, String slot, String key, int shownPriceMicros) throws Exception {
            String requestHash = text(prepared, "requestHash"), proofDigest = text(prepared, "proofDigest");
            long projectNumber = Long.parseLong(text(prepared, "cloudProjectNumber"));
            Object amount = prepared.opt("priceMicros");
            if (prepared.length() != 11 || !(amount instanceof Integer) || (Integer) amount <= 0 || projectNumber <= 0 ||
                !PublicPlayEnrollment.digest(requestHash) || !PublicPlayEnrollment.digest(proofDigest) ||
                !interval.equals(text(prepared, "interval"))) throw new IOException("Invalid Play checkout preparation");
            if ((Integer) amount != shownPriceMicros) throw new IOException("Approved Play terms changed");
            String account = hexDigest(slot).substring(0, 32);
            var purchase = new PublicPlayLaunchPermit.Purchase(text(prepared, "attemptId"), text(prepared, "binding"), account,
                hexDigest(key), hexDigest(text(prepared, "scope")), PublicPlayLaunchPermit.Environment.PRODUCTION,
                text(prepared, "product"), text(prepared, "basePlan"), interval);
            return new Quote(purchase, requestHash, proofDigest, projectNumber, (Integer) amount);
        }

        boolean matches(String currency, long micros, String period, int recurrence, int cycles) {
            return "EUR".equals(currency) && micros == priceMicros && cycles == 0 &&
                recurrence == ProductDetails.RecurrenceMode.INFINITE_RECURRING &&
                ("monthly".equals(purchase.interval()) ? "P1M" : "P1Y").equals(period);
        }
    }
}
