package com.gkldevelopment.mychef.preview;

import android.util.Base64;
import android.util.Log;
import android.app.Activity;
import android.content.Intent;
import android.net.Uri;
import android.net.ConnectivityManager;
import android.net.Network;
import android.content.Context;
import android.content.pm.ApplicationInfo;
import android.os.SystemClock;
import android.os.Bundle;
import androidx.activity.result.ActivityResult;
import com.getcapacitor.annotation.ActivityCallback;
import com.getcapacitor.JSArray;
import com.getcapacitor.JSObject;
import com.getcapacitor.Plugin;
import com.getcapacitor.PluginCall;
import com.getcapacitor.PluginMethod;
import com.getcapacitor.annotation.CapacitorPlugin;
import java.io.ByteArrayOutputStream;
import java.io.InputStream;
import java.net.URI;
import java.util.Arrays;
import java.util.HashMap;
import java.util.HashSet;
import java.util.Iterator;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import okhttp3.Authenticator;
import okhttp3.Call;
import okhttp3.Callback;
import okhttp3.CookieJar;
import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;
import java.io.IOException;
import java.io.OutputStream;
import java.util.UUID;

@CapacitorPlugin(name = "MyChefNative", permissions = {
    @com.getcapacitor.annotation.Permission(strings = { android.Manifest.permission.POST_NOTIFICATIONS }, alias = "reminders")
})
public class MyChefNativePlugin extends Plugin {
    private final Map<String, Call> calls = new ConcurrentHashMap<>();
    private final OkHttpClient http = new OkHttpClient.Builder()
        .cookieJar(CookieJar.NO_COOKIES).cache(null)
        .authenticator(Authenticator.NONE).proxyAuthenticator(Authenticator.NONE)
        .followRedirects(false).followSslRedirects(false).retryOnConnectionFailure(false)
        .connectTimeout(20, TimeUnit.SECONDS).readTimeout(60, TimeUnit.SECONDS).callTimeout(90, TimeUnit.SECONDS).build();
    private final PublicReviewerSession reviewer = new PublicReviewerSession();
    private final ExecutorService reviewerExecutor = Executors.newFixedThreadPool(4);
    private final OkHttpClient reviewerHTTP = http.newBuilder()
        .connectTimeout(15, TimeUnit.SECONDS).readTimeout(15, TimeUnit.SECONDS)
        .callTimeout(20, TimeUnit.SECONDS).build();
    private ProtectedRefresh refresh;
    private ProtectedShopping shopping;
    private PublicPlaySubscriberRecovery playRecovery;
    private PublicPlayInstallation playInstallation;
    private PublicPlayPurchase playPurchase;
    private URI origin;

    private String identityLane() {
        return getConfig().getString("identityLane", "preview");
    }

    private boolean keepPrivateStorageClosed(PluginCall call) {
        if (!NativeAppIdentity.isPublic(identityLane())) return false;
        call.reject("Public account storage is unavailable", "native_storage");
        return true;
    }
    private ConnectivityManager connectivity;
    private ConnectivityManager.NetworkCallback networkCallback;
    private final java.util.concurrent.atomic.AtomicLong reminderPermissionGeneration = new java.util.concurrent.atomic.AtomicLong();
    private final Map<String, Long> reminderPermissionRequests = new ConcurrentHashMap<>();
    private void traceNativeCheck(String path, String method, String result) {
        if (origin == null || !"localhost".equals(origin.getHost())
                || (getContext().getApplicationInfo().flags & ApplicationInfo.FLAG_DEBUGGABLE) == 0) return;
        if (path.startsWith("/api/native/app/v1/")) path = "/api/native/v1/" + path.substring("/api/native/app/v1/".length());
        String operation;
        if ("/api/native/v1/session".equals(path) && ("GET".equals(method) || "POST".equals(method))) {
            operation = "session";
        } else if ("/api/native/v1/profile".equals(path) && "PUT".equals(method)) {
            operation = "profile";
        } else if (path.matches("/api/native/v1/favorite-weeks/[0-9]{4}-[0-9]{2}-[0-9]{2}") && "GET".equals(method)) {
            operation = "favorite-week";
        } else if (("/api/native/v1/menus".equals(path) || path.startsWith("/api/native/v1/menus?")) && "GET".equals(method)) {
            operation = "menus";
        } else if ("/api/native/v1/generations".equals(path) && "POST".equals(method)) {
            operation = "generations";
        } else return;
        Log.i("MyChefNativeCheck", operation + " " + method + " " + result);
    }
    void runtimeChanged() { notifyListeners("runtime", new JSObject()); }
    @PluginMethod public void readRuntime(PluginCall call) {
        try {
            MainActivity activity = (MainActivity)getActivity();
            JSObject result = new JSObject();
            result.put("active",activity.active);
            result.put("online",connectivity != null && connectivity.getActiveNetwork() != null);
            result.put("back",activity.runtime.takeBack());
            String link = activity.runtime.takeLink(SystemClock.elapsedRealtime());
            if (link != null) {
                try {
                    if (NativeAppIdentity.appOpeningLink(getConfig().getString("identityLane", "preview"), link)) result.put("link",link);
                    else result.put("link",NativeBoundary.accountLink(origin,link));
                }
                catch (Exception ignored) { result.put("invalidLink",true); }
            }
            String reminder = ReminderNotifications.take(SystemClock.elapsedRealtime());
            if (reminder != null) result.put("reminder", reminder);
            reply(call,result);
        } catch (Exception ignored) { call.reject("App state is unavailable", "native_runtime"); }
    }
    @PluginMethod public void reminderPermission(PluginCall call) {
        MainActivity activity = (MainActivity)getActivity();
        long generation = reminderPermissionGeneration.incrementAndGet();
        if (!ReminderRegistration.available(activity) && !isReminderFixture()) {
            finishReminderPermission(call, false);
            return;
        }
        if (!ReminderNotifications.allowed(activity) && Boolean.TRUE.equals(call.getBoolean("prompt"))
                && android.os.Build.VERSION.SDK_INT >= 33 && getPermissionState("reminders") == com.getcapacitor.PermissionState.PROMPT) {
            reminderPermissionRequests.clear();
            reminderPermissionRequests.put(call.getCallbackId(), generation);
            requestPermissionForAlias("reminders", call, "reminderPermissionResult");
            return;
        }
        finishReminderPermission(call, ReminderNotifications.allowed(activity));
    }
    @com.getcapacitor.annotation.PermissionCallback
    private void reminderPermissionResult(PluginCall call) {
        Long generation = reminderPermissionRequests.remove(call.getCallbackId());
        finishReminderPermission(call, generation != null && generation == reminderPermissionGeneration.get()
                && ReminderNotifications.allowed(getContext()));
    }
    private boolean isReminderFixture() {
        return origin != null && "https://localhost:8977".equals(origin.toString())
                && (getContext().getApplicationInfo().flags & ApplicationInfo.FLAG_DEBUGGABLE) != 0;
    }
    private void finishReminderPermission(PluginCall call, boolean allowed) {
        if (allowed) {
            if (isReminderFixture()) {
                long generation = ReminderNotifications.begin(getContext());
                if (generation >= 0) ReminderNotifications.registered("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", generation);
            } else {
                ReminderRegistration.start((MainActivity)getActivity(), identityLane());
            }
        }
        JSObject result = new JSObject();
        result.put("allowed", allowed);
        reply(call, result);
    }
    @PluginMethod public void reminderRegistration(PluginCall call) {
        boolean allowed = ReminderNotifications.allowed(getContext());
        if (!allowed) ReminderRegistration.stop(getContext());
        JSObject result = new JSObject();
        result.put("allowed", allowed);
        result.put("token", allowed && ReminderNotifications.token() != null ? ReminderNotifications.token() : org.json.JSONObject.NULL);
        reply(call, result);
    }
    @PluginMethod public void stopReminderRegistration(PluginCall call) {
        reminderPermissionGeneration.incrementAndGet();
        reminderPermissionRequests.clear();
        ReminderRegistration.stop(getContext());
        reply(call);
    }
    @PluginMethod public void openReminderSettings(PluginCall call) {
        getActivity().startActivity(ReminderNotifications.settings(getContext()));
        reply(call);
    }

    private volatile PluginCall mediaPending;
    private volatile boolean mediaOutstanding;
    private volatile long mediaEpoch;
    private byte[] exportBytes;
    private final Set<String> responseHeaders = new HashSet<>(Arrays.asList(
        "content-type", "content-disposition", "date", "etag", "x-mychef-user", "retry-after"));

    private void reply(PluginCall call) { reply(call, new JSObject()); }
    private void reply(PluginCall call, JSObject value) {
        value.put("_callNonce", call.getString("_callNonce", "")); call.resolve(value);
    }
    @Override public void load() {
        refresh = new ProtectedRefresh(getContext(), NativeAppIdentity.isPublic(identityLane()));
        shopping = new ProtectedShopping(getContext(), NativeAppIdentity.isPublic(identityLane()));
        connectivity = (ConnectivityManager)getContext().getSystemService(Context.CONNECTIVITY_SERVICE);
        networkCallback = new ConnectivityManager.NetworkCallback() {
            @Override public void onAvailable(Network network) { runtimeChanged(); }
            @Override public void onLost(Network network) { runtimeChanged(); }
        };
        if (connectivity != null) connectivity.registerDefaultNetworkCallback(networkCallback);
        try {
            origin = NativeAppIdentity.apiOrigin(
                getContext().getPackageName(), identityLane(), getConfig().getString("apiOrigin", ""));
        }
        catch (Exception ignored) { origin = null; }
        if (origin != null && NativeAppIdentity.isPublic(identityLane())) {
            playRecovery = new PublicPlaySubscriberRecovery(getContext(), reviewerHTTP);
            playInstallation = new PublicPlayInstallation(reviewerHTTP);
            playPurchase = new PublicPlayPurchase(getContext(), playInstallation);
        }
    }
    @PluginMethod public void restorePublicSubscription(PluginCall call) {
        if (playRecovery != null) {
            try {
                playRecovery.restore(call.getString("email"), call.getString("password")).whenComplete((restored, error) -> {
                    if (error == null) {
                        JSObject result = new JSObject();
                        result.put("restored", restored);
                        reply(call, result);
                    } else call.reject("Subscription restore is unavailable", "native_subscription");
                });
                return;
            } catch (IllegalStateException ignored) { }
        }
        call.reject("Subscription restore is unavailable", "native_subscription");
    }
    @PluginMethod public void enrollPublicPlayInstallation(PluginCall call) {
        if (playInstallation != null) {
            try {
                playInstallation.ensure(call.getString("accessToken")).whenComplete((ignored, error) -> {
                    if (error == null) reply(call);
                    else call.reject("Play enrollment unavailable", "native_subscription");
                });
                return;
            } catch (IllegalStateException ignored) { }
        }
        call.reject("Play enrollment unavailable", "native_subscription");
    }
    @PluginMethod public void purchasePublicSubscription(PluginCall call) {
        Object price = call.getData().opt("priceMicros");
        if (playPurchase != null && price instanceof Integer) {
            try {
                playPurchase.purchase(getActivity(), call.getString("accessToken"), call.getString("interval"), (Integer) price).whenComplete((status, error) -> {
                    if (error == null) {
                        JSObject result = new JSObject();
                        result.put("status", status);
                        reply(call, result);
                    } else call.reject("Play checkout unavailable", "native_subscription");
                });
                return;
            } catch (IllegalStateException ignored) { }
        }
        call.reject("Play checkout unavailable", "native_subscription");
    }

    @PluginMethod public void configuration(PluginCall call) {
        if (origin == null) { call.reject("Private API configuration is unavailable", "native_configuration"); return; }
        JSObject value = new JSObject(); value.put("platform", "android"); value.put("apiOrigin", origin.toString()); value.put("identityLane", getConfig().getString("identityLane", "preview")); reply(call, value);
    }
    @PluginMethod public void readRefresh(PluginCall call) {
        if (!keepPrivateStorageClosed(call)) readRefreshValue(call);
    }
    @PluginMethod public void writeRefresh(PluginCall call) {
        if (!keepPrivateStorageClosed(call)) writeRefreshValue(call);
    }
    @PluginMethod public void readPublicRefresh(PluginCall call) {
        if (NativeAppIdentity.isPublic(identityLane())) readRefreshValue(call);
        else call.reject("Protected device storage is unavailable", "native_storage");
    }
    @PluginMethod public void writePublicRefresh(PluginCall call) {
        if (NativeAppIdentity.isPublic(identityLane())) {
            Runnable finish = beginPlayAccountTransition();
            try { writeRefreshValue(call); }
            finally { finish.run(); }
        }
        else call.reject("Protected device storage is unavailable", "native_storage");
    }
    private void readRefreshValue(PluginCall call) {
        try {
            String value = refresh.read();
            JSObject result = new JSObject();
            result.put("value", value == null ? org.json.JSONObject.NULL : value);
            reply(call, result);
        } catch (Exception ignored) {
            call.reject("Protected device storage is unavailable", "native_storage");
        }
    }
    private void writeRefreshValue(PluginCall call) {
        try {
            if (!call.getData().has("value")) throw new IllegalArgumentException();
            if (!call.getData().isNull("value") && !(call.getData().get("value") instanceof String)) throw new IllegalArgumentException();
            if (call.getData().has("expected")) {
                if (!NativeAppIdentity.isPublic(identityLane()) || !call.getData().isNull("value") ||
                        !(call.getData().get("expected") instanceof String expected) ||
                        !expected.matches("[a-f0-9]{64}")) throw new IllegalArgumentException();
                synchronized (refresh) {
                    if (expected.equals(refresh.read())) refresh.write(null);
                }
            } else {
                refresh.write(call.getString("value"));
            }
            reply(call);
        } catch (Exception ignored) {
            call.reject("Protected device storage is unavailable", "native_storage");
        }
    }
    @PluginMethod public void readShopping(PluginCall call) {
        if (!keepPrivateStorageClosed(call)) readShoppingValue(call);
    }
    @PluginMethod public void writeShopping(PluginCall call) {
        if (!keepPrivateStorageClosed(call)) writeShoppingValue(call);
    }
    @PluginMethod public void clearShopping(PluginCall call) {
        if (!keepPrivateStorageClosed(call)) clearShoppingValue(call);
    }
    @PluginMethod public void readPublicShopping(PluginCall call) {
        if (NativeAppIdentity.isPublic(identityLane())) readShoppingValue(call);
        else call.reject("Protected shopping storage is unavailable", "native_storage");
    }
    @PluginMethod public void writePublicShopping(PluginCall call) {
        if (NativeAppIdentity.isPublic(identityLane())) writeShoppingValue(call);
        else call.reject("Protected shopping storage is unavailable", "native_storage");
    }
    @PluginMethod public void clearPublicShopping(PluginCall call) {
        if (NativeAppIdentity.isPublic(identityLane())) clearShoppingValue(call);
        else call.reject("Protected shopping storage is unavailable", "native_storage");
    }
    @PluginMethod public void pilotShoppingUpdate(PluginCall call) {
        String id = call.getString("requestId", "");
        String step = call.getString("step", "");
        String access = call.getString("accessToken", "");
        if (!NativeAppIdentity.isPublic(identityLane()) || origin == null ||
                !"https://mychef.dev".equals(origin.toString()) || !access.matches("[a-f0-9]{64}") ||
                !Arrays.asList("inspect", "commit", "retire").contains(step) ||
                !id.matches("[a-f0-9-]{36}")) {
            rejectShoppingUpdate(call);
            return;
        }
        ProtectedShopping pilot = new ProtectedShopping(getContext(), false);
        try {
            synchronized (shopping) {
                if ("inspect".equals(step) && !pilot.hasSnapshot() && !shopping.hasRecoverableUpdate()) {
                    JSObject result = new JSObject();
                    result.put("value", org.json.JSONObject.NULL);
                    reply(call, result);
                    return;
                }
            }
        } catch (Exception ignored) {
            rejectShoppingUpdate(call);
            return;
        }
        String target = "https://mychef.dev/api/native/app/v1/profile";
        Request request = new Request.Builder().url(target).get()
            .header("Accept", "application/json").header("Cache-Control", "no-store")
            .header("Authorization", "Bearer " + access).build();
        Call pending = reviewerHTTP.newCall(request);
        if (calls.size() >= 32 || calls.putIfAbsent(id, pending) != null) {
            rejectShoppingUpdate(call);
            return;
        }
        pending.enqueue(new Callback() {
            @Override public void onFailure(Call operation, IOException error) {
                calls.remove(id, operation);
                rejectShoppingUpdate(call);
            }
            @Override public void onResponse(Call operation, Response response) {
                try (Response owned = response) {
                    if (response.code() != 200 || !response.request().url().toString().equals(target) ||
                            response.body() == null || response.body().contentLength() > 32768) throw new IOException();
                    ByteArrayOutputStream data = new ByteArrayOutputStream();
                    try (InputStream stream = response.body().byteStream()) {
                        byte[] buffer = new byte[4096];
                        int count;
                        while ((count = stream.read(buffer)) != -1) {
                            if (data.size() + count > 32768) throw new IOException();
                            data.write(buffer, 0, count);
                        }
                    }
                    org.json.JSONObject profile = new org.json.JSONObject(data.toString(java.nio.charset.StandardCharsets.UTF_8.name()));
                    String owner = profile.getString("id"), instance = profile.getString("accountInstance");
                    if (!owner.matches("[0-9]{1,20}") || !instance.matches("[a-f0-9]{32}") ||
                            !owner.equals(response.header("X-MyChef-User"))) throw new IOException();
                    reply(call, updatePilotShopping(call, step, pilot, owner, instance, operation));
                } catch (Exception ignored) {
                    rejectShoppingUpdate(call);
                } finally {
                    calls.remove(id, operation);
                }
            }
        });
    }
    private static void rejectShoppingUpdate(PluginCall call) {
        call.reject("Protected shopping update is unavailable", "native_storage");
    }
    private static boolean shoppingOwner(org.json.JSONObject value, String owner, String instance) {
        return value != null && value.optInt("version", 0) == 1 &&
                owner.equals(value.opt("accountId")) && instance.equals(value.opt("accountInstance"));
    }
    private JSObject updatePilotShopping(PluginCall call, String step, ProtectedShopping pilot,
                                       String owner, String instance, Call operation) throws Exception {
        synchronized (shopping) {
            if (operation.isCanceled()) throw new IOException();
            boolean storageChanged = "inspect".equals(step) &&
                    shopping.preparePendingFor(owner, instance, () -> !operation.isCanceled());
            String committed = shopping.pendingReceipt(owner, instance);
            org.json.JSONObject source = pilot.read().optJSONObject("value");
            String sourcePayload = shoppingOwner(source, owner, instance) ? source.getString("payload") : null;
            String receipt = sourcePayload == null ? null : shoppingSourceReceipt(owner, instance, sourcePayload);
            if ("inspect".equals(step)) {
                JSObject result = new JSObject();
                if (storageChanged) result.put("storageChanged", true);
                if (committed != null) {
                    if (source != null && !committed.equals(receipt)) throw new IOException();
                    result.put("committedReceipt", committed);
                } else if (receipt != null) {
                    result.put("value", source);
                    result.put("receipt", receipt);
                } else {
                    result.put("value", org.json.JSONObject.NULL);
                }
                return result;
            }
            if ("retire".equals(step)) {
                if (committed == null || !committed.equals(call.getString("receipt"))) throw new IOException();
                if (source != null) {
                    if (!committed.equals(receipt)) throw new IOException();
                    if (operation.isCanceled()) throw new IOException();
                    pilot.clear();
                }
                if (pilot.hasSnapshot() || operation.isCanceled()) throw new IOException();
                JSObject result = new JSObject();
                result.put("generation", shopping.finishUpdate(owner, instance, committed));
                return result;
            }
            if (receipt == null || !receipt.equals(call.getString("receipt"))) throw new IOException();
            org.json.JSONObject current = shopping.read().optJSONObject("value");
            org.json.JSONObject expected = call.getData().optJSONObject("expected");
            JSObject proposed = call.getObject("value");
            if (!call.getData().has("expected") || (current == null && !call.getData().isNull("expected")) ||
                    (current != null && (!shoppingOwner(current, owner, instance) || !shoppingOwner(expected, owner, instance) ||
                        !current.getString("payload").equals(expected.getString("payload")))) ||
                    !shoppingOwner(proposed, owner, instance)) throw new IOException();
            String destination = ShoppingTransfer.canonicalSnapshot(proposed.getString("payload"));
            String currentPayload = current == null ? null : current.getString("payload");
            if (!ShoppingTransfer.containsPending(sourcePayload, destination, owner, instance) ||
                    (currentPayload != null && !ShoppingTransfer.containsPending(currentPayload, destination, owner, instance)) ||
                    !ShoppingTransfer.retainsListData(sourcePayload, currentPayload, destination))
                throw new IOException();
            if (operation.isCanceled()) throw new IOException();
            proposed.put("payload", destination);
            JSObject result = new JSObject();
            result.put("generation", shopping.commitUpdate(call.getString("generation"), proposed, receipt));
            return result;
        }
    }
    private static String shoppingSourceReceipt(String owner, String instance, String payload) throws Exception {
        byte[] fingerprint = java.security.MessageDigest.getInstance("SHA-256").digest(
            (owner + ":" + instance + ":" + payload).getBytes(java.nio.charset.StandardCharsets.UTF_8));
        StringBuilder hex = new StringBuilder(64);
        for (byte value : fingerprint) hex.append(String.format(java.util.Locale.ROOT, "%02x", value & 0xff));
        return hex.toString();
    }
    private void readShoppingValue(PluginCall call) {
        try { reply(call, shopping.read()); }
        catch (Exception ignored) { call.reject("Protected shopping storage is unavailable", "native_storage"); }
    }
    private void writeShoppingValue(PluginCall call) {
        try {
            if (!call.getData().has("value")) throw new IllegalArgumentException();
            JSObject value = call.getObject("value");
            if (value == null && !call.getData().isNull("value")) throw new IllegalArgumentException();
            shopping.write(call.getString("generation", ""), value); reply(call);
        } catch (Exception ignored) { call.reject("Protected shopping storage is unavailable", "native_storage"); }
    }
    private void clearShoppingValue(PluginCall call) {
        try { reply(call, shopping.clear()); }
        catch (Exception ignored) { call.reject("Protected shopping storage is unavailable", "native_storage"); }
    }
    @PluginMethod public void request(PluginCall call) {
        String requestId = call.getString("requestId", "");
        String path = call.getString("path", ""), method = call.getString("method", "");
        traceNativeCheck(path, method, "bridge");
        try {
            if (origin == null || !requestId.matches("[a-f0-9-]{36}") || calls.size() >= 32) throw new IllegalArgumentException();
            NativeBoundary.target(origin, path);
            boolean ordinary = path.startsWith(NativeAppIdentity.ORDINARY_PREFIX);
            boolean subscriber = path.startsWith(NativeAppIdentity.SUBSCRIBER_PREFIX);
            String routed;
            if (subscriber) routed = NativeAppIdentity.publicSubscriberStatusPath(identityLane(), method, path);
            else if (ordinary) routed = NativeAppIdentity.publicOrdinaryPath(identityLane(), method, path);
            else routed = NativeAppIdentity.apiPath(identityLane(), path);
            boolean accountTransition = ordinary && "POST".equals(method)
                && routed.matches("/api/native/app/v1/(?:login|logout|refresh|account/deletion)");
            URI target = new URI(origin + routed);
            if (!Arrays.asList("GET", "HEAD", "POST", "PUT", "PATCH", "DELETE").contains(method)) throw new IllegalArgumentException();
            JSObject input = call.getObject("headers", new JSObject());
            Map<String, String> raw = new HashMap<>();
            for (Iterator<String> keys = input.keys(); keys.hasNext();) { String key = keys.next(); raw.put(key, input.getString(key)); }
            if (NativeAppIdentity.isPublic(identityLane()) && !ordinary && !subscriber && !"/api/native/v1/identity-status".equals(path)) {
                reviewerRequest(call, requestId, path, method, raw);
                return;
            }
            Map<String, String> headers = NativeBoundary.headers(raw);
            String encoded = call.getString("body", "");
            if (subscriber && (!raw.equals(Map.of("accept", "application/json", "content-type", "application/json"))
                || encoded.isEmpty() || encoded.length() > 5464)) throw new IllegalArgumentException();
            if (!ordinary && !subscriber) NativeAppIdentity.requirePublicProbe(identityLane(), method, path, headers, encoded);
            int limit = subscriber ? 4096 : NativeBoundary.MAX_REQUEST;
            if (encoded.length() > limit * 4 / 3 + 4) throw new IllegalArgumentException();
            byte[] bytes = Base64.decode(encoded, Base64.NO_WRAP);
            if (bytes.length > limit) throw new IllegalArgumentException();
            boolean noBody = method.equals("GET") || method.equals("HEAD");
            if (noBody && bytes.length > 0) throw new IllegalArgumentException();
            Request.Builder builder = new Request.Builder().url(target.toString()).header("Cache-Control", "no-store");
            for (Map.Entry<String, String> header : headers.entrySet()) builder.header(header.getKey(), header.getValue());
            String contentType = headers.get("content-type");
            builder.method(method, noBody ? null : RequestBody.create(bytes, contentType == null ? null : MediaType.get(contentType)));
            enqueue(call, builder.build(), requestId, false, accountTransition);
        } catch (Exception ignored) {
            traceNativeCheck(path, method, "rejected");
            call.reject("The private API request failed", "native_request");
        }
    }
    private void reviewerRequest(PluginCall call, String id, String path, String method, Map<String, String> headers) throws IOException {
        String encoded = call.getString("body");
        if (encoded != null && (encoded.length() > 87384 || !encoded.matches("[A-Za-z0-9+/]+={0,2}")))
            throw new IOException("Invalid public reviewer body");
        byte[] body = encoded == null ? null : Base64.decode(encoded, Base64.NO_WRAP);
        PublicReviewerSession.Operation op = reviewer.begin(id, path, method, headers, body);
        try {
            reviewerExecutor.execute(() -> {
                try {
                    PublicReviewerSession.Reply response = reviewer.execute(op, this::fetchReviewer,
                        (json, field) -> new org.json.JSONObject(new String(json, java.nio.charset.StandardCharsets.UTF_8)).opt(field));
                    JSObject safeHeaders = new JSObject();
                    for (Map.Entry<String, String> header : response.headers.entrySet())
                        safeHeaders.put(header.getKey(), header.getValue());
                    JSObject answer = new JSObject();
                    answer.put("status", response.status);
                    answer.put("headers", safeHeaders);
                    answer.put("body", Base64.encodeToString(response.body, Base64.NO_WRAP));
                    reply(call, answer);
                } catch (Exception ignored) {
                    call.reject("Reviewer access is unavailable", "native_request");
                } finally {
                    reviewer.finish(op);
                }
            });
        } catch (RuntimeException error) {
            reviewer.finish(op);
            throw error;
        }
    }

    private PublicReviewerSession.Reply fetchReviewer(PublicReviewerSession.Operation op, String suffix,
            String method, byte[] body, String bearer, String proof, int limit) throws IOException {
        String target = "https://mychef.dev/api/native/app/v1/" + suffix;
        Request.Builder request = new Request.Builder().url(target)
            .header("Accept", "application/json").header("Cache-Control", "no-store");
        if (bearer != null) request.header("Authorization", "Bearer " + bearer);
        if (proof != null) request.header("X-MyChef-Reviewer-Proof", proof);
        RequestBody payload = body != null ? RequestBody.create(body, MediaType.get("application/json"))
            : "POST".equals(method) ? RequestBody.create(new byte[0], (MediaType)null) : null;
        Call operation = reviewerHTTP.newCall(request.method(method, payload).build());
        op.bindNetwork(operation::cancel);
        try (Response response = operation.execute()) {
            int status = response.code();
            if (!response.request().url().toString().equals(target) || status < 200 || status > 599 ||
                (status >= 300 && status < 400) || response.body() == null || response.body().contentLength() > limit)
                throw new IOException("Invalid public reviewer response");
            ByteArrayOutputStream bytes = new ByteArrayOutputStream();
            try (InputStream stream = response.body().byteStream()) {
                byte[] buffer = new byte[8192];
                int count;
                while ((count = stream.read(buffer)) != -1) {
                    if (bytes.size() + count > limit) throw new IOException("Public reviewer response exceeds limit");
                    bytes.write(buffer, 0, count);
                }
            }
            Map<String, String> safe = new HashMap<>();
            for (String name : Arrays.asList("content-type", "x-mychef-user", "retry-after")) {
                String value = response.header(name);
                if (value != null) safe.put(name, value);
            }
            return new PublicReviewerSession.Reply(status, safe, bytes.toByteArray());
        }
    }

    private Runnable beginPlayAccountTransition() {
        return playPurchase == null ? () -> {} : playPurchase.beginAccountTransition();
    }

    private void enqueue(PluginCall call, Request request, String requestId, boolean image, boolean accountTransition) {
        String path = request.url().encodedPath(), method = request.method();
        try {
            if (calls.size() >= 32) throw new IllegalArgumentException();
            final int limit = image ? 8 * 1024 * 1024 : NativeBoundary.MAX_RESPONSE;
            Call operation = http.newCall(request);
            if (calls.putIfAbsent(requestId, operation) != null) throw new IllegalArgumentException();
            Runnable finish = accountTransition ? beginPlayAccountTransition() : () -> {};
            traceNativeCheck(path, method, "queued");
            Callback callback = new Callback() {
                @Override public void onFailure(Call operation, IOException error) {
                    calls.remove(requestId, operation);
                    traceNativeCheck(path, method,
                        error instanceof javax.net.ssl.SSLException ? "io-tls" :
                        error instanceof java.net.ConnectException ? "io-connect" :
                        error instanceof java.net.SocketTimeoutException ? "io-timeout" :
                        error instanceof java.io.EOFException ? "io-eof" :
                        error instanceof java.net.ProtocolException ? "io-protocol" :
                        error instanceof java.net.SocketException ? "io-socket" : "io-other");
                    try { call.reject("The private API request failed", "native_request"); }
                    finally { finish.run(); }
                }
                @Override public void onResponse(Call operation, Response response) {
                    traceNativeCheck(path, method, "response");
                    try (Response owned = response) {
                        if (response.code() >= 300 && response.code() < 400) throw new IOException();
                        if (response.body() == null || response.body().contentLength() > limit || (image && !response.isSuccessful())) throw new IOException();
                        ByteArrayOutputStream body = new ByteArrayOutputStream();
                        try (InputStream stream = response.body().byteStream()) {
                            byte[] buffer = new byte[8192]; int count;
                            while ((count = stream.read(buffer)) != -1) {
                                if (body.size() + count > limit) throw new IOException();
                                body.write(buffer, 0, count);
                            }
                        }
                        JSObject result = new JSObject(), safe = new JSObject();
                        if (image) {
                            String mime = response.header("content-type", "").split(";", 2)[0].trim();
                            if (!Arrays.asList("image/jpeg", "image/png", "image/webp").contains(mime)) throw new IOException();
                            result.put("mimeType", mime); result.put("data", Base64.encodeToString(body.toByteArray(), Base64.NO_WRAP));
                            reply(call, result); return;
                        }
                        for (String header : responseHeaders) if (response.header(header) != null) safe.put(header, response.header(header));
                        result.put("status", response.code()); result.put("headers", safe);
                        result.put("body", Base64.encodeToString(body.toByteArray(), Base64.NO_WRAP));
                        reply(call, result);
                    } catch (Exception ignored) {
                        traceNativeCheck(path, method, "response-rejected");
                        call.reject("The private API request failed", "native_request");
                    }
                    finally {
                        calls.remove(requestId, operation);
                        finish.run();
                    }
                }
            };
            try {
                operation.enqueue(callback);
            } catch (RuntimeException error) {
                calls.remove(requestId, operation);
                operation.cancel();
                finish.run();
                throw error;
            }
        } catch (Exception ignored) {
            traceNativeCheck(path, method, "enqueue-failure");
            call.reject("The private API request failed", "native_request");
        }
    }
    @PluginMethod public void publicImage(PluginCall call) {
        try {
            URI uri = NativeBoundary.publicPhoto(call.getString("url", ""));
            Request request = new Request.Builder().url(uri.toString()).tag("media")
                .header("Accept", "image/jpeg,image/png,image/webp").header("Cache-Control", "no-store").get().build();
            enqueue(call, request, UUID.randomUUID().toString(), true, false);
        } catch (Exception ignored) { call.reject("The photo is unavailable", "native_media"); }
    }
    @PluginMethod public void openExternal(PluginCall call) {
        try {
            URI uri = NativeBoundary.externalLink(call.getString("url", ""));
            getBridge().executeOnMainThread(() -> {
                try {
                    Intent intent = new Intent("mailto".equals(uri.getScheme()) ? Intent.ACTION_SENDTO : Intent.ACTION_VIEW, Uri.parse(uri.toString()));
                    intent.addCategory(Intent.CATEGORY_BROWSABLE); getActivity().startActivity(intent); reply(call);
                } catch (Exception ignored) { call.reject("This link could not be opened", "native_media"); }
            });
        } catch (Exception ignored) { call.reject("This link could not be opened", "native_media"); }
    }
    @PluginMethod public void pickPhotos(PluginCall call) {
        try {
            String purpose = call.getString("purpose", "");
            if (mediaOutstanding || !Arrays.asList("dish", "recipe-pages").contains(purpose)) throw new IllegalArgumentException();
            boolean pages = purpose.equals("recipe-pages");
            Intent intent = new Intent(Intent.ACTION_OPEN_DOCUMENT).addCategory(Intent.CATEGORY_OPENABLE).setType("image/*");
            intent.putExtra(Intent.EXTRA_MIME_TYPES, pages ? new String[] {"image/jpeg", "image/png", "image/heic", "image/heif"} : new String[] {"image/jpeg", "image/png", "image/webp"});
            intent.putExtra(Intent.EXTRA_ALLOW_MULTIPLE, pages); intent.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION);
            launchMedia(call, intent, "photoPicked");
        } catch (Exception ignored) { call.reject("The photo picker could not be opened", "native_media"); }
    }
    @PluginMethod public void saveExport(PluginCall call) {
        boolean prepared = false;
        try {
            if (mediaOutstanding) throw new IllegalArgumentException();
            String filename = NativeBoundary.exportName(call.getString("filename", ""));
            String encoded = call.getString("data", "");
            if (encoded.length() > (NativeBoundary.MAX_RESPONSE + 2) / 3 * 4) throw new IllegalArgumentException();
            byte[] bytes = Base64.decode(encoded, Base64.NO_WRAP); NativeBoundary.zip(bytes);
            // Capacitor's default activity-state serializer saves call options.
            // Export contents remain only in this bounded in-memory buffer.
            call.getData().remove("data"); exportBytes = bytes; prepared = true;
            Intent intent = new Intent(Intent.ACTION_CREATE_DOCUMENT).addCategory(Intent.CATEGORY_OPENABLE).setType("application/zip");
            intent.putExtra(Intent.EXTRA_TITLE, filename); launchMedia(call, intent, "exportSaved");
        } catch (Exception ignored) { if (prepared) clearExport(); call.reject("The download could not be saved", "native_media"); }
    }
    private void launchMedia(PluginCall call, Intent intent, String callback) {
        mediaPending = call; mediaOutstanding = true; long generation = mediaEpoch;
        getBridge().executeOnMainThread(() -> {
            if (generation != mediaEpoch || mediaPending != call) { mediaOutstanding = false; return; }
            try { startActivityForResult(call, intent, callback); }
            catch (Exception ignored) {
                getBridge().execute(() -> { mediaPending = null; mediaOutstanding = false; clearExport(); call.reject("The file picker could not be opened", "native_media"); });
            }
        });
    }
    @ActivityCallback private void photoPicked(PluginCall call, ActivityResult result) {
        getBridge().execute(() -> {
            try {
                if (call == null || mediaPending != call) return;
                JSArray files = result.getResultCode() == Activity.RESULT_OK && result.getData() != null
                    ? NativeMediaFiles.readPhotos(getContext(), result.getData(), call.getString("purpose", "")) : new JSArray();
                if (mediaPending == call) { JSObject response = new JSObject(); response.put("files", files); reply(call, response); }
            } catch (Exception ignored) { if (call != null) call.reject("The selected photo could not be opened", "native_media"); }
            finally { mediaPending = null; mediaOutstanding = false; }
        });
    }
    @ActivityCallback private void exportSaved(PluginCall call, ActivityResult result) {
        getBridge().execute(() -> {
            Uri target = result.getData() == null ? null : result.getData().getData();
            boolean saved = false;
            try {
                if (call == null || mediaPending != call || exportBytes == null) {
                    if (result.getResultCode() == Activity.RESULT_OK) NativeMediaFiles.discardIncompleteExport(getContext(), target);
                    return;
                }
                if (result.getResultCode() == Activity.RESULT_OK && target != null) {
                    if (!"content".equals(target.getScheme())) throw new IOException();
                    try (OutputStream output = getContext().getContentResolver().openOutputStream(target, "w")) {
                        if (output == null) throw new IOException(); output.write(exportBytes); output.flush();
                    }
                    saved = true;
                }
                JSObject response = new JSObject(); response.put("saved", saved); reply(call, response);
            } catch (Exception ignored) {
                NativeMediaFiles.discardIncompleteExport(getContext(), target);
                if (call != null) call.reject("The download could not be saved", "native_media");
            } finally { clearExport(); mediaPending = null; mediaOutstanding = false; }
        });
    }
    private void clearExport() { if (exportBytes != null) Arrays.fill(exportBytes, (byte) 0); exportBytes = null; }
    @PluginMethod public void cancelMedia(PluginCall call) {
        mediaEpoch++; PluginCall pending = mediaPending; mediaPending = null; clearExport();
        if (pending != null) pending.reject("The account changed", "native_cancelled");
        for (Call operation : calls.values()) if ("media".equals(operation.request().tag()) || (operation.request().url().encodedPath().startsWith("/api/native/v1/personal-photos/") || operation.request().url().encodedPath().startsWith("/api/native/app/v1/personal-photos/"))) operation.cancel();
        reply(call);
    }
    private NativePlaySubscriptions subscriptions;
    private NativePlaySubscriptions subscriptions() {
        if (subscriptions == null) subscriptions = new NativePlaySubscriptions(getContext());
        return subscriptions;
    }
    private boolean previewBillingAllowed(PluginCall call) {
        if (origin != null && "preview".equals(identityLane()) &&
                "com.gkldevelopment.mychef.preview".equals(getContext().getPackageName())) return true;
        call.reject("Subscription is unavailable", "native_billing");
        return false;
    }
    private void billingReply(PluginCall call, JSObject value) {
        if (value == null) call.reject("Play Billing is unavailable", "native_billing");
        else reply(call, value);
    }
    @PluginMethod public void billingQuotes(PluginCall call) {
        if (!previewBillingAllowed(call)) return;
        getBridge().executeOnMainThread(() -> subscriptions().quotes(call.getArray("plans"), value -> billingReply(call, value)));
    }
    @PluginMethod public void billingPurchase(PluginCall call) {
        if (!previewBillingAllowed(call)) return;
        getBridge().executeOnMainThread(() -> subscriptions().purchase(getActivity(), call.getData(), value -> billingReply(call, value)));
    }
    @PluginMethod public void billingUnfinished(PluginCall call) {
        if (!previewBillingAllowed(call)) return;
        getBridge().executeOnMainThread(() -> subscriptions().receipts(true, value -> billingReply(call, value)));
    }
    @PluginMethod public void billingRestore(PluginCall call) {
        if (!previewBillingAllowed(call)) return;
        getBridge().executeOnMainThread(() -> subscriptions().receipts(false, value -> billingReply(call, value)));
    }
    @PluginMethod public void billingFinish(PluginCall call) {
        if (!previewBillingAllowed(call)) return;
        getBridge().executeOnMainThread(() -> subscriptions().finish(call.getString("id"), value -> billingReply(call, value)));
    }
    // Private files, source URIs and export bytes are never activity-restorable.
    @Override protected Bundle saveInstanceState() { return null; }
    @PluginMethod public void cancelRequest(PluginCall call) {
        String id = call.getString("requestId", "");
        Call operation = calls.get(id);
        if (operation != null) operation.cancel();
        if (NativeAppIdentity.isPublic(identityLane()) && id.matches("[a-f0-9-]{36}")) reviewer.cancel(id);
        reply(call);
    }
    @Override protected void handleOnDestroy() {
        if (subscriptions != null) subscriptions.close();
        if (connectivity != null && networkCallback != null) connectivity.unregisterNetworkCallback(networkCallback);
        mediaEpoch++; clearExport(); mediaPending = null;
        for (Call call : calls.values()) call.cancel(); calls.clear();
        reviewer.close();
        if (playRecovery != null) playRecovery.close();
        if (playPurchase != null) playPurchase.close();
        if (playInstallation != null) playInstallation.close();
        reviewerExecutor.shutdownNow();
        http.dispatcher().executorService().shutdown(); http.connectionPool().evictAll();
        super.handleOnDestroy();
    }
}
