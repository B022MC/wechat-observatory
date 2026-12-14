package cc.wechat.observatory.gateway;

import android.content.SharedPreferences;
import cc.wechat.observatory.wechat.AccountSession;
import cc.wechat.observatory.wechat.SendResult;
import java.io.IOException;
import java.lang.reflect.Proxy;
import java.util.HashMap;
import java.util.Map;
import java.util.concurrent.Callable;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.Test;
import static org.junit.Assert.*;

public class OutboxReceiptsTest {
    private final Map<String,Object> disk = new HashMap<>();
    private final AccountSession a = new AccountSession("install-one", "session-a", 1);
    private final AtomicInteger sends = new AtomicInteger();
    private final Callable<SendResult> send = () -> SendResult.sent(100L + sends.incrementAndGet());
    private boolean rejectWrite;

    @Test public void lostAckThenRedeliveryOverAnotherTransportUsesOriginalResult() throws Exception {
        OutboxReceipts first = open(a, "owner-a");
        assertEquals(101, first.deliver(7, send).chatRecordId);
        // Nothing reached the server. Recreate the client over persisted preferences,
        // as when HTTP takes over from a broken stream in the same registered session.
        OutboxReceipts fallback = open(a, "owner-a");
        assertEquals(101, fallback.deliver(7, send).chatRecordId);
        assertFalse(fallback.confirmed(7, "sent", 999));
        assertFalse(fallback.confirmed(7, "failed", 101));
        assertFalse(fallback.confirmed(8, "sent", 101));
        assertTrue(fallback.confirmed(7, "sent", 101));
        assertEquals(101, fallback.deliver(7, send).chatRecordId);
        assertEquals(1, sends.get());
        assertEquals(102, fallback.deliver(8, send).chatRecordId);
    }

    @Test public void olderUnconfirmedReceiptSurvivesManyConfirmedOnes() throws Exception {
        OutboxReceipts receipts = open(a, "owner-a");
        receipts.deliver(1, send);
        for (int id = 2; id < 100; id++) {
            SendResult res = receipts.deliver(id, send);
            assertTrue(receipts.confirmed(id, "sent", res.chatRecordId));
        }
        assertEquals(101, open(a, "owner-a").deliver(1, send).chatRecordId);
        assertTrue(disk.size() < 40);
        assertFalse(disk.toString().contains("session-a"));
        assertFalse(disk.toString().contains("owner-a"));
    }

    @Test public void restartAndSwitchFenceOldHandlesAndAcks() throws Exception {
        OutboxReceipts old = open(a, "owner-a");
        old.deliver(3, send);
        OutboxReceipts restarted = open(new AccountSession("install-one", "session-a2", 2), "owner-a");
        assertNull(restarted.takeRetry());
        assertFalse(restarted.confirmed(3, "sent", 101));
        assertFalse(old.confirmed(3, "sent", 101));
        assertThrows(IllegalStateException.class, () -> old.deliver(3, send));
        assertThrows(IllegalStateException.class, () -> open(a, "owner-a"));
        OutboxReceipts b = open(new AccountSession("install-one", "session-b", 3), "owner-b");
        b.deliver(4, send);
        OutboxReceipts back = open(new AccountSession("install-one", "session-a3", 4), "owner-a");
        assertFalse(back.confirmed(4, "sent", 102));
        assertThrows(IllegalStateException.class, () -> b.deliver(4, send));
        assertEquals(2, sends.get());
    }

    @Test public void sameGenerationCannotCrossInstallationEndpointDeviceOwnerOrToken() throws Exception {
        open(a, "owner-a").deliver(1, send);
        assertThrows(IllegalStateException.class, () -> open(a, "owner-b"));
        assertThrows(IllegalStateException.class, () -> open(new AccountSession("other", a.id, 1), "owner-a"));
        assertThrows(IllegalStateException.class, () -> open(new AccountSession(a.instanceId, "other", 1), "owner-a"));
        assertThrows(IllegalStateException.class, () -> new OutboxReceipts(prefs(), a, "second", "device", "owner-a"));
        assertThrows(IllegalStateException.class, () -> new OutboxReceipts(prefs(), a, "endpoint", "other", "owner-a"));
        assertEquals(1, sends.get());
    }

    @Test public void nestedClaimAndInterruptedOutcomeSuppressAnotherSideEffect() throws Exception {
        OutboxReceipts receipts = open(a, "owner-a");
        assertThrows(IOException.class, () -> receipts.deliver(2, () -> {
            sends.incrementAndGet();
            assertThrows(IllegalStateException.class, () -> open(a, "owner-a").deliver(2, send));
            throw new IOException("interrupted");
        }));
        assertThrows(IllegalStateException.class, () -> open(a, "owner-a").deliver(2, send));
        assertFalse(receipts.confirmed(2, "sent", 42));
        assertEquals(1, sends.get());
    }

    @Test public void failedReservationDoesNotCallSenderAndFailedResultCommitNeverRetriesBlindly() throws Exception {
        OutboxReceipts receipts = open(a, "owner-a");
        rejectWrite = true;
        assertThrows(IllegalStateException.class, () -> receipts.deliver(1, send));
        assertEquals(0, sends.get());
        rejectWrite = false;
        assertThrows(IllegalStateException.class, () -> receipts.deliver(2, () -> {
            rejectWrite = true;
            return send.call();
        }));
        rejectWrite = false;
        assertThrows(IllegalStateException.class, () -> open(a, "owner-a").deliver(2, send));
        assertEquals(1, sends.get());
    }

    @Test public void switchDuringSendNeverStoresResultInNewSession() throws Exception {
        OutboxReceipts old = open(a, "owner-a");
        AccountSession b = new AccountSession(a.instanceId, "session-b", 2);
        assertThrows(IllegalStateException.class, () -> old.deliver(8, () -> {
            open(b, "owner-b");
            return send.call();
        }));
        assertFalse(open(b, "owner-b").confirmed(8, "sent", 101));
        assertEquals(1, sends.get());
    }

    @Test public void missingNativeIdAndFailedResultsAreNotUpgradedToExactSuccess() throws Exception {
        OutboxReceipts receipts = open(a, "owner-a");
        receipts.deliver(1, () -> SendResult.sent(0));
        assertEquals(0, receipts.deliver(1, send).chatRecordId);
        assertFalse(receipts.confirmed(1, "sent", 100));
        receipts.deliver(2, () -> SendResult.failed(87, "temporary detail"));
        assertNull(receipts.takeRetry());
        assertFalse(receipts.deliver(2, send).ok);
        assertEquals(87, receipts.deliver(2, send).chatRecordId);
        assertTrue(receipts.confirmed(2, "failed", 87));
        assertEquals(0, sends.get());
        assertFalse(disk.toString().contains("temporary detail"));
    }

    @Test public void missingAckCanBeConfirmedBeforeTheLeaseExpiresWithoutAnotherSend() throws Exception {
        OutboxReceipts http = open(a, "owner-a");
        http.deliver(17, send);
        OutboxReceipts reconnected = open(a, "owner-a");
        OutboxReceipts.ExactReceipt retry = reconnected.takeRetry();
        assertEquals(17, retry.taskId);
        assertEquals(101, retry.recordId);
        assertNull(reconnected.takeRetry());
        // Even if that second ACK also goes missing, a subsequent lease only returns evidence.
        assertEquals(101, reconnected.deliver(17, send).chatRecordId);
        assertTrue(reconnected.confirmed(17, "sent", retry.recordId));
        assertEquals(1, sends.get());
        reconnected.deliver(18, send);
        assertTrue(reconnected.confirmed(18, "sent", 102));
        assertNull(reconnected.takeRetry());
    }

    private OutboxReceipts open(AccountSession session, String owner) {
        return new OutboxReceipts(prefs(), session, "endpoint", "device", owner);
    }

    private SharedPreferences prefs() {
        return (SharedPreferences) Proxy.newProxyInstance(getClass().getClassLoader(),
                new Class<?>[]{SharedPreferences.class}, (proxy, method, args) -> {
                    switch (method.getName()) {
                        case "getString": case "getLong": return disk.getOrDefault(args[0], args[1]);
                        case "edit": return editor();
                        default: throw new AssertionError(method.getName());
                    }
                });
    }

    private SharedPreferences.Editor editor() {
        Map<String,Object> staged = new HashMap<>(disk);
        return (SharedPreferences.Editor) Proxy.newProxyInstance(getClass().getClassLoader(),
                new Class<?>[]{SharedPreferences.Editor.class}, (proxy, method, args) -> {
                    switch (method.getName()) {
                        case "clear": staged.clear(); return proxy;
                        case "remove": staged.remove(args[0]); return proxy;
                        case "putString": case "putLong": staged.put((String) args[0], args[1]); return proxy;
                        case "commit": case "apply":
                            if (!rejectWrite) { disk.clear(); disk.putAll(staged); }
                            return method.getName().equals("commit") ? !rejectWrite : null;
                        default: throw new AssertionError(method.getName());
                    }
                });
    }
}
