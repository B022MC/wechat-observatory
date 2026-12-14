package cc.wechat.observatory.gateway;

import android.content.Context;
import android.content.SharedPreferences;
import cc.wechat.observatory.wechat.AccountSession;
import java.util.List;

/** Cold-start reconciliation under the registration lock. The old session can
 * only be submitted to the ACK endpoint, never registered or used to poll. */
public final class AckRecovery {
    private static final int MAX_PER_ROUND = 4;
    private static final int MAX_FAILURES = 3;
    private static final String SEAL = "ack.seal";
    private static final String SCOPE = "ack.scope";
    private static final String SUCCESSOR = "ack.successor";
    private long generation;
    private long cursor;
    private int failures;

    public enum Result { CONFIRMED, UNPROVEN, RETIRED, RETRY }
    public interface Sender {
        Result submit(String device, String originalSession, OutboxReceipts.ExactReceipt ack);
    }

    private static String scope(String instance, long generation, String endpoint, String owner,
                                String apiKey, String directory, String binding) {
        return OutboxReceipts.bindingHash("ack-v1", instance, Long.toString(generation),
                endpoint, owner, apiKey, directory, binding);
    }

    static void arm(SharedPreferences prefs, AccountSession session, String endpoint, String device,
                    String owner, String apiKey, String directory, ReceiptSeal cipher) {
        synchronized (OutboxReceipts.LOCK) {
            String binding = OutboxReceipts.bindingHash(session.instanceId, session.id, endpoint, device, owner);
            if (!binding.equals(prefs.getString("binding", "")) || session.generation != prefs.getLong("generation", 0)) {
                throw new IllegalStateException("Receipt binding changed");
            }
            String scope = scope(session.instanceId, session.generation, endpoint, owner, apiKey, directory, binding);
            String saved = prefs.getString(SCOPE, null);
            if (saved != null) {
                if (!scope.equals(saved)) throw new IllegalStateException("Receipt authority changed");
                return;
            }
            String encrypted;
            try {
                encrypted = cipher.seal(scope, device, session.id);
            } catch (Exception unavailable) {
                // No plaintext fallback. The ordinary same-session task journal
                // still works if the device cannot provide a hardware/OS key.
                encrypted = "";
            }
            OutboxReceipts.commit(prefs.edit().putString(SCOPE, scope).putString(SEAL, encrypted));
        }
    }

    public boolean beforeRegistration(Context context, AccountSession next, String endpoint, String owner,
                                      String apiKey, String directory, Sender sender) {
        return recover(OutboxReceipts.storage(context), next, endpoint, owner, apiKey, directory, ReceiptSeal.ANDROID, sender);
    }

    // Return false to postpone registration (which cancels prior leases). A
    // rejected session or a response without exact evidence never becomes sent.
    synchronized boolean recover(SharedPreferences prefs, AccountSession next, String endpoint, String owner,
                                 String apiKey, String directory, ReceiptSeal cipher, Sender sender) {
        final OutboxReceipts journal;
        final String device, original;
        final List<OutboxReceipts.ExactReceipt> pending;
        synchronized (OutboxReceipts.LOCK) {
            long prior = prefs.getLong("generation", 0);
            long successor = prefs.getLong(SUCCESSOR, prior);
            if (prior <= 0 || prior >= next.generation || successor < prior
                    || (successor != next.generation && successor != next.generation - 1)) return true;
            String binding = prefs.getString("binding", "");
            String sealed = prefs.getString(SEAL, "");
            if (binding.isEmpty() || sealed.isEmpty()) return true; // v20 has no original session proof
            String expected = scope(next.instanceId, prior, endpoint, owner, apiKey, directory, binding);
            if (!expected.equals(prefs.getString(SCOPE, null))) return true;
            try {
                String[] identity = cipher.open(expected, sealed);
                device = identity[0];
                original = identity[1];
            } catch (Exception unavailable) {
                return true; // lost key or invalid envelope: never try another identity
            }
            if (!binding.equals(OutboxReceipts.bindingHash(next.instanceId, original, endpoint, device, owner))) return true;
            journal = new OutboxReceipts(prefs, new AccountSession(next.instanceId, original, prior), endpoint, device, owner);
            pending = journal.pending();
            if (pending.isEmpty()) return true;
            // A second crash before registration can continue only a contiguous
            // chain of boot attempts with the same authenticated scope.
            if (successor != next.generation) OutboxReceipts.commit(prefs.edit().putLong(SUCCESSOR, next.generation));
        }
        if (generation != next.generation) {
            generation = next.generation;
            failures = 0;
            cursor = 0;
        }
        int attempts = 0;
        for (OutboxReceipts.ExactReceipt ack : pending) {
            if (ack.taskId <= cursor) continue;
            if (attempts++ >= MAX_PER_ROUND) return false;
            // No preference lock across network I/O. The server must still
            // accept the original account session and exact queue evidence.
            Result result = sender.submit(device, original, ack);
            if (result == Result.RETIRED) {
                synchronized (OutboxReceipts.LOCK) {
                    if (prefs.getLong(SUCCESSOR, 0) == next.generation) {
                        OutboxReceipts.commit(prefs.edit().remove(SEAL));
                    }
                }
                return true;
            }
            if (result == Result.RETRY) {
                // Don't wedge fresh registration on a broken ACK endpoint.
                // A failed registration will retry reconciliation next round.
                return ++failures >= MAX_FAILURES;
            }
            if (result == Result.CONFIRMED && !journal.confirmed(ack.taskId, "sent", ack.recordId)) return false;
            failures = 0;
            cursor = ack.taskId;
        }
        return true;
    }
}
