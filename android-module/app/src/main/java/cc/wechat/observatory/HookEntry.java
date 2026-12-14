package cc.wechat.observatory;

import android.content.BroadcastReceiver;
import android.content.ContentValues;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.content.pm.PackageInfo;
import android.app.Activity;
import android.app.Application;
import android.net.Uri;
import android.os.Build;
import android.os.PowerManager;
import android.widget.Toast;
import android.os.Handler;
import android.os.Looper;
import android.util.Base64;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.BufferedReader;
import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.lang.reflect.Field;
import java.lang.reflect.Constructor;
import java.lang.reflect.Method;
import java.lang.reflect.Modifier;
import java.net.HttpURLConnection;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.util.Locale;
import java.util.Map;
import java.util.concurrent.Callable;
import java.util.concurrent.FutureTask;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Set;

import javax.net.ssl.HttpsURLConnection;
import javax.net.ssl.SSLHandshakeException;
import javax.net.ssl.SSLSocket;
import javax.net.ssl.SSLSocketFactory;

import cc.wechat.observatory.config.BridgeConfig;
import cc.wechat.observatory.gateway.GatewayEndpoint;
import cc.wechat.observatory.gateway.AckRecovery;
import cc.wechat.observatory.gateway.OutboxReceipts;
import cc.wechat.observatory.gateway.WebSocketFrame;
import cc.wechat.observatory.model.MessagePayload;
import cc.wechat.observatory.util.BridgeLogger;
import cc.wechat.observatory.wechat.LocalMessageConfirmation;
import cc.wechat.observatory.wechat.OutboxLoopTelemetry;
import cc.wechat.observatory.wechat.QueueSubmissionRetrier;
import cc.wechat.observatory.wechat.OutboxDeliveryPacing;
import cc.wechat.observatory.wechat.SendResult;
import cc.wechat.observatory.wechat.RuntimeAccount;
import cc.wechat.observatory.wechat.AccountSession;
import cc.wechat.observatory.wechat.AccountDatabaseSelector;
import cc.wechat.observatory.wechat.WeChatAccountResolver;
import cc.wechat.observatory.wechat.DeviceRole;
import cc.wechat.observatory.wechat.HookTargets;
import cc.wechat.observatory.wechat.ScreenAwarePacing;
import cc.wechat.observatory.wechat.WeChatScope;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import de.robv.android.xposed.IXposedHookLoadPackage;
import de.robv.android.xposed.XC_MethodHook;
import de.robv.android.xposed.XposedBridge;
import de.robv.android.xposed.XposedHelpers;
import de.robv.android.xposed.callbacks.XC_LoadPackage;

import static cc.wechat.observatory.util.Strings.isBlank;
import static cc.wechat.observatory.util.Strings.json;
import static cc.wechat.observatory.util.Strings.shortError;
import static cc.wechat.observatory.util.Strings.trimRight;

public final class HookEntry implements IXposedHookLoadPackage {
    private static final String WECHAT_PACKAGE = "com.tencent.mm";
    private static final AtomicBoolean WORKER_STARTED = new AtomicBoolean(false);
    private static final AtomicBoolean OUTBOX_WORKER_STARTED = new AtomicBoolean(false);
    private static volatile String LAST_READY_STATE = "";
    private static volatile String LAST_CLASSLOADER_STATE = "";
    private static volatile long LAST_CONTACT_SCAN_LOG_AT = 0L;
    private static volatile boolean CAPABILITY_REPORTED = false;
    private static volatile long LAST_WEBSOCKET_FAIL_LOG_AT = 0L;
    private static volatile String CURRENT_WXID = "";
    private static volatile String REGISTERED_KEY = "";
    private static volatile String REGISTERED_DEVICE = "";
    private static volatile long LAST_REGISTER_ATTEMPT_AT = 0L;
    private static volatile long LAST_REGISTER_SUCCESS_AT = 0L;
    private static volatile Context APP_CONTEXT;
    private static volatile ClassLoader WECHAT_CLASS_LOADER;
    private static volatile RuntimeAccount CURRENT_ACCOUNT;
    private static volatile long LAST_ACCOUNT_ERROR_AT;
    private static final Object ACCOUNT_UPLOAD_LOCK = new Object();
    private static final ExecutorService INSERT_REPORTER = Executors.newSingleThreadExecutor();
    private static final int SEND_QUEUE_MAX_ATTEMPTS = 5;
    private static final long SEND_QUEUE_RETRY_DELAY_MS = 500L;
    private static final int SEND_STATUS_MAX_CHECKS = 10;

    private static final cc.wechat.observatory.gateway.DiagnosticsReporter DIAGNOSTICS =
            cc.wechat.observatory.gateway.DiagnosticsReporter.create();
    private static volatile String LAST_ACCOUNT_ERROR = "";
    private static volatile String LAST_REGISTER_PROBLEM = "";
    private static volatile String LAST_CAPABILITY_REPORT = "";
    private static final AtomicBoolean STARTUP_REPORTED = new AtomicBoolean(false);
    private static volatile boolean WECHAT_READY;
    private static volatile String LAST_OUTBOX_STAGE = "";
    private static volatile long LAST_OUTBOX_PROGRESS_AT = System.currentTimeMillis();
    private static final long OUTBOX_QUIET_REPORT_MS = 60000L;
    private static final long OUTBOX_STALL_REPORT_MS = 300000L;
    /** A failed outbox cycle retries in about a second instead of the idle floor. */
    private static final long OUTBOX_FAILURE_RETRY_MIN_MS = 1000L;
    private static final long OUTBOX_FAILURE_RETRY_MAX_MS = 5000L;
    /**
     * One pickup summary per window. Phones share a NAT address and the server
     * accepts 30 diagnostic posts per IP per minute, so 20 duty phones at a
     * 3-minute window stay well under the limit.
     */
    private static final long OUTBOX_TELEMETRY_WINDOW_MS = 180000L;
    /** A single pick-up slower than this is reported immediately, not at window end. */
    private static final long OUTBOX_SLOW_FETCH_MS = 5000L;
    /**
     * Held while the screen is off so the scheduler keeps running the outbox
     * loop. A frozen process does not sleep and does not poll; the lock is the
     * only lever a module running inside WeChat can pull on its own.
     *
     * <p>Every acquire carries a timeout and is renewed by the next round, so a
     * stuck thread cannot pin the CPU forever.
     */
    private static final long OUTBOX_WAKE_LOCK_TIMEOUT_MS = 10L * 60L * 1000L;
    private static final long OUTBOX_WAKE_LOCK_ERROR_INTERVAL_MS = 5L * 60L * 1000L;
    private static volatile PowerManager.WakeLock OUTBOX_WAKE_LOCK;
    private static volatile long LAST_OUTBOX_WAKE_LOCK_ERROR_AT;
    private static final AtomicBoolean OUTBOX_WATCHDOG_STARTED = new AtomicBoolean(false);
    private static final DeviceRole ROLE = new DeviceRole();
    private static final AckRecovery COLD_ACKS = new AckRecovery();
    private static final ScreenAwarePacing SCREEN_PACING = new ScreenAwarePacing();
    private static final AtomicBoolean SCREEN_RECEIVER_REGISTERED = new AtomicBoolean(false);
    private static volatile HookTargets HOOK_TARGETS = HookTargets.defaults();
    private static volatile boolean FORCE_REREGISTER;
    private static final AtomicInteger STARTED_ACTIVITIES = new AtomicInteger(0);
    private static volatile long BACKGROUND_SINCE = 0L;
    private static final long FOREGROUND_DEBOUNCE_MS = 1500L;
    private static final String STATUS_PROVIDER_URI = "content://cc.wechat.observatory.config/status";

    @Override
    public void handleLoadPackage(XC_LoadPackage.LoadPackageParam lpparam) {
        if (!WECHAT_PACKAGE.equals(lpparam.packageName)) {
            return;
        }
        boolean mainProcess = WECHAT_PACKAGE.equals(lpparam.processName);
        if (!mainProcess) {
            return; // Only the main process owns the logged-in account and its registration.
        }

        // Resolve hook targets before the first findClass. A WeChat release that
        // renamed an internal class is exactly what a bound override exists for.
        HookTargets targets = resolveHookTargets();
        HOOK_TARGETS = targets;

        try {
            Class<?> sqliteDatabase = XposedHelpers.findClass(targets.observationClass, lpparam.classLoader);
            XposedHelpers.findAndHookMethod(
                    sqliteDatabase,
                    targets.observationMethod,
                    String.class,
                    String.class,
                    ContentValues.class,
                    int.class,
                    new XC_MethodHook() {
                        @Override
                        protected void afterHookedMethod(MethodHookParam param) {
                            final Object database = param.thisObject;
                            final Object[] arguments = param.args.clone();
                            if (arguments.length > 2 && arguments[2] instanceof ContentValues) {
                                arguments[2] = new ContentValues((ContentValues) arguments[2]);
                            }
                            if (arguments.length > 0 && "message".equals(arguments[0])) {
                                final RuntimeAccount sourceAccount = CURRENT_ACCOUNT;
                                INSERT_REPORTER.execute(new Runnable() {
                                    @Override
                                    public void run() {
                                        handleInsert(database, arguments, sourceAccount);
                                    }
                                });
                            }
                        }
                    });
            log("hooked WeChat WCDB access methods via "
                    + targets.observationClass + "#" + targets.observationMethod);
            hookApplicationAttach(lpparam.classLoader);
            hookWeChatApplication(lpparam.classLoader, targets);
            hookForeground();
            registerScreenStateReceiver();
        } catch (Throwable t) {
            log("hook failed: " + t);
            reportHookFailureLater("hook failed: " + t);
        }
    }

    /**
     * Hook targets for this run, falling back to the built-in defaults.
     *
     * <p>An override is honoured only when it declares this exact WeChat build, so
     * a stale config can never redirect a working hook onto a wrong class.
     */
    private static HookTargets resolveHookTargets() {
        try {
            BridgeConfig config = BridgeConfig.load(bridgeContext());
            HookTargets targets = config.hookTargets(wechatVersion());
            log("hook targets: " + targets.describe());
            return targets;
        } catch (Throwable t) {
            log("hook target resolve failed, using built-in targets: " + shortError(t));
            return HookTargets.defaults();
        }
    }

    private static String shorten(String value, int maxLength) {
        if (value == null || value.length() <= maxLength) {
            return value;
        }
        return value.substring(0, maxLength) + "...";
    }

    private static void hookApplicationAttach(final ClassLoader classLoader) {
        try {
            XposedHelpers.findAndHookMethod(
                    Application.class,
                    "attach",
                    Context.class,
                    new XC_MethodHook() {
                        @Override
                        protected void afterHookedMethod(MethodHookParam param) {
                            if (param.args != null && param.args.length > 0 && param.args[0] instanceof Context) {
                                APP_CONTEXT = (Context) param.args[0];
                                ClassLoader runtimeLoader = param.thisObject == null ? null : param.thisObject.getClass().getClassLoader();
                                log("Application.attach captured context; start outbox worker");
                                startWorker(runtimeLoader == null ? classLoader : runtimeLoader);
                                registerScreenStateReceiver();
                            }
                        }
                    });
            log("hooked Application.attach");
        } catch (Throwable t) {
            log("hook Application.attach failed: " + t);
        }
    }

    private static void hookWeChatApplication(final ClassLoader classLoader, final HookTargets targets) {
        try {
            XposedHelpers.findAndHookMethod(
                    targets.appClass,
                    classLoader,
                    targets.appAttachMethod,
                    Context.class,
                    new XC_MethodHook() {
                        @Override
                        protected void afterHookedMethod(MethodHookParam param) {
                            if (param.args != null && param.args.length > 0 && param.args[0] instanceof Context) {
                                APP_CONTEXT = (Context) param.args[0];
                            }
                            ClassLoader runtimeLoader = param.thisObject == null ? null : param.thisObject.getClass().getClassLoader();
                            log("WeChat application init completed; start outbox worker");
                            startWorker(runtimeLoader == null ? classLoader : runtimeLoader);
                        }
                    });
            XposedHelpers.findAndHookMethod(
                    targets.appClass,
                    classLoader,
                    targets.appCreateMethod,
                    new XC_MethodHook() {
                        @Override
                        protected void afterHookedMethod(MethodHookParam param) {
                            Object app = currentApplication();
                            if (app instanceof Context) {
                                APP_CONTEXT = (Context) app;
                            }
                            ClassLoader runtimeLoader = param.thisObject == null ? null : param.thisObject.getClass().getClassLoader();
                            log("WeChat application onCreate completed; start outbox worker");
                            startWorker(runtimeLoader == null ? classLoader : runtimeLoader);
                        }
                    });
            log("hooked WeChat application init");
            startDelayedWorker(classLoader, 20000L);
        } catch (Throwable t) {
            log("hook WeChat application init failed, start worker with readiness gate: " + t);
            startWorker(classLoader);
        }
    }

    /**
     * Detects the user opening WeChat on this phone: the number of started
     * activities in the main process goes from 0 to 1. Configuration changes stop
     * and start activities within milliseconds, so short gaps are ignored.
     */
    private static void hookForeground() {
        try {
            XposedHelpers.findAndHookMethod(Activity.class, "onStart", new XC_MethodHook() {
                @Override
                protected void afterHookedMethod(MethodHookParam param) {
                    if (STARTED_ACTIVITIES.incrementAndGet() != 1) {
                        return;
                    }
                    long now = System.currentTimeMillis();
                    long since = BACKGROUND_SINCE;
                    if (since == 0L || now - since >= FOREGROUND_DEBOUNCE_MS) {
                        ROLE.onForeground(now);
                        if (ROLE.isStandby()) {
                            log("WeChat opened on a standby phone; claiming the device binding");
                        }
                    }
                }
            });
            XposedHelpers.findAndHookMethod(Activity.class, "onStop", new XC_MethodHook() {
                @Override
                protected void afterHookedMethod(MethodHookParam param) {
                    if (STARTED_ACTIVITIES.decrementAndGet() <= 0) {
                        STARTED_ACTIVITIES.set(0);
                        BACKGROUND_SINCE = System.currentTimeMillis();
                    }
                }
            });
            log("hooked WeChat foreground transitions");
        } catch (Throwable t) {
            log("hook foreground transitions failed: " + t);
        }
    }

    /**
     * Watches screen state so an idle phone polls less.
     *
     * <p>Messages arrive through the database insert hook, so a slower poll loop
     * only delays reconciliation. The receiver is registered from inside the hooked
     * process, for that process alone.
     */
    private static void registerScreenStateReceiver() {
        Context context = APP_CONTEXT;
        if (context == null || !SCREEN_RECEIVER_REGISTERED.compareAndSet(false, true)) {
            return;
        }
        try {
            IntentFilter filter = new IntentFilter();
            filter.addAction(Intent.ACTION_SCREEN_ON);
            filter.addAction(Intent.ACTION_SCREEN_OFF);
            BroadcastReceiver receiver = new BroadcastReceiver() {
                @Override
                public void onReceive(Context ignored, Intent intent) {
                    String action = intent == null ? null : intent.getAction();
                    if (Intent.ACTION_SCREEN_ON.equals(action)) {
                        SCREEN_PACING.onScreenOn();
                        log("screen on; resume the configured poll interval");
                    } else if (Intent.ACTION_SCREEN_OFF.equals(action)) {
                        SCREEN_PACING.onScreenOff();
                        log("screen off; idle pacing " + SCREEN_PACING.describe());
                    }
                }
            };
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                context.registerReceiver(receiver, filter, Context.RECEIVER_NOT_EXPORTED);
            } else {
                context.registerReceiver(receiver, filter);
            }
            log("screen state receiver registered");
        } catch (Throwable t) {
            SCREEN_RECEIVER_REGISTERED.set(false);
            log("screen state receiver registration failed: " + shortError(t));
        }
    }

    private static void startDelayedWorker(final ClassLoader classLoader, final long delayMs) {
        Thread thread = new Thread(new Runnable() {
            @Override
            public void run() {
                if (!sleepOnce(delayMs)) {
                    return;
                }
                log("delayed worker fallback fired");
                startWorker(classLoader);
            }
        }, "wechat-observatory-delayed-start");
        thread.setDaemon(true);
        thread.start();
    }

    private static void handleInsert(Object database, Object[] arguments, RuntimeAccount sourceAccount) {
        try {
            String table = stringArg(arguments, 0);
            if (!"message".equals(table)) {
                return;
            }
            if (!(arguments[2] instanceof ContentValues)) {
                return;
            }

            ContentValues values = (ContentValues) arguments[2];
            String talker = values.getAsString("talker");
            String content = values.getAsString("content");
            Integer isSend = values.getAsInteger("isSend");
            Long msgId = values.getAsLong("msgId");
            Long createTime = values.getAsLong("createTime");
            Integer type = values.getAsInteger("type");
            String imgPath = values.getAsString("imgPath");

            int messageType = type == null ? 1 : type;
            if (!shouldReportMessage(talker, content, messageType)) {
                return;
            }

            BridgeConfig config = BridgeConfig.load(bridgeContext());
            if (!config.enabled || isBlank(config.baseUrl) || isBlank(config.apiKey)) {
                return;
            }
            long normalizedCreateTime = normalizeCreateTime(createTime);
            if (!bindRuntimeIdentity(config)) {
                return;
            }
            if (sourceAccount == null || config.runtimeAccount != sourceAccount
                    || !sourceAccount.ownsDatabase(databasePath(database))) {
                return;
            }
            if (!ensureRegistered(config)) {
                return;
            }
            if (!allowsHistoricalMessage(config, msgId == null ? 0L : msgId, normalizedCreateTime, false)) {
                return;
            }

            MessagePayload payload = buildMessagePayload(config, talker, content, isSend, msgId, createTime, messageType, imgPath);
            post(config, payload);
            if (msgId != null) sourceAccount.replayGuard.uploaded(msgId, normalizedCreateTime);
            // Only the ordered poll advances its watermark. A later successful
            // hook upload must not skip earlier rows awaiting a network retry.
        } catch (Throwable t) {
            log("handle insert failed: " + t);
        }
    }

    private static void post(BridgeConfig config, MessagePayload payload) throws Exception {
        synchronized (ACCOUNT_UPLOAD_LOCK) {
            if (!ensureRegistered(config) || !payload.accountSession.equals(config.runtimeAccount.session.id)) {
                throw new IllegalStateException("Account changed or registration is pending");
            }
            JSONObject response = new JSONObject(postJson(config, "/webhook/lsposed/message", payload.toJson()));
            JSONObject result = response.optJSONObject("result");
            if (result == null || !result.optBoolean("published", false)
                    || !result.optString("persistence_error", "").isEmpty()) {
                throw new IOException("Message persistence pending; retry from source database");
            }
        }
    }

    private static void startWorker(final ClassLoader classLoader) {
        if (!WORKER_STARTED.compareAndSet(false, true)) {
            return;
        }
        startOutboxWorker(classLoader);
        Thread thread = new Thread(new Runnable() {
            @Override
            public void run() {
                runWorker(classLoader);
            }
        }, "wechat-observatory-worker");
        thread.setDaemon(true);
        thread.start();
    }

    private static void runWorker(ClassLoader classLoader) {
        WECHAT_CLASS_LOADER = classLoader;
        while (true) {
            BridgeConfig config = BridgeConfig.load(bridgeContext());
            String stage = "startup";
            try {
                reportCapabilities(classLoader);
                if (config.enabled && !isBlank(config.baseUrl) && !isBlank(config.apiKey)) {
                    reportStartupOnce(config);
                    stage = "identity";
                    if (!bindRuntimeIdentity(config)) {
                        reportDiagnostic(config, "identity", "current WeChat account unavailable: " + LAST_ACCOUNT_ERROR);
                        if (!sleepOnce(Math.max(3000L, config.pollIntervalMs))) {
                            return;
                        }
                        continue;
                    }
                    stage = "register";
                    if (!ensureRegistered(config)) {
                        String problem = LAST_REGISTER_PROBLEM;
                        if (!isBlank(problem)) {
                            reportDiagnostic(config, "register", problem);
                        }
                        if (!sleepOnce(Math.max(3000L, config.pollIntervalMs))) {
                            return;
                        }
                        continue;
                    }
                    stage = "contacts";
                    syncContactsIfDue(config);
                    stage = "poll";
                    pollMessagesIfDue(config);
                } else if (config.enabled && !isBlank(config.baseUrl)) {
                    reportDiagnostic(config, "config", "api key not configured");
                }
            } catch (Throwable t) {
                log("worker failed: " + t);
                reportDiagnostic(config, stage, String.valueOf(t));
            }
            if (!sleepPaced(Math.max(1000L, config.pollIntervalMs), config.screenOffMinDelayMs)) {
                return;
            }
        }
    }

    private static void startOutboxWorker(final ClassLoader classLoader) {
        if (!OUTBOX_WORKER_STARTED.compareAndSet(false, true)) {
            return;
        }
        Thread thread = new Thread(new Runnable() {
            @Override
            public void run() {
                runOutboxWorker(classLoader);
            }
        }, "wechat-observatory-outbox");
        thread.setDaemon(true);
        thread.start();
        startOutboxWatchdog();
    }

    private static void runOutboxWorker(ClassLoader classLoader) {
        OutboxLoopTelemetry telemetry = new OutboxLoopTelemetry(OUTBOX_TELEMETRY_WINDOW_MS);
        int consecutiveFailures = 0;
        long lastSleepMs = 0L;
        while (true) {
            long roundAt = System.currentTimeMillis();
            BridgeConfig config = BridgeConfig.load(bridgeContext());
            noteOutboxStage("loop");
            updateOutboxWakeLock(SCREEN_PACING.isScreenOn(),
                    config.enabled && !isBlank(config.baseUrl) && !isBlank(config.apiKey));
            boolean completedOutboxItem = false;
            boolean failed = false;
            long fetchMs = 0L;
            long registerMs = 0L;
            int taskCount = 0;
            try {
                if (config.enabled && !isBlank(config.baseUrl) && !isBlank(config.apiKey)) {
                    if (!bindRuntimeIdentity(config)) {
                        telemetry.round(roundAt, 0L, 0, true, lastSleepMs, 0L);
                        reportLoopTelemetry(telemetry, config, consecutiveFailures);
                        lastSleepMs = Math.max(3000L, config.pollIntervalMs);
                        if (!sleepOnce(lastSleepMs)) {
                            return;
                        }
                        continue;
                    }
                    long registerStarted = System.currentTimeMillis();
                    boolean registered = ensureRegistered(config);
                    registerMs = System.currentTimeMillis() - registerStarted;
                    if (!registered) {
                        telemetry.round(roundAt, 0L, 0, true, lastSleepMs, registerMs);
                        reportLoopTelemetry(telemetry, config, consecutiveFailures);
                        lastSleepMs = Math.max(3000L, config.pollIntervalMs);
                        if (!sleepOnce(lastSleepMs)) {
                            return;
                        }
                        continue;
                    }
                    WECHAT_READY = isWeChatReadyForSend(classLoader);
                    if (!WECHAT_READY) {
                        log("WeChat send stack not ready; skip outbox delivery");
                        // Reconciliation does not need the native send adapter.
                        AccountSession session = config.runtimeAccount.session;
                        retryOutboxReceipt(config, session, openOutboxReceipts(config, session));
                    } else if (!config.outboxWebSocketEnabled) {
                        // A completed ACK releases the next queued item immediately.
                        noteOutboxStage("poll");
                        long fetchStarted = System.currentTimeMillis();
                        completedOutboxItem = pollOutbox(config, classLoader);
                        fetchMs = System.currentTimeMillis() - fetchStarted;
                        noteOutboxStage("idle");
                    } else if (!runOutboxWebSocket(config, classLoader)) {
                        noteOutboxStage("poll");
                        long fetchStarted = System.currentTimeMillis();
                        completedOutboxItem = pollOutbox(config, classLoader);
                        fetchMs = System.currentTimeMillis() - fetchStarted;
                        noteOutboxStage("idle");
                    }
                    if (completedOutboxItem) {
                        taskCount = 1;
                    }
                }
            } catch (Throwable t) {
                failed = true;
                consecutiveFailures++;
                log("outbox worker failed (" + consecutiveFailures + " in a row): " + t);
                reportDiagnostic(config, "outbox-worker", String.valueOf(t));
            }
            telemetry.round(roundAt, fetchMs, taskCount, failed, lastSleepMs, registerMs);
            if (fetchMs >= OUTBOX_SLOW_FETCH_MS) {
                reportDiagnostic(config, "outbox-slow", "fetch_ms=" + fetchMs
                        + " screen=" + (SCREEN_PACING.isScreenOn() ? "on" : "off")
                        + " ws=" + (config.outboxWebSocketEnabled ? 1 : 0)
                        + " floor_ms=" + config.screenOffMinDelayMs
                        + " streak=" + consecutiveFailures);
            }
            reportLoopTelemetry(telemetry, config, consecutiveFailures);
            if (failed) {
                // A broken poll must retry in about a second. The screen-off floor
                // exists to keep an idle radio quiet, not to stretch an error into
                // the same 15 s gap that an idle phone already has.
                long retry = Math.min(OUTBOX_FAILURE_RETRY_MAX_MS,
                        OUTBOX_FAILURE_RETRY_MIN_MS * consecutiveFailures);
                lastSleepMs = retry;
                if (!sleepOnce(retry)) {
                    return;
                }
                continue;
            }
            consecutiveFailures = 0;
            long delay = OutboxDeliveryPacing.nextDelayMs(completedOutboxItem, config.pollIntervalMs);
            lastSleepMs = delay;
            if (delay > 0 && !sleepPaced(delay, config.screenOffMinDelayMs)) {
                return;
            }
        }
    }

    /**
     * Uploads one pickup summary per window so a phone without adb still
     * explains where its latency came from. The trailing {@code window=} token
     * keeps consecutive summaries distinct for the reporter's repeat window.
     */
    private static void reportLoopTelemetry(OutboxLoopTelemetry telemetry, BridgeConfig config, int consecutiveFailures) {
        long now = System.currentTimeMillis();
        if (!telemetry.due(now)) {
            return;
        }
        String summary = telemetry.summary(
                SCREEN_PACING.isScreenOn(),
                config.outboxWebSocketEnabled,
                isOutboxWakeLockHeld(),
                config.pollIntervalMs,
                config.screenOffMinDelayMs,
                consecutiveFailures);
        reportDiagnostic(config, "outbox-loop", summary + " window=" + (now / 1000L));
        telemetry.reset(now);
    }

    /**
     * Holds a partial wake lock while the screen is off and delivery is enabled,
     * and releases it when the phone is in use or the module is switched off, so
     * a duty phone keeps polling through screen-off sleep without holding a lock
     * during the hours a human is operating it.
     */
    private static void updateOutboxWakeLock(boolean screenOn, boolean deliveryEnabled) {
        try {
            Context context = bridgeContext();
            if (context == null) {
                return;
            }
            PowerManager power = (PowerManager) context.getSystemService(Context.POWER_SERVICE);
            if (power == null) {
                return;
            }
            boolean hold = deliveryEnabled && !screenOn;
            synchronized (HookEntry.class) {
                if (OUTBOX_WAKE_LOCK == null) {
                    OUTBOX_WAKE_LOCK = power.newWakeLock(
                            PowerManager.PARTIAL_WAKE_LOCK, "wechat-observatory:outbox");
                    OUTBOX_WAKE_LOCK.setReferenceCounted(false);
                }
                if (hold && !OUTBOX_WAKE_LOCK.isHeld()) {
                    // Timeout-bounded: the next round renews it, a stuck thread
                    // lets it lapse instead of pinning the CPU indefinitely.
                    OUTBOX_WAKE_LOCK.acquire(OUTBOX_WAKE_LOCK_TIMEOUT_MS);
                    log("outbox wake lock held (screen off, renewed every round)");
                } else if (!hold && OUTBOX_WAKE_LOCK.isHeld()) {
                    OUTBOX_WAKE_LOCK.release();
                    log("outbox wake lock released (screen on or delivery disabled)");
                }
            }
        } catch (Throwable t) {
            // A refused wake lock must not stop delivery; log at most every 5 min.
            long now = System.currentTimeMillis();
            if (now - LAST_OUTBOX_WAKE_LOCK_ERROR_AT >= OUTBOX_WAKE_LOCK_ERROR_INTERVAL_MS) {
                LAST_OUTBOX_WAKE_LOCK_ERROR_AT = now;
                log("outbox wake lock unavailable: " + shortError(t));
            }
        }
    }

    private static boolean isOutboxWakeLockHeld() {
        try {
            PowerManager.WakeLock lock = OUTBOX_WAKE_LOCK;
            return lock != null && lock.isHeld();
        } catch (Throwable ignored) {
            return false;
        }
    }

    private static boolean sleepOnce(long millis) {
        try {
            Thread.sleep(millis);
            return true;
        } catch (InterruptedException ignored) {
            Thread.currentThread().interrupt();
            return false;
        }
    }

    /**
     * Sleeps one paced delay, served in slices so a screen-on transition shortens
     * the wait instead of being noticed only after the whole idle delay.
     */
    private static boolean sleepPaced(long baseDelayMs, long screenOffMinDelayMs) {
        if (SCREEN_PACING.consumeWakeRequest()) {
            return true;
        }
        long remaining = SCREEN_PACING.paceDelay(baseDelayMs, screenOffMinDelayMs);
        while (remaining > 0L) {
            long slice = ScreenAwarePacing.nextSlice(remaining);
            if (slice <= 0L) {
                return true;
            }
            if (!sleepOnce(slice)) {
                return false;
            }
            remaining -= slice;
            if (SCREEN_PACING.consumeWakeRequest()) {
                return true;
            }
        }
        return true;
    }

    /**
     * One-shot startup probe of every WeChat hook point this module depends on.
     *
     * <p>WeChat re-obfuscates its internal class and field names on every
     * release, so a build that used to work can silently lose the send path.
     * This logs a single line that makes the loss visible in logcat (and in any
     * shipped log) without changing module behaviour.
     */
    private static void reportCapabilities(ClassLoader classLoader) {
        if (CAPABILITY_REPORTED) {
            return;
        }
        CAPABILITY_REPORTED = true;
        StringBuilder report = new StringBuilder("capability report: wechat=");
        report.append(wechatVersion());
        report.append(" instance=").append(WeChatScope.describe(android.os.Process.myUid()));
        report.append(" observation=").append(checkObservation(classLoader));
        report.append(" identity=").append(isBlank(CURRENT_WXID) ? "pending" : "ok");
        report.append(" send.builder=").append(checkPath(classLoader,
                new String[]{"w11.s1", "v51.s1"},
                new String[]{"w11.r1", "v51.r1"},
                new String[]{"w11.n1", "v51.n1"}));
        report.append(" send.netscene=").append(checkPath(classLoader,
                new String[]{"w11.r0", "v51.r0"},
                new String[]{"com.tencent.mm.modelbase.z2"},
                new String[]{"com.tencent.mm.modelbase.m1"}));
        report.append(" send.event=").append(checkPath(classLoader,
                new String[]{"com.tencent.mm.autogen.events.SendMsgEvent"}));
        report.append(" send.mgr=").append(checkPath(classLoader,
                new String[]{"tg3.t1", "rn3.u1"}));
        report.append(" bootstrap=").append(checkBootstrap(classLoader));
        report.append(" gates=").append(readinessDetail(classLoader));
        report.append(" targets=").append(HOOK_TARGETS.describe());
        LAST_CAPABILITY_REPORT = report.toString();
        log(LAST_CAPABILITY_REPORT);
    }

    /** Why isWeChatReadyForSend() would pass or fail: registry slot and kernel flag. */
    private static String readinessDetail(ClassLoader classLoader) {
        StringBuilder detail = new StringBuilder("registrySlot=");
        try {
            Field field = findFieldAny(resolveClass(classLoader,
                    new String[]{"fs.g", "qs.g"}, "f283324a", "a"), "f283324a", "a");
            Object value = field.get(null);
            if (value != null && value.getClass().isArray()
                    && java.lang.reflect.Array.getLength(value) > 0) {
                detail.append(java.lang.reflect.Array.get(value, 0) != null);
            } else {
                detail.append("empty");
            }
        } catch (Throwable t) {
            detail.append("err(").append(shortError(t)).append(")");
        }
        detail.append(" kernelFlag=");
        try {
            Field field = findFieldAny(resolveClass(classLoader, KERNEL_NAMES,
                    "f307062f", "f"), "f307062f", "f");
            Object value = field.get(null);
            if (value instanceof boolean[] && ((boolean[]) value).length > 0) {
                detail.append(((boolean[]) value)[0]);
            } else if (value instanceof Boolean) {
                detail.append(value);
            } else {
                detail.append("unknown");
            }
        } catch (Throwable t) {
            detail.append("err(").append(shortError(t)).append(")");
        }
        return detail.toString();
    }

    /**
     * The running WeChat build as {@code <versionName>/<versionCode>}.
     *
     * <p>Falls back to the system context because hook targets are resolved during
     * {@code handleLoadPackage}, before the WeChat application has attached and
     * {@code APP_CONTEXT} is available.
     */
    private static String wechatVersion() {
        try {
            Context context = packageManagerContext();
            if (context == null) {
                return "unknown";
            }
            PackageInfo info = context.getPackageManager().getPackageInfo("com.tencent.mm", 0);
            return info.versionName + "/" + info.versionCode;
        } catch (Throwable t) {
            return "unknown";
        }
    }

    private static Context packageManagerContext() {
        Context context = bridgeContext();
        if (context != null) {
            return context;
        }
        try {
            Class<?> activityThreadClass = Class.forName("android.app.ActivityThread");
            Method currentThread = activityThreadClass.getDeclaredMethod("currentActivityThread");
            Object thread = currentThread.invoke(null);
            if (thread == null) {
                return null;
            }
            Method getSystemContext = activityThreadClass.getDeclaredMethod("getSystemContext");
            Object value = getSystemContext.invoke(thread);
            if (value instanceof Context) {
                return (Context) value;
            }
        } catch (Throwable ignored) {
        }
        return null;
    }

    private static String checkObservation(ClassLoader classLoader) {
        try {
            findField(findClass(classLoader, "com.tencent.wcdb.database.SQLiteDatabase"),
                    "sActiveDatabases");
            return "ok";
        } catch (Throwable t) {
            return "missing(" + shortError(t) + ")";
        }
    }

    /** A send path is available when every one of its classes resolves. */
    private static String checkPath(ClassLoader classLoader, String[]... groups) {
        try {
            for (String[] group : groups) {
                resolveClass(classLoader, group);
            }
            return "ok";
        } catch (Throwable t) {
            return "missing(" + shortError(t) + ")";
        }
    }

    private static String checkBootstrap(ClassLoader classLoader) {
        try {
            findFieldAny(resolveClass(classLoader, new String[]{"fs.g", "qs.g"},
                    "f283324a", "a"), "f283324a", "a");
            findFieldAny(resolveClass(classLoader, KERNEL_NAMES, "f307062f", "f"), "f307062f", "f");
            return "ok";
        } catch (Throwable t) {
            return "missing(" + shortError(t) + ")";
        }
    }

    private static boolean isWeChatReadyForSend(ClassLoader classLoader) {
        try {
            classLoader = runtimeClassLoader(classLoader);
            WECHAT_CLASS_LOADER = classLoader;
            ensureWeChatRegistries(classLoader);
            if (!isStaticArraySlotReady(classLoader, new String[]{"fs.g", "qs.g"}, "f283324a", "a")) {
                return readyState(false, "extension registry not initialized ["
                        + readinessDetail(classLoader) + "]");
            }
            if (!isStaticBooleanFlag(classLoader, KERNEL_NAMES, "f307062f", "f")) {
                return readyState(false, "service manager not initialized ["
                        + readinessDetail(classLoader) + "]");
            }
            return readyState(true, "ready");
        } catch (Throwable t) {
            StackTraceElement[] trace = t.getStackTrace();
            return readyState(false, "readiness check failed: " + t.getClass().getSimpleName()
                    + ": " + shortError(t)
                    + " at " + (trace.length > 0 ? trace[0] : "?")
                    + " [" + readinessDetail(classLoader) + "]");
        }
    }

    private static void ensureWeChatRegistries(ClassLoader classLoader) throws Exception {
        classLoader = runtimeClassLoader(classLoader);
        // The application-context holder is re-obfuscated like everything else,
        // and a name can be reused for an unrelated class, so this lookup must
        // never abort registry init: fall back to the running application.
        Class<?> appContext = null;
        Object application = null;
        try {
            appContext = findClass(classLoader, "com.tencent.mm.sdk.platformtools.x2");
            application = staticFieldOfType(appContext, Context.class);
        } catch (Throwable t) {
            log("application context holder lookup skipped: " + shortError(t));
        }
        if (application == null) {
            application = currentApplication();
        }
        if (application == null) {
            log("WeChat application context is null during registry init");
            return;
        }
        if (appContext != null) {
            try {
                if (staticFieldOfType(appContext, Context.class) == null) {
                    findMethod(appContext, "u", Context.class).invoke(null, application);
                    log("initialized WeChat MMApplicationContext from module");
                }
            } catch (Throwable t) {
                log("MMApplicationContext init skipped: " + shortError(t));
            }
        }

        Class<?> extensionRegistry = resolveClass(classLoader,
                new String[]{"fs.g", "qs.g"}, "f283324a", "a");
        Field registryField = findFieldAny(extensionRegistry, "f283324a", "a");
        Object registryArray = registryField.get(null);
        if (registryArray != null
                && registryArray.getClass().isArray()
                && java.lang.reflect.Array.getLength(registryArray) > 0
                && java.lang.reflect.Array.get(registryArray, 0) == null) {
            java.lang.reflect.Array.set(registryArray, 0,
                    enumConstantAny(classLoader, new String[]{"fs.k2", "qs.k2"}, "INSTANCE"));
            findFieldAny(extensionRegistry, "f283326c", "c").set(null, application);
            findFieldAny(extensionRegistry, "f283325b", "b").set(null,
                    enumConstantAny(classLoader, SERVICE_ENUM_NAMES, "INSTANCE"));
            log("initialized extension registry from module");
        }

        if (!isStaticBooleanFlag(classLoader, KERNEL_NAMES, "f307062f", "f")) {
            Class<?> kernel = resolveClass(classLoader, KERNEL_NAMES, "f307062f", "f");
            Class<?> kernelArg = resolveClass(classLoader, new String[]{"i95.y", "ph5.y"});
            Class<?> kernelService = resolveClass(classLoader, new String[]{"k95.a", "rh5.a"});
            Object argument = staticFieldOfType(kernel, kernelArg);
            if (argument == null) {
                // Older builds expose the argument through the app provider.
                Class<?> providerClass = resolveClass(classLoader,
                        new String[]{"com.tencent.mm.app.p0"}, "f70808d", "d");
                Object provider = findFieldAny(providerClass, "f70808d", "d").get(null);
                argument = findMethod(provider.getClass(), "b").invoke(provider);
            }
            Method initialize = findMethod(kernel, "d", Application.class, kernelArg, kernelService);
            initialize.invoke(null, application, argument,
                    enumConstantAny(classLoader, SERVICE_ENUM_NAMES, "INSTANCE"));
            log("initialized WeChat service manager from module");
        }
    }

    /** Kernel service-manager class, renamed between WeChat releases. */
    private static final String[] KERNEL_NAMES = new String[]{"i95.n0", "ph5.n0"};

    /** Send builder factory (w11.s1 on 8.0.74/75, v51.s1 on 8.0.78). */
    private static final String[] BUILDER_FACTORY_NAMES = new String[]{"w11.s1", "v51.s1"};

    /** Session factory used to seed the builder factory field. */
    private static final String[] SESSION_FACTORY_NAMES = new String[]{"aq1.l", "vu1.l"};

    /** Forward-info payload passed to the builder. */
    private static final String[] FORWARD_INFO_NAMES = new String[]{"c01.h7", "b41.h7"};

    /** Type resolver used to pick the message type for a talker. */
    private static final String[] TYPE_RESOLVER_NAMES = new String[]{"c01.e2", "b41.e2"};

    /** Text message NetScene (w11.r0 on 8.0.74/75, v51.r0 on 8.0.78). */
    private static final String[] NETSCENE_NAMES = new String[]{"w11.r0", "v51.r0"};

    /** SendMsgMgr accessor class. */
    private static final String[] SENDMGR_ACCESSOR_NAMES = new String[]{"tg3.t1", "rn3.u1"};

    /** Enum implementing the kernel service interface, renamed between releases. */
    private static final String[] SERVICE_ENUM_NAMES =
            new String[]{"com.tencent.mm.app.q0", "com.tencent.mm.app.l0"};

    private static Object enumConstant(ClassLoader classLoader, String className, String name) throws Exception {
        Class<?> enumClass = findClass(classLoader, className);
        Object[] constants = enumClass.getEnumConstants();
        if (constants != null && constants.length > 0) {
            for (Object constant : constants) {
                if (name.equals(String.valueOf(constant))) {
                    return constant;
                }
            }
            return constants[0];
        }
        Field field = findFieldAny(enumClass, name);
        return field.get(null);
    }

    private static Object currentApplication() {
        try {
            Class<?> activityThread = Class.forName("android.app.ActivityThread");
            Object app = findNoArgMethod(activityThread, "currentApplication").invoke(null);
            if (app != null) {
                return app;
            }
            Object thread = findNoArgMethod(activityThread, "currentActivityThread").invoke(null);
            return thread == null ? null : findNoArgMethod(thread.getClass(), "getApplication").invoke(thread);
        } catch (Throwable t) {
            log("read current application failed: " + shortError(t));
            return null;
        }
    }

    private static Context bridgeContext() {
        Context context = APP_CONTEXT;
        if (context != null) {
            return context;
        }
        Object app = currentApplication();
        return app instanceof Context ? (Context) app : null;
    }

    private static ClassLoader runtimeClassLoader(ClassLoader fallback) {
        List<ClassLoader> candidates = new ArrayList<>();
        addClassLoader(candidates, Thread.currentThread().getContextClassLoader());
        Object app = currentApplication();
        addClassLoader(candidates, app instanceof Application ? ((Application) app).getClassLoader() : null);
        addClassLoader(candidates, app == null ? null : app.getClass().getClassLoader());
        addClassLoader(candidates, fallback);

        ClassLoader loader = null;
        for (ClassLoader candidate : candidates) {
            if (candidate == null) {
                continue;
            }
            if (isPatchedWeChatLoader(candidate)) {
                loader = candidate;
                break;
            }
        }
        if (loader == null) {
            loader = firstLoadable(candidates);
        }
        if (loader == null) {
            return fallback;
        }
        String state = loader.toString();
        if (!state.equals(LAST_CLASSLOADER_STATE)) {
            LAST_CLASSLOADER_STATE = state;
            log("using WeChat runtime classLoader: " + state);
        }
        return loader;
    }

    private static void addClassLoader(List<ClassLoader> loaders, ClassLoader loader) {
        if (loader == null) {
            return;
        }
        for (ClassLoader existing : loaders) {
            if (existing == loader) {
                return;
            }
        }
        loaders.add(loader);
    }

    private static boolean isPatchedWeChatLoader(ClassLoader loader) {
        String description = String.valueOf(loader);
        return description.contains("DelegateLastClassLoader")
                || description.contains("tinker_classN")
                || description.contains("/tinker/");
    }

    private static ClassLoader firstLoadable(List<ClassLoader> candidates) {
        for (ClassLoader candidate : candidates) {
            for (String name : NETSCENE_NAMES) {
                try {
                    Class.forName(name, false, candidate);
                    return candidate;
                } catch (Throwable ignored) {
                    // Try the next name or loader.
                }
            }
        }
        for (ClassLoader candidate : candidates) {
            for (String name : KERNEL_NAMES) {
                try {
                    Class.forName(name, false, candidate);
                    return candidate;
                } catch (Throwable ignored) {
                    // Try the next name or loader.
                }
            }
        }
        return null;
    }

    private static boolean readyState(boolean ready, String reason) {
        String state = ready ? "ready" : reason;
        if (!state.equals(LAST_READY_STATE)) {
            LAST_READY_STATE = state;
            log("WeChat readiness: " + state);
        }
        return ready;
    }

    private static boolean isStaticArraySlotReady(ClassLoader classLoader, String[] classNames, String... fieldNames) throws Exception {
        Field field = findFieldAny(resolveClass(classLoader, classNames, fieldNames), fieldNames);
        Object value = field.get(null);
        if (value == null || !value.getClass().isArray() || java.lang.reflect.Array.getLength(value) == 0) {
            return false;
        }
        return java.lang.reflect.Array.get(value, 0) != null;
    }

    private static boolean isStaticBooleanFlag(ClassLoader classLoader, String[] classNames, String... fieldNames) throws Exception {
        Field field = findFieldAny(resolveClass(classLoader, classNames, fieldNames), fieldNames);
        Object value = field.get(null);
        if (value instanceof boolean[]) {
            boolean[] flags = (boolean[]) value;
            return flags.length > 0 && flags[0];
        }
        if (value instanceof Boolean) {
            return (Boolean) value;
        }
        return false;
    }

    private static boolean booleanNoArg(Class<?> cls, String methodName) throws Exception {
        Object result = findNoArgMethod(cls, methodName).invoke(null);
        return result instanceof Boolean && (Boolean) result;
    }

    private static boolean bindRuntimeIdentity(final BridgeConfig config) {
        try {
            return callOnMainThread(new Callable<Boolean>() {
                @Override
                public Boolean call() throws Exception {
                    RuntimeAccount detected;
                    try {
                        detected = resolveCurrentAccount();
                    } catch (Exception e) {
                        // Only the serialized main-thread resolver invalidates a binding.
                        // A delayed worker failure must not clear a newer successful one.
                        // Short read failures (kernel busy, WeChat restarting its UI) keep
                        // the session so the server does not see a new generation and
                        // cancel queued replies; a persistent failure drops the binding.
                        if (ROLE.identityFailed(System.currentTimeMillis())) {
                            CURRENT_ACCOUNT = null;
                            CURRENT_WXID = "";
                        }
                        throw e;
                    }
                    ROLE.identityResolved();
                    RuntimeAccount account = CURRENT_ACCOUNT;
                    String target = config.baseUrl + "\n" + config.apiKey;
                    if (!detected.sameLogin(account) || !target.equals(account.registrationTarget)) {
                        account = detected;
                        account.session = AccountSession.allocate(bridgeContext());
                        account.registrationTarget = target;
                        CURRENT_ACCOUNT = account;
                        log("current WeChat account wxid=" + account.wxid
                                + " nickname=" + account.nickname + " path=" + account.mainDatabasePath);
                    }
                    CURRENT_WXID = account.wxid;
                    config.runtimeAccount = account;
                    config.selfWxid = account.wxid;
                    config.nickname = isBlank(detected.nickname) ? account.wxid : detected.nickname;
                    return true;
                }
            });
        } catch (Throwable t) {
            LAST_ACCOUNT_ERROR = shortError(t);
            if (System.currentTimeMillis() - LAST_ACCOUNT_ERROR_AT > 60000L) {
                LAST_ACCOUNT_ERROR_AT = System.currentTimeMillis();
                log("current account pending: " + shortError(t));
            }
            return false;
        }
    }

    private static RuntimeAccount resolveCurrentAccount() throws Exception {
        ClassLoader loader = runtimeClassLoader(WECHAT_CLASS_LOADER == null
                ? HookEntry.class.getClassLoader() : WECHAT_CLASS_LOADER);
        return WeChatAccountResolver.resolve(loader);
    }

    private static boolean isCurrentAccount(final RuntimeAccount account) {
        if (account == null || CURRENT_ACCOUNT != account) {
            return false;
        }
        try {
            return callOnMainThread(new Callable<Boolean>() {
                @Override
                public Boolean call() throws Exception {
                    return CURRENT_ACCOUNT == account && account.sameLogin(resolveCurrentAccount());
                }
            });
        } catch (Throwable t) {
            return false;
        }
    }

    private static boolean ensureRegistered(BridgeConfig config) throws Exception {
        synchronized (ACCOUNT_UPLOAD_LOCK) {
            if (!isCurrentAccount(config.runtimeAccount)) {
                LAST_REGISTER_PROBLEM = "WeChat account changed before registration";
                return false;
            }
            if (isBlank(config.apiKey) || isBlank(config.selfWxid)) {
                LAST_REGISTER_PROBLEM = isBlank(config.apiKey) ? "api key not configured" : "own wxid unavailable";
                return false;
            }
            String key = config.apiKey + "\n" + config.selfWxid + "\n" + config.signature + "\n" + config.runtimeAccount.session.id;
            long now = System.currentTimeMillis();
            // A 409 elsewhere means another phone may own the binding now: ask again.
            if (FORCE_REREGISTER) {
                FORCE_REREGISTER = false;
                REGISTERED_KEY = "";
            }
            String takeover = ROLE.takeoverFor(now);
            if (!ROLE.isStandby() && key.equals(REGISTERED_KEY) && !isBlank(REGISTERED_DEVICE)) {
                config.device = REGISTERED_DEVICE;
                if (now - LAST_REGISTER_SUCCESS_AT < 60000L) {
                    return true;
                }
            }
            // The user just opened WeChat on a standby phone: claim without pacing.
            if (isBlank(takeover) && now - LAST_REGISTER_ATTEMPT_AT < 5000L) {
                return false;
            }
            LAST_REGISTER_ATTEMPT_AT = now;
            if (ROLE.state() == DeviceRole.State.UNKNOWN) {
                // Registering the new generation retires the old lease. Never
                // use that generation to acknowledge an old delivery instead.
                AccountSession next = config.runtimeAccount.session;
                boolean ready = COLD_ACKS.beforeRegistration(bridgeContext(), next, config.baseUrl,
                        config.selfWxid, config.apiKey, config.runtimeAccount.directory,
                        (device, original, ack) -> recoverAck(config, next, device, original, ack));
                if (!ready || next != config.runtimeAccount.session || configChanged(config)) return false;
            }
            return registerModule(config, key, takeover);
        }
    }

    private static boolean registerModule(BridgeConfig config, String key, String takeover) throws Exception {
        if (isBlank(config.apiKey) || isBlank(config.selfWxid)) {
            return false;
        }
        RuntimeAccount runtimeAccount = config.runtimeAccount;
        JSONObject registration = new JSONObject();
        registration.put("api_key", config.apiKey);
        registration.put("device", config.device);
        registration.put("wxid", config.selfWxid);
        registration.put("nickname", config.nickname);
        registration.put("instance_id", runtimeAccount.session.instanceId);
        registration.put("account_session", runtimeAccount.session.id);
        registration.put("account_generation", runtimeAccount.session.generation);
        if (!isBlank(takeover)) {
            registration.put("takeover", takeover);
        }
        registration.put("device_model", deviceModel());
        registration.put("android_version", android.os.Build.VERSION.RELEASE);
        registration.put("wechat_version", wechatVersion());
        registration.put("module_version", BuildConfig.VERSION_NAME + "/" + BuildConfig.VERSION_CODE);
        String body = registration.toString();
        String response;
        try {
            response = postJson(config, "/module/register", body);
        } catch (IllegalStateException e) {
            String message = String.valueOf(e.getMessage());
            if (message.startsWith("bridge returned HTTP 409") && message.contains("\"device_standby\"")) {
                if (!isBlank(takeover)) {
                    ROLE.claimSent();
                }
                enterStandby(config, standbySummary(message));
                return false;
            }
            if (message.startsWith("bridge returned HTTP 409") && message.contains("account session conflict")) {
                // This session can never be accepted again (older generation, revoked
                // credential or reused identity). A fresh generation recovers.
                runtimeAccount.session = AccountSession.allocate(bridgeContext());
                runtimeAccount.resetMessageWatermark();
                REGISTERED_KEY = "";
                LAST_REGISTER_PROBLEM = "account session rejected by server; allocated a new session";
                log(LAST_REGISTER_PROBLEM);
                return false;
            }
            throw e;
        }
        JSONObject root = new JSONObject(response);
        JSONObject result = root.optJSONObject("result");
        String device = "";
        if (result != null) {
            JSONObject deviceObject = result.optJSONObject("device");
            if (deviceObject != null) {
                device = deviceObject.optString("name", "");
            }
            if (isBlank(device)) {
                JSONObject account = result.optJSONObject("account");
                if (account != null) {
                    device = account.optString("device", "");
                }
            }
        }
        if (result == null || !runtimeAccount.session.acceptsEcho(
                result.optString("account_session", ""), result.optLong("account_generation", 0))) {
            log("module register pending: server account-session support required");
            LAST_REGISTER_PROBLEM = "server did not confirm account session: " + shorten(response, 300);
            return false;
        }
        if (!isBlank(takeover)) {
            ROLE.claimSent();
        }
        if (!isCurrentAccount(runtimeAccount)) return false;
        if (isBlank(device)) {
            log("module register response missing server device");
            LAST_REGISTER_PROBLEM = "register response missing server device";
            return false;
        }
        DeviceRole.State previous = ROLE.enterActive();
        String takeoverReason = result.optString("takeover", "");
        if (previous == DeviceRole.State.STANDBY) {
            // Never replay what arrived while another phone was serving this Key:
            // restart message polling from now and refresh the contact snapshot.
            runtimeAccount.resetMessageWatermark();
            runtimeAccount.lastContactSyncAt = 0L;
        }
        if (previous != DeviceRole.State.ACTIVE) {
            publishRoleStatus("active", device + (isBlank(takeoverReason) ? "" : " takeover=" + takeoverReason));
        }
        if (!isBlank(takeoverReason)) {
            log("this phone took over device=" + device + " reason=" + takeoverReason);
            showToast("微信网关：本机已接管 " + device);
        }
        LAST_REGISTER_PROBLEM = "";
        REGISTERED_KEY = key;
        REGISTERED_DEVICE = device;
        LAST_REGISTER_SUCCESS_AT = System.currentTimeMillis();
        config.device = device;
        log("module registered device=" + device + " wxid=" + config.selfWxid);
        return true;
    }

    private static void enterStandby(BridgeConfig config, String summary) {
        REGISTERED_KEY = "";
        // Standby is a normal state, not a registration problem to diagnose.
        LAST_REGISTER_PROBLEM = "";
        if (ROLE.enterStandby(summary)) {
            String who = isBlank(summary) ? "另一台手机" : summary;
            log("this phone is on standby; active phone: " + who);
            showToast("微信网关：本机待命中，" + who + " 正在使用该 Key。需要切到本机请在后台点“切到这台手机”。");
            publishRoleStatus("standby", who);
        }
    }

    /** Builds "model（nickname）" from a device_standby response body. */
    static String standbySummary(String message) {
        try {
            int start = message.indexOf('{');
            if (start < 0) {
                return "";
            }
            JSONObject active = new JSONObject(message.substring(start)).optJSONObject("active");
            if (active == null) {
                return "";
            }
            String model = active.optString("device_model", "");
            if (isBlank(model)) {
                String shortId = active.optString("short_id", "");
                model = "另一台手机" + (isBlank(shortId) ? "" : " #" + shortId);
            }
            String name = active.optString("wechat_nickname", "");
            if (isBlank(name)) {
                name = active.optString("owner_wxid", "");
            }
            return isBlank(name) ? model : model + "（" + name + "）";
        } catch (Throwable t) {
            return "";
        }
    }

    private static String deviceModel() {
        String manufacturer = android.os.Build.MANUFACTURER == null ? "" : android.os.Build.MANUFACTURER.trim();
        String model = android.os.Build.MODEL == null ? "" : android.os.Build.MODEL.trim();
        if (model.toLowerCase(Locale.US).startsWith(manufacturer.toLowerCase(Locale.US))) {
            return model;
        }
        return (manufacturer + " " + model).trim();
    }

    private static void noteConflictStatus(String path, int status) {
        if (status == 409 && path != null && !path.startsWith("/module/register") && !path.startsWith("/module/diagnostics")) {
            FORCE_REREGISTER = true;
        }
    }

    private static void showToast(final String text) {
        final Context context = bridgeContext();
        if (context == null) {
            return;
        }
        new Handler(Looper.getMainLooper()).post(new Runnable() {
            @Override
            public void run() {
                try {
                    Toast.makeText(context, text, Toast.LENGTH_LONG).show();
                } catch (Throwable ignored) {
                    // A toast is only a hint; never disturb WeChat.
                }
            }
        });
    }

    /** Lets the module settings page show "active" or "standby" for this phone. */
    private static void publishRoleStatus(String state, String detail) {
        Context context = bridgeContext();
        if (context == null) {
            return;
        }
        try {
            ContentValues values = new ContentValues();
            values.put("state", state);
            values.put("detail", detail == null ? "" : detail);
            values.put("updated_at", System.currentTimeMillis());
            context.getContentResolver().update(Uri.parse(STATUS_PROVIDER_URI), values, null, null);
        } catch (Throwable t) {
            log("publish module status failed: " + shortError(t));
        }
    }

    private static void syncContactsIfDue(BridgeConfig config) {
        RuntimeAccount account = config.runtimeAccount;
        long now = System.currentTimeMillis();
        if (account == null || config.contactSyncIntervalMs <= 0L
                || now - account.lastContactSyncAt < config.contactSyncIntervalMs) {
            return;
        }
        Object db = findAccountDatabase(account, true);
        if (db == null) {
            noteOutboxStage("contacts-db-missing");
            return;
        }
        try {
            JSONArray contacts = readContacts(db, config);
            if (contacts.length() == 0) {
                account.contactDatabase = null;
                logAccountScan("current account contact snapshot pending path=" + databasePath(db));
                return;
            }
            JSONObject body = new JSONObject();
            body.put("api_key", config.apiKey);
            body.put("device", config.device);
            body.put("wxid", account.wxid);
            body.put("account_session", account.session.id);
            body.put("complete", true);
            body.put("contacts", contacts);
            synchronized (ACCOUNT_UPLOAD_LOCK) {
                if (!ensureRegistered(config)) {
                    return;
                }
                noteOutboxStage("contacts");
                postJson(config, "/module/contacts/snapshot", body.toString());
                noteOutboxStage("idle");
                account.lastContactSyncAt = now;
            }
            log("contact sync uploaded count=" + contacts.length() + " wxid=" + account.wxid);
        } catch (Throwable t) {
            account.contactDatabase = null;
            logAccountScan("contact sync pending: " + shortError(t));
        }
    }

    private static void pollMessagesIfDue(BridgeConfig config) {
        RuntimeAccount account = config.runtimeAccount;
        long now = System.currentTimeMillis();
        if (account == null || now - account.lastMessagePollAt < Math.max(1000L, config.pollIntervalMs)) {
            return;
        }
        account.lastMessagePollAt = now;
        Object db = findAccountDatabase(account, false);
        if (db == null) {
            return;
        }
        try {
            if (!account.watermarkReady()) {
                account.initializeWatermark(readMaxMessageId(db));
                log("message watermark initialized wxid=" + account.wxid + " msgId=" + account.messageWatermark());
                return;
            }
            int count = pollNewMessages(db, config);
            if (count > 0) {
                log("message poll uploaded count=" + count + " wxid=" + account.wxid);
            }
        } catch (Throwable t) {
            account.messageDatabase = null;
            logAccountScan("message poll pending: " + shortError(t));
        }
    }

    private static long readMaxMessageId(Object db) throws Exception {
        Object cursor = rawQuery(db, "SELECT MAX(msgId) FROM message", new String[]{});
        if (cursor == null) {
            return 0L;
        }
        try {
            Method moveToFirst = findNoArgMethod(cursor.getClass(), "moveToFirst");
            if (Boolean.TRUE.equals(moveToFirst.invoke(cursor))) {
                return longColumn(cursor, 0);
            }
            return 0L;
        } finally {
            closeQuietly(cursor);
        }
    }

    private static int pollNewMessages(Object db, BridgeConfig config) throws Exception {
        RuntimeAccount account = config.runtimeAccount;
        boolean hasMediaHint = true;
        Object cursor;
        try {
            cursor = rawQuery(db, ""
                    + "SELECT msgId,talker,COALESCE(content,''),isSend,createTime,type,COALESCE(imgPath,'') "
                    + "FROM message "
                    + "WHERE msgId > ? AND talker IS NOT NULL AND talker <> '' "
                    + "ORDER BY msgId ASC "
                    + "LIMIT 50", new String[]{String.valueOf(account.messageWatermark())});
        } catch (Throwable t) {
            hasMediaHint = false;
            cursor = rawQuery(db, ""
                    + "SELECT msgId,talker,COALESCE(content,''),isSend,createTime,type "
                    + "FROM message "
                    + "WHERE msgId > ? AND talker IS NOT NULL AND talker <> '' "
                    + "ORDER BY msgId ASC "
                    + "LIMIT 50", new String[]{String.valueOf(account.messageWatermark())});
        }
        if (cursor == null) {
            return 0;
        }
        int count = 0;
        try {
            Method moveToNext = findNoArgMethod(cursor.getClass(), "moveToNext");
            while (Boolean.TRUE.equals(moveToNext.invoke(cursor))) {
                long msgId = longColumn(cursor, 0);
                if (msgId <= account.messageWatermark()) {
                    continue;
                }
                if (!isCurrentAccount(account)) {
                    return count;
                }
                String talker = stringColumn(cursor, 1);
                String content = stringColumn(cursor, 2);
                int isSend = intColumn(cursor, 3);
                long createTime = normalizeCreateTime(longColumn(cursor, 4));
                int type = intColumn(cursor, 5);
                String imgPath = hasMediaHint ? stringColumn(cursor, 6) : "";
                if (!shouldReportMessage(talker, content, type)
                        || !allowsHistoricalMessage(config, msgId, createTime, true)) {
                    account.advanceWatermark(msgId);
                    continue;
                }

                MessagePayload payload = buildMessagePayload(config, talker, content, isSend == 1 ? Integer.valueOf(1) : Integer.valueOf(0), msgId, createTime, type <= 0 ? 1 : type, imgPath);
                post(config, payload);
                account.advanceWatermark(msgId);
                count++;
            }
        } finally {
            closeQuietly(cursor);
        }
        return count;
    }

    private static boolean shouldReportMessage(String talker, String content, int type) {
        if (isBlank(talker)) {
            return false;
        }
        String normalizedTalker = talker.trim().toLowerCase(Locale.US);
        if (normalizedTalker.startsWith("gh_") || isSystemContact(normalizedTalker)) {
            return false;
        }
        if (type == 1) {
            if (isBlank(content)) {
                return false;
            }
            String text = normalizeMessageText(talker, content);
            return !looksLikeXmlPayload(text);
        }
        return type > 0;
    }

    private static MessagePayload buildMessagePayload(BridgeConfig config, String talker, String content, Integer isSend, Long msgId, Long createTime, int type, String mediaHint) {
        MessagePayload payload = new MessagePayload();
        String normalizedTalker = talker == null ? "" : talker.trim();
        boolean chatroom = isChatroomTalker(normalizedTalker);
        String text = displayMessageText(normalizedTalker, content, type);
        payload.id = msgId == null || msgId <= 0 ? "" : String.valueOf(msgId);
        payload.eventId = msgId == null ? 0L : msgId;
        payload.chatRecordId = msgId == null ? 0L : msgId;
        payload.apiKey = config.apiKey;
        payload.device = config.device;
        payload.ownerWxid = config.runtimeAccount.wxid;
        payload.accountSession = config.runtimeAccount.session.id;
        payload.chatId = normalizedTalker;
        payload.chatKind = chatroom ? "room" : "direct";
        payload.roomId = chatroom ? normalizedTalker : "";
        payload.text = text;
        payload.messageType = type;
        payload.createTime = normalizeCreateTime(createTime);
        attachMedia(config, payload, type, mediaHint);

        boolean sent = isSend != null && isSend == 1;
        if (sent) {
            payload.direction = "sent";
            payload.from = config.selfWxid;
            payload.to = normalizedTalker;
            payload.sender = chatroom ? config.selfWxid : "";
        } else {
            payload.direction = "recv";
            payload.from = normalizedTalker;
            payload.to = config.selfWxid;
            payload.sender = chatroom ? extractChatroomSender(content) : "";
        }
        return payload;
    }

    private static void attachMedia(BridgeConfig config, MessagePayload payload, int type, String mediaHint) {
        String kind = mediaKindForMessageType(type);
        if (isBlank(kind)) {
            return;
        }
        payload.mediaKind = kind;
        if (!config.mediaUploadEnabled) {
            return;
        }
        File file = resolveMediaFile(config.runtimeAccount, type, mediaHint);
        if (file == null || !file.isFile()) {
            return;
        }
        long length = file.length();
        if (length <= 0 || length > config.mediaUploadLimitBytes) {
            log("skip media upload type=" + type + " size=" + length + " path=" + file.getAbsolutePath());
            return;
        }
        try {
            byte[] bytes = readFileBytes(file, config.mediaUploadLimitBytes);
            String mime = detectMediaMime(type, file, bytes);
            payload.mediaMime = mime;
            payload.mediaName = mediaUploadName(file, mime, payload.id);
            payload.mediaSize = bytes.length;
            payload.mediaBase64 = Base64.encodeToString(bytes, Base64.NO_WRAP);
        } catch (Throwable t) {
            log("read media failed type=" + type + " hint=" + mediaHint + " error=" + shortError(t));
        }
    }

    private static String mediaKindForMessageType(int type) {
        switch (type) {
            case 3:
                return "image";
            case 34:
                return "voice";
            case 43:
            case 62:
                return "video";
            case 47:
                return "emoji";
            case 48:
                return "location";
            case 49:
                return "file";
            default:
                return "";
        }
    }

    private static File resolveMediaFile(RuntimeAccount account, int type, String mediaHint) {
        if (account == null) {
            return null;
        }
        List<String> names = mediaCandidateNames(type, mediaHint);
        if (names.isEmpty()) {
            return null;
        }
        File direct = directMediaFile(mediaHint);
        if (direct != null && account.ownsDatabase(direct.getAbsolutePath())) {
            return direct;
        }
        File profile = new File(account.directory);
        String[] roots = mediaSearchRoots(type);
        for (String rootName : roots) {
            File found = findNamedFile(new File(profile, rootName), names, 5, new int[]{0});
            if (found != null && account.ownsDatabase(found.getAbsolutePath())) {
                return found;
            }
        }
        return null;
    }

    private static File directMediaFile(String mediaHint) {
        if (isBlank(mediaHint)) {
            return null;
        }
        String[] candidates = new String[]{mediaHint.trim(), normalizeMediaHint(mediaHint)};
        Context context = APP_CONTEXT;
        File appRoot = null;
        if (context != null && context.getFilesDir() != null) {
            appRoot = context.getFilesDir().getParentFile();
        }
        for (String candidate : candidates) {
            if (isBlank(candidate)) {
                continue;
            }
            File direct = new File(candidate);
            if (direct.isFile()) {
                return direct;
            }
            if (appRoot != null) {
                File relative = new File(appRoot, candidate);
                if (relative.isFile()) {
                    return relative;
                }
            }
        }
        return null;
    }

    private static List<String> mediaCandidateNames(int type, String mediaHint) {
        List<String> names = new ArrayList<>();
        String normalized = normalizeMediaHint(mediaHint);
        addMediaCandidate(names, normalized);
        int slash = Math.max(normalized.lastIndexOf('/'), normalized.lastIndexOf(File.separatorChar));
        if (slash >= 0 && slash + 1 < normalized.length()) {
            addMediaCandidate(names, normalized.substring(slash + 1));
        }
        List<String> snapshot = new ArrayList<>(names);
        for (String candidate : snapshot) {
            if (type == 3 && candidate.startsWith("th_") && candidate.length() > 3) {
                addMediaCandidate(names, candidate.substring(3));
            }
            if (type == 34 && candidate.indexOf('.') < 0) {
                addMediaCandidate(names, candidate + ".amr");
                addMediaCandidate(names, candidate + ".silk");
            }
        }
        return names;
    }

    private static String normalizeMediaHint(String mediaHint) {
        if (isBlank(mediaHint)) {
            return "";
        }
        String value = mediaHint.trim();
        int query = value.indexOf('?');
        if (query >= 0) {
            value = value.substring(0, query);
        }
        int scheme = value.indexOf("://");
        if (scheme >= 0 && scheme + 3 < value.length()) {
            value = value.substring(scheme + 3);
        }
        return value.trim();
    }

    private static void addMediaCandidate(List<String> names, String name) {
        if (isBlank(name)) {
            return;
        }
        String value = name.trim();
        for (String existing : names) {
            if (existing.equals(value)) {
                return;
            }
        }
        names.add(value);
    }

    private static String[] mediaSearchRoots(int type) {
        switch (type) {
            case 3:
                return new String[]{"image2"};
            case 34:
                return new String[]{"voice2"};
            case 43:
            case 62:
                return new String[]{"video"};
            case 49:
                return new String[]{"attachment", "openapi", "image2"};
            default:
                return new String[]{"image2", "voice2", "video", "attachment"};
        }
    }

    private static File findNamedFile(File root, List<String> names, int depth, int[] visited) {
        if (root == null || !root.isDirectory() || depth < 0 || visited[0] > 6000) {
            return null;
        }
        File[] files = root.listFiles();
        if (files == null) {
            return null;
        }
        for (File file : files) {
            if (file == null) {
                continue;
            }
            visited[0]++;
            if (file.isFile() && mediaNameMatches(file.getName(), names)) {
                return file;
            }
        }
        for (File file : files) {
            if (file != null && file.isDirectory()) {
                File found = findNamedFile(file, names, depth - 1, visited);
                if (found != null) {
                    return found;
                }
            }
        }
        return null;
    }

    private static boolean mediaNameMatches(String fileName, List<String> names) {
        if (isBlank(fileName)) {
            return false;
        }
        for (String name : names) {
            if (fileName.equals(name)) {
                return true;
            }
        }
        return false;
    }

    private static byte[] readFileBytes(File file, long limit) throws IOException {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        byte[] buffer = new byte[8192];
        long total = 0L;
        try (FileInputStream input = new FileInputStream(file)) {
            int read;
            while ((read = input.read(buffer)) != -1) {
                total += read;
                if (total > limit) {
                    throw new IOException("media file exceeds limit");
                }
                out.write(buffer, 0, read);
            }
        }
        return out.toByteArray();
    }

    private static String detectMediaMime(int type, File file, byte[] bytes) {
        String name = file == null ? "" : file.getName().toLowerCase(Locale.US);
        if (name.endsWith(".jpg") || name.endsWith(".jpeg") || startsWith(bytes, new byte[]{(byte) 0xff, (byte) 0xd8})) {
            return "image/jpeg";
        }
        if (name.endsWith(".png") || startsWith(bytes, new byte[]{(byte) 0x89, 0x50, 0x4e, 0x47})) {
            return "image/png";
        }
        if (name.endsWith(".gif") || startsWith(bytes, new byte[]{0x47, 0x49, 0x46})) {
            return "image/gif";
        }
        if (name.endsWith(".webp") || containsAsciiAt(bytes, "WEBP", 8)) {
            return "image/webp";
        }
        if (name.endsWith(".mp4") || containsAsciiAt(bytes, "ftyp", 4)) {
            return "video/mp4";
        }
        if (name.endsWith(".amr") || startsWith(bytes, "#!AMR".getBytes(StandardCharsets.US_ASCII))) {
            return "audio/amr";
        }
        if (type == 34) {
            return "audio/amr";
        }
        if (type == 3) {
            return "image/jpeg";
        }
        if (type == 43 || type == 62) {
            return "video/mp4";
        }
        return "application/octet-stream";
    }

    private static boolean startsWith(byte[] bytes, byte[] prefix) {
        if (bytes == null || prefix == null || bytes.length < prefix.length) {
            return false;
        }
        for (int i = 0; i < prefix.length; i++) {
            if (bytes[i] != prefix[i]) {
                return false;
            }
        }
        return true;
    }

    private static boolean containsAsciiAt(byte[] bytes, String text, int offset) {
        if (bytes == null || text == null || offset < 0 || bytes.length < offset + text.length()) {
            return false;
        }
        byte[] expected = text.getBytes(StandardCharsets.US_ASCII);
        for (int i = 0; i < expected.length; i++) {
            if (bytes[offset + i] != expected[i]) {
                return false;
            }
        }
        return true;
    }

    private static String mediaUploadName(File file, String mime, String id) {
        String name = file == null ? "" : file.getName();
        if (isBlank(name)) {
            name = isBlank(id) ? "media" : "media-" + id;
        }
        if (name.indexOf('.') >= 0) {
            return name;
        }
        return name + extensionForMime(mime);
    }

    private static String extensionForMime(String mime) {
        if ("image/png".equals(mime)) {
            return ".png";
        }
        if ("image/gif".equals(mime)) {
            return ".gif";
        }
        if ("image/webp".equals(mime)) {
            return ".webp";
        }
        if ("audio/amr".equals(mime)) {
            return ".amr";
        }
        if ("video/mp4".equals(mime)) {
            return ".mp4";
        }
        if ("image/jpeg".equals(mime)) {
            return ".jpg";
        }
        return ".bin";
    }

    private static String displayMessageText(String talker, String content, int type) {
        if (type == 1) {
            return normalizeMessageText(talker, content);
        }
        String label = messageTypeLabel(type);
        String detail = nonTextMessageDetail(type, normalizeMessageText(talker, content));
        if (isBlank(detail)) {
            return label;
        }
        return label + " " + detail;
    }

    private static String nonTextMessageDetail(int type, String content) {
        String detail = firstNonBlank(
                extractXmlField(content, "title"),
                extractXmlField(content, "des"),
                extractXmlField(content, "filename"),
                extractXmlField(content, "appname"),
                extractXmlField(content, "displayname"));
        if (!isBlank(detail)) {
            return compactDisplayText(detail, 80);
        }
        if (!looksLikeXmlPayload(content)) {
            return compactDisplayText(content, 80);
        }
        if (type == 10000) {
            return "";
        }
        return "";
    }

    private static String messageTypeLabel(int type) {
        switch (type) {
            case 1:
                return "[文本]";
            case 3:
                return "[图片]";
            case 34:
                return "[语音]";
            case 37:
                return "[好友请求]";
            case 43:
                return "[视频]";
            case 47:
                return "[表情]";
            case 48:
                return "[位置]";
            case 49:
                return "[链接/文件]";
            case 50:
                return "[通话]";
            case 62:
                return "[小视频]";
            case 10000:
                return "[系统消息]";
            default:
                return "[消息 " + type + "]";
        }
    }

    private static boolean looksLikeXmlPayload(String value) {
        if (isBlank(value)) {
            return false;
        }
        String text = value.trim().toLowerCase(Locale.US);
        return text.startsWith("<msg")
                || text.startsWith("<?xml")
                || text.startsWith("<sysmsg")
                || text.startsWith("<appmsg")
                || text.startsWith("<template>");
    }

    private static String extractXmlField(String xml, String field) {
        if (isBlank(xml) || isBlank(field)) {
            return "";
        }
        String text = xml.trim();
        String lower = text.toLowerCase(Locale.US);
        String openTag = "<" + field.toLowerCase(Locale.US) + ">";
        int start = lower.indexOf(openTag);
        if (start >= 0) {
            start += openTag.length();
        } else {
            String prefix = "<" + field.toLowerCase(Locale.US);
            start = lower.indexOf(prefix);
            if (start < 0) {
                return "";
            }
            start = lower.indexOf(">", start);
            if (start < 0) {
                return "";
            }
            start++;
        }
        String closeTag = "</" + field.toLowerCase(Locale.US) + ">";
        int end = lower.indexOf(closeTag, start);
        if (end <= start) {
            return "";
        }
        return cleanDisplayText(text.substring(start, end), 120);
    }

    private static String cleanDisplayText(String text, int maxLen) {
        if (isBlank(text)) {
            return "";
        }
        String value = text.trim()
                .replace("\r", " ")
                .replace("\n", " ")
                .replace("\t", " ");
        if (value.startsWith("<![CDATA[") && value.endsWith("]]>") && value.length() >= 12) {
            value = value.substring(9, value.length() - 3).trim();
        }
        value = value.replace("&lt;", "<")
                .replace("&gt;", ">")
                .replace("&amp;", "&")
                .replace("&quot;", "\"")
                .replace("&#39;", "'");
        while (value.contains("  ")) {
            value = value.replace("  ", " ");
        }
        if (maxLen > 0 && value.length() > maxLen) {
            value = value.substring(0, maxLen).trim();
        }
        return value;
    }

    private static String compactDisplayText(String text, int maxLen) {
        return cleanDisplayText(text, maxLen);
    }

    private static String firstNonBlank(String... values) {
        if (values == null) {
            return "";
        }
        for (String value : values) {
            if (!isBlank(value)) {
                return value;
            }
        }
        return "";
    }

    private static boolean isChatroomTalker(String talker) {
        return !isBlank(talker) && talker.toLowerCase(Locale.US).endsWith("@chatroom");
    }

    private static String normalizeMessageText(String talker, String content) {
        if (isBlank(content)) {
            return "";
        }
        String text = content.trim();
        if (!isChatroomTalker(talker)) {
            return text;
        }
        int newline = text.indexOf(":\n");
        if (newline <= 0) {
            return text;
        }
        String prefix = text.substring(0, newline).trim();
        String body = text.substring(newline + 2).trim();
        if (looksLikeWxid(prefix) && !isBlank(body)) {
            return body;
        }
        return text;
    }

    private static String extractChatroomSender(String content) {
        if (isBlank(content)) {
            return "";
        }
        String text = content.trim();
        int newline = text.indexOf(":\n");
        if (newline <= 0) {
            return "";
        }
        String prefix = text.substring(0, newline).trim();
        return looksLikeWxid(prefix) ? prefix : "";
    }

    private static boolean looksLikeWxid(String value) {
        if (isBlank(value)) {
            return false;
        }
        String normalized = value.trim();
        if (normalized.length() < 3 || normalized.indexOf(' ') >= 0 || normalized.indexOf('\n') >= 0 || normalized.indexOf('\r') >= 0) {
            return false;
        }
        return normalized.startsWith("wxid_")
                || normalized.startsWith("gh_")
                || normalized.contains("@chatroom")
                || normalized.contains("_");
    }

    private static JSONArray readContacts(Object db, BridgeConfig config) throws Exception {
        int limit = ContactSnapshotPlan.outputLimit(config.contactSyncLimit);
        JSONArray out = new JSONArray();
        Set<String> seen = new HashSet<>();
        appendContactRows(db, config, out, seen, limit);
        Object[] databases = activeDatabases();
        for (Object candidate : databases) {
            if (candidate != db && out.length() < limit
                    && config.runtimeAccount.ownsDatabase(databasePath(candidate))
                    && supportsQuery(candidate, "SELECT username,nickname,conRemark,alias,type,verifyFlag FROM rcontact LIMIT 0")) {
                appendContactRows(candidate, config, out, seen, limit);
            }
        }
        if (config.includeChatrooms && out.length() < limit) {
            appendChatroomContacts(db, out, seen, limit - out.length());
            for (Object candidate : databases) {
                if (out.length() >= limit) {
                    break;
                }
                if (candidate != db && config.runtimeAccount.ownsDatabase(databasePath(candidate))
                        && supportsQuery(candidate, "SELECT chatroomname FROM chatroom LIMIT 0")) {
                    appendChatroomContacts(candidate, out, seen, limit - out.length());
                }
            }
        }
        return out;
    }

    private static void appendContactRows(Object db, BridgeConfig config, JSONArray out,
                                          Set<String> seen, int limit) throws Exception {
        Object cursor = rawQuery(db, ContactSnapshotPlan.CONTACT_QUERY, new String[0]);
        if (cursor == null) {
            throw new IllegalStateException("Contact cursor is pending");
        }
        try {
            Method moveToNext = findNoArgMethod(cursor.getClass(), "moveToNext");
            while (out.length() < limit && Boolean.TRUE.equals(moveToNext.invoke(cursor))) {
                String wxid = stringColumn(cursor, 0);
                int type = intColumn(cursor, 4);
                boolean chatroom = wxid.toLowerCase(Locale.US).endsWith("@chatroom");
                if (!shouldIncludeContact(wxid, type, chatroom, config)) {
                    continue;
                }
                String normalized = wxid.trim().toLowerCase(Locale.US);
                if (!seen.add(normalized)) {
                    continue;
                }
                JSONObject contact = new JSONObject();
                contact.put("wxid", wxid);
                contact.put("nickname", contactNickname(wxid, stringColumn(cursor, 1)));
                contact.put("remark", stringColumn(cursor, 2));
                contact.put("alias", stringColumn(cursor, 3));
                contact.put("type", type);
                contact.put("verify_flag", intColumn(cursor, 5));
                contact.put("chatroom", chatroom);
                contact.put("deleted", false);
                out.put(contact);
            }
        } finally {
            closeQuietly(cursor);
        }
    }

    private static int appendChatroomContacts(Object db, JSONArray out, Set<String> seen, int limit) {
        if (limit <= 0) {
            return 0;
        }
        Object cursor = null;
        try {
            cursor = rawQuery(db, ""
                    + "SELECT chatroomname,displayname "
                    + "FROM chatroom "
                    + "WHERE chatroomname IS NOT NULL AND chatroomname <> '' "
                    + "LIMIT ?", new String[]{String.valueOf(limit)});
        } catch (Throwable first) {
            try {
                cursor = rawQuery(db, ""
                        + "SELECT chatroomname,'' "
                        + "FROM chatroom "
                        + "WHERE chatroomname IS NOT NULL AND chatroomname <> '' "
                        + "LIMIT ?", new String[]{String.valueOf(limit)});
            } catch (Throwable second) {
                log("chatroom contact scan skipped: " + shortError(second));
                return 0;
            }
        }
        if (cursor == null) {
            return 0;
        }
        int added = 0;
        try {
            Method moveToNext = findNoArgMethod(cursor.getClass(), "moveToNext");
            while (Boolean.TRUE.equals(moveToNext.invoke(cursor))) {
                String wxid = stringColumn(cursor, 0);
                if (isBlank(wxid) || !wxid.toLowerCase(Locale.US).endsWith("@chatroom")) {
                    continue;
                }
                String normalized = wxid.trim().toLowerCase(Locale.US);
                if (!seen.add(normalized)) {
                    continue;
                }
                String nickname = stringColumn(cursor, 1);
                JSONObject contact = new JSONObject();
                contact.put("wxid", wxid);
                contact.put("nickname", isBlank(nickname) ? wxid : nickname);
                contact.put("remark", "");
                contact.put("alias", "");
                contact.put("type", 0);
                contact.put("verify_flag", 0);
                contact.put("chatroom", true);
                contact.put("deleted", false);
                out.put(contact);
                added++;
            }
        } catch (Throwable t) {
            log("chatroom contact scan failed: " + shortError(t));
        } finally {
            closeQuietly(cursor);
        }
        if (added > 0) {
            log("chatroom contact scan added=" + added);
        }
        return added;
    }

    private static Object findAccountDatabase(RuntimeAccount account, boolean contacts) {
        if (!isCurrentAccount(account)) {
            return null;
        }
        Object cached = contacts ? account.contactDatabase : account.messageDatabase;
        String query = contacts
                ? "SELECT username,nickname,conRemark,alias,type,verifyFlag FROM rcontact LIMIT 0"
                : "SELECT msgId,talker,content,isSend,createTime,type FROM message LIMIT 0";
        if (cached != null && account.ownsDatabase(databasePath(cached)) && supportsQuery(cached, query)) {
            return cached;
        }
        try {
            Object chosen = AccountDatabaseSelector.select(account, activeDatabases(),
                    new AccountDatabaseSelector.Probe() {
                        @Override public String path(Object database) {
                            return databasePath(database);
                        }
                        @Override public boolean supports(Object database) {
                            return supportsQuery(database, query);
                        }
                    });
            if (contacts) {
                account.contactDatabase = chosen;
            } else {
                account.messageDatabase = chosen;
            }
            return chosen;
        } catch (Throwable t) {
            logAccountScan("current-account database pending: " + shortError(t));
        }
        return null;
    }

    private static Object[] activeDatabases() throws Exception {
        ClassLoader loader = runtimeClassLoader(WECHAT_CLASS_LOADER);
        Class<?> dbClass = findClass(loader, "com.tencent.wcdb.database.SQLiteDatabase");
        Object active = findField(dbClass, "sActiveDatabases").get(null);
        if (!(active instanceof Map)) {
            return new Object[0];
        }
        synchronized (active) {
            return ((Map<?, ?>) active).keySet().toArray();
        }
    }

    private static boolean supportsQuery(Object db, String query) {
        Object cursor = null;
        try {
            cursor = rawQuery(db, query, new String[0]);
            return cursor != null;
        } catch (Throwable t) {
            return false;
        } finally {
            closeQuietly(cursor);
        }
    }

    private static void logAccountScan(String message) {
        long now = System.currentTimeMillis();
        if (now - LAST_CONTACT_SCAN_LOG_AT > 60000L) {
            LAST_CONTACT_SCAN_LOG_AT = now;
            log(message);
        }
    }

    private static String databasePath(Object db) {
        try {
            Object value = findNoArgMethod(db.getClass(), "getPath").invoke(db);
            return value == null ? "<unknown>" : String.valueOf(value);
        } catch (Throwable ignored) {
            return "<unknown>";
        }
    }

    private static Object rawQuery(Object db, String sql, String[] args) throws Exception {
        try {
            Method rawQuery = findMethod(db.getClass(), "rawQuery", String.class, Object[].class);
            return rawQuery.invoke(db, sql, (Object) args);
        } catch (NoSuchMethodException ignored) {
            try {
                Method rawQuery = findMethod(db.getClass(), "rawQuery", String.class, Object[].class, findClass(db.getClass().getClassLoader(), "com.tencent.wcdb.support.CancellationSignal"));
                return rawQuery.invoke(db, sql, (Object) args, null);
            } catch (NoSuchMethodException ignoredObjectOverload) {
                try {
                    Method rawQuery = findMethod(db.getClass(), "rawQuery", String.class, String[].class);
                    return rawQuery.invoke(db, sql, (Object) args);
                } catch (NoSuchMethodException ignoredStringOverload) {
                    Method rawQuery = findMethod(db.getClass(), "rawQuery", String.class, String[].class, int.class);
                    return rawQuery.invoke(db, sql, (Object) args, 0);
                }
            }
        }
    }

    private static boolean shouldIncludeContact(String wxid, int type, boolean chatroom, BridgeConfig config) {
        if (isBlank(wxid)) {
            return false;
        }
        String normalized = wxid.trim().toLowerCase(Locale.US);
        if (!isBlank(config.selfWxid) && normalized.equals(config.selfWxid.trim().toLowerCase(Locale.US))) {
            return false;
        }
        if (isFileHelperContact(normalized)) {
            return true;
        }
        if (chatroom) {
            return config.includeChatrooms;
        }
        if ((type & 1) == 0) {
            return false;
        }
        if (normalized.startsWith("gh_")) {
            return false;
        }
        return !isSystemContact(normalized);
    }

    private static String contactNickname(String wxid, String nickname) {
        if (isFileHelperContact(wxid) && isBlank(nickname)) {
            return "文件传输助手";
        }
        return nickname;
    }

    private static boolean isFileHelperContact(String wxid) {
        return "filehelper".equals(wxid == null ? "" : wxid.trim().toLowerCase(Locale.US));
    }

    private static boolean isSystemContact(String wxid) {
        return "weixin".equals(wxid)
                || "medianote".equals(wxid)
                || "fmessage".equals(wxid)
                || "qmessage".equals(wxid)
                || "tmessage".equals(wxid)
                || "qqmail".equals(wxid)
                || "qqsync".equals(wxid)
                || "lbsapp".equals(wxid)
                || "shakeapp".equals(wxid)
                || "feedsapp".equals(wxid)
                || "masssendapp".equals(wxid)
                || "newsapp".equals(wxid)
                || "blogapp".equals(wxid)
                || "officialaccounts".equals(wxid)
                || "helper_entry".equals(wxid)
                || "voiceinputapp".equals(wxid)
                || "voicevoipapp".equals(wxid)
                || "weixinreminder".equals(wxid)
                || "notifymessage".equals(wxid);
    }

    private static String stringColumn(Object cursor, int index) {
        try {
            Object value = findMethod(cursor.getClass(), "getString", int.class).invoke(cursor, index);
            return value == null ? "" : String.valueOf(value);
        } catch (Throwable t) {
            return "";
        }
    }

    private static int intColumn(Object cursor, int index) {
        try {
            Object value = findMethod(cursor.getClass(), "getInt", int.class).invoke(cursor, index);
            if (value instanceof Number) {
                return ((Number) value).intValue();
            }
            return Integer.parseInt(String.valueOf(value));
        } catch (Throwable t) {
            return 0;
        }
    }

    private static long longColumn(Object cursor, int index) {
        try {
            Object value = findMethod(cursor.getClass(), "getLong", int.class).invoke(cursor, index);
            if (value instanceof Number) {
                return ((Number) value).longValue();
            }
            return Long.parseLong(String.valueOf(value));
        } catch (Throwable t) {
            return 0L;
        }
    }

    private static void closeQuietly(Object closeable) {
        if (closeable == null) {
            return;
        }
        try {
            findNoArgMethod(closeable.getClass(), "close").invoke(closeable);
        } catch (Throwable ignored) {
            // Ignore close failures from WeChat cursor implementations.
        }
    }

    private static boolean pollOutbox(BridgeConfig config, ClassLoader classLoader) throws Exception {
        AccountSession session = config.runtimeAccount.session;
        String body = "{"
                + "\"api_key\":\"" + json(config.apiKey) + "\","
                + "\"device\":\"" + json(config.device) + "\","
                + "\"wxid\":\"" + json(config.selfWxid) + "\","
                + "\"account_session\":\"" + json(session.id) + "\","
                + "\"limit\":" + config.pollLimit
                + "}";
        long started = System.currentTimeMillis();
        String response = postJson(config, "/module/outbox/poll", body);
        logSlowOutboxStage("poll", 0, started);
        JSONObject root = new JSONObject(response);
        JSONArray items = root.optJSONArray("items");
        if (!root.optBoolean("ok") || !root.has("items") || (items == null && !root.isNull("items"))) {
            return false;
        }
        OutboxReceipts receipts = openOutboxReceipts(config, session);
        if (items == null || items.length() == 0) {
            return retryOutboxReceipt(config, session, receipts);
        }

        JSONArray ackItems = handleOutboxItems(items, classLoader, config, session, receipts);
        if (ackItems.length() == 0) {
            return false;
        }
        boolean accepted = postOutboxAck(config, session, receipts, ackItems);
        // A busy queue must not starve older, unacknowledged sends.
        if (accepted) retryOutboxReceipt(config, session, receipts);
        return accepted;
    }

    private static boolean retryOutboxReceipt(BridgeConfig config, AccountSession session, OutboxReceipts receipts) throws Exception {
        OutboxReceipts.ExactReceipt retry = receipts.takeRetry();
        if (retry == null || configChanged(config)) return false;
        return postOutboxAck(config, session, receipts, exactAck(retry));
    }

    private static JSONArray exactAck(OutboxReceipts.ExactReceipt retry) throws Exception {
        JSONObject ack = new JSONObject();
        ack.put("id", retry.taskId);
        ack.put("status", "sent");
        ack.put("chat_record_id", retry.recordId);
        return new JSONArray().put(ack);
    }

    private static boolean postOutboxAck(BridgeConfig config, AccountSession session, OutboxReceipts receipts,
                                         JSONArray ackItems) throws Exception {
        if (CURRENT_ACCOUNT != config.runtimeAccount || config.runtimeAccount.session != session) {
            throw new IllegalStateException("Outbox ACK session changed");
        }
        JSONObject ackBody = ackBody(config, config.device, session.id, ackItems);
        long started = System.currentTimeMillis();
        String ackResponse = postJson(config, "/module/outbox/ack", ackBody.toString());
        logSlowOutboxStage("ack", ackItems.getJSONObject(0).optLong("id", 0), started);
        return confirmOutboxReceipts(new JSONObject(ackResponse), config, receipts);
    }

    private static JSONObject ackBody(BridgeConfig config, String device, String session, JSONArray items) throws Exception {
        return new JSONObject().put("api_key", config.apiKey).put("device", device)
                .put("wxid", config.selfWxid).put("account_session", session).put("items", items);
    }

    private static AckRecovery.Result recoverAck(BridgeConfig config, AccountSession next, String device,
                                                  String original, OutboxReceipts.ExactReceipt retry) {
        try {
            if (ROLE.state() != DeviceRole.State.UNKNOWN || config.runtimeAccount.session != next
                    || configChanged(config)) return AckRecovery.Result.RETRY;
            String body = ackBody(config, device, original, exactAck(retry)).toString();
            String path = "/module/outbox/ack";
            String response = GatewayEndpoint.parse(config.baseUrl).isTls()
                    ? postJsonOnce(config, path, body) : postJsonSocket(config, path, body);
            JSONObject result = new JSONObject(response);
            if (!result.optBoolean("ok")) return AckRecovery.Result.RETRY;
            JSONArray items = result.optJSONArray("items");
            JSONObject row = items != null && items.length() == 1 ? items.optJSONObject(0) : null;
            if (row != null && retry.matches(device, config.selfWxid, row.optString("device"),
                    row.optString("owner_wxid"), row.optString("status"), row.optString("id"),
                    row.optString("chat_record_id"))) return AckRecovery.Result.CONFIRMED;
            return AckRecovery.Result.UNPROVEN;
        } catch (Exception e) {
            // Do not log or report response bodies, session identifiers or credentials.
            String reason = String.valueOf(e.getMessage());
            if (reason.startsWith("bridge returned HTTP 401:") || reason.startsWith("bridge returned HTTP 403:")
                    || reason.startsWith("bridge returned HTTP 409:") || reason.startsWith("bridge returned HTTP 426:")) {
                return AckRecovery.Result.RETIRED;
            }
            return AckRecovery.Result.RETRY;
        }
    }

    private static OutboxReceipts openOutboxReceipts(BridgeConfig config, AccountSession session) {
        if (CURRENT_ACCOUNT != config.runtimeAccount || config.runtimeAccount.session != session) {
            throw new IllegalStateException("Outbox receipt session changed");
        }
        return OutboxReceipts.open(bridgeContext(), session, config.baseUrl, config.device, config.selfWxid,
                config.apiKey, config.runtimeAccount.directory);
    }

    private static boolean confirmOutboxReceipts(JSONObject response, BridgeConfig config, OutboxReceipts receipts) {
        JSONArray items = response.optJSONArray("items");
        if (!response.optBoolean("ok") || items == null) return false;
        boolean confirmed = false;
        for (int i = 0; i < items.length(); i++) {
            JSONObject row = items.optJSONObject(i);
            if (row != null && config.device.equals(row.optString("device"))
                    && config.selfWxid.equals(row.optString("owner_wxid"))) {
                confirmed |= receipts.confirmed(row.optLong("id"), row.optString("status"), row.optLong("chat_record_id"));
            }
        }
        return confirmed;
    }

    private static void logSlowOutboxStage(String stage, long id, long started) {
        long elapsed = System.currentTimeMillis() - started;
        if (elapsed >= 5000L) {
            log("outbox slow stage=" + stage + " id=" + id + " elapsed_ms=" + elapsed);
        }
    }


    private static boolean runOutboxWebSocket(BridgeConfig config, ClassLoader classLoader) {
        if (!supportsWebSocket(config)) {
            return false;
        }
        try {
            websocketLoop(config, classLoader);
        } catch (Throwable t) {
            logWebSocketFailure("outbox websocket unavailable: " + shortError(t));
            reportDiagnostic(config, "outbox-ws", shortError(t));
        }
        return false;
    }

    private static void websocketLoop(BridgeConfig config, ClassLoader classLoader) throws Exception {
        AccountSession session = config.runtimeAccount.session;
        OutboxReceipts receipts = null;
        long waitingAckSince = 0L;
        GatewayEndpoint endpoint = GatewayEndpoint.parse(config.baseUrl);
        String host = endpoint.host();
        String hostHeader = endpoint.hostHeader();
        String path = endpoint.requestPath("/module/outbox/ws")
                + "?api_key=" + urlEncode(config.apiKey)
                + "&device=" + urlEncode(config.device)
                + "&wxid=" + urlEncode(config.selfWxid)
                + "&account_session=" + urlEncode(session.id);
        byte[] nonce = new byte[16];
        new SecureRandom().nextBytes(nonce);
        String key = Base64.encodeToString(nonce, Base64.NO_WRAP);

        try (Socket socket = openGatewaySocket(host, endpoint.port(), endpoint.isTls())) {
            socket.setSoTimeout(30000);
            InputStream input = socket.getInputStream();
            OutputStream output = socket.getOutputStream();
            String request = "GET " + path + " HTTP/1.1\r\n"
                    + "Host: " + hostHeader + "\r\n"
                    + "Upgrade: websocket\r\n"
                    + "Connection: Upgrade\r\n"
                    + "Sec-WebSocket-Version: 13\r\n"
                    + "Sec-WebSocket-Key: " + key + "\r\n"
                    + "\r\n";
            output.write(request.getBytes(StandardCharsets.ISO_8859_1));
            output.flush();
            verifyWebSocketHandshake(input, key);
            log("outbox websocket connected host=" + hostHeader + " device=" + config.device);
            writeWebSocketText(output, "{\"type\":\"poll\"}");

            while (true) {
                if (config.runtimeAccount.session != session || configChanged(config)) {
                    log("outbox websocket config or WeChat identity changed; reconnect");
                    return;
                }
                WebSocketFrame frame = readWebSocketFrame(input);
                if (frame.opcode == 0x8) {
                    return;
                }
                if (frame.opcode == 0x9) {
                    writeWebSocketFrame(output, 0xA, frame.payload);
                    // An unsolicited socket ACK could release a different
                    // in-flight lease. Reconcile old receipts over HTTP only.
                    if (receipts != null && "ping".equals(new String(frame.payload, StandardCharsets.UTF_8))) {
                        if (waitingAckSince == 0L) {
                            retryOutboxReceipt(config, session, receipts);
                        } else if (android.os.SystemClock.elapsedRealtime() - waitingAckSince >= 5000L) {
                            return; // close the stuck stream before HTTP fallback
                        }
                    }
                    continue;
                }
                if (frame.opcode == 0xA) {
                    continue;
                }
                if (frame.opcode != 0x1) {
                    continue;
                }
                JSONObject root = new JSONObject(new String(frame.payload, StandardCharsets.UTF_8));
                String type = root.optString("type", "");
                if ("outbox".equals(type)) {
                    JSONArray items = root.optJSONArray("items");
                    if (items == null || items.length() == 0) continue;
                    if (receipts == null) receipts = openOutboxReceipts(config, session);
                    JSONArray ackItems = handleOutboxItems(items, classLoader, config, session, receipts);
                    if (ackItems.length() > 0) {
                        writeSocketAck(output, config, session, ackItems);
                        waitingAckSince = android.os.SystemClock.elapsedRealtime();
                    }
                } else if ("ack".equals(type) && receipts != null) {
                    if (!confirmOutboxReceipts(root, config, receipts)) return;
                    waitingAckSince = 0L;
                } else if ("ready".equals(type) && root.optBoolean("ok")) {
                    log("outbox websocket ready");
                    receipts = openOutboxReceipts(config, session);
                    retryOutboxReceipt(config, session, receipts);
                } else if ("error".equals(type)) {
                    String error = root.optString("error", "");
                    log("outbox websocket server error: " + error);
                    if (error.contains("account session conflict")) {
                        FORCE_REREGISTER = true;
                        return;
                    }
                    if (waitingAckSince != 0L) return;
                }
            }
        }
    }

    private static void writeSocketAck(OutputStream output, BridgeConfig config, AccountSession session,
                                       JSONArray items) throws Exception {
        if (CURRENT_ACCOUNT != config.runtimeAccount || config.runtimeAccount.session != session) {
            throw new IllegalStateException("Outbox ACK session changed");
        }
        JSONObject ack = ackBody(config, config.device, session.id, items);
        writeWebSocketText(output, new JSONObject().put("type", "ack").put("ack", ack).toString());
    }

    private static boolean configChanged(BridgeConfig config) {
        BridgeConfig latest = BridgeConfig.load(bridgeContext());
        if (!String.valueOf(config.signature).equals(String.valueOf(latest.signature))) {
            return true;
        }
        // A WeChat account switch updates CURRENT_WXID without changing module config.
        // Close the old stream so the outer worker can register and reconnect with the
        // new account identity instead of continuing to lease the old session.
        return !isCurrentAccount(config.runtimeAccount);
    }

    private static JSONArray handleOutboxItems(JSONArray items, ClassLoader classLoader, BridgeConfig config,
                                               AccountSession session, OutboxReceipts receipts) throws Exception {
        JSONArray ackItems = new JSONArray();
        if (items == null) {
            return ackItems;
        }
        for (int i = 0; i < items.length(); i++) {
            JSONObject item = items.getJSONObject(i);
            long id = item.optLong("id", 0);
            String wxid = item.optString("wxid", "");
            String text = item.optString("text", "");
            if (id <= 0 || isBlank(wxid) || isBlank(text)) {
                continue;
            }
            if (!config.selfWxid.equals(item.optString("owner_wxid", ""))
                    || !config.device.equals(item.optString("device", ""))
                    || config.runtimeAccount.session != session || !isCurrentAccount(config.runtimeAccount)) {
                throw new IllegalStateException("Outbox account scope changed");
            }
            long started = System.currentTimeMillis();
            SendResult result = receipts.deliver(id, () -> sendText(classLoader, wxid, text, config.runtimeAccount));
            logSlowOutboxStage("send", id, started);
            JSONObject ack = new JSONObject();
            ack.put("id", id);
            ack.put("status", result.ok ? "sent" : "failed");
            if (result.chatRecordId > 0) {
                ack.put("chat_record_id", result.chatRecordId);
            }
            if (!result.ok) {
                ack.put("error", result.error);
            }
            ackItems.put(ack);
        }
        return ackItems;
    }

    private static void verifyWebSocketHandshake(InputStream input, String key) throws Exception {
        String headers = readHttpHeaders(input);
        String[] lines = headers.split("\r\n");
        if (lines.length == 0 || !lines[0].contains("101")) {
            if (lines.length > 0 && lines[0].contains(" 409")) {
                // account_session_conflict or device_session_active: re-check the role.
                FORCE_REREGISTER = true;
            }
            throw new IOException("websocket upgrade failed: " + (lines.length == 0 ? "" : lines[0]));
        }
        String accept = "";
        for (String line : lines) {
            int index = line.indexOf(':');
            if (index <= 0) {
                continue;
            }
            String name = line.substring(0, index).trim();
            if ("Sec-WebSocket-Accept".equalsIgnoreCase(name)) {
                accept = line.substring(index + 1).trim();
            }
        }
        if (!webSocketAccept(key).equals(accept)) {
            throw new IOException("websocket accept mismatch");
        }
    }

    private static String readHttpHeaders(InputStream input) throws Exception {
        ByteArrayOutputStream buffer = new ByteArrayOutputStream();
        int matched = 0;
        int value;
        byte[] end = new byte[]{'\r', '\n', '\r', '\n'};
        while ((value = input.read()) != -1) {
            buffer.write(value);
            if ((byte) value == end[matched]) {
                matched++;
                if (matched == end.length) {
                    break;
                }
            } else {
                matched = (byte) value == end[0] ? 1 : 0;
            }
            if (buffer.size() > 32768) {
                throw new IOException("websocket headers too large");
            }
        }
        return new String(buffer.toByteArray(), StandardCharsets.ISO_8859_1);
    }

    private static String webSocketAccept(String key) throws Exception {
        MessageDigest sha1 = MessageDigest.getInstance("SHA-1");
        byte[] digest = sha1.digest((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").getBytes(StandardCharsets.ISO_8859_1));
        return Base64.encodeToString(digest, Base64.NO_WRAP);
    }

    private static WebSocketFrame readWebSocketFrame(InputStream input) throws Exception {
        int first = input.read();
        int second = input.read();
        if (first < 0 || second < 0) {
            throw new IOException("websocket closed");
        }
        int opcode = first & 0x0F;
        boolean masked = (second & 0x80) != 0;
        long length = second & 0x7F;
        if (length == 126) {
            length = ((long) readByte(input) << 8) | readByte(input);
        } else if (length == 127) {
            length = 0L;
            for (int i = 0; i < 8; i++) {
                length = (length << 8) | readByte(input);
            }
        }
        if (length > 1024L * 1024L) {
            throw new IOException("websocket frame too large");
        }
        byte[] mask = null;
        if (masked) {
            mask = new byte[]{(byte) readByte(input), (byte) readByte(input), (byte) readByte(input), (byte) readByte(input)};
        }
        byte[] payload = new byte[(int) length];
        int offset = 0;
        while (offset < payload.length) {
            int read = input.read(payload, offset, payload.length - offset);
            if (read < 0) {
                throw new IOException("websocket payload truncated");
            }
            offset += read;
        }
        if (masked) {
            for (int i = 0; i < payload.length; i++) {
                payload[i] = (byte) (payload[i] ^ mask[i % 4]);
            }
        }
        return new WebSocketFrame(opcode, payload);
    }

    private static int readByte(InputStream input) throws Exception {
        int value = input.read();
        if (value < 0) {
            throw new IOException("websocket frame truncated");
        }
        return value & 0xFF;
    }

    private static void writeWebSocketText(OutputStream output, String text) throws Exception {
        writeWebSocketFrame(output, 0x1, text.getBytes(StandardCharsets.UTF_8));
    }

    private static void writeWebSocketFrame(OutputStream output, int opcode, byte[] payload) throws Exception {
        if (payload == null) {
            payload = new byte[0];
        }
        byte[] mask = new byte[4];
        new SecureRandom().nextBytes(mask);
        ByteArrayOutputStream frame = new ByteArrayOutputStream();
        frame.write(0x80 | (opcode & 0x0F));
        int length = payload.length;
        if (length < 126) {
            frame.write(0x80 | length);
        } else if (length <= 65535) {
            frame.write(0x80 | 126);
            frame.write((length >> 8) & 0xFF);
            frame.write(length & 0xFF);
        } else {
            frame.write(0x80 | 127);
            for (int i = 7; i >= 0; i--) {
                frame.write((int) (((long) length >> (8 * i)) & 0xFF));
            }
        }
        frame.write(mask);
        for (int i = 0; i < payload.length; i++) {
            frame.write(payload[i] ^ mask[i % 4]);
        }
        output.write(frame.toByteArray());
        output.flush();
    }

    private static boolean supportsWebSocket(BridgeConfig config) {
        try {
            GatewayEndpoint.parse(config.baseUrl);
            return true;
        } catch (Throwable t) {
            logWebSocketFailure("outbox websocket URL unavailable: " + shortError(t));
            return false;
        }
    }

    private static Socket openGatewaySocket(String host, int port, boolean tls) throws Exception {
        Socket plain = new Socket();
        try {
            plain.connect(new InetSocketAddress(host, port), 5000);
            plain.setSoTimeout(5000);
            if (!tls) {
                return plain;
            }

            SSLSocketFactory factory = (SSLSocketFactory) SSLSocketFactory.getDefault();
            SSLSocket secure = (SSLSocket) factory.createSocket(plain, host, port, true);
            secure.startHandshake();
            if (!HttpsURLConnection.getDefaultHostnameVerifier().verify(host, secure.getSession())) {
                throw new SSLHandshakeException("TLS hostname verification failed for " + host);
            }
            return secure;
        } catch (Throwable t) {
            try {
                plain.close();
            } catch (IOException ignored) {
            }
            throw t;
        }
    }

    private static String urlEncode(String value) {
        if (value == null) {
            return "";
        }
        StringBuilder out = new StringBuilder(value.length() + 16);
        for (int i = 0; i < value.length(); i++) {
            char ch = value.charAt(i);
            if ((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.' || ch == '~') {
                out.append(ch);
            } else {
                byte[] bytes = String.valueOf(ch).getBytes(StandardCharsets.UTF_8);
                for (byte b : bytes) {
                    out.append('%');
                    int v = b & 0xFF;
                    char high = Character.toUpperCase(Character.forDigit((v >> 4) & 0xF, 16));
                    char low = Character.toUpperCase(Character.forDigit(v & 0xF, 16));
                    out.append(high).append(low);
                }
            }
        }
        return out.toString();
    }

    private static void logWebSocketFailure(String message) {
        long now = System.currentTimeMillis();
        if (now - LAST_WEBSOCKET_FAIL_LOG_AT < 30000L) {
            return;
        }
        LAST_WEBSOCKET_FAIL_LOG_AT = now;
        log(message);
    }

    private static SendResult sendText(ClassLoader classLoader, String wxid, String text, final RuntimeAccount account) {
        final ClassLoader targetClassLoader = classLoader;
        final String targetWxid = wxid;
        final String targetText = text;
        try {
            final PreparedTextSend prepared = callOnMainThread(new Callable<PreparedTextSend>() {
                @Override
                public PreparedTextSend call() {
                    if (!isCurrentAccount(account)) {
                        return PreparedTextSend.completed(SendResult.failed("WeChat account changed before send"));
                    }
                    return prepareTextSendOnWeChatThread(targetClassLoader, targetWxid, targetText);
                }
            });
            if (prepared.result != null) {
                return prepared.result;
            }

            final int[] attempts = new int[]{0};
            boolean accepted = QueueSubmissionRetrier.awaitAccepted(
                    new QueueSubmissionRetrier.Attempt() {
                        @Override
                        public boolean submit() throws Exception {
                            attempts[0]++;
                            final Object request = prepared.builderRequest;
                            boolean queued = callOnMainThread(new Callable<Boolean>() {
                                @Override
                                public Boolean call() throws Exception {
                                    if (!isCurrentAccount(account)) {
                                        throw new IllegalStateException("WeChat account changed before queue submission");
                                    }
                                    return executeSendBuilderRequest(request);
                                }
                            });
                            if (!queued) {
                                log("w11.r1 queue busy; keep same request wxid=" + targetWxid
                                        + " msgType=" + prepared.msgType
                                        + " msgId=" + prepared.chatRecordId
                                        + " attempt=" + attempts[0] + "/" + SEND_QUEUE_MAX_ATTEMPTS);
                            }
                            return queued;
                        }
                    },
                    new QueueSubmissionRetrier.Sleeper() {
                        @Override
                        public void sleep(long delayMillis) throws InterruptedException {
                            Thread.sleep(delayMillis);
                        }
                    },
                    SEND_QUEUE_MAX_ATTEMPTS,
                    SEND_QUEUE_RETRY_DELAY_MS);
            if (!accepted) {
                LocalMessageConfirmation.Result confirmation = confirmLocalMessage(prepared.chatRecordId, account);
                if (confirmation == LocalMessageConfirmation.Result.SENT) {
                    log("sendText confirmed by local message status wxid=" + targetWxid
                            + " msgType=" + prepared.msgType
                            + " msgId=" + prepared.chatRecordId);
                    return SendResult.sent(prepared.chatRecordId);
                }
                if (confirmation == LocalMessageConfirmation.Result.FAILED) {
                    return SendResult.failed(prepared.chatRecordId,
                            "WeChat local message marked failed; local msg id=" + prepared.chatRecordId);
                }
                return SendResult.failed(prepared.chatRecordId,
                        "WeChat send builder queue stayed busy after "
                                + SEND_QUEUE_MAX_ATTEMPTS + " attempts and local message did not reach a terminal status; local msg id="
                                + prepared.chatRecordId);
            }
            log("sendText queued via w11.r1 builder wxid=" + targetWxid
                    + " msgType=" + prepared.msgType
                    + " msgId=" + prepared.chatRecordId
                    + " attempts=" + attempts[0]);
            return SendResult.sent(prepared.chatRecordId);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            return SendResult.failed("WeChat send interrupted while waiting for queue");
        } catch (Throwable t) {
            return SendResult.failed("WeChat send failed on main thread: " + shortError(t));
        }
    }

    private static LocalMessageConfirmation.Result confirmLocalMessage(final long chatRecordId, final RuntimeAccount account) throws Exception {
        if (chatRecordId <= 0L) {
            return LocalMessageConfirmation.Result.TIMEOUT;
        }
        return LocalMessageConfirmation.awaitTerminal(
                new LocalMessageConfirmation.StatusReader() {
                    @Override
                    public int readStatus() throws Exception {
                        return readLocalMessageStatus(chatRecordId, account);
                    }
                },
                new LocalMessageConfirmation.Sleeper() {
                    @Override
                    public void sleep(long delayMillis) throws InterruptedException {
                        Thread.sleep(delayMillis);
                    }
                },
                SEND_STATUS_MAX_CHECKS,
                SEND_QUEUE_RETRY_DELAY_MS);
    }

    private static int readLocalMessageStatus(long chatRecordId, RuntimeAccount account) throws Exception {
        Object db = findAccountDatabase(account, false);
        if (db == null) {
            return LocalMessageConfirmation.STATUS_UNKNOWN;
        }
        Object cursor = rawQuery(
                db,
                "SELECT status FROM message WHERE msgId = ? LIMIT 1",
                new String[]{String.valueOf(chatRecordId)});
        if (cursor == null) {
            return LocalMessageConfirmation.STATUS_UNKNOWN;
        }
        try {
            Method moveToFirst = findNoArgMethod(cursor.getClass(), "moveToFirst");
            if (!Boolean.TRUE.equals(moveToFirst.invoke(cursor))) {
                return LocalMessageConfirmation.STATUS_UNKNOWN;
            }
            return intColumn(cursor, 0);
        } finally {
            closeQuietly(cursor);
        }
    }

    private static PreparedTextSend prepareTextSendOnWeChatThread(ClassLoader classLoader, String wxid, String text) {
        classLoader = runtimeClassLoader(classLoader);
        if (classLoader == null) {
            return PreparedTextSend.completed(SendResult.failed("WeChat classLoader is not available"));
        }
        if (isBlank(wxid) || isBlank(text)) {
            return PreparedTextSend.completed(SendResult.failed("wxid and text are required"));
        }

        int msgType = resolveMessageType(classLoader, wxid);
        Throwable builderUnavailable = null;
        Throwable directUnavailable = null;
        Throwable eventUnavailable = null;
        try {
            PreparedBuilderSend prepared = prepareSendBuilder(classLoader, wxid, text, msgType);
            return PreparedTextSend.builder(prepared.request, prepared.chatRecordId, msgType);
        } catch (ClassNotFoundException | NoSuchMethodException e) {
            builderUnavailable = e;
            log("w11.r1 builder path unavailable, trying dk5.s5.fj: " + shortError(e));
        } catch (Throwable t) {
            return PreparedTextSend.completed(
                    SendResult.failed("WeChat send failed via w11.r1 builder: " + shortError(t)));
        }

        try {
            long msgId = sendViaNetScene(classLoader, wxid, text, msgType);
            log("sendText sent via w11.r0 NetScene wxid=" + wxid + " msgType=" + msgType + " msgId=" + msgId);
            return PreparedTextSend.completed(SendResult.sent(msgId));
        } catch (ClassNotFoundException | NoSuchMethodException e) {
            directUnavailable = e;
            log("w11.r0 NetScene path unavailable, trying dk5.s5.fj: " + shortError(e));
        } catch (Throwable t) {
            directUnavailable = t;
            log("w11.r0 NetScene send failed, trying dk5.s5.fj: " + shortError(t));
        }

        try {
            boolean published = sendViaSendMsgEvent(classLoader, wxid, text, msgType);
            if (!published) {
                throw new IllegalStateException("SendMsgEvent had no listener");
            }
            log("sendText published SendMsgEvent wxid=" + wxid + " msgType=" + msgType);
            return PreparedTextSend.completed(SendResult.sent(0L));
        } catch (ClassNotFoundException | NoSuchMethodException e) {
            eventUnavailable = e;
            log("SendMsgEvent path unavailable, trying dk5.s5.fj: " + shortError(e));
        } catch (Throwable t) {
            eventUnavailable = t;
            log("SendMsgEvent send failed, trying dk5.s5.fj: " + shortError(t));
        }

        try {
            sendViaSendMsgMgr(classLoader, wxid, text, msgType);
            log("sendText sent via dk5.s5.fj wxid=" + wxid + " msgType=" + msgType);
            return PreparedTextSend.completed(SendResult.sent(0L));
        } catch (Throwable t) {
            return PreparedTextSend.completed(
                    SendResult.failed("WeChat send failed via dk5.s5.fj fallback: "
                            + shortError(t)
                            + "; event unavailable: " + shortError(eventUnavailable)
                            + "; direct unavailable: " + shortError(directUnavailable)
                            + "; builder unavailable: " + shortError(builderUnavailable)));
        }
    }

    private static boolean sendViaSendMsgEvent(ClassLoader classLoader, String wxid, String text, int msgType) throws Exception {
        Object event = findClass(classLoader, "com.tencent.mm.autogen.events.SendMsgEvent")
                .getDeclaredConstructor()
                .newInstance();
        Field payloadField = findFieldAny(event.getClass(), "f71992g", "g");
        Object payload = payloadField.get(event);
        setObjectField(payload, wxid, "f7337a", "a");
        setObjectField(payload, text, "f7338b", "b");
        setIntFieldAny(payload, msgType, "f7339c", "c");
        setIntFieldAny(payload, 0, "f7340d", "d");
        Object result = findNoArgMethod(event.getClass(), "e").invoke(event);
        return result instanceof Boolean && (Boolean) result;
    }

    private static <T> T callOnMainThread(Callable<T> callable) throws Exception {
        if (Looper.myLooper() == Looper.getMainLooper()) {
            return callable.call();
        }
        FutureTask<T> task = new FutureTask<>(callable);
        new Handler(Looper.getMainLooper()).post(task);
        return task.get();
    }

    private static long sendViaNetScene(ClassLoader classLoader, String wxid, String text, int msgType) throws Exception {
        Class<?> netSceneClass = resolveClass(classLoader, NETSCENE_NAMES);
        Object scene = newNetScene(netSceneClass, wxid, text, msgType);
        long msgId = getLongField(scene, "f459357f", "f");
        if (msgId == -1L) {
            throw new IllegalStateException("NetScene inserted local msg failed");
        }

        Class<?> runCgi = findClass(classLoader, "com.tencent.mm.modelbase.z2");
        Object ready = findNoArgMethod(runCgi, "c").invoke(null);
        if (ready instanceof Boolean && !((Boolean) ready)) {
            throw new IllegalStateException("NetSceneQueue is not ready");
        }

        Method enqueue = findMethod(runCgi, "b", findClass(classLoader, "com.tencent.mm.modelbase.m1"));
        enqueue.invoke(null, scene);
        return msgId;
    }

    /**
     * Build the text NetScene. WeChat 8.0.78 appended a trailing String to the
     * constructor, so both shapes are attempted.
     */
    private static Object newNetScene(Class<?> netSceneClass, String wxid, String text, int msgType) throws Exception {
        try {
            return findConstructor(netSceneClass, String.class, String.class, int.class, int.class, long.class)
                    .newInstance(wxid, text, msgType, 4, 0L);
        } catch (NoSuchMethodException ignored) {
            return findConstructor(netSceneClass, String.class, String.class, int.class, int.class,
                    long.class, String.class).newInstance(wxid, text, msgType, 4, 0L, "");
        }
    }

    private static void sendViaSendMsgMgr(ClassLoader classLoader, String wxid, String text, int msgType) throws Exception {
        Class<?> accessorClass = resolveClass(classLoader, SENDMGR_ACCESSOR_NAMES);
        Method accessor = findNoArgMethod(accessorClass, "a");
        Object service = accessor.invoke(null);
        if (service == null) {
            throw new IllegalStateException("SendMsgMgr accessor returned null");
        }
        Method send = findMethod(service.getClass(), "fj", String.class, String.class, int.class, int.class);
        send.invoke(service, wxid, text, msgType, 0);
    }

    private static PreparedBuilderSend prepareSendBuilder(ClassLoader classLoader, String wxid, String text, int msgType) throws Exception {
        ensureSendBuilderFactory(classLoader);
        Class<?> builderFactory = resolveClass(classLoader, BUILDER_FACTORY_NAMES, "f459386a", "a");
        Method create = findMethod(builderFactory, "a", String.class);
        Object builder = create.invoke(null, wxid);
        if (builder == null) {
            throw new IllegalStateException("send builder factory returned null");
        }

        findMethod(builder.getClass(), "g", String.class).invoke(builder, wxid);
        findMethod(builder.getClass(), "e", String.class).invoke(builder, text);
        findMethodAny(builder.getClass(), new String[]{"h", "i"}, int.class).invoke(builder, msgType);
        setForwardInfo(classLoader, builder);
        setOptionalIntField(builder, 0, "f459371f", "f");
        setOptionalIntField(builder, 4, "f459374i", "i");

        Object request = findNoArgMethod(builder.getClass(), "a").invoke(builder);
        if (request == null) {
            throw new IllegalStateException("send builder produced no request");
        }
        long chatRecordId = getOptionalLongField(request, "f459336b", "b");
        return new PreparedBuilderSend(request, chatRecordId);
    }

    private static boolean executeSendBuilderRequest(Object request) throws Exception {
        Object result = findNoArgMethod(request.getClass(), "a").invoke(request);
        return !(result instanceof Boolean) || (Boolean) result;
    }

    private static void ensureSendBuilderFactory(ClassLoader classLoader) throws Exception {
        Class<?> builderFactory = resolveClass(classLoader, BUILDER_FACTORY_NAMES, "f459386a", "a");
        Field factoryField = findFieldAny(builderFactory, "f459386a", "a");
        if (factoryField.get(null) != null) {
            return;
        }
        Object factory = newInstanceAny(resolveClass(classLoader, SESSION_FACTORY_NAMES));
        factoryField.set(null, factory);
        log("initialized send factory from session factory");
    }

    private static void setForwardInfo(ClassLoader classLoader, Object builder) {
        try {
            Object forwardInfo = resolveClass(classLoader, FORWARD_INFO_NAMES)
                    .getDeclaredConstructor().newInstance();
            findMethod(builder.getClass(), "f", forwardInfo.getClass()).invoke(builder, forwardInfo);
        } catch (Throwable t) {
            log("forward info setup skipped: " + shortError(t));
        }
    }

    private static int resolveMessageType(ClassLoader classLoader, String wxid) {
        try {
            Class<?> typeResolver = resolveClass(classLoader, TYPE_RESOLVER_NAMES);
            Object result = findMethod(typeResolver, "C", String.class).invoke(null, wxid);
            if (result instanceof Number) {
                int value = ((Number) result).intValue();
                return value > 0 ? value : 1;
            }
            if (result != null) {
                int value = Integer.parseInt(String.valueOf(result));
                return value > 0 ? value : 1;
            }
        } catch (Throwable t) {
            log("resolve message type failed, fallback to text type 1: " + shortError(t));
        }
        return 1;
    }

    private static Class<?> findClass(ClassLoader classLoader, String name) throws ClassNotFoundException {
        return Class.forName(name, false, classLoader);
    }

    /**
     * Resolve a WeChat internal class across builds.
     *
     * <p>WeChat renames its obfuscated packages on every release (w11.s1 became
     * v51.s1 in 8.0.78, fs.g became qs.g). A name can even be reused for a
     * different class, so candidates are validated by the fields they must
     * declare before they are accepted.
     */
    private static Class<?> resolveClass(ClassLoader classLoader, String[] names, String... requiredFields) throws Exception {
        Throwable last = null;
        for (String name : names) {
            try {
                Class<?> cls = findClass(classLoader, name);
                if (requiredFields == null || requiredFields.length == 0) {
                    return cls;
                }
                for (String field : requiredFields) {
                    try {
                        findField(cls, field);
                        return cls;
                    } catch (NoSuchFieldException ignored) {
                        // try the next required field of this candidate
                    }
                }
            } catch (Throwable t) {
                last = t;
            }
        }
        throw new ClassNotFoundException("none of " + joinNames(names) + " resolved"
                + (last == null ? "" : " (" + shortError(last) + ")"));
    }

    /**
     * First enum constant of a class that may live under several names.
     *
     * <p>A name can be reused by an unrelated, non-enum class on a newer WeChat
     * build (com.tencent.mm.app.q0 is one), so candidates that are not enums are
     * skipped instead of selected.
     */
    private static Object enumConstantAny(ClassLoader classLoader, String[] names, String preferred) throws Exception {
        Throwable last = null;
        for (String name : names) {
            try {
                Class<?> cls = findClass(classLoader, name);
                Object[] constants = cls.getEnumConstants();
                if (constants == null || constants.length == 0) {
                    continue;
                }
                return enumConstant(cls, preferred);
            } catch (Throwable t) {
                last = t;
            }
        }
        throw new ClassNotFoundException("no enum among " + joinNames(names)
                + (last == null ? "" : " (" + shortError(last) + ")"));
    }

    private static Object enumConstant(Class<?> enumClass, String name) throws Exception {
        Object[] constants = enumClass.getEnumConstants();
        if (constants != null && constants.length > 0) {
            for (Object constant : constants) {
                if (name.equals(String.valueOf(constant))) {
                    return constant;
                }
            }
            return constants[0];
        }
        return findFieldAny(enumClass, name).get(null);
    }

    /** Static field whose declared type is {@code type} or a subtype of it. */
    private static Object staticFieldOfType(Class<?> cls, Class<?> type) {
        Class<?> current = cls;
        while (current != null) {
            for (Field field : current.getDeclaredFields()) {
                if (!java.lang.reflect.Modifier.isStatic(field.getModifiers())
                        || !type.isAssignableFrom(field.getType())) {
                    continue;
                }
                try {
                    field.setAccessible(true);
                    Object value = field.get(null);
                    if (value != null) {
                        return value;
                    }
                } catch (Throwable ignored) {
                    // keep looking
                }
            }
            current = current.getSuperclass();
        }
        return null;
    }

    private static Object newInstanceAny(Class<?> cls) throws Exception {
        try {
            Constructor<?> ctor = cls.getDeclaredConstructor();
            ctor.setAccessible(true);
            return ctor.newInstance();
        } catch (NoSuchMethodException ignored) {
            Constructor<?>[] constructors = cls.getDeclaredConstructors();
            for (Constructor<?> ctor : constructors) {
                ctor.setAccessible(true);
                try {
                    Class<?>[] types = ctor.getParameterTypes();
                    Object[] args = new Object[types.length];
                    for (int i = 0; i < types.length; i++) {
                        args[i] = defaultValue(types[i]);
                    }
                    return ctor.newInstance(args);
                } catch (Throwable t) {
                    log("constructor " + cls.getName() + "(" + ctor.getParameterTypes().length + ") failed: " + shortError(t));
                }
            }
            throw new NoSuchMethodException(cls.getName() + " constructors=" + describeConstructors(constructors));
        }
    }

    private static Object defaultValue(Class<?> type) {
        if (!type.isPrimitive()) {
            return null;
        }
        if (type == boolean.class) {
            return false;
        }
        if (type == byte.class) {
            return (byte) 0;
        }
        if (type == short.class) {
            return (short) 0;
        }
        if (type == int.class) {
            return 0;
        }
        if (type == long.class) {
            return 0L;
        }
        if (type == float.class) {
            return 0F;
        }
        if (type == double.class) {
            return 0D;
        }
        if (type == char.class) {
            return (char) 0;
        }
        return null;
    }

    private static Method findNoArgMethod(Class<?> cls, String name) throws NoSuchMethodException {
        return findMethod(cls, name);
    }

    private static Method findMethod(Class<?> cls, String name, Class<?>... parameterTypes) throws NoSuchMethodException {
        Class<?> current = cls;
        while (current != null) {
            try {
                Method method = current.getDeclaredMethod(name, parameterTypes);
                method.setAccessible(true);
                return method;
            } catch (NoSuchMethodException ignored) {
                current = current.getSuperclass();
            }
        }
        Method method = cls.getMethod(name, parameterTypes);
        method.setAccessible(true);
        return method;
    }

    /** First method that exists under any of the given names (renames across builds). */
    private static Method findMethodAny(Class<?> cls, String[] names, Class<?>... parameterTypes)
            throws NoSuchMethodException {
        NoSuchMethodException last = null;
        for (String name : names) {
            try {
                return findMethod(cls, name, parameterTypes);
            } catch (NoSuchMethodException e) {
                last = e;
            }
        }
        throw last == null ? new NoSuchMethodException(joinNames(names)) : last;
    }

    private static Constructor<?> findConstructor(Class<?> cls, Class<?>... parameterTypes) throws NoSuchMethodException {
        Constructor<?> ctor = cls.getDeclaredConstructor(parameterTypes);
        ctor.setAccessible(true);
        return ctor;
    }

    private static void setIntField(Object target, String name, int value) throws Exception {
        Field field = findField(target.getClass(), name);
        field.setInt(target, value);
    }

    private static void setOptionalIntField(Object target, int value, String... names) {
        try {
            Field field = findFieldAny(target.getClass(), names);
            field.setInt(target, value);
        } catch (NoSuchFieldException e) {
            log("optional fields " + joinNames(names) + " not found on " + target.getClass().getName());
        } catch (Throwable t) {
            log("optional fields " + joinNames(names) + " set failed: " + shortError(t));
        }
    }

    private static void setIntFieldAny(Object target, int value, String... names) throws Exception {
        Field field = findFieldAny(target.getClass(), names);
        field.setInt(target, value);
    }

    private static void setObjectField(Object target, Object value, String... names) throws Exception {
        Field field = findFieldAny(target.getClass(), names);
        field.set(target, value);
    }

    private static Field findFieldAny(Class<?> cls, String... names) throws NoSuchFieldException {
        NoSuchFieldException last = null;
        for (String name : names) {
            try {
                return findField(cls, name);
            } catch (NoSuchFieldException e) {
                last = e;
            }
        }
        throw last == null ? new NoSuchFieldException("") : last;
    }

    private static long getLongField(Object target, String... names) throws Exception {
        Field field = findFieldAny(target.getClass(), names);
        Object value = field.get(target);
        if (value instanceof Number) {
            return ((Number) value).longValue();
        }
        return Long.parseLong(String.valueOf(value));
    }

    private static long getOptionalLongField(Object target, String... names) {
        try {
            return getLongField(target, names);
        } catch (Throwable t) {
            log("optional long fields " + joinNames(names) + " read failed: " + shortError(t));
            return 0L;
        }
    }

    private static final class PreparedBuilderSend {
        private final Object request;
        private final long chatRecordId;

        private PreparedBuilderSend(Object request, long chatRecordId) {
            this.request = request;
            this.chatRecordId = chatRecordId;
        }
    }

    private static final class PreparedTextSend {
        private final SendResult result;
        private final Object builderRequest;
        private final long chatRecordId;
        private final int msgType;

        private PreparedTextSend(SendResult result, Object builderRequest, long chatRecordId, int msgType) {
            this.result = result;
            this.builderRequest = builderRequest;
            this.chatRecordId = chatRecordId;
            this.msgType = msgType;
        }

        private static PreparedTextSend completed(SendResult result) {
            return new PreparedTextSend(result, null, 0L, 0);
        }

        private static PreparedTextSend builder(Object request, long chatRecordId, int msgType) {
            return new PreparedTextSend(null, request, chatRecordId, msgType);
        }
    }

    private static String joinNames(String... names) {
        StringBuilder out = new StringBuilder();
        for (String name : names) {
            if (out.length() > 0) {
                out.append("/");
            }
            out.append(name);
        }
        return out.toString();
    }

    private static String describeConstructors(Constructor<?>[] constructors) {
        if (constructors == null || constructors.length == 0) {
            return "[]";
        }
        StringBuilder out = new StringBuilder("[");
        for (int i = 0; i < constructors.length; i++) {
            if (i > 0) {
                out.append(", ");
            }
            Class<?>[] types = constructors[i].getParameterTypes();
            out.append("(");
            for (int j = 0; j < types.length; j++) {
                if (j > 0) {
                    out.append(",");
                }
                out.append(types[j].getName());
            }
            out.append(")");
        }
        out.append("]");
        return out.toString();
    }

    private static Field findField(Class<?> cls, String name) throws NoSuchFieldException {
        Class<?> current = cls;
        while (current != null) {
            try {
                Field field = current.getDeclaredField(name);
                field.setAccessible(true);
                return field;
            } catch (NoSuchFieldException ignored) {
                current = current.getSuperclass();
            }
        }
        throw new NoSuchFieldException(name);
    }

    private static String postJson(BridgeConfig config, String path, String bodyJson) throws Exception {
        GatewayEndpoint endpoint = GatewayEndpoint.parse(config.baseUrl);
        if (!endpoint.isTls()) {
            return postJsonSocket(config, path, bodyJson);
        }
        try {
            return postJsonOnce(config, path, bodyJson);
        } catch (IOException first) {
            log("postJson retry after io error: " + shortError(first));
            System.setProperty("http.keepAlive", "false");
            return postJsonOnce(config, path, bodyJson);
        }
    }

    private static String postJsonSocket(BridgeConfig config, String path, String bodyJson) throws Exception {
        GatewayEndpoint endpoint = GatewayEndpoint.parse(config.baseUrl);
        URL url = endpoint.resolve(path);
        String requestPath = url.getFile();
        if (isBlank(requestPath)) {
            requestPath = "/";
        }
        int port = endpoint.port();
        String host = endpoint.host();
        String hostHeader = endpoint.hostHeader();
        byte[] body = bodyJson.getBytes(StandardCharsets.UTF_8);
        log("postJsonSocket path=" + path + " host=" + hostHeader + " bodyBytes=" + body.length);

        StringBuilder headers = new StringBuilder();
        headers.append("POST ").append(requestPath).append(" HTTP/1.1\r\n");
        headers.append("Host: ").append(hostHeader).append("\r\n");
        headers.append("User-Agent: WechatObservatoryModule/0.1\r\n");
        headers.append("Accept: application/json\r\n");
        headers.append("Content-Type: application/json; charset=utf-8\r\n");
        headers.append("Content-Length: ").append(body.length).append("\r\n");
        headers.append("Connection: close\r\n\r\n");

        ByteArrayOutputStream response = new ByteArrayOutputStream();
        try (Socket socket = new Socket()) {
            socket.connect(new InetSocketAddress(host, port), 5000);
            socket.setSoTimeout(5000);
            OutputStream out = socket.getOutputStream();
            out.write(headers.toString().getBytes(StandardCharsets.ISO_8859_1));
            out.write(body);
            out.flush();
            socket.shutdownOutput();

            InputStream input = socket.getInputStream();
            byte[] buffer = new byte[4096];
            int read;
            while ((read = input.read(buffer)) != -1) {
                response.write(buffer, 0, read);
            }
        }

        byte[] responseBytes = response.toByteArray();
        if (responseBytes.length == 0) {
            throw new IOException("bridge returned empty socket response");
        }
        String responseText = new String(responseBytes, StandardCharsets.ISO_8859_1);
        int headerEnd = responseText.indexOf("\r\n\r\n");
        if (headerEnd < 0) {
            throw new IOException("bridge returned malformed socket response");
        }
        int statusEnd = responseText.indexOf("\r\n");
        String statusLine = statusEnd < 0 ? responseText : responseText.substring(0, statusEnd);
        String[] statusParts = statusLine.split(" ");
        int status = statusParts.length >= 2 ? Integer.parseInt(statusParts[1]) : 0;
        byte[] bodyBytes = new byte[responseBytes.length - headerEnd - 4];
        System.arraycopy(responseBytes, headerEnd + 4, bodyBytes, 0, bodyBytes.length);

        String headersText = responseText.substring(0, headerEnd).toLowerCase(Locale.US);
        String responseBody = headersText.contains("transfer-encoding: chunked")
                ? decodeChunkedBody(bodyBytes)
                : new String(bodyBytes, StandardCharsets.UTF_8);
        if (status < 200 || status >= 300) {
            noteConflictStatus(path, status);
            throw new IllegalStateException("bridge returned HTTP " + status + ": " + responseBody);
        }
        return responseBody;
    }

    private static String decodeChunkedBody(byte[] bodyBytes) throws Exception {
        ByteArrayOutputStream decoded = new ByteArrayOutputStream();
        int offset = 0;
        while (offset < bodyBytes.length) {
            int lineEnd = indexOfCrlf(bodyBytes, offset);
            if (lineEnd < 0) {
                break;
            }
            String sizeLine = new String(bodyBytes, offset, lineEnd - offset, StandardCharsets.ISO_8859_1).trim();
            int semicolon = sizeLine.indexOf(';');
            if (semicolon >= 0) {
                sizeLine = sizeLine.substring(0, semicolon);
            }
            int chunkSize = Integer.parseInt(sizeLine, 16);
            offset = lineEnd + 2;
            if (chunkSize == 0) {
                break;
            }
            if (offset + chunkSize > bodyBytes.length) {
                throw new IOException("truncated chunked response");
            }
            decoded.write(bodyBytes, offset, chunkSize);
            offset += chunkSize + 2;
        }
        return new String(decoded.toByteArray(), StandardCharsets.UTF_8);
    }

    private static int indexOfCrlf(byte[] bytes, int start) {
        for (int i = start; i + 1 < bytes.length; i++) {
            if (bytes[i] == '\r' && bytes[i + 1] == '\n') {
                return i;
            }
        }
        return -1;
    }

    private static String postJsonOnce(BridgeConfig config, String path, String bodyJson) throws Exception {
        URL url = GatewayEndpoint.parse(config.baseUrl).resolve(path);
        HttpURLConnection connection = (HttpURLConnection) url.openConnection();
        connection.setConnectTimeout(5000);
        connection.setReadTimeout(5000);
        connection.setRequestMethod("POST");
        if ("/module/outbox/ack".equals(path)) connection.setInstanceFollowRedirects(false);
        connection.setDoOutput(true);
        connection.setRequestProperty("Content-Type", "application/json; charset=utf-8");
        connection.setRequestProperty("Connection", "close");

        byte[] body = bodyJson.getBytes(StandardCharsets.UTF_8);
        connection.setFixedLengthStreamingMode(body.length);
        try (OutputStream out = connection.getOutputStream()) {
            out.write(body);
        }

        int status = connection.getResponseCode();
        String response = readResponse(status >= 200 && status < 300 ? connection.getInputStream() : connection.getErrorStream());
        connection.disconnect();
        if (status < 200 || status >= 300) {
            noteConflictStatus(path, status);
            throw new IllegalStateException("bridge returned HTTP " + status + ": " + response);
        }
        return response;
    }

    private static String readResponse(InputStream input) throws Exception {
        if (input == null) {
            return "";
        }
        StringBuilder out = new StringBuilder();
        try (BufferedReader reader = new BufferedReader(new InputStreamReader(input, StandardCharsets.UTF_8))) {
            String line;
            while ((line = reader.readLine()) != null) {
                out.append(line);
            }
        }
        return out.toString();
    }

    private static String stringArg(Object[] args, int index) {
        if (args == null || args.length <= index || args[index] == null) {
            return "";
        }
        return String.valueOf(args[index]);
    }

    private static long normalizeCreateTime(Long createTime) {
        return normalizeCreateTime(createTime == null ? 0L : createTime.longValue());
    }

    private static long normalizeCreateTime(long createTime) {
        if (createTime <= 0) {
            return System.currentTimeMillis() / 1000L;
        }
        return createTime > 10_000_000_000L ? createTime / 1000L : createTime;
    }

    private static boolean allowsHistoricalMessage(BridgeConfig config, long msgId, long createTimeSeconds, boolean ordered) {
        if (config.runtimeAccount.replayGuard.allowsRow(msgId, createTimeSeconds, System.currentTimeMillis(),
                config.staleMessageGraceMs, config.staleMessageReplayLimit, ordered)) {
            return true;
        }
        if (!config.runtimeAccount.replayLimitLogged) {
            config.runtimeAccount.replayLimitLogged = true;
            log("stale message replay limit reached; skipping additional historical inserts limit="
                    + config.staleMessageReplayLimit);
        }
        return false;
    }

    private static void log(String message) {
        BridgeLogger.log(message);
    }

    // --- Diagnostics upload (additive; never changes worker behaviour) ---

    private static void reportDiagnostic(final BridgeConfig config, String stage, String message) {
        try {
            if (config == null || !config.enabled || isBlank(config.baseUrl)) {
                return;
            }
            cc.wechat.observatory.gateway.DiagnosticsReporter.Report report =
                    new cc.wechat.observatory.gateway.DiagnosticsReporter.Report();
            report.apiKey = config.apiKey;
            report.device = config.device;
            report.wxid = config.selfWxid;
            report.stage = stage;
            report.message = message;
            report.moduleVersion = BuildConfig.VERSION_NAME + "/" + BuildConfig.VERSION_CODE;
            report.wechatVersion = wechatVersion();
            report.android = "Android " + android.os.Build.VERSION.RELEASE + " sdk=" + android.os.Build.VERSION.SDK_INT
                    + " " + android.os.Build.MANUFACTURER + " " + android.os.Build.MODEL;
            DIAGNOSTICS.report(new cc.wechat.observatory.gateway.DiagnosticsReporter.Transport() {
                @Override
                public void post(String path, String body) throws Exception {
                    postJson(config, path, body);
                }
            }, report, System.currentTimeMillis());
        } catch (Throwable ignored) {
            // Diagnostics must never affect the module.
        }
    }

    private static void reportStartupOnce(BridgeConfig config) {
        if (STARTUP_REPORTED.compareAndSet(false, true)) {
            reportDiagnostic(config, "startup", isBlank(LAST_CAPABILITY_REPORT) ? "module started" : LAST_CAPABILITY_REPORT);
        }
    }

    /** The WCDB hook failing means no worker ever starts, so report it from its own thread. */
    private static void reportHookFailureLater(final String message) {
        try {
            Thread thread = new Thread(new Runnable() {
                @Override
                public void run() {
                    if (!sleepOnce(20000L)) {
                        return;
                    }
                    reportDiagnostic(BridgeConfig.load(bridgeContext()), "hook", message);
                }
            }, "wechat-observatory-hook-report");
            thread.setDaemon(true);
            thread.start();
        } catch (Throwable ignored) {
            // Diagnostics must never affect the module.
        }
    }

    private static void noteOutboxStage(String stage) {
        LAST_OUTBOX_STAGE = stage;
        LAST_OUTBOX_PROGRESS_AT = System.currentTimeMillis();
    }

    /**
     * Replies stop silently when WeChat's send stack never becomes ready or a
     * delivery stage hangs, so report both from an independent thread.
     */
    private static void startOutboxWatchdog() {
        if (!OUTBOX_WATCHDOG_STARTED.compareAndSet(false, true)) {
            return;
        }
        Thread thread = new Thread(new Runnable() {
            @Override
            public void run() {
                while (true) {
                    if (!sleepOnce(OUTBOX_QUIET_REPORT_MS)) {
                        return;
                    }
                    try {
                        if (!WECHAT_READY) {
                            reportDiagnostic(BridgeConfig.load(bridgeContext()), "ready",
                                    "WeChat send stack is not ready: " + LAST_READY_STATE);
                        }
                        long stale = System.currentTimeMillis() - LAST_OUTBOX_PROGRESS_AT;
                        if (stale > OUTBOX_STALL_REPORT_MS) {
                            reportDiagnostic(BridgeConfig.load(bridgeContext()), "outbox-stalled",
                                    "reply delivery stalled at stage=" + LAST_OUTBOX_STAGE);
                        }
                    } catch (Throwable ignored) {
                        // Diagnostics must never affect the module.
                    }
                }
            }
        }, "wechat-observatory-outbox-watchdog");
        thread.setDaemon(true);
        thread.start();
    }

}
