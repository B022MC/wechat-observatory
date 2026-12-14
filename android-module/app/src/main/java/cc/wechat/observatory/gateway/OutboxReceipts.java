package cc.wechat.observatory.gateway;

import android.content.Context;
import android.content.SharedPreferences;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.concurrent.Callable;
import cc.wechat.observatory.wechat.AccountSession;
import cc.wechat.observatory.wechat.SendResult;

/** Local evidence of outbox side effects for one registered account session. */
public final class OutboxReceipts {
    static final Object LOCK = new Object();
    private static final String STARTED = "?";
    private static final long RETRY_DELAY_MS = 30_000L;
    private static final int CONFIRMED_SLOTS = 32;
    private final SharedPreferences prefs;
    private final String binding;
    private final long generation;

    static SharedPreferences storage(Context context) {
        if (context == null) throw new IllegalStateException("Receipt storage unavailable");
        return context.getSharedPreferences("observatory_outbox_receipts", Context.MODE_PRIVATE);
    }

    public static OutboxReceipts open(Context context, AccountSession session, String endpoint,
                                      String device, String owner, String apiKey, String directory) {
        SharedPreferences prefs = storage(context);
        synchronized (LOCK) {
            OutboxReceipts receipts = new OutboxReceipts(prefs, session, endpoint, device, owner);
            AckRecovery.arm(prefs, session, endpoint, device, owner, apiKey, directory, ReceiptSeal.ANDROID);
            return receipts;
        }
    }

    OutboxReceipts(SharedPreferences prefs, AccountSession session, String endpoint, String device, String owner) {
        this.prefs = prefs;
        this.generation = session.generation;
        this.binding = bindingHash(session.instanceId, session.id, endpoint, device, owner);
        synchronized (LOCK) {
            long previous = prefs.getLong("generation", 0);
            if (previous < generation) {
                // The old lease cannot be sent under a new binding. Keep one
                // review-only snapshot, never a replayable token or message.
                String review = priorEvidence(prefs, previous);
                SharedPreferences.Editor next = prefs.edit().clear().putLong("generation", generation)
                        .putString("binding", binding);
                if (!review.isEmpty()) next.putString("retired", review);
                commit(next);
            }
            requireBinding();
        }
    }

    private static String priorEvidence(SharedPreferences prefs, long generation) {
        StringBuilder rows = new StringBuilder();
        if (generation > 0) {
            for (Map.Entry<String, ?> entry : prefs.getAll().entrySet()) {
                String key = entry.getKey();
                if (!key.startsWith("task:")) continue;
                String value = String.valueOf(entry.getValue());
                if (key.matches("task:[1-9][0-9]{0,18}") && (STARTED.equals(value) || value.matches("[sf]:[0-9]{1,19}"))) {
                    rows.append(';').append(key.substring(5)).append('=').append(value);
                }
            }
        }
        return rows.length() == 0 ? prefs.getString("retired", "") : generation + rows.toString();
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
            commit(prefs.edit().putString(key, value(result.ok, result.chatRecordId)));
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

        public boolean matches(String device, String owner, String receivedDevice, String receivedOwner,
                               String status, String task, String record) {
            return device.equals(receivedDevice) && owner.equals(receivedOwner) && "sent".equals(status)
                    && Long.toString(taskId).equals(task) && Long.toString(recordId).equals(record);
        }
    }

    /** Claim one due receipt without deleting it. A lost ACK must not require
     * another lease. The per-task deadline keeps unconfirmed rows from spinning. */
    public ExactReceipt takeRetry() {
        return takeRetry(System.currentTimeMillis());
    }

    ExactReceipt takeRetry(long now) {
        synchronized (LOCK) {
            requireBinding();
            ExactReceipt next = null;
            long earliest = Long.MAX_VALUE;
            for (ExactReceipt row : pending()) {
                long due = prefs.getLong("due:" + row.taskId, 0L);
                if (due > now + RETRY_DELAY_MS) due = 0L; // wall clock moved back
                if (due <= now && due < earliest) {
                    earliest = due;
                    next = row;
                }
            }
            if (next != null) commit(prefs.edit().putLong("due:" + next.taskId, now + RETRY_DELAY_MS));
            return next;
        }
    }

    List<ExactReceipt> pending() {
        synchronized (LOCK) {
            requireBinding();
            List<ExactReceipt> result = new ArrayList<>();
            for (Map.Entry<String, ?> entry : prefs.getAll().entrySet()) {
                String key = entry.getKey();
                if (!key.startsWith("task:") || !(entry.getValue() instanceof String)) continue;
                String saved = (String) entry.getValue();
                if (!saved.startsWith("s:")) continue;
                try {
                    long id = Long.parseLong(key.substring(5));
                    long record = Long.parseLong(saved.substring(2));
                    if (id > 0 && record > 0 && key.equals("task:" + id) && saved.equals(value(true, record))) {
                        result.add(new ExactReceipt(id, record));
                    }
                } catch (NumberFormatException ignored) {
                    // Invalid or partial evidence is not proof of a sent message.
                }
            }
            Collections.sort(result, (left, right) -> Long.compare(left.taskId, right.taskId));
            return result;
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
            commit(edit.remove("due:" + id));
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

    static void commit(SharedPreferences.Editor editor) {
        if (!editor.commit()) throw new IllegalStateException("Outbox receipt storage write failed");
    }

    static String bindingHash(String... fields) {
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
