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
import android.graphics.Color;
import android.graphics.drawable.Icon;
import android.net.Uri;
import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.util.Locale;

final class Presentation {
    private final Icon defaultSmall = circle();

    Notification build(Context ctx, Request r, String channelId) {
        Bitmap small = decode(r.smallIcon);
        int appIcon = ctx.getApplicationInfo().icon;
        Icon icon = small != null ? maskIcon(small)
                : appIcon != 0 ? Icon.createWithResource(r.pkg, appIcon) : defaultSmall;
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

    private static Bitmap decode(String path) {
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

    private static Icon maskIcon(Bitmap source) {
        int width = source.getWidth(), height = source.getHeight();
        int[] pixels = new int[width * height];
        source.getPixels(pixels, 0, width, 0, 0, width, height);
        for (int i = 0; i < pixels.length; i++) pixels[i] |= 0x00ffffff;
        return Icon.createWithBitmap(Bitmap.createBitmap(pixels, width, height, Bitmap.Config.ARGB_8888));
    }

    private static Icon circle() {
        int size = 96;
        int[] pixels = new int[size * size];
        for (int y = 0; y < size; y++) {
            for (int x = 0; x < size; x++) {
                int dx = 2 * x + 1 - size, dy = 2 * y + 1 - size;
                if (dx * dx + dy * dy <= 80 * 80) pixels[y * size + x] = Color.WHITE;
            }
        }
        return Icon.createWithBitmap(Bitmap.createBitmap(pixels, size, size, Bitmap.Config.ARGB_8888));
    }
}
