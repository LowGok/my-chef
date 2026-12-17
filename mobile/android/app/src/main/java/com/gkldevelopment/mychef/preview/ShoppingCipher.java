package com.gkldevelopment.mychef.preview;

import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.util.Arrays;
import javax.crypto.Cipher;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;

public final class ShoppingCipher {
    private static final int MAX_PAYLOAD_BYTES = 8 * 1024 * 1024;
    private static final int RECEIPT_LENGTH = 64;

    static final class Pending {
        final String receipt;
        final String payload;

        private Pending(String receipt, String payload) {
            this.receipt = receipt;
            this.payload = payload;
        }
    }

    private static byte[] aad(String owner, String instance, int version) throws GeneralSecurityException {
        if (owner == null || instance == null || !owner.matches("[0-9]{1,20}") || !instance.matches("[a-f0-9]{32}"))
            throw new GeneralSecurityException("Invalid shopping owner");
        return ("mychef:shopping:v" + version + ":" + owner + ":" + instance).getBytes(StandardCharsets.UTF_8);
    }
    public static byte[] encrypt(SecretKey key, String owner, String instance, String payload) throws GeneralSecurityException {
        return encrypt(key, owner, instance, 1, payload.getBytes(StandardCharsets.UTF_8), MAX_PAYLOAD_BYTES);
    }
    static byte[] encryptPending(SecretKey key, String owner, String instance, String receipt, String payload) throws GeneralSecurityException {
        if (!receipt.matches("[a-f0-9]{64}")) throw new GeneralSecurityException("Invalid shopping recovery receipt");
        return encrypt(key, owner, instance, 2, (receipt + payload).getBytes(StandardCharsets.UTF_8), MAX_PAYLOAD_BYTES + RECEIPT_LENGTH);
    }
    private static byte[] encrypt(SecretKey key, String owner, String instance, int version, byte[] plain, int limit) throws GeneralSecurityException {
        if (plain.length > limit) throw new GeneralSecurityException("Shopping snapshot too large");
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding"); cipher.init(Cipher.ENCRYPT_MODE, key); cipher.updateAAD(aad(owner, instance, version));
        byte[] encrypted = cipher.doFinal(plain), iv = cipher.getIV();
        if (iv.length != 12) throw new GeneralSecurityException("Invalid IV");
        byte[] result = new byte[12 + encrypted.length];
        System.arraycopy(iv, 0, result, 0, 12); System.arraycopy(encrypted, 0, result, 12, encrypted.length); return result;
    }
    public static String decrypt(SecretKey key, String owner, String instance, byte[] input) throws GeneralSecurityException {
        return decrypt(key, owner, instance, 1, input, MAX_PAYLOAD_BYTES);
    }
    static Pending decryptPending(SecretKey key, String owner, String instance, byte[] input) throws GeneralSecurityException {
        String decrypted = decrypt(key, owner, instance, 2, input, MAX_PAYLOAD_BYTES + RECEIPT_LENGTH);
        if (decrypted.length() <= RECEIPT_LENGTH) throw new GeneralSecurityException("Invalid shopping recovery payload");
        String receipt = decrypted.substring(0, RECEIPT_LENGTH);
        if (!receipt.matches("[a-f0-9]{64}")) throw new GeneralSecurityException("Invalid shopping recovery receipt");
        return new Pending(receipt, decrypted.substring(RECEIPT_LENGTH));
    }
    private static String decrypt(SecretKey key, String owner, String instance, int version, byte[] input, int limit) throws GeneralSecurityException {
        if (input.length < 28 || input.length > limit + 28) throw new GeneralSecurityException("Invalid shopping snapshot");
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.DECRYPT_MODE, key, new GCMParameterSpec(128, Arrays.copyOf(input, 12))); cipher.updateAAD(aad(owner, instance, version));
        return new String(cipher.doFinal(Arrays.copyOfRange(input, 12, input.length)), StandardCharsets.UTF_8);
    }
}
