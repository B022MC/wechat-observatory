package cc.wechat.observatory.wechat;

/**
 * One window of outbox loop rounds, aggregated for diagnostics upload.
 *
 * <p>A duty phone has no adb, so the only way to explain "the reply waited
 * 30 s" afterwards is to report what the loop actually did: how long each
 * pickup took, how often it failed, how long it slept between rounds and
 * whether the screen was off. Every counter is a primitive so the class stays
 * allocation-free on the hot path.
 */
public final class OutboxLoopTelemetry {
    private final long windowMs;
    private long windowStartedAt;
    private long lastRoundAt;
    private int rounds;
    private int tasks;
    private int failures;
    private int pollSamples;
    private long pollMinMs = -1L;
    private long pollMaxMs;
    private long pollSumMs;
    private long gapMaxMs;
    private long sleepMaxMs;
    private long registerMaxMs;

    public OutboxLoopTelemetry(long windowMs) {
        this.windowMs = Math.max(10_000L, windowMs);
    }

    /**
     * Records one loop round.
     *
     * @param now         round start, monotonic enough for interval math
     * @param fetchMs     time spent inside one poll/stream pick-up, 0 when skipped
     * @param taskCount   outbox items delivered in this round
     * @param failed      the round threw
     * @param sleepMs     the delay this round waited before starting (previous tail)
     * @param registerMs  time spent in registration, 0 when it was not attempted
     */
    public void round(long now, long fetchMs, int taskCount, boolean failed, long sleepMs, long registerMs) {
        if (windowStartedAt == 0L) {
            windowStartedAt = now;
        }
        if (lastRoundAt > 0L && now > lastRoundAt) {
            gapMaxMs = Math.max(gapMaxMs, now - lastRoundAt);
        }
        lastRoundAt = now;
        rounds++;
        if (taskCount > 0) {
            tasks += taskCount;
        }
        if (failed) {
            failures++;
        }
        if (sleepMs > sleepMaxMs) {
            sleepMaxMs = sleepMs;
        }
        if (registerMs > registerMaxMs) {
            registerMaxMs = registerMs;
        }
        if (fetchMs > 0L) {
            pollSamples++;
            pollSumMs += fetchMs;
            if (pollMinMs < 0L || fetchMs < pollMinMs) {
                pollMinMs = fetchMs;
            }
            if (fetchMs > pollMaxMs) {
                pollMaxMs = fetchMs;
            }
        }
    }

    /** True once the window is full and worth one upload. */
    public boolean due(long now) {
        return rounds > 0 && now - windowStartedAt >= windowMs;
    }

    /** Compact key=value line; keys are stable so the server side can diff them. */
    public String summary(boolean screenOn, boolean webSocket, boolean wakeLockHeld,
                          long pollIntervalMs, long screenOffMinDelayMs, int consecutiveFailures) {
        long average = pollSamples == 0 ? 0L : pollSumMs / pollSamples;
        StringBuilder out = new StringBuilder(200);
        out.append("rounds=").append(rounds)
                .append(" tasks=").append(tasks)
                .append(" fail=").append(failures)
                .append(" fetch_ms=").append(pollMinMs < 0L ? 0L : pollMinMs)
                .append('/').append(average)
                .append('/').append(pollMaxMs)
                .append(" gap_max_ms=").append(gapMaxMs)
                .append(" sleep_max_ms=").append(sleepMaxMs)
                .append(" reg_max_ms=").append(registerMaxMs)
                .append(" screen=").append(screenOn ? "on" : "off")
                .append(" wl=").append(wakeLockHeld ? 1 : 0)
                .append(" ws=").append(webSocket ? 1 : 0)
                .append(" poll_ms=").append(pollIntervalMs)
                .append(" floor_ms=").append(screenOffMinDelayMs)
                .append(" streak=").append(consecutiveFailures);
        return out.toString();
    }

    /** Starts a new window; the previous round time is kept so the next gap is still measured. */
    public void reset(long now) {
        windowStartedAt = now;
        rounds = 0;
        tasks = 0;
        failures = 0;
        pollSamples = 0;
        pollMinMs = -1L;
        pollMaxMs = 0L;
        pollSumMs = 0L;
        gapMaxMs = 0L;
        sleepMaxMs = 0L;
        registerMaxMs = 0L;
    }
}
