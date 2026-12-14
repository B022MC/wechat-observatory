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

    private static ReceiptSeal testSeal() throws Exception {
        javax.crypto.SecretKey key = javax.crypto.KeyGenerator.getInstance("AES").generateKey();
        return new ReceiptSeal(create -> key);
    }

    private OutboxReceipts armed(ReceiptSeal seal) {
        OutboxReceipts journal = open(a, "owner-a");
        AckRecovery.arm(prefs(), a, "endpoint", "device", "owner-a", "mock-key", "db-a", seal);
        return journal;
    }

    private boolean resume(AckRecovery recovery, long generation, ReceiptSeal seal, AckRecovery.Sender sender) {
        return recovery.recover(prefs(), new AccountSession(a.instanceId, "fresh-" + generation, generation),
                "endpoint", "owner-a", "mock-key", "db-a", seal, sender);
    }

    @Test public void twoRestartsAfterLostResponseSubmitOnlyTheOriginalAck() throws Exception {
        ReceiptSeal seal = testSeal();
        OutboxReceipts q = armed(seal);
        q.deliver(19, send);
        q.deliver(20, send);
        q.deliver(21, () -> SendResult.sent(0));
        q.deliver(22, () -> SendResult.failed(42, "not sent"));
        assertThrows(IOException.class, () -> q.deliver(23, () -> { throw new IOException(); }));
        for (String value : new String[]{a.id, a.instanceId, "device", "owner-a", "mock-key", "db-a", "not sent"}) {
            assertFalse(disk.toString().contains(value));
        }
        AtomicInteger calls = new AtomicInteger();
        AckRecovery.Sender transport = (device, token, ack) -> {
            assertEquals("device", device);
            assertEquals(a.id, token);
            assertEquals(ack.taskId + 82, ack.recordId);
            assertFalse(Thread.holdsLock(OutboxReceipts.LOCK));
            return calls.incrementAndGet() == 1 ? AckRecovery.Result.RETRY : AckRecovery.Result.CONFIRMED;
        };
        assertFalse(resume(new AckRecovery(), 2, seal, transport));
        assertTrue(resume(new AckRecovery(), 3, seal, transport));
        assertTrue(resume(new AckRecovery(), 3, seal, transport));
        assertEquals(3, calls.get());
        assertEquals(2, sends.get());
        assertTrue(q.pending().isEmpty());
        assertEquals("?", disk.get("task:23"));
        assertEquals("s:0", disk.get("task:21"));
        assertEquals("f:42", disk.get("task:22"));
    }

    @Test public void unverifiedOrRetiredIsNotAConfirmationAndNeverCrossesOwner() throws Exception {
        ReceiptSeal seal = testSeal();
        OutboxReceipts q = armed(seal);
        q.deliver(1, send);
        q.deliver(2, send);
        assertTrue(resume(new AckRecovery(), 2, seal, (device, token, ack) -> {
            assertTrue(ack.matches(device, "owner-a", "device", "owner-a", "sent", "1", "101"));
            assertFalse(ack.matches(device, "owner-a", "other", "owner-a", "sent", "1", "101"));
            assertFalse(ack.matches(device, "owner-a", "device", "owner-b", "sent", "1", "101"));
            assertFalse(ack.matches(device, "owner-a", "device", "owner-a", "failed", "1", "101"));
            assertFalse(ack.matches(device, "owner-a", "device", "owner-a", "sent", "2", "101"));
            assertFalse(ack.matches(device, "owner-a", "device", "owner-a", "sent", "1", "102"));
            return AckRecovery.Result.RETIRED;
        }));
        assertEquals(2, q.pending().size());
        assertTrue(resume(new AckRecovery(), 2, seal, (d, token, ack) -> { throw new AssertionError("retired"); }));
        assertEquals(2, q.pending().size());
        open(new AccountSession(a.instanceId, "other-login", 3), "owner-b");
        assertTrue(disk.get("retired").toString().contains(";1=s:101"));
        assertFalse(disk.containsKey("ack.seal"));
        assertTrue(resume(new AckRecovery(), 4, seal, (d, token, ack) -> { throw new AssertionError("ABA"); }));
        assertEquals(2, sends.get());
    }

    @Test public void legacyMissingKeyTamperOrDifferentScopeNeverPosts() throws Exception {
        ReceiptSeal seal = testSeal();
        AckRecovery.Sender reject = (d, token, ack) -> { throw new AssertionError("cross-scope ACK"); };
        open(a, "owner-a").deliver(3, send);
        assertTrue(resume(new AckRecovery(), 2, seal, reject)); // pre-upgrade evidence
        armed(seal);
        String[] fields = {a.instanceId, "endpoint", "owner-a", "mock-key", "db-a"};
        for (int i = 0; i < fields.length; i++) {
            String[] tuple = fields.clone();
            tuple[i] = "different";
            assertTrue(new AckRecovery().recover(prefs(), new AccountSession(tuple[0], "fresh", 2),
                    tuple[1], tuple[2], tuple[3], tuple[4], seal, reject));
        }
        assertTrue(resume(new AckRecovery(), 3, seal, reject)); // skipped generation
        assertTrue(resume(new AckRecovery(), 2, testSeal(), reject));
        String original = (String) disk.get("ack.seal");
        disk.put("ack.seal", (original.startsWith("0") ? "1" : "0") + original.substring(1));
        assertTrue(resume(new AckRecovery(), 2, seal, reject));
        assertEquals(1, sends.get());
    }

    @Test public void noKeystoreDoesNotSaveCleartextOrDisableSameSessionDedupe() throws Exception {
        ReceiptSeal unavailable = new ReceiptSeal(create -> { throw new IOException("no key"); });
        OutboxReceipts q = armed(unavailable);
        assertEquals(101, q.deliver(9, send).chatRecordId);
        assertEquals(101, open(a, "owner-a").deliver(9, send).chatRecordId);
        assertTrue(resume(new AckRecovery(), 2, unavailable, (d, s, ack) -> { throw new AssertionError(); }));
        assertFalse(disk.toString().contains(a.id));
        assertFalse(disk.toString().contains("mock-key"));
        assertEquals(1, sends.get());
    }

    @Test public void unprovenReplyDoesNotClaimSuccessOrBlockAnIndependentAck() throws Exception {
        ReceiptSeal seal = testSeal();
        OutboxReceipts q = armed(seal);
        q.deliver(1, send);
        q.deliver(2, send);
        assertTrue(resume(new AckRecovery(), 2, seal, (d, token, ack) -> ack.taskId == 1
                ? AckRecovery.Result.UNPROVEN : AckRecovery.Result.CONFIRMED));
        assertEquals(1, q.pending().size());
        assertEquals(1, q.pending().get(0).taskId);
        assertEquals(2, sends.get());
    }

    @Test public void boundedRecoveryDoesNotLoseTheRestOfTheBatch() throws Exception {
        ReceiptSeal seal = testSeal();
        OutboxReceipts q = armed(seal);
        for (long id = 1; id <= 5; id++) q.deliver(id, send);
        AckRecovery retry = new AckRecovery();
        AckRecovery.Sender ok = (d, token, ack) -> AckRecovery.Result.CONFIRMED;
        assertFalse(resume(retry, 2, seal, ok));
        assertEquals(1, q.pending().size());
        assertTrue(resume(retry, 2, seal, ok));
        assertTrue(q.pending().isEmpty());
        assertEquals(5, sends.get());
    }

    @Test public void persistentTransportFailureDoesNotBlockRegistrationForever() throws Exception {
        ReceiptSeal seal = testSeal();
        OutboxReceipts q = armed(seal);
        q.deliver(1, send);
        AckRecovery retry = new AckRecovery();
        AckRecovery.Sender offline = (d, token, ack) -> AckRecovery.Result.RETRY;
        assertFalse(resume(retry, 2, seal, offline));
        assertFalse(resume(retry, 2, seal, offline));
        assertTrue(resume(retry, 2, seal, offline));
        assertEquals(1, q.pending().size());
        assertEquals(1, sends.get());
    }

    @Test public void pendingBatchRetriesFairlyUntilEachExactAckSurvivesReopen() throws Exception {
        OutboxReceipts q = open(a, "owner-a");
        q.deliver(17, send);
        q.deliver(18, send);
        assertEquals(17, q.takeRetry(1000L).taskId);
        assertEquals(18, open(a, "owner-a").takeRetry(1001L).taskId);
        assertNull(q.takeRetry(1200L));
        assertEquals(17, q.takeRetry(32000L).taskId);
        assertFalse(q.confirmed(17, "sent", 102));
        assertTrue(q.confirmed(18, "sent", 102));
        assertEquals(17, open(a, "owner-a").takeRetry(65000L).taskId);
        assertEquals(101, q.deliver(17, send).chatRecordId);
        assertTrue(q.confirmed(17, "sent", 101));
        assertNull(q.takeRetry(120000L));
        assertEquals(2, sends.get());
    }

    @Test public void failedAckCommitLeavesReceiptRetryable() throws Exception {
        OutboxReceipts q = open(a, "owner-a");
        q.deliver(5, send);
        rejectWrite = true;
        assertThrows(IllegalStateException.class, () -> q.confirmed(5, "sent", 101));
        rejectWrite = false;
        assertEquals(5, open(a, "owner-a").takeRetry().taskId);
        assertEquals(1, sends.get());
    }

    private OutboxReceipts open(AccountSession session, String owner) {
        return new OutboxReceipts(prefs(), session, "endpoint", "device", owner);
    }

    private SharedPreferences prefs() {
        return (SharedPreferences) Proxy.newProxyInstance(getClass().getClassLoader(),
                new Class<?>[]{SharedPreferences.class}, (proxy, method, args) -> {
                    switch (method.getName()) {
                        case "getAll": return new HashMap<>(disk);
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
