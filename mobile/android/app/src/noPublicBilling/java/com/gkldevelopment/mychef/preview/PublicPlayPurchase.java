package com.gkldevelopment.mychef.preview;

import android.app.Activity;
import android.content.Context;
import java.util.concurrent.CompletableFuture;

final class PublicPlayPurchase implements AutoCloseable {
    PublicPlayPurchase(Context context, PublicPlayInstallation installation) { }

    CompletableFuture<String> purchase(Activity activity, String bearer, String interval, int shownPriceMicros) {
        throw new IllegalStateException("Play checkout unavailable");
    }

    Runnable beginAccountTransition() { return () -> {}; }

    @Override public void close() { }
}
