package cc.wechat.observatory.gateway;

import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.KeyStore;
import java.util.Arrays;
import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;

/** Authenticated local envelope for the original ACK session, never the API key. */
final class ReceiptSeal {
    private static final String ALIAS = "cc.wechat.observatory.ack.v1";
    static final ReceiptSeal ANDROID = new ReceiptSeal(ReceiptSeal::deviceKey);
    interface Keys { SecretKey load(boolean create) throws Exception; }
    private final Keys keys;

    ReceiptSeal(Keys keys) { this.keys = keys; }

    private static SecretKey deviceKey(boolean create) throws Exception {
        KeyStore store = KeyStore.getInstance("AndroidKeyStore");
        store.load(null);
        SecretKey key = (SecretKey) store.getKey(ALIAS, null);
        if (key != null) return key;
        if (!create) throw new GeneralSecurityException("Missing receipt key");
        KeyGenerator generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore");
        generator.init(new KeyGenParameterSpec.Builder(ALIAS,
                KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE).build());
        return generator.generateKey();
    }

    String seal(String scope, String device, String session) throws Exception {
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.ENCRYPT_MODE, keys.load(true));
        cipher.updateAAD(scope.getBytes(StandardCharsets.UTF_8));
        byte[] iv = cipher.getIV();
        if (iv.length != 12) throw new GeneralSecurityException("Unexpected receipt IV");
        byte[] body = cipher.doFinal((device + '\0' + session).getBytes(StandardCharsets.UTF_8));
        StringBuilder encoded = new StringBuilder();
        for (byte[] bytes : new byte[][] {iv, body}) {
            for (byte b : bytes) {
                encoded.append(Character.forDigit((b >>> 4) & 15, 16));
                encoded.append(Character.forDigit(b & 15, 16));
            }
        }
        return encoded.toString();
    }

    String[] open(String scope, String encoded) throws Exception {
        if (encoded.length() <= 56 || encoded.length() > 4096 || encoded.length() % 2 != 0) {
            throw new GeneralSecurityException("Invalid receipt envelope");
        }
        byte[] bytes = new byte[encoded.length() / 2];
        for (int i = 0; i < bytes.length; i++) {
            int hi = Character.digit(encoded.charAt(2 * i), 16);
            int lo = Character.digit(encoded.charAt(2 * i + 1), 16);
            if (hi < 0 || lo < 0) throw new GeneralSecurityException("Invalid receipt envelope");
            bytes[i] = (byte) (hi * 16 + lo);
        }
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.DECRYPT_MODE, keys.load(false), new GCMParameterSpec(128, Arrays.copyOf(bytes, 12)));
        cipher.updateAAD(scope.getBytes(StandardCharsets.UTF_8));
        String decoded = new String(cipher.doFinal(bytes, 12, bytes.length - 12), StandardCharsets.UTF_8);
        int split = decoded.indexOf('\0');
        if (split <= 0 || split != decoded.lastIndexOf('\0') || split == decoded.length() - 1) {
            throw new GeneralSecurityException("Invalid receipt binding");
        }
        return new String[]{decoded.substring(0, split), decoded.substring(split + 1)};
    }
}
