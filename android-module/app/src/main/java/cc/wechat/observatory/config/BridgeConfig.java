package cc.wechat.observatory.config;

import android.content.Context;
import android.database.Cursor;
import android.net.Uri;
import android.os.Environment;
import android.content.SharedPreferences;

import java.io.File;
import java.io.FileInputStream;
import java.lang.reflect.Method;
import java.util.Locale;
import java.util.Properties;
import java.util.Map;

import cc.wechat.observatory.gateway.GatewayEndpoint;
import cc.wechat.observatory.util.BridgeLogger;
import cc.wechat.observatory.util.Strings;
import cc.wechat.observatory.wechat.RuntimeAccount;
import cc.wechat.observatory.wechat.HookTargets;
import cc.wechat.observatory.wechat.WeChatScope;
import de.robv.android.xposed.XSharedPreferences;

public final class BridgeConfig {
    public static final int DEFAULT_CONTACT_SYNC_LIMIT = 10000;
    public static final long DEFAULT_STALE_MESSAGE_GRACE_MS = 15L * 60L * 1000L;
    public static final int DEFAULT_STALE_MESSAGE_REPLAY_LIMIT = 500;
    public static final long DEFAULT_SCREEN_OFF_MIN_DELAY_MS = 15000L;
    public static final long MIN_SCREEN_OFF_MIN_DELAY_MS = 1000L;
    public static final long MAX_SCREEN_OFF_MIN_DELAY_MS = 60000L;

    private static final String CONFIG_PROVIDER_URI = "content://cc.wechat.observatory.config/config";
    private static final String MODULE_PACKAGE = "cc.wechat.observatory";
    private static final String PREFS_NAME = "bridge_config";
    private static final String LOCAL_TMP_CONFIG = "/data/local/tmp/wechat-observatory/config.properties";
    private static volatile long lastConfigLogAt = 0L;
    private static volatile long lastProviderConfigLogAt = 0L;

    public boolean enabled;
    public String baseUrl;
    public String device;
    public String selfWxid;
    public String apiKey;
    public String nickname;
    /** Filled only from the current WeChat kernel, never from saved operator settings. */
    public RuntimeAccount runtimeAccount;
    public long pollIntervalMs;
    public int pollLimit;
    public boolean outboxWebSocketEnabled;
    /**
     * How slowly an idle, screen-off phone may check the outbox. A duty phone
     * that answers WeChat commands must keep this low; the default matches the
     * historical 15 s floor that kept the radio quiet.
     */
    public long screenOffMinDelayMs;
    public long contactSyncIntervalMs;
    public int contactSyncLimit;
    public boolean includeChatrooms;
    public boolean mediaUploadEnabled;
    public long mediaUploadLimitBytes;
    public long staleMessageGraceMs;
    public int staleMessageReplayLimit;
    /** Which WeChat on this phone the module serves: main, clone or all. */
    public String wechatScope;
    /** True when this process is the WeChat instance the scope excludes. */
    public boolean scopeExcluded;
    public String signature;
    /**
     * Only the {@code hook_*} keys. Hook targets are resolved against the running
     * WeChat build, which is unknown while parsing properties.
     */
    private Properties hookOverrideProperties = new Properties();

    private BridgeConfig() {
    }

    public static BridgeConfig load(Context context) {
        Properties properties = readProperties(context);
        BridgeConfig config = fromProperties(properties);
        applyWeChatScope(config, android.os.Process.myUid());
        logConfigOnce(config, properties);
        return config;
    }

    /**
     * Turns the module off inside a WeChat instance the operator did not select.
     * Every worker, upload, registration and diagnostic path already stops when
     * {@code enabled} is false, so the unselected main WeChat or clone never
     * claims the device binding nor reports anything.
     */
    static void applyWeChatScope(BridgeConfig config, int uid) {
        if (config != null && config.enabled && !WeChatScope.serves(config.wechatScope, uid)) {
            config.enabled = false;
            config.scopeExcluded = true;
        }
    }

    static BridgeConfig fromProperties(Properties properties) {
        BridgeConfig config = new BridgeConfig();
        config.enabled = !"0".equals(setting(properties, "enabled", "1"));
        config.baseUrl = baseUrlSetting(properties);
        config.device = "";
        config.selfWxid = "";
        config.apiKey = setting(properties, "api_key", "");
        config.nickname = "";
        config.pollIntervalMs = longSetting(properties, "poll_interval_ms", 1000L);
        config.pollLimit = (int) longSetting(properties, "poll_limit", 20L);
        // HTTP polling re-reads the current wxid on every cycle and is more
        // tolerant of WeChat replacing its account database while running.
        config.outboxWebSocketEnabled = booleanSetting(properties, "outbox_websocket_enabled", false);
        config.screenOffMinDelayMs = clampLong(
                longSetting(properties, "screen_off_min_delay_ms", DEFAULT_SCREEN_OFF_MIN_DELAY_MS),
                MIN_SCREEN_OFF_MIN_DELAY_MS,
                MAX_SCREEN_OFF_MIN_DELAY_MS);        config.contactSyncIntervalMs = longSetting(properties, "contact_sync_interval_ms", 600000L);
        config.contactSyncLimit = (int) longSetting(properties, "contact_sync_limit", DEFAULT_CONTACT_SYNC_LIMIT);
        config.includeChatrooms = booleanSetting(properties, "contact_include_chatrooms", true);
        config.mediaUploadEnabled = booleanSetting(properties, "media_upload_enabled", false);
        config.mediaUploadLimitBytes = longSetting(properties, "media_upload_limit_bytes", 5L * 1024L * 1024L);
        config.staleMessageGraceMs = nonNegativeLongSetting(properties, "stale_message_grace_ms", DEFAULT_STALE_MESSAGE_GRACE_MS);
        config.staleMessageReplayLimit = nonNegativeIntSetting(properties, "stale_message_replay_limit", DEFAULT_STALE_MESSAGE_REPLAY_LIMIT);
        config.wechatScope = WeChatScope.normalize(setting(properties, WeChatScope.KEY, WeChatScope.MAIN));
        config.hookOverrideProperties = hookOverrideProperties(properties);
        config.signature = configSignature(properties);
        return config;
    }

    /**
     * Which WeChat internals to hook on the given build.
     *
     * <p>The bind value is the running {@code versionName/versionCode}. An override
     * that does not carry that exact bind is ignored, so a config written for
     * another WeChat release can never move a working hook onto a wrong class.
     */
    public HookTargets hookTargets(String runtimeBind) {
        return HookTargets.resolve(hookOverrideProperties, runtimeBind);
    }

    private static Properties hookOverrideProperties(Properties source) {
        Properties out = new Properties();
        if (source == null) {
            return out;
        }
        String bind = setting(source, HookTargets.KEY_BIND, "");
        if (!Strings.isBlank(bind)) {
            out.setProperty(HookTargets.KEY_BIND, bind);
        }
        for (String key : HookTargets.OVERRIDE_KEYS) {
            String value = setting(source, key, "");
            if (!Strings.isBlank(value)) {
                out.setProperty(key, value);
            }
        }
        return out;
    }

    private static Properties readProperties(Context context) {
        Properties localTmpProperties = readLocalTmpProperties();
        if (!localTmpProperties.isEmpty()) {
            return localTmpProperties;
        }

        Properties xposedProperties = readXposedPreferences();
        if (!xposedProperties.isEmpty()) {
            return xposedProperties;
        }

        Properties providerProperties = readProviderProperties(context);
        if (!providerProperties.isEmpty()) {
            return providerProperties;
        }

        Properties packagePreferences = readPackagePreferences(context);
        if (!packagePreferences.isEmpty()) {
            return packagePreferences;
        }

        Properties properties = new Properties();
        File root = Environment.getExternalStorageDirectory();
        File[] candidates = new File[]{
                new File(LOCAL_TMP_CONFIG),
                new File(root, "Android/media/cc.wechat.observatory/config.properties"),
                new File(root, "Download/wechat-observatory/config.properties")
        };
        for (File file : candidates) {
            if (!file.isFile()) {
                continue;
            }
            try {
                try (FileInputStream input = new FileInputStream(file)) {
                    properties.load(input);
                }
                return properties;
            } catch (Throwable t) {
                BridgeLogger.log("read config failed from " + file.getAbsolutePath() + ": " + t);
            }
        }
        return properties;
    }

    private static Properties readPackagePreferences(Context context) {
        Properties properties = new Properties();
        if (context == null) {
            return properties;
        }
        try {
            Context moduleContext = context.createPackageContext(
                    MODULE_PACKAGE,
                    Context.CONTEXT_IGNORE_SECURITY);
            SharedPreferences prefs = moduleContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE);
            Map<String, ?> all = prefs.getAll();
            if (all == null || all.isEmpty()) {
                return properties;
            }
            for (Map.Entry<String, ?> entry : all.entrySet()) {
                if (!Strings.isBlank(entry.getKey()) && entry.getValue() != null) {
                    properties.setProperty(entry.getKey(), String.valueOf(entry.getValue()));
                }
            }
            BridgeLogger.log("read config from package preferences keys=" + properties.size());
        } catch (Throwable t) {
            logProviderConfigOnce("read config from package preferences failed: " + Strings.shortError(t));
        }
        return properties;
    }

    private static Properties readLocalTmpProperties() {
        Properties properties = new Properties();
        File mirror = new File(LOCAL_TMP_CONFIG);
        if (!mirror.isFile()) {
            return properties;
        }
        try {
            try (FileInputStream input = new FileInputStream(mirror)) {
                properties.load(input);
            }
            if (!properties.isEmpty()) {
                BridgeLogger.log("read config from local tmp keys=" + properties.size());
            }
        } catch (Throwable t) {
            logProviderConfigOnce("read config from local tmp failed: " + Strings.shortError(t));
        }
        return properties;
    }

    private static Properties readXposedPreferences() {
        Properties properties = new Properties();
        try {
            XSharedPreferences prefs = new XSharedPreferences(MODULE_PACKAGE, PREFS_NAME);
            prefs.reload();
            Map<String, ?> all = prefs.getAll();
            if (all == null || all.isEmpty()) {
                return properties;
            }
            for (Map.Entry<String, ?> entry : all.entrySet()) {
                if (!Strings.isBlank(entry.getKey()) && entry.getValue() != null) {
                    properties.setProperty(entry.getKey(), String.valueOf(entry.getValue()));
                }
            }
            BridgeLogger.log("read config from xshared preferences keys=" + properties.size());
        } catch (Throwable t) {
            logProviderConfigOnce("read config from xshared preferences failed: " + Strings.shortError(t));
        }
        return properties;
    }

    private static Properties readProviderProperties(Context context) {
        Properties properties = new Properties();
        if (context == null) {
            logProviderConfigOnce("read config from provider skipped: no context");
            return properties;
        }
        Context moduleContext = moduleContext(context);
        if (moduleContext != null) {
            readProviderPropertiesFromContext(moduleContext, properties, "module");
        }
        if (!properties.isEmpty()) {
            return properties;
        }
        readProviderPropertiesFromContext(context, properties, "process");
        if (!properties.isEmpty()) {
            return properties;
        }
        Context systemContext = systemContext();
        if (systemContext != null && systemContext != context) {
            readProviderPropertiesFromContext(systemContext, properties, "system");
        }
        return properties;
    }

    private static Context moduleContext(Context context) {
        if (context == null) {
            return null;
        }
        try {
            return context.createPackageContext(MODULE_PACKAGE, Context.CONTEXT_IGNORE_SECURITY);
        } catch (Throwable t) {
            logProviderConfigOnce("create module context failed: " + Strings.shortError(t));
            return null;
        }
    }

    private static void readProviderPropertiesFromContext(Context context, Properties properties, String source) {
        if (context == null || properties == null) {
            return;
        }
        Cursor cursor = null;
        try {
            cursor = context.getContentResolver().query(
                    Uri.parse(CONFIG_PROVIDER_URI),
                    new String[]{"key", "value"},
                    null,
                    null,
                    null);
            if (cursor == null) {
                logProviderConfigOnce("read config from provider returned null cursor");
                return;
            }
            int keyIndex = cursor.getColumnIndex("key");
            int valueIndex = cursor.getColumnIndex("value");
            if (keyIndex < 0 || valueIndex < 0) {
                return;
            }
            while (cursor.moveToNext()) {
                String key = cursor.getString(keyIndex);
                String value = cursor.getString(valueIndex);
                if (!Strings.isBlank(key) && value != null) {
                    properties.setProperty(key, value);
                }
            }
            if (!properties.isEmpty()) {
                BridgeLogger.log("read config from " + source + " provider keys=" + properties.size());
            }
        } catch (Throwable t) {
            logProviderConfigOnce("read config from " + source + " provider failed: " + Strings.shortError(t));
        } finally {
            if (cursor != null) {
                try {
                    cursor.close();
                } catch (Throwable ignored) {
                }
            }
        }
    }

    private static Context systemContext() {
        try {
            Class<?> activityThreadClass = Class.forName("android.app.ActivityThread");
            Method current = activityThreadClass.getDeclaredMethod("currentActivityThread");
            Object thread = current.invoke(null);
            if (thread == null) {
                return null;
            }
            Method getSystemContext = activityThreadClass.getDeclaredMethod("getSystemContext");
            Object value = getSystemContext.invoke(thread);
            if (value instanceof Context) {
                return (Context) value;
            }
        } catch (Throwable t) {
            logProviderConfigOnce("get system context failed: " + Strings.shortError(t));
        }
        return null;
    }

    private static void logConfigOnce(BridgeConfig config, Properties properties) {
        long now = System.currentTimeMillis();
        if (now - lastConfigLogAt < 30000L) {
            return;
        }
        lastConfigLogAt = now;
        BridgeLogger.log("config loaded keys=" + properties.size()
                + " enabled=" + config.enabled
                + " wechatScope=" + config.wechatScope
                + (config.scopeExcluded ? "(excluded:" + WeChatScope.describe(android.os.Process.myUid()) + ")" : "")
                + " baseUrl=" + (Strings.isBlank(config.baseUrl) ? "<empty>" : config.baseUrl)
                + " device=" + config.device
                + " selfWxid=" + (Strings.isBlank(config.selfWxid) ? "<empty>" : config.selfWxid)
                + " apiKey=" + (Strings.isBlank(config.apiKey) ? "<empty>" : "<set>")
                + " pollIntervalMs=" + config.pollIntervalMs
                + " outboxWebSocketEnabled=" + config.outboxWebSocketEnabled
                + " screenOffMinDelayMs=" + config.screenOffMinDelayMs
                + " includeChatrooms=" + config.includeChatrooms);
    }

    private static void logProviderConfigOnce(String message) {
        long now = System.currentTimeMillis();
        if (now - lastProviderConfigLogAt < 30000L) {
            return;
        }
        lastProviderConfigLogAt = now;
        BridgeLogger.log(message);
    }

    private static String setting(Properties properties, String name, String fallback) {
        try {
            String value = properties.getProperty(name);
            return Strings.isBlank(value) ? fallback : value.trim();
        } catch (Throwable t) {
            return fallback;
        }
    }

    private static String baseUrlSetting(Properties properties) {
        String value = setting(properties, "bridge_url", GatewayEndpoint.PRODUCTION_BASE_URL);
        try {
            return GatewayEndpoint.normalizeBaseUrl(value);
        } catch (Throwable ignored) {
            return GatewayEndpoint.PRODUCTION_BASE_URL;
        }
    }

    private static long longSetting(Properties properties, String name, long fallback) {
        try {
            String value = properties.getProperty(name);
            return Strings.isBlank(value) ? fallback : Long.parseLong(value.trim());
        } catch (Throwable t) {
            return fallback;
        }
    }

    private static long nonNegativeLongSetting(Properties properties, String name, long fallback) {
        long value = longSetting(properties, name, fallback);
        return value >= 0L ? value : fallback;
    }

    private static long clampLong(long value, long minimum, long maximum) {
        return Math.max(minimum, Math.min(maximum, value));
    }

    private static int nonNegativeIntSetting(Properties properties, String name, int fallback) {
        long value = nonNegativeLongSetting(properties, name, fallback);
        return value <= Integer.MAX_VALUE ? (int) value : fallback;
    }

    private static boolean booleanSetting(Properties properties, String name, boolean fallback) {
        try {
            String value = properties.getProperty(name);
            if (Strings.isBlank(value)) {
                return fallback;
            }
            value = value.trim().toLowerCase(Locale.US);
            return "1".equals(value) || "true".equals(value) || "yes".equals(value) || "on".equals(value);
        } catch (Throwable t) {
            return fallback;
        }
    }

    private static String configSignature(Properties properties) {
        StringBuilder out = new StringBuilder();
        for (String key : new String[]{
                "enabled",
                "bridge_url",
                "api_key",
                "poll_interval_ms",
                "poll_limit",
                "outbox_websocket_enabled",
                "contact_sync_interval_ms",
                "contact_sync_limit",
                "contact_include_chatrooms",
                "media_upload_enabled",
                "media_upload_limit_bytes",
                "stale_message_grace_ms",
                "stale_message_replay_limit",
                WeChatScope.KEY
        }) {
            out.append(key).append('=').append(setting(properties, key, "")).append('\n');
        }
        // Hook targets are part of the effective config: changing them must restart
        // the workers exactly like changing the bridge URL does.
        out.append(HookTargets.KEY_BIND).append('=')
                .append(setting(properties, HookTargets.KEY_BIND, "")).append('\n');
        for (String key : HookTargets.OVERRIDE_KEYS) {
            out.append(key).append('=').append(setting(properties, key, "")).append('\n');
        }
        return out.toString();
    }
}
