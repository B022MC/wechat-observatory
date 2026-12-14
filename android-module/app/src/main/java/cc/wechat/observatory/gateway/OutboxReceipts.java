package cc.wechat.observatory.gateway;

import android.content.Context;
import android.content.SharedPreferences;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.concurrent.Callable;
import cc.wechat.observatory.wechat.AccountSession;
import cc.wechat.observatory.wechat.SendResult;

/** Local evidence of outbox side effects for one registered account session. */
public final class OutboxReceipts {
    private static final Object LOCK = new Object();
    private static final String STARTED = "?";
    private static final String RETRY = "retry";
    private static final int CONFIRMED_SLOTS = 32;
    private final SharedPreferences prefs;
    private final String binding;
    private final long generation;

    public static OutboxReceipts open(Context context, AccountSession session, String endpoint,
                                      String device, String owner) {
        if (context == null) throw new IllegalStateException("Receipt storage unavailable");
        return new OutboxReceipts(context.getSharedPreferences("observatory_outbox_receipts", Context.MODE_PRIVATE),
                session, endpoint, device, owner);
    }

    OutboxReceipts(SharedPreferences prefs, AccountSession session, String endpoint, String device, String owner) {
        this.prefs = prefs;
        this.generation = session.generation;
        this.binding = bindingHash(session.instanceId, session.id, endpoint, device, owner);
        synchronized (LOCK) {
            long previous = prefs.getLong("generation", 0);
            if (previous < generation) {
                // A new registered binding cancels the old leases on the server.
                commit(prefs.edit().clear().putLong("generation", generation).putString("binding", binding));
            }
            requireBinding();
        }
    }

    public SendResult deliver(long id, Callable<SendResult> send) throws Exception {
        if (id <= 0) throw new IllegalArgumentException("Invalid outbox ID");
        String key = "task:" + id;
        synchronized (LOCK) {
            requireBinding();
            String saved = prefs.getString(key, null);
            if (saved == null) {
                String recent = prefs.getString(slot(id), "");
                String prefix = id + "/";
                if (recent.startsWith(prefix)) saved = recent.substring(prefix.length());
            }
            if (saved != null) return restore(saved);
            // A crash between dispatch and recording the outcome leaves an explicit unknown.
            commit(prefs.edit().putString(key, STARTED));
        }
        SendResult result = send.call();
        synchronized (LOCK) {
            requireBinding();
            SharedPreferences.Editor edit = prefs.edit().putString(key, value(result.ok, result.chatRecordId));
            if (result.ok && result.chatRecordId > 0 && prefs.getLong(RETRY, 0L) == 0) edit.putLong(RETRY, id);
            commit(edit);
        }
        return result;
    }

    public static final class ExactReceipt {
        public final long taskId;
        public final long recordId;

        private ExactReceipt(long taskId, long recordId) {
            this.taskId = taskId;
            this.recordId = recordId;
        }
    }

    /** Offer one ACK-only retry on the next idle poll or stream reconnect. A failed retry
     * leaves the original task journal intact for an actual server redelivery. */
    public ExactReceipt takeRetry() {
        synchronized (LOCK) {
            requireBinding();
            long id = prefs.getLong(RETRY, 0L);
            if (id <= 0) return null;
            String saved = prefs.getString("task:" + id, null);
            commit(prefs.edit().remove(RETRY));
            if (saved == null || !saved.startsWith("s:")) return null;
            long recordId = restore(saved).chatRecordId;
            return recordId > 0 ? new ExactReceipt(id, recordId) : null;
        }
    }

    public boolean confirmed(long id, String status, long recordId) {
        if (id <= 0 || recordId < 0 || !("sent".equals(status) || "failed".equals(status))) return false;
        synchronized (LOCK) {
            if (!sameBinding()) return false;
            String key = "task:" + id;
            String expected = value("sent".equals(status), recordId);
            String recent = id + "/" + expected;
            if (!expected.equals(prefs.getString(key, null))) return recent.equals(prefs.getString(slot(id), ""));
            // Only a matching server result may evict the unconfirmed receipt.
            SharedPreferences.Editor edit = prefs.edit().remove(key).putString(slot(id), recent);
            if (prefs.getLong(RETRY, 0L) == id) edit.remove(RETRY);
            edit.apply();
            return true;
        }
    }

    private static SendResult restore(String saved) {
        if (STARTED.equals(saved)) throw new IllegalStateException("Previous delivery outcome unknown; duplicate suppressed");
        boolean sent = saved.startsWith("s:");
        if (!sent && !saved.startsWith("f:")) throw new IllegalStateException("Invalid local outbox receipt");
        long id = Long.parseLong(saved.substring(2));
        if (id < 0) throw new IllegalStateException("Invalid stored message ID");
        return sent ? SendResult.sent(id) : SendResult.failed(id, "Previous delivery failed");
    }

    private static String value(boolean sent, long recordId) {
        if (recordId < 0) throw new IllegalArgumentException("Invalid message ID");
        return (sent ? "s:" : "f:") + recordId;
    }

    private static String slot(long id) { return "confirmed:" + (id % CONFIRMED_SLOTS); }

    private boolean sameBinding() {
        return generation == prefs.getLong("generation", 0) && binding.equals(prefs.getString("binding", ""));
    }

    private void requireBinding() {
        if (!sameBinding()) throw new IllegalStateException("Outbox receipt session changed");
    }

    private static void commit(SharedPreferences.Editor editor) {
        if (!editor.commit()) throw new IllegalStateException("Outbox receipt storage write failed");
    }

    private static String bindingHash(String... fields) {
        try {
            MessageDigest digest = MessageDigest.getInstance("SHA-256");
            for (String field : fields) {
                if (field == null || field.isEmpty() || field.indexOf('\0') >= 0) {
                    throw new IllegalArgumentException("Incomplete outbox receipt binding");
                }
                digest.update(field.getBytes(StandardCharsets.UTF_8));
                digest.update((byte) 0);
            }
            StringBuilder hex = new StringBuilder(64);
            for (byte b : digest.digest()) {
                hex.append(Character.forDigit((b >>> 4) & 15, 16));
                hex.append(Character.forDigit(b & 15, 16));
            }
            return hex.toString();
        } catch (NoSuchAlgorithmException e) {
            throw new AssertionError(e);
        }
    }
}
