package com.gkldevelopment.mychef.preview;

import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;
import android.util.Base64;
import java.io.IOException;
import java.math.BigInteger;
import java.security.Key;
import java.security.KeyPairGenerator;
import java.security.KeyStore;
import java.security.MessageDigest;
import java.security.PrivateKey;
import java.security.Signature;
import java.security.SecureRandom;
import java.security.cert.Certificate;
import java.security.spec.ECGenParameterSpec;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import okhttp3.Call;
import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;
import okhttp3.ResponseBody;
import org.json.JSONArray;
import org.json.JSONObject;
import org.json.JSONTokener;
import okio.BufferedSource;

/** Attestation material stays within the fixed ordinary Android enrollment transport. */
final class PublicPlayInstallation implements AutoCloseable {
    private static final String ROOT = "https://mychef.dev/api/native/app/v1/billing/play/";
    private static final String KEYSTORE = "AndroidKeyStore";
    private static final int BASE64_FLAGS = Base64.URL_SAFE | Base64.NO_PADDING | Base64.NO_WRAP;
    private static final int MAX_RESPONSE = 4096;
    private static final int MAX_CERTIFICATES = 6;
    private static final int MAX_CERTIFICATE = 8192;
    private static final int MAX_REQUEST = 64 * 1024;
    private final OkHttpClient http;
    private final ExecutorService worker = Executors.newSingleThreadExecutor();
    private CompletableFuture<String> pending;
    private Call network;
    private boolean closed;

    PublicPlayInstallation(OkHttpClient http) { this.http = http; }

    synchronized CompletableFuture<String> ensure(String accessToken) {
        if (closed || pending != null || accessToken == null || !accessToken.matches("[a-f0-9]{64}"))
            throw new IllegalStateException("Play enrollment unavailable");
        var result = new CompletableFuture<String>();
        pending = result;
        worker.execute(() -> {
            String slot = null;
            try {
                slot = PublicPlayEnrollment.ensure(new EnrollmentServer(accessToken), new InstallationKeys());
            } catch (Exception ignored) {
                // Provider and certificate errors can contain private material.
            }
            synchronized (this) {
                if (closed || slot == null) result.completeExceptionally(new IOException("Play enrollment unavailable"));
                else result.complete(slot);
                pending = null;
            }
        });
        return result;
    }

    @Override public synchronized void close() {
        closed = true;
        if (network != null) network.cancel();
        if (pending != null) pending.completeExceptionally(new IOException("Play enrollment unavailable"));
        worker.shutdownNow();
    }

    JSONObject post(String endpoint, String bearer, JSONObject data, boolean confirm) throws Exception {
        String payload = data.toString();
        if (payload.length() > MAX_REQUEST) throw new IOException("Play enrollment exceeds the request limit");
        Request request = new Request.Builder().url(ROOT + endpoint)
            .header("Authorization", "Bearer " + bearer).header("Accept", "application/json")
            .header("Cache-Control", "no-store")
            .post(RequestBody.create(payload, MediaType.get("application/json"))).build();
        Call call;
        synchronized (this) {
            if (closed || network != null) throw new IOException("Play enrollment unavailable");
            network = call = http.newCall(request);
        }
        try (Response response = call.execute()) {
            if (confirm && response.code() == 204) return new JSONObject();
            if (confirm && response.code() == 404) return null;
            if (confirm || response.code() != 200) throw new IOException("Play enrollment unavailable");
            ResponseBody body = response.body();
            if (body == null || body.contentType() == null || !"application".equals(body.contentType().type()) ||
                !"json".equals(body.contentType().subtype())) throw new IOException("Invalid Play enrollment reply");
            BufferedSource source = body.source();
            if (source.request(MAX_RESPONSE + 1L)) throw new IOException("Play enrollment reply exceeds the limit");
            JSONTokener json = new JSONTokener(source.readUtf8());
            Object value = json.nextValue();
            if (!(value instanceof JSONObject) || json.nextClean() != 0) throw new IOException("Invalid Play enrollment reply");
            return (JSONObject) value;
        } finally {
            synchronized (this) { network = null; }
        }
    }

    synchronized void cancelNetwork() {
        if (network != null) network.cancel();
    }

    static String keyId(String slot) throws Exception { return new InstallationKeys().existingId(slot); }

    static String sign(String slot, String expectedKey, String challenge) throws Exception {
        if (!PublicPlayEnrollment.digest(slot) || !PublicPlayEnrollment.digest(expectedKey) ||
            !PublicPlayEnrollment.digest(challenge)) throw new IOException("Invalid Play signing request");
        KeyStore store = InstallationKeys.loadKeys();
        String alias = InstallationKeys.alias(slot);
        Certificate certificate = store.getCertificate(alias);
        Key privateKey = store.getKey(alias, null);
        if (certificate == null || !expectedKey.equals(InstallationKeys.keyId(certificate)) ||
            !(privateKey instanceof PrivateKey)) throw new IOException("Original Play key unavailable");
        Signature signer = Signature.getInstance("SHA256withECDSA");
        signer.initSign((PrivateKey) privateKey);
        signer.update(Base64.decode(challenge, BASE64_FLAGS));
        return Base64.encodeToString(signer.sign(), BASE64_FLAGS);
    }

    private final class EnrollmentServer implements PublicPlayEnrollment.Server {
        private final String bearer;
        EnrollmentServer(String bearer) { this.bearer = bearer; }

        @Override public PublicPlayEnrollment.Slot context() throws Exception {
            JSONObject reply = post("installation/context", bearer, new JSONObject(), false);
            Object slot = reply.opt("slot"), registered = reply.opt("registered");
            if (reply.length() != 2 || !(slot instanceof String) || !(registered instanceof Boolean))
                throw new IOException("Invalid Play enrollment context");
            return new PublicPlayEnrollment.Slot((String) slot, (Boolean) registered);
        }

        @Override public boolean confirm(String keyId) throws Exception {
            return post("installation/confirm", bearer, new JSONObject().put("keyId", keyId), true) != null;
        }

        @Override public PublicPlayEnrollment.Challenge challenge() throws Exception {
            JSONObject reply = post("installation/challenge", bearer, new JSONObject(), false);
            Object slot = reply.opt("slot"), challenge = reply.opt("challenge");
            if (reply.length() != 2 || !(slot instanceof String) || !(challenge instanceof String))
                throw new IOException("Invalid Play enrollment challenge");
            return new PublicPlayEnrollment.Challenge((String) slot, (String) challenge);
        }

        @Override public String enroll(String nonce, List<String> chain) throws Exception {
            JSONObject input = new JSONObject().put("challenge", nonce).put("certificates", new JSONArray(chain));
            JSONObject reply = post("installation/enroll", bearer, input, false);
            Object id = reply.opt("keyId");
            if (reply.length() != 1 || !(id instanceof String)) throw new IOException("Invalid Play enrollment receipt");
            return (String) id;
        }
    }

    private static final class InstallationKeys implements PublicPlayEnrollment.Keys {
        @Override public String existingId(String slot) throws Exception {
            KeyStore store = loadKeys();
            String alias = alias(slot);
            if (!store.containsAlias(alias)) return null;
            Certificate certificate = store.getCertificate(alias);
            if (!store.isKeyEntry(alias) || certificate == null) throw new IOException("Invalid Play enrollment key");
            return keyId(certificate);
        }

        @Override public PublicPlayEnrollment.Attestation replaceUnregistered(String slot, String challenge) throws Exception {
            KeyStore store = loadKeys();
            String alias = alias(slot);
            if (store.containsAlias(alias)) store.deleteEntry(alias);
            byte[] serial = new byte[20];
            new SecureRandom().nextBytes(serial);
            serial[0] = (byte) ((serial[0] & 0x7f) | 0x40);
            KeyPairGenerator generator = KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, KEYSTORE);
            generator.initialize(new KeyGenParameterSpec.Builder(alias, KeyProperties.PURPOSE_SIGN)
                .setAlgorithmParameterSpec(new ECGenParameterSpec("secp256r1"))
                .setDigests(KeyProperties.DIGEST_SHA256)
                .setCertificateSerialNumber(new BigInteger(1, serial))
                .setAttestationChallenge(Base64.decode(challenge, BASE64_FLAGS)).build());
            generator.generateKeyPair();
            Certificate[] certificates = loadKeys().getCertificateChain(alias);
            if (certificates == null || certificates.length < 2 || certificates.length > MAX_CERTIFICATES)
                throw new IOException("Play enrollment requires a certificate chain");
            var chain = new ArrayList<String>(certificates.length);
            for (Certificate certificate : certificates) {
                byte[] der = certificate.getEncoded();
                if (der.length == 0 || der.length > MAX_CERTIFICATE) throw new IOException("Invalid attestation certificate");
                chain.add(Base64.encodeToString(der, BASE64_FLAGS));
            }
            return new PublicPlayEnrollment.Attestation(keyId(certificates[0]), chain);
        }

        private static KeyStore loadKeys() throws Exception {
            KeyStore store = KeyStore.getInstance(KEYSTORE);
            store.load(null);
            return store;
        }

        private static String alias(String slot) { return "mychef.public.play.installation.v1." + slot; }

        private static String keyId(Certificate certificate) throws Exception {
            return Base64.encodeToString(MessageDigest.getInstance("SHA-256").digest(certificate.getPublicKey().getEncoded()), BASE64_FLAGS);
        }
    }
}
