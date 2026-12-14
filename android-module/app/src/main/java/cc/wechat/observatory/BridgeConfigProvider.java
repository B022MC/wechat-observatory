package cc.wechat.observatory;

import android.content.ContentProvider;
import android.content.ContentValues;
import android.content.Context;
import android.content.SharedPreferences;
import android.database.Cursor;
import android.database.MatrixCursor;
import android.net.Uri;

import java.util.Map;

import cc.wechat.observatory.wechat.HookTargets;
import cc.wechat.observatory.wechat.WeChatScope;

public final class BridgeConfigProvider extends ContentProvider {
    static final String PREFS_NAME = "bridge_config";
    static final String STATUS_PREFS_NAME = "bridge_status";
    static final String AUTHORITY = "cc.wechat.observatory.config";
    static final String[] CONFIG_KEYS = new String[]{
            "enabled",
            "bridge_url",
            "api_key",
            "poll_interval_ms",
            "poll_limit",
            "outbox_websocket_enabled",
            // Without this key the settings screen cannot save it and the WeChat
            // process cannot read it, so v17's screen-off floor never took effect.
            "screen_off_min_delay_ms",
            "contact_sync_interval_ms",
            "contact_sync_limit",
            "contact_include_chatrooms",
            "media_upload_enabled",
            "media_upload_limit_bytes",
            "stale_message_grace_ms",
            "stale_message_replay_limit",
            WeChatScope.KEY,
            HookTargets.KEY_BIND,
            HookTargets.KEY_OBSERVATION_CLASS,
            HookTargets.KEY_OBSERVATION_METHOD,
            HookTargets.KEY_APP_CLASS,
            HookTargets.KEY_APP_ATTACH_METHOD,
            HookTargets.KEY_APP_CREATE_METHOD
    };

    @Override
    public boolean onCreate() {
        return true;
    }

    @Override
    public Cursor query(Uri uri, String[] projection, String selection, String[] selectionArgs, String sortOrder) {
        Context context = getContext();
        MatrixCursor cursor = new MatrixCursor(new String[]{"key", "value"});
        if (context == null) {
            return cursor;
        }

        SharedPreferences prefs = context.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE);
        Map<String, ?> all = prefs.getAll();
        for (String key : CONFIG_KEYS) {
            Object value = all.get(key);
            if (value != null) {
                cursor.addRow(new Object[]{key, String.valueOf(value)});
            }
        }
        return cursor;
    }

    @Override
    public String getType(Uri uri) {
        return "vnd.android.cursor.dir/vnd.cc.wechat.observatory.config";
    }

    @Override
    public Uri insert(Uri uri, ContentValues values) {
        return null;
    }

    @Override
    public int delete(Uri uri, String selection, String[] selectionArgs) {
        return 0;
    }

    @Override
    public int update(Uri uri, ContentValues values, String selection, String[] selectionArgs) {
        // The hooked WeChat process reports whether this phone is active or on standby.
        Context context = getContext();
        if (context == null || values == null || uri == null || !"/status".equals(uri.getPath())) {
            return 0;
        }
        String state = values.getAsString("state");
        if (!"active".equals(state) && !"standby".equals(state)) {
            return 0;
        }
        String detail = values.getAsString("detail");
        if (detail == null) {
            detail = "";
        } else if (detail.length() > 200) {
            detail = detail.substring(0, 200);
        }
        Long updatedAt = values.getAsLong("updated_at");
        context.getSharedPreferences(STATUS_PREFS_NAME, Context.MODE_PRIVATE).edit()
                .putString("state", state)
                .putString("detail", detail)
                .putLong("updated_at", updatedAt == null ? System.currentTimeMillis() : updatedAt)
                .apply();
        return 1;
    }
}
