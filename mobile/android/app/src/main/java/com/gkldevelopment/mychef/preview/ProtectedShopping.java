package com.gkldevelopment.mychef.preview;

import android.content.Context;
import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;
import android.util.AtomicFile;
import com.getcapacitor.JSObject;
import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.security.KeyStore;
import java.util.UUID;
import java.util.function.BooleanSupplier;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;

final class ProtectedShopping {
    private static final int CIPHERTEXT_LIMIT = 8 * 1024 * 1024 + 64 + 28;
    private final boolean publicLane;
    private final String alias;
    private final AtomicFile file;
    private final AtomicFile erased;
    private final ProtectedShopping held;
    private String generation = UUID.randomUUID().toString();
    ProtectedShopping(Context context, boolean publicLane) {
        this(context, publicLane, false);
    }
    private ProtectedShopping(Context context, boolean publicLane, boolean recoverySlot) {
        this.publicLane = publicLane;
        alias = recoverySlot ? "mychef.public.shopping.recovery.v1" :
                publicLane ? "mychef.public.shopping.v1" : "mychef.shopping.v1";
        String prefix = recoverySlot ? "native-public-shopping-recovery" :
                publicLane ? "native-public-shopping" : "native-shopping";
        file = new AtomicFile(new File(context.getNoBackupFilesDir(), prefix + ".v1"));
        erased = new AtomicFile(new File(context.getNoBackupFilesDir(), prefix + "-erased.v1"));
        held = publicLane && !recoverySlot ? new ProtectedShopping(context, true, true) : null;
    }
    private SecretKey key(boolean create) throws Exception {
        KeyStore store = KeyStore.getInstance("AndroidKeyStore"); store.load(null);
        if (!store.containsAlias(alias)) {
            if (!create) throw new IOException("Shopping key unavailable");
            KeyGenerator generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore");
            generator.init(new KeyGenParameterSpec.Builder(alias, KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM).setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setRandomizedEncryptionRequired(true).setKeySize(256).build()); generator.generateKey();
        }
        return (SecretKey) store.getKey(alias, null);
    }
    private void atomic(AtomicFile target, byte[] bytes) throws IOException {
        FileOutputStream output = null;
        try { output = target.startWrite(); output.write(bytes); target.finishWrite(output); }
        catch (IOException error) { if (output != null) target.failWrite(output); throw error; }
    }
    private boolean exists(AtomicFile value) {
        return value.getBaseFile().exists() || new File(value.getBaseFile().getPath() + ".bak").exists();
    }
    synchronized boolean hasSnapshot() {
        return exists(file) && !exists(erased);
    }
    private static final class Contents {
        final JSObject value;
        final String receipt;

        Contents(String owner, String instance, String payload, String receipt) {
            value = new JSObject();
            value.put("version", 1);
            value.put("accountId", owner);
            value.put("accountInstance", instance);
            value.put("payload", payload);
            this.receipt = receipt;
        }

        boolean matches(String owner, String instance) {
            return owner.equals(value.getString("accountId")) && instance.equals(value.getString("accountInstance"));
        }
    }

    private Contents readContents() throws Exception {
        if (exists(erased) || !exists(file)) return null;
        if (file.getBaseFile().length() > 8 * 1024 * 1024 + 1024 || new File(file.getBaseFile().getPath() + ".bak").length() > 8 * 1024 * 1024 + 1024) throw new IOException("Shopping snapshot too large");
        try (DataInputStream input = new DataInputStream(new ByteArrayInputStream(file.readFully()))) {
            int version = input.readInt();
            if (version != 1 && (version != 2 || !publicLane)) throw new IOException("Unsupported shopping snapshot");
            String owner = input.readUTF(), instance = input.readUTF(); int length = input.readInt();
            if (length < 28 || length > CIPHERTEXT_LIMIT || input.available() != length) throw new IOException("Invalid shopping snapshot");
            byte[] ciphertext = new byte[length]; input.readFully(ciphertext);
            if (version == 1) return new Contents(owner, instance, ShoppingCipher.decrypt(key(false), owner, instance, ciphertext), null);
            ShoppingCipher.Pending pending = ShoppingCipher.decryptPending(key(false), owner, instance, ciphertext);
            return new Contents(owner, instance, pending.payload, pending.receipt);
        }
    }
    synchronized JSObject read() throws Exception {
        Contents current = readContents();
        JSObject result = new JSObject();
        result.put("generation", generation);
        result.put("value", current == null || current.receipt != null ? org.json.JSONObject.NULL : current.value);
        return result;
    }
    private void refusePendingWrite() throws Exception {
        if (hasPendingUpdate()) throw new IOException("Shopping recovery needs its original account");
    }
    synchronized boolean hasPendingUpdate() throws Exception {
        if (!publicLane || !hasSnapshot()) return false;
        try (DataInputStream input = new DataInputStream(file.openRead())) {
            return input.readInt() == 2;
        }
    }
    synchronized boolean hasRecoverableUpdate() throws Exception {
        return hasPendingUpdate() || (held != null && held.hasSnapshot());
    }
    synchronized boolean preparePendingFor(String owner, String instance, BooleanSupplier current) throws Exception {
        if (held == null) throw new IOException("Private shopping recovery is unavailable");
        return ShoppingRecovery.prepare(recoverySlot(), held.recoverySlot(), owner, instance, current);
    }
    private ShoppingRecovery.Slot recoverySlot() {
        return new ShoppingRecovery.Slot() {
            @Override public ShoppingRecovery.Snapshot read() throws Exception {
                Contents current = readContents();
                if (current == null) return null;
                return new ShoppingRecovery.Snapshot(current.value.getString("accountId"),
                    current.value.getString("accountInstance"), current.value.getString("payload"), current.receipt);
            }
            @Override public void write(ShoppingRecovery.Snapshot snapshot) throws Exception {
                generation = UUID.randomUUID().toString();
                writeContents(new Contents(snapshot.owner(), snapshot.instance(), snapshot.payload(),
                        snapshot.receipt()).value, snapshot.receipt());
            }
            @Override public void erase() throws Exception {
                generation = UUID.randomUUID().toString();
                eraseContent();
            }
        };
    }
    synchronized void write(String expected, JSObject value) throws Exception {
        if (!generation.equals(expected)) throw new IOException("Stale shopping write");
        refusePendingWrite();
        if (value == null) { eraseContent(); return; }
        writeContents(value, null);
    }
    private void writeContents(JSObject value, String receipt) throws Exception {
        if (value.getInteger("version", 0) != 1) throw new IOException("Unsupported shopping snapshot");
        String owner = value.getString("accountId"), instance = value.getString("accountInstance"), payload = value.getString("payload");
        if (payload == null) throw new IOException("Invalid shopping snapshot");
        int version = receipt == null ? 1 : 2;
        byte[] cipher = receipt == null ? ShoppingCipher.encrypt(key(true), owner, instance, payload) :
                ShoppingCipher.encryptPending(key(true), owner, instance, receipt, payload);
        ByteArrayOutputStream bytes = new ByteArrayOutputStream();
        try (DataOutputStream output = new DataOutputStream(bytes)) { output.writeInt(version); output.writeUTF(owner); output.writeUTF(instance); output.writeInt(cipher.length); output.write(cipher); }
        atomic(file, bytes.toByteArray()); erased.delete();
        if (exists(erased)) throw new IOException("Shopping erasure could not be replaced");
    }
    synchronized JSObject clear() throws Exception {
        refusePendingWrite();
        generation = UUID.randomUUID().toString(); eraseContent();
        JSObject result = new JSObject(); result.put("generation", generation); return result;
    }
    synchronized String pendingReceipt(String owner, String instance) throws Exception {
        if (!publicLane) throw new IOException("Private shopping recovery is unavailable");
        if (held != null && held.hasSnapshot()) return null;
        Contents current = readContents();
        return current != null && current.matches(owner, instance) ? current.receipt : null;
    }
    synchronized String commitUpdate(String expected, JSObject value, String receipt) throws Exception {
        if (!publicLane || !generation.equals(expected)) throw new IOException("Stale shopping recovery");
        if (held != null && held.hasSnapshot()) throw new IOException("A Shopping update is already held");
        refusePendingWrite();
        writeContents(value, receipt);
        generation = UUID.randomUUID().toString();
        return generation;
    }
    synchronized String finishUpdate(String owner, String instance, String receipt) throws Exception {
        Contents current = readContents();
        if (!publicLane || (held != null && held.hasSnapshot()) || current == null ||
                !current.matches(owner, instance) || !receipt.equals(current.receipt))
            throw new IOException("Shopping recovery was not committed");
        writeContents(current.value, null);
        generation = UUID.randomUUID().toString();
        return generation;
    }
    private void eraseContent() throws Exception {
        // A durable marker hides prior content even if key/file cleanup fails.
        atomic(erased, new byte[] {1});
        KeyStore store = KeyStore.getInstance("AndroidKeyStore"); store.load(null); store.deleteEntry(alias); file.delete();
    }
}
