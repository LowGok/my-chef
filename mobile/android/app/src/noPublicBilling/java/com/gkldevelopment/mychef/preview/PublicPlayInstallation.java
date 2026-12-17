package com.gkldevelopment.mychef.preview;

import java.util.concurrent.CompletableFuture;
import okhttp3.OkHttpClient;

final class PublicPlayInstallation implements AutoCloseable {
    PublicPlayInstallation(OkHttpClient http) { }

    CompletableFuture<String> ensure(String accessToken) {
        throw new IllegalStateException("Play enrollment unavailable");
    }

    @Override public void close() { }
}
