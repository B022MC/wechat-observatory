package cc.wechat.observatory;

import android.Manifest;
import android.app.Activity;
import android.content.Context;
import android.content.SharedPreferences;
import android.content.pm.PackageManager;
import android.os.Build;
import android.os.Bundle;
import android.text.InputType;
import android.text.method.PasswordTransformationMethod;
import android.view.Gravity;
import android.view.View;
import android.widget.Button;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.RadioButton;
import android.widget.RadioGroup;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import java.util.LinkedHashMap;
import java.util.Map;

import cc.wechat.observatory.config.BridgeConfig;
import cc.wechat.observatory.gateway.GatewayEndpoint;
import cc.wechat.observatory.wechat.WeChatScope;

public final class SettingsActivity extends Activity {
    private static final String DEFAULT_POLL_INTERVAL_MS = "1000";
    private static final String DEFAULT_POLL_LIMIT = "1";
    private static final String DEFAULT_OUTBOX_WEBSOCKET_ENABLED = "0";
    private static final String DEFAULT_CONTACT_SYNC_INTERVAL_MS = "600000";
    private static final String DEFAULT_CONTACT_SYNC_LIMIT = String.valueOf(BridgeConfig.DEFAULT_CONTACT_SYNC_LIMIT);
    private static final String DEFAULT_CONTACT_INCLUDE_CHATROOMS = "1";
    private static final String DEFAULT_MEDIA_UPLOAD_ENABLED = "0";
    private static final String DEFAULT_MEDIA_UPLOAD_LIMIT_BYTES = "5242880";
    private static final String DEFAULT_STALE_MESSAGE_GRACE_MS = String.valueOf(BridgeConfig.DEFAULT_STALE_MESSAGE_GRACE_MS);
    private static final String DEFAULT_STALE_MESSAGE_REPLAY_LIMIT = String.valueOf(BridgeConfig.DEFAULT_STALE_MESSAGE_REPLAY_LIMIT);
    private static final String[] SENSITIVE_CONFIG_KEYS = new String[]{"bridge_url", "api_key"};
    private static final int REQUEST_NOTIFICATIONS = 0x0b5f;
    private static final Map<String, String> DEFAULTS = new LinkedHashMap<>();

    static {
        DEFAULTS.put("enabled", "1");
        DEFAULTS.put("bridge_url", GatewayEndpoint.PRODUCTION_BASE_URL);
        DEFAULTS.put("api_key", "");
        DEFAULTS.put("poll_interval_ms", DEFAULT_POLL_INTERVAL_MS);
        DEFAULTS.put("poll_limit", DEFAULT_POLL_LIMIT);
        DEFAULTS.put("outbox_websocket_enabled", DEFAULT_OUTBOX_WEBSOCKET_ENABLED);
        DEFAULTS.put("screen_off_min_delay_ms",
                String.valueOf(BridgeConfig.DEFAULT_SCREEN_OFF_MIN_DELAY_MS));
        DEFAULTS.put("contact_sync_interval_ms", DEFAULT_CONTACT_SYNC_INTERVAL_MS);
        DEFAULTS.put("contact_sync_limit", DEFAULT_CONTACT_SYNC_LIMIT);
        DEFAULTS.put("contact_include_chatrooms", DEFAULT_CONTACT_INCLUDE_CHATROOMS);
        DEFAULTS.put("media_upload_enabled", DEFAULT_MEDIA_UPLOAD_ENABLED);
        DEFAULTS.put("media_upload_limit_bytes", DEFAULT_MEDIA_UPLOAD_LIMIT_BYTES);
        DEFAULTS.put("stale_message_grace_ms", DEFAULT_STALE_MESSAGE_GRACE_MS);
        DEFAULTS.put("stale_message_replay_limit", DEFAULT_STALE_MESSAGE_REPLAY_LIMIT);
    }

    private final Map<String, EditText> fields = new LinkedHashMap<>();
    private final Map<String, RadioButton> scopeButtons = new LinkedHashMap<>();
    private TextView statusView;

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        setTitle(getString(R.string.settings_title));
        setContentView(createContentView());
        loadValues();
        requestNotificationPermissionIfNeeded();
        KeepAliveService.start(this);
    }

    /**
     * Android 13+ hides a foreground-service notification until this permission
     * is granted. The service still runs, but the operator would lose the visual
     * "keep-alive running" cue, so ask once when the settings screen opens.
     */
    private void requestNotificationPermissionIfNeeded() {
        try {
            if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) {
                return;
            }
            if (checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED) {
                return;
            }
            requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, REQUEST_NOTIFICATIONS);
        } catch (Throwable ignored) {
            // A refused or unsupported request only hides the notification.
        }
    }

    @Override
    protected void onResume() {
        super.onResume();
        showRuntimeStatus();
    }

    /** Shows whether this phone serves its Key or waits on standby (written by the WeChat process). */
    private void showRuntimeStatus() {
        if (statusView == null) {
            return;
        }
        SharedPreferences status = getSharedPreferences(BridgeConfigProvider.STATUS_PREFS_NAME, Context.MODE_PRIVATE);
        String state = status.getString("state", "");
        String detail = status.getString("detail", "");
        long updatedAt = status.getLong("updated_at", 0L);
        String time = updatedAt <= 0L ? "" : android.text.format.DateFormat.format("MM-dd HH:mm:ss", updatedAt).toString();
        if ("standby".equals(state)) {
            statusView.setText(getString(R.string.status_standby, detail, time));
        } else if ("active".equals(state)) {
            statusView.setText(getString(R.string.status_active, detail, time));
        } else {
            statusView.setText(R.string.status_unknown);
        }
    }

    private View createContentView() {
        ScrollView scrollView = new ScrollView(this);
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setPadding(dp(18), dp(18), dp(18), dp(24));
        scrollView.addView(root);

        TextView title = new TextView(this);
        title.setText(R.string.settings_title);
        title.setTextSize(22);
        title.setGravity(Gravity.START);
        title.setPadding(0, 0, 0, dp(6));
        root.addView(title, new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT));

        TextView hint = new TextView(this);
        hint.setText(R.string.settings_hint);
        hint.setTextSize(14);
        hint.setPadding(0, 0, 0, dp(14));
        root.addView(hint);

        statusView = new TextView(this);
        statusView.setTextSize(14);
        statusView.setPadding(0, 0, 0, dp(14));
        root.addView(statusView);

        addField(root, "bridge_url", R.string.label_bridge_url, InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_PASSWORD);
        addField(root, "api_key", R.string.label_api_key, InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_PASSWORD);
        maskSensitiveFields();
        addScopeSelector(root);
        addField(root, "poll_interval_ms", R.string.label_poll_interval, InputType.TYPE_CLASS_NUMBER);
        addField(root, "poll_limit", R.string.label_poll_limit, InputType.TYPE_CLASS_NUMBER);
        addField(root, "outbox_websocket_enabled", R.string.label_outbox_websocket_enabled, InputType.TYPE_CLASS_NUMBER);
        addField(root, "contact_sync_interval_ms", R.string.label_contact_sync_interval, InputType.TYPE_CLASS_NUMBER);
        addField(root, "contact_sync_limit", R.string.label_contact_sync_limit, InputType.TYPE_CLASS_NUMBER);
        addField(root, "contact_include_chatrooms", R.string.label_contact_include_chatrooms, InputType.TYPE_CLASS_NUMBER);
        addField(root, "media_upload_enabled", R.string.label_media_upload_enabled, InputType.TYPE_CLASS_NUMBER);
        addField(root, "media_upload_limit_bytes", R.string.label_media_upload_limit, InputType.TYPE_CLASS_NUMBER);
        addField(root, "stale_message_grace_ms", R.string.label_stale_message_grace, InputType.TYPE_CLASS_NUMBER);
        addField(root, "stale_message_replay_limit", R.string.label_stale_message_replay_limit, InputType.TYPE_CLASS_NUMBER);

        Button saveButton = new Button(this);
        saveButton.setText(R.string.action_save);
        saveButton.setAllCaps(false);
        saveButton.setOnClickListener(v -> saveValues());
        LinearLayout.LayoutParams saveParams = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT);
        saveParams.topMargin = dp(12);
        root.addView(saveButton, saveParams);

        TextView footer = new TextView(this);
        footer.setText(R.string.settings_restart_hint);
        footer.setTextSize(13);
        footer.setPadding(0, dp(12), 0, 0);
        root.addView(footer);

        return scrollView;
    }

    private void addField(LinearLayout root, String key, int labelResId, int inputType) {
        TextView label = new TextView(this);
        label.setText(labelResId);
        label.setTextSize(14);
        label.setPadding(0, dp(10), 0, dp(4));
        root.addView(label);

        EditText editText = new EditText(this);
        editText.setSingleLine(true);
        editText.setInputType(inputType);
        editText.setTextSize(15);
        editText.setSelectAllOnFocus(false);
        root.addView(editText, new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT));
        fields.put(key, editText);
    }

    /** Single choice of which WeChat on this phone the module works in. */
    private void addScopeSelector(LinearLayout root) {
        TextView label = new TextView(this);
        label.setText(R.string.label_wechat_scope);
        label.setTextSize(14);
        label.setPadding(0, dp(10), 0, dp(4));
        root.addView(label);

        RadioGroup group = new RadioGroup(this);
        group.setOrientation(RadioGroup.VERTICAL);
        addScopeButton(group, WeChatScope.MAIN, R.string.scope_main);
        addScopeButton(group, WeChatScope.CLONE, R.string.scope_clone);
        addScopeButton(group, WeChatScope.ALL, R.string.scope_all);
        root.addView(group, new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT));

        TextView hint = new TextView(this);
        hint.setText(R.string.hint_wechat_scope);
        hint.setTextSize(12);
        hint.setPadding(0, dp(2), 0, dp(4));
        root.addView(hint);
    }

    private void addScopeButton(RadioGroup group, String scope, int labelResId) {
        RadioButton button = new RadioButton(this);
        button.setId(View.generateViewId());
        button.setText(labelResId);
        group.addView(button);
        scopeButtons.put(scope, button);
    }

    private void setScope(String scope) {
        String normalized = WeChatScope.normalize(scope);
        for (Map.Entry<String, RadioButton> entry : scopeButtons.entrySet()) {
            entry.getValue().setChecked(entry.getKey().equals(normalized));
        }
    }

    private String selectedScope() {
        for (Map.Entry<String, RadioButton> entry : scopeButtons.entrySet()) {
            if (entry.getValue().isChecked()) {
                return entry.getKey();
            }
        }
        return WeChatScope.MAIN;
    }

    private void maskSensitiveFields() {
        for (String key : SENSITIVE_CONFIG_KEYS) {
            EditText field = fields.get(key);
            if (field != null) {
                field.setTransformationMethod(PasswordTransformationMethod.getInstance());
            }
        }
    }

    private void loadValues() {
        SharedPreferences prefs = getSharedPreferences(BridgeConfigProvider.PREFS_NAME, Context.MODE_PRIVATE);
        for (String key : BridgeConfigProvider.CONFIG_KEYS) {
            if (fields.containsKey(key)) {
                setValue(key, prefs.getString(key, DEFAULTS.get(key)));
            }
        }
        setScope(prefs.getString(WeChatScope.KEY, WeChatScope.MAIN));
    }

    private void saveValues() {
        EditText bridgeUrlField = fields.get("bridge_url");
        String bridgeUrl = bridgeUrlField == null ? "" : bridgeUrlField.getText().toString().trim();
        if (bridgeUrl.isEmpty()) {
            bridgeUrl = GatewayEndpoint.PRODUCTION_BASE_URL;
        }
        try {
            bridgeUrl = GatewayEndpoint.normalizeBaseUrl(bridgeUrl);
        } catch (Throwable ignored) {
            if (bridgeUrlField != null) {
                bridgeUrlField.setError(getString(R.string.error_bridge_url_invalid));
                bridgeUrlField.requestFocus();
            }
            Toast.makeText(this, R.string.error_bridge_url_invalid, Toast.LENGTH_LONG).show();
            return;
        }
        if (bridgeUrlField != null) {
            bridgeUrlField.setText(bridgeUrl);
        }

        SharedPreferences prefs = getSharedPreferences(BridgeConfigProvider.PREFS_NAME, Context.MODE_PRIVATE);
        SharedPreferences.Editor editor = prefs.edit();
        for (String key : BridgeConfigProvider.CONFIG_KEYS) {
            if ("enabled".equals(key)) {
                editor.putString(key, "1");
                continue;
            }
            if (WeChatScope.KEY.equals(key)) {
                editor.putString(key, selectedScope());
                continue;
            }
            EditText field = fields.get(key);
            if (field != null) {
                String value = field.getText().toString().trim();
                if (value.isEmpty()) {
                    editor.remove(key);
                } else {
                    editor.putString(key, value);
                }
            }
        }
        editor.commit();
        BridgeConfigFiles.writeExternalMirror(this, prefs);
        maskSensitiveFields();
        Toast.makeText(this, R.string.settings_saved, Toast.LENGTH_LONG).show();
    }

    private void setValue(String key, String value) {
        EditText editText = fields.get(key);
        if (editText != null) {
            editText.setText(value == null ? "" : value);
        }
    }

    private int dp(int value) {
        return (int) (value * getResources().getDisplayMetrics().density + 0.5f);
    }
}
