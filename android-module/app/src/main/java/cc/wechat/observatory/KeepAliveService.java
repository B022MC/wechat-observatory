package cc.wechat.observatory;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.app.Service;
import android.content.Context;
import android.content.Intent;
import android.content.pm.ServiceInfo;
import android.os.Build;
import android.os.IBinder;

/**
 * Keeps the module application resident on a duty phone.
 *
 * <p>The outbox loop itself runs inside the WeChat process, so this service
 * cannot wake that thread directly. What it does provide is a stable module
 * process (so the operator sees an explicit "keep-alive running" state instead
 * of a silently frozen queue), a place to hold the notification that raises the
 * module's own priority, and a hook for the battery-optimisation exemption that
 * matters most on manufacturer builds.
 */
public final class KeepAliveService extends Service {
    static final String CHANNEL_ID = "observatory-keepalive";
    static final String CHANNEL_NAME = "取单保活";
    static final int NOTIFICATION_ID = 0x0b5e;

    /** Starts (or refreshes) the foreground service. Never throws into the caller. */
    public static void start(Context context) {
        if (context == null) {
            return;
        }
        try {
            Intent intent = new Intent(context, KeepAliveService.class);
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                context.startForegroundService(intent);
            } else {
                context.startService(intent);
            }
        } catch (Throwable ignored) {
            // A missing notification permission must never break the settings screen.
        }
    }

    @Override
    public IBinder onBind(Intent intent) {
        return null;
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        enterForeground();
        return START_STICKY;
    }

    private void enterForeground() {
        try {
            Notification notification = buildNotification();
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                startForeground(NOTIFICATION_ID, notification, ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC);
            } else {
                startForeground(NOTIFICATION_ID, notification);
            }
        } catch (Throwable ignored) {
            // Foreground promotion is best effort; the settings screen stays usable.
        }
    }

    private Notification buildNotification() {
        Notification.Builder builder;
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            NotificationManager manager = (NotificationManager) getSystemService(NOTIFICATION_SERVICE);
            if (manager != null) {
                NotificationChannel channel = new NotificationChannel(
                        CHANNEL_ID, CHANNEL_NAME, NotificationManager.IMPORTANCE_LOW);
                channel.setDescription("息屏时保持模块进程，便于值班机持续取单");
                channel.setShowBadge(false);
                manager.createNotificationChannel(channel);
            }
            builder = new Notification.Builder(this, CHANNEL_ID);
        } else {
            builder = new Notification.Builder(this);
        }
        builder.setContentTitle("WeChat Observatory 保活中")
                .setContentText("息屏时保持模块进程与取单状态")
                .setSmallIcon(android.R.drawable.stat_notify_sync)
                .setOngoing(true)
                .setShowWhen(false);
        try {
            int flags = Build.VERSION.SDK_INT >= Build.VERSION_CODES.M ? PendingIntent.FLAG_IMMUTABLE : 0;
            PendingIntent open = PendingIntent.getActivity(
                    this, 0, new Intent(this, SettingsActivity.class), flags);
            builder.setContentIntent(open);
        } catch (Throwable ignored) {
            // The notification works without a tap target.
        }
        return builder.build();
    }
}
