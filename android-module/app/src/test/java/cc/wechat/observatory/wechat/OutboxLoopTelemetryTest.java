package cc.wechat.observatory.wechat;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

public final class OutboxLoopTelemetryTest {
    @Test
    public void summaryReportsPickupSleepAndGap() {
        OutboxLoopTelemetry telemetry = new OutboxLoopTelemetry(180_000L);
        telemetry.round(1_000L, 120L, 0, false, 1_000L, 0L);
        telemetry.round(3_000L, 240L, 1, false, 1_000L, 0L);
        telemetry.round(19_000L, 60L, 0, false, 15_000L, 40L);

        String summary = telemetry.summary(false, false, true, 1_000L, 15_000L, 0);

        assertTrue(summary.contains("rounds=3"));
        assertTrue(summary.contains("tasks=1"));
        assertTrue(summary.contains("fail=0"));
        assertTrue(summary.contains("fetch_ms=60/140/240"));
        assertTrue(summary.contains("gap_max_ms=16000"));
        assertTrue(summary.contains("sleep_max_ms=15000"));
        assertTrue(summary.contains("reg_max_ms=40"));
        assertTrue(summary.contains("screen=off"));
        assertTrue(summary.contains("wl=1"));
        assertTrue(summary.contains("ws=0"));
        assertTrue(summary.contains("poll_ms=1000"));
        assertTrue(summary.contains("floor_ms=15000"));
        assertTrue(summary.contains("streak=0"));
    }

    @Test
    public void windowIsOnlyDueAfterTheConfiguredSpan() {
        OutboxLoopTelemetry telemetry = new OutboxLoopTelemetry(60_000L);

        assertFalse(telemetry.due(1_000L));
        telemetry.round(1_000L, 10L, 0, false, 1_000L, 0L);
        assertFalse(telemetry.due(30_000L));
        assertTrue(telemetry.due(61_000L));
    }

    @Test
    public void resetStartsANewWindowButKeepsMeasuringGaps() {
        OutboxLoopTelemetry telemetry = new OutboxLoopTelemetry(60_000L);
        telemetry.round(1_000L, 10L, 0, false, 1_000L, 0L);
        telemetry.round(2_000L, 10L, 0, false, 1_000L, 0L);
        telemetry.reset(3_000L);

        assertFalse(telemetry.due(3_000L));
        telemetry.round(5_000L, 10L, 0, false, 1_000L, 0L);

        String summary = telemetry.summary(true, true, false, 1_000L, 2_000L, 0);
        // The previous round time survives reset, so the 2 s gap is still visible.
        assertTrue(summary.contains("gap_max_ms=3000"));
        assertTrue(summary.contains("rounds=1"));
        assertTrue(summary.contains("screen=on"));
        assertTrue(summary.contains("ws=1"));
    }

    @Test
    public void failuresAndStreakAreCarriedThrough() {
        OutboxLoopTelemetry telemetry = new OutboxLoopTelemetry(60_000L);
        telemetry.round(1_000L, 0L, 0, true, 1_000L, 0L);
        telemetry.round(2_500L, 900L, 0, true, 1_500L, 0L);

        String summary = telemetry.summary(false, false, true, 1_000L, 15_000L, 2);

        assertTrue(summary.contains("fail=2"));
        assertTrue(summary.contains("streak=2"));
        assertTrue(summary.contains("fetch_ms=900/900/900"));
    }

    @Test
    public void minimumWindowIsClamped() {
        OutboxLoopTelemetry telemetry = new OutboxLoopTelemetry(1L);
        telemetry.round(0L, 0L, 0, false, 0L, 0L);

        assertFalse(telemetry.due(5_000L));
        assertTrue(telemetry.due(10_000L));
        assertEquals(0, telemetry.summary(true, false, false, 0L, 0L, 0).indexOf("rounds=1"));
    }
}
