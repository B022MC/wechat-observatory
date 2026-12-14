package cc.wechat.observatory;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

/** Restores the keep-alive service after a reboot so a duty phone recovers unattended. */
public final class BootReceiver extends BroadcastReceiver {
    @Override
    public void onReceive(Context context, Intent intent) {
        if (context == null || intent == null) {
            return;
        }
        if (!Intent.ACTION_BOOT_COMPLETED.equals(intent.getAction())) {
            return;
        }
        KeepAliveService.start(context);
    }
}
