package cc.wechat.observatory.wechat;

import org.junit.Test;
import static org.junit.Assert.*;

public final class ReplayAdmissionTest {
    @Test public void failedUploadAndHookPollOverlapConsumeOneSlot() {
        RuntimeAccount a = new RuntimeAccount("A", "", "/fixture/A/EnMicroMsg.db");
        a.initializeWatermark(12L);
        HistoricalMessageReplayGuard guard = a.replayGuard;
        assertTrue(guard.allowsRow(13, 3, 100000, 1000, 1, false));
        for (int i = 0; i < 5; i++) {
            assertTrue(guard.allowsRow(13, 3, 100001 + i, 1000, 1, true));
            assertEquals(12, a.messageWatermark());
        }
        assertFalse(guard.allowsRow(14, 3, 100010, 1000, 1, false));
        assertFalse(guard.allowsRow(13, 4, 100010, 1000, 1, false));
        a.advanceWatermark(13);
        assertEquals(13, a.messageWatermark());
        assertTrue(guard.allowsRow(14, 100, 100010, 1000, 1, true));
    }

    @Test public void orderedRowAgingOfflineIsNotReclassifiedAsNewHistory() {
        RuntimeAccount a = new RuntimeAccount("A", "", "/fixture/A/EnMicroMsg.db");
        a.initializeWatermark(8);
        assertTrue(a.replayGuard.allowsRow(9, 99, 100000, 1000, 0, true));
        assertTrue(a.replayGuard.allowsRow(9, 99, 200000, 1000, 0, true));
        assertFalse(a.replayGuard.allowsRow(10, 99, 200000, 1000, 0, false));
        a.resetMessageWatermark();
        assertFalse(a.watermarkReady());
        assertFalse(a.replayGuard.allowsRow(9, 99, 200000, 1000, 0, true));
        a.initializeWatermark(21);
        assertEquals(21, a.messageWatermark());
    }

    @Test public void noStableIdentityCannotClaimAnotherMessagesAdmission() {
        HistoricalMessageReplayGuard guard = new HistoricalMessageReplayGuard();
        assertTrue(guard.allowsRow(0, 3, 100000, 1000, 1, false));
        assertFalse(guard.allowsRow(0, 3, 100001, 1000, 1, false));
        assertFalse(guard.allowsRow(4, 3, 100001, 1000, 1, true));
    }

    @Test public void freshInsertFailedThenOrderedReaderCatchesUpAfterGrace() {
        HistoricalMessageReplayGuard guard = new HistoricalMessageReplayGuard();
        assertTrue(guard.allowsRow(7, 99, 100000, 1000, 0, false));
        assertTrue(guard.allowsRow(8, 99, 100000, 1000, 0, false));
        guard.uploaded(8, 99);
        assertFalse(guard.allowsRow(8, 99, 200000, 1000, 0, false));
        assertTrue(guard.allowsRow(7, 99, 200000, 1000, 0, true));
        guard.advanced(7);
        assertFalse(guard.allowsRow(7, 99, 200000, 1000, 0, false));
    }
}
