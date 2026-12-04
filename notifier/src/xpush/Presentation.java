package xpush;

import android.app.Notification;
import android.app.PendingIntent;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.pm.ActivityInfo;
import android.content.pm.PackageManager;
import android.content.pm.ResolveInfo;
import android.graphics.Bitmap;
import android.graphics.BitmapFactory;
import android.graphics.drawable.Icon;
import android.net.Uri;
import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.util.Locale;

final class Presentation {
    Notification build(Context ctx, Request r, String channelId, Icon icon) {
        Notification.Builder builder = new Notification.Builder(ctx, channelId)
                .setSmallIcon(icon)
                .setContentTitle(r.title).setAutoCancel(true).setShowWhen(true);
        if (!r.body.isEmpty()) builder.setContentText(r.body).setStyle(new Notification.BigTextStyle().bigText(r.body));
        Bitmap large = decode(r.largeIcon);
        if (large != null) builder.setLargeIcon(large);
        Intent intent = click(ctx.getPackageManager(), r.pkg, r.link);
        if (intent != null) {
            intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            builder.setContentIntent(PendingIntent.getActivity(ctx, r.requestCode, intent,
                    PendingIntent.FLAG_IMMUTABLE | PendingIntent.FLAG_UPDATE_CURRENT));
        }
        return builder.build();
    }

    private static Intent click(PackageManager pm, String pkg, String link) {
        Uri uri = Uri.parse(link);
        if (allowedScheme(uri.getScheme())) {
            Intent view = new Intent(Intent.ACTION_VIEW, uri).setPackage(pkg);
            if (pinPublicActivity(pm, view, pkg)) return view;
        }
        Intent home = pm.getLaunchIntentForPackage(pkg);
        return home != null && pinPublicActivity(pm, home, pkg) ? home : null;
    }

    private static boolean allowedScheme(String scheme) {
        if (scheme == null || scheme.isEmpty()) return false;
        switch (scheme.toLowerCase(Locale.ROOT)) {
            case "file": case "content": case "intent": case "javascript": case "data": return false;
            default: return true;
        }
    }

    private static boolean pinPublicActivity(PackageManager pm, Intent intent, String pkg) {
        ResolveInfo match = pm.resolveActivity(intent, PackageManager.MATCH_DEFAULT_ONLY);
        ActivityInfo activity = match == null ? null : match.activityInfo;
        if (activity == null || !pkg.equals(activity.packageName) || !activity.exported
                || (activity.permission != null && !activity.permission.isEmpty())) return false;
        intent.setComponent(new ComponentName(pkg, activity.name));
        return true;
    }

    static Bitmap decode(String path) {
        if (path.isEmpty() || !new File(path).isFile()) return null;
        try (FileInputStream in = new FileInputStream(path)) {
            BitmapFactory.Options options = new BitmapFactory.Options();
            options.inJustDecodeBounds = true;
            BitmapFactory.decodeFileDescriptor(in.getFD(), null, options);
            int largest = Math.max(options.outWidth, options.outHeight);
            if (options.outWidth <= 0 || options.outHeight <= 0) return null;
            options.inSampleSize = 1;
            while ((long) options.inSampleSize * 512 < largest) options.inSampleSize *= 2;
            options.inJustDecodeBounds = false;
            in.getChannel().position(0);
            Bitmap bmp = BitmapFactory.decodeFileDescriptor(in.getFD(), null, options);
            if (bmp != null && (bmp.getWidth() > 512 || bmp.getHeight() > 512)) {
                bmp.recycle();
                return null;
            }
            return bmp;
        } catch (IOException | RuntimeException e) {
            System.err.println("Ignoring unreadable icon: " + e.getClass().getSimpleName());
            return null;
        }
    }
}
