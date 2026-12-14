package cc.wechat.observatory.wechat;

import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.Set;

/**
 * Limits stale database insert replays while allowing newly created messages.
 */
public final class HistoricalMessageReplayGuard {
    private int admittedStaleMessages;
    // One guard belongs to a single RuntimeAccount. Never retain message bodies.
    private final Set<String> admitted = new HashSet<>();
    // Only pending hook uploads need a grace-period bridge to the ordered
    // reader. Bound this independently of the lifetime stale admission count.
    private final LinkedHashMap<Long, Long> pendingInserts = new LinkedHashMap<>();
    private static final int MAX_PENDING_INSERTS = 512;
    private String pendingPoll;

    public synchronized boolean allows(long nowMillis, long createTimeSeconds, long graceMillis, int staleLimit) {
        return allowsRow(0L, createTimeSeconds, nowMillis, graceMillis, staleLimit, false);
    }

    /** An admission is not a network attempt. The ordered reader can also
     * retry its current live row if it ages beyond the grace period offline. */
    public synchronized boolean allowsRow(long msgId, long created, long now, long grace, int limit, boolean ordered) {
        String key = msgId > 0 && created > 0 ? msgId + ":" + created : null;
        boolean stale = isStale(now, created, grace);
        boolean known = key != null && (key.equals(pendingPoll) || admitted.contains(key)
                || Long.valueOf(created).equals(pendingInserts.get(msgId)));
        if (!known && stale) {
            if (limit <= 0 || admittedStaleMessages >= limit) return false;
            admittedStaleMessages++;
            if (key != null) admitted.add(key);
        }
        if (ordered) {
            pendingPoll = key;
        } else if (!stale && key != null) {
            pendingInserts.put(msgId, created);
            if (pendingInserts.size() > MAX_PENDING_INSERTS) {
                pendingInserts.remove(pendingInserts.keySet().iterator().next());
            }
        }
        return true;
    }

    public synchronized void uploaded(long msgId, long created) {
        if (Long.valueOf(created).equals(pendingInserts.get(msgId))) pendingInserts.remove(msgId);
    }

    synchronized void advanced(long msgId) {
        pendingInserts.remove(msgId);
        pendingPoll = null;
    }

    synchronized void fence() {
        pendingPoll = null;
        admitted.clear();
        pendingInserts.clear();
        // Changing role must not replenish the existing account's quota.
    }

    static boolean isStale(long nowMillis, long createTimeSeconds, long graceMillis) {
        if (nowMillis <= 0L || createTimeSeconds <= 0L || graceMillis < 0L) {
            return false;
        }
        long createMillis = createTimeSeconds > Long.MAX_VALUE / 1000L
                ? Long.MAX_VALUE
                : createTimeSeconds * 1000L;
        return createMillis < nowMillis && nowMillis - createMillis > graceMillis;
    }
}
