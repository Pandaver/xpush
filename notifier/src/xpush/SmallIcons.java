package xpush;

import android.content.Context;
import android.content.pm.PackageManager;
import android.graphics.Bitmap;
import android.graphics.Canvas;
import android.graphics.Color;
import android.graphics.drawable.AdaptiveIconDrawable;
import android.graphics.drawable.BitmapDrawable;
import android.graphics.drawable.Drawable;
import android.graphics.drawable.Icon;
import android.os.Bundle;
import android.os.Process;
import android.service.notification.StatusBarNotification;
import java.lang.reflect.Method;
import java.util.List;

final class SmallIcons {
    private static final String FCM_ICON = "com.google.firebase.messaging.default_notification_icon";
    private static final String[] DRAWABLES = {
            "mipush_small_notification", "ic_notification", "ic_stat_notification", "notification_icon"
    };
    private static final int SIZE = 96;
    private static final Icon DEFAULT = circle();

    // Owned by the versioned Dispatcher.Target. Only successful app lookups are cached.
    private Icon cached;

    Icon select(Context ctx, Request r, Class<?> manager, Object service) {
        if (!r.smallIcon.isEmpty()) {
            Icon supplied = attempt("supplied bitmap", () -> {
                Bitmap bitmap = Presentation.decode(r.smallIcon);
                return bitmap == null ? null : maskIcon(bitmap);
            });
            if (supplied != null) return supplied;
        }
        if (cached != null) return cached;

        cached = attempt(FCM_ICON, () -> {
            Bundle metadata = ctx.getPackageManager()
                    .getApplicationInfo(r.pkg, PackageManager.GET_META_DATA).metaData;
            return resource(ctx, r.pkg, metadata == null ? 0 : metadata.getInt(FCM_ICON));
        });
        if (cached != null) return cached;
        for (String name : DRAWABLES) {
            cached = attempt(name, () -> resource(ctx, r.pkg,
                    ctx.getResources().getIdentifier(name, "drawable", r.pkg)));
            if (cached != null) return cached;
        }
        cached = attempt("active notifications", () -> activeIcon(ctx, r, manager, service));
        if (cached == null) cached = attempt("adaptive foreground", () -> foregroundIcon(ctx));
        return cached != null ? cached : DEFAULT;
    }

    private interface Candidate {
        Icon get() throws Exception;
    }

    private static Icon attempt(String source, Candidate candidate) {
        try {
            return candidate.get();
        } catch (Exception | LinkageError e) {
            System.err.println("Skipping small icon (" + source + "): " + e);
            return null;
        }
    }

    private static Icon resource(Context ctx, String pkg, int id) {
        // createWithResource only wraps an ID, so verify that the drawable actually loads.
        if (id == 0 || ctx.getDrawable(id) == null) return null;
        return Icon.createWithResource(pkg, id);
    }

    private static Icon activeIcon(Context ctx, Request r, Class<?> manager, Object service) throws Exception {
        Method query = Hidden.variants(manager, "getAppActiveNotifications",
                new Class<?>[]{String.class, int.class}, new Class<?>[]{String.class});
        Object slice = query.getParameterCount() == 2
                ? Hidden.call(query, service, r.pkg, r.user) : Hidden.call(query, service, r.pkg);
        if (slice == null) return null;
        List<?> list = slice instanceof List ? (List<?>) slice
                : (List<?>) Hidden.call(Hidden.method(slice.getClass(), "getList"), slice);
        for (Object entry : list) {
            if (!(entry instanceof StatusBarNotification)) continue;
            StatusBarNotification sbn = (StatusBarNotification) entry;
            if (!r.pkg.equals(sbn.getPackageName()) || !Process.myUserHandle().equals(sbn.getUser())) continue;
            if (sbn.getTag() != null && sbn.getTag().startsWith("xpush")) continue;
            Icon icon = attempt("active notification icon", () -> fromNotification(ctx, sbn));
            if (icon != null) return icon;
        }
        return null;
    }

    private static Icon fromNotification(Context ctx, StatusBarNotification sbn) {
        Icon icon = sbn.getNotification().getSmallIcon();
        if (icon == null) return null;
        Drawable drawable = icon.loadDrawable(ctx);
        if (drawable == null) return null;
        if (icon.getType() == Icon.TYPE_RESOURCE) {
            String owner = icon.getResPackage();
            if (owner == null || owner.isEmpty()) owner = sbn.getPackageName();
            return Icon.createWithResource(owner, icon.getResId());
        }
        if (drawable instanceof BitmapDrawable) {
            Bitmap bitmap = ((BitmapDrawable) drawable).getBitmap();
            int width = bitmap.getWidth(), height = bitmap.getHeight();
            int longest = Math.max(width, height);
            if (longest > 512) {
                bitmap = Bitmap.createScaledBitmap(bitmap, Math.max(1, (int) (512L * width / longest)),
                        Math.max(1, (int) (512L * height / longest)), true);
            }
            if (bitmap.getConfig() == Bitmap.Config.HARDWARE) bitmap = bitmap.copy(Bitmap.Config.ARGB_8888, false);
            return maskIcon(bitmap);
        }
        return maskIcon(render(drawable));
    }

    private static Icon foregroundIcon(Context ctx) {
        int id = ctx.getApplicationInfo().icon;
        Drawable appIcon = id == 0 ? null : ctx.getDrawable(id);
        if (!(appIcon instanceof AdaptiveIconDrawable)) return null;
        Drawable foreground = ((AdaptiveIconDrawable) appIcon).getForeground();
        if (foreground == null) return null;
        Bitmap bitmap = render(foreground);
        int[] pixels = new int[SIZE * SIZE];
        bitmap.getPixels(pixels, 0, SIZE, 0, 0, SIZE, SIZE);
        // At 96 px, the centered 66% square contains the 64 middle pixel centers.
        int inset = SIZE / 6, safeWidth = SIZE - 2 * inset;
        int opaque = 0;
        boolean visible = false;
        for (int y = 0; y < SIZE; y++) {
            for (int x = 0; x < SIZE; x++) {
                int alpha = Color.alpha(pixels[y * SIZE + x]);
                if (alpha != 0) visible = true;
                if (alpha == 255 && x >= inset && x < SIZE - inset && y >= inset && y < SIZE - inset)
                    opaque++;
            }
        }
        if (!visible || opaque * 100 > safeWidth * safeWidth * 85) return null;
        return maskIcon(bitmap);
    }

    private static Bitmap render(Drawable drawable) {
        Bitmap bitmap = Bitmap.createBitmap(SIZE, SIZE, Bitmap.Config.ARGB_8888);
        drawable.setBounds(0, 0, SIZE, SIZE);
        drawable.draw(new Canvas(bitmap));
        return bitmap;
    }

    private static Icon maskIcon(Bitmap source) {
        int width = source.getWidth(), height = source.getHeight();
        int[] pixels = new int[width * height];
        source.getPixels(pixels, 0, width, 0, 0, width, height);
        for (int i = 0; i < pixels.length; i++) pixels[i] |= 0x00ffffff;
        return Icon.createWithBitmap(Bitmap.createBitmap(pixels, width, height, Bitmap.Config.ARGB_8888));
    }

    private static Icon circle() {
        int[] pixels = new int[SIZE * SIZE];
        for (int y = 0; y < SIZE; y++) {
            for (int x = 0; x < SIZE; x++) {
                int dx = 2 * x + 1 - SIZE, dy = 2 * y + 1 - SIZE;
                if (dx * dx + dy * dy <= 80 * 80) pixels[y * SIZE + x] = Color.WHITE;
            }
        }
        return Icon.createWithBitmap(Bitmap.createBitmap(pixels, SIZE, SIZE, Bitmap.Config.ARGB_8888));
    }
}
