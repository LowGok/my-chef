package com.gkldevelopment.mychef.preview;

import android.content.Context;
import java.util.concurrent.CompletableFuture;
import okhttp3.OkHttpClient;

final class PublicPlaySubscriberRecovery implements AutoCloseable {
    PublicPlaySubscriberRecovery(Context context, OkHttpClient http) { }

    CompletableFuture<Boolean> restore(String email, String password) {
        throw new IllegalStateException("Play restore unavailable");
    }

    @Override public void close() { }
}
