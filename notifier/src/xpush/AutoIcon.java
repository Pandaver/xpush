package xpush;

import android.content.Context;
import android.graphics.Bitmap;
import android.graphics.BitmapFactory;
import android.graphics.Canvas;
import android.graphics.drawable.AdaptiveIconDrawable;
import android.graphics.drawable.Drawable;
import android.graphics.drawable.Icon;
import java.io.File;
import java.io.FileOutputStream;
import java.util.HashMap;
import java.util.Map;

/**
 * Derives a monochrome status-bar icon for a target package from its launcher icon, because the
 * status bar only uses the small icon's alpha channel (a full launcher icon renders as a square).
 * Order: MiPush/FCM conventional small icon, the icon the app used in its own notifications, adaptive monochrome layer,
 * adaptive foreground silhouette, background-colour segmentation.
 * Results are cached in memory and on disk per package version. Never draws text (no Typeface).
 */
final class AutoIcon {
    private static final int SIZE = 96;
    private static final File DIR = new File("/data/adb/xpush/icons/auto");
    private static final File LEARNED = new File("/data/adb/xpush/icons/learned");
    private static final long RELEARN_MS = 60 * 60 * 1000L;
    /** Final answers (app-provided icons). */
    private final Map<String, Icon> cache = new HashMap<>();
    /** Derived fallbacks, re-checked against the app's own notifications at most hourly. */
    private final Map<String, Icon> derived = new HashMap<>();
    private final Map<String, Long> lastLearn = new HashMap<>();

    /** Returns null when no usable icon can be found or derived. */
    Icon get(Context target, String pkg, long version, Object inm) {
        String key = pkg + "@" + version;
        if (cache.containsKey(key)) return cache.get(key);
        Icon icon = conventional(target, pkg);
        if (icon == null) icon = learned(target, pkg, key, inm);
        if (icon != null) {
            cache.put(key, icon);
            return icon;
        }
        if (derived.containsKey(key)) return derived.get(key);
        File file = new File(DIR, key + ".png");
        try {
            Bitmap mask = file.isFile() ? BitmapFactory.decodeFile(file.getPath()) : null;
            if (mask == null) {
                mask = derive(target);
                if (mask != null) save(pkg, file, mask);
            }
            if (mask != null) icon = Icon.createWithBitmap(mask);
        } catch (RuntimeException | LinkageError e) {
            System.err.println("AutoIcon failed for " + pkg + ": " + e);
        }
        derived.put(key, icon);
        return icon;
    }

    /**
     * The small icon the app itself used most often in its own notifications (active ones, plus the
     * system notification history when enabled). Our own posts use channels named xpush_* and are
     * skipped. A learned resource id is valid for one app version and is persisted, because the
     * platform history only keeps about a day.
     */
    private Icon learned(Context ctx, String pkg, String key, Object inm) {
        File file = new File(LEARNED, key);
        int id = 0;
        try {
            if (file.isFile()) id = Integer.parseInt(new String(java.nio.file.Files.readAllBytes(file.toPath())).trim());
        } catch (Exception ignored) {
            id = 0;
        }
        long now = System.currentTimeMillis();
        if (id == 0 && inm != null && now - lastLearn.getOrDefault(pkg, 0L) >= RELEARN_MS) {
            lastLearn.put(pkg, now);
            id = scan(pkg, inm);
            if (id != 0) saveLearned(pkg, file, id);
        }
        if (id == 0) return null;
        try {
            if (ctx.getResources().getDrawable(id, null) == null) return null;
        } catch (Exception e) {
            return null;
        }
        return Icon.createWithResource(pkg, id);
    }

    private static int scan(String pkg, Object inm) {
        Map<Integer, Integer> votes = new HashMap<>();
        try {
            Object active = invoke(inm, "getActiveNotificationsWithAttribution", "android", null);
            if (active instanceof android.service.notification.StatusBarNotification[]) {
                for (android.service.notification.StatusBarNotification s : (android.service.notification.StatusBarNotification[]) active) {
                    if (!pkg.equals(s.getPackageName()) || "android".equals(s.getOpPkg())) continue;
                    String ch = s.getNotification().getChannelId();
                    if (ch != null && ch.startsWith("xpush_")) continue;
                    vote(votes, pkg, s.getNotification().getSmallIcon());
                }
            }
            Object history = invoke(inm, "getNotificationHistory", "android", null);
            if (history != null) {
                java.lang.reflect.Method hasNext = history.getClass().getMethod("hasNextNotification");
                java.lang.reflect.Method next = history.getClass().getMethod("getNextNotification");
                while ((boolean) hasNext.invoke(history)) {
                    Object n = next.invoke(history);
                    if (!pkg.equals(n.getClass().getMethod("getPackage").invoke(n))) continue;
                    Object ch = n.getClass().getMethod("getChannelId").invoke(n);
                    if (ch instanceof String && ((String) ch).startsWith("xpush_")) continue;
                    vote(votes, pkg, (Icon) n.getClass().getMethod("getIcon").invoke(n));
                }
            }
        } catch (Exception | LinkageError e) {
            System.err.println("AutoIcon learn failed for " + pkg + ": " + e);
        }
        int best = 0, count = 0;
        for (Map.Entry<Integer, Integer> e : votes.entrySet()) if (e.getValue() > count) { count = e.getValue(); best = e.getKey(); }
        return best;
    }

    private static void vote(Map<Integer, Integer> votes, String pkg, Icon icon) {
        if (icon != null && icon.getType() == Icon.TYPE_RESOURCE && pkg.equals(icon.getResPackage()) && icon.getResId() != 0)
            votes.merge(icon.getResId(), 1, Integer::sum);
    }

    private static Object invoke(Object target, String name, Object... args) throws Exception {
        for (java.lang.reflect.Method m : target.getClass().getMethods())
            if (m.getName().equals(name) && m.getParameterTypes().length == args.length) return Hidden.call(m, target, args);
        return null;
    }

    private static void saveLearned(String pkg, File file, int id) {
        try {
            if (!LEARNED.isDirectory() && !LEARNED.mkdirs()) return;
            File[] old = LEARNED.listFiles((dir, name) -> name.startsWith(pkg + "@"));
            if (old != null) for (File f : old) f.delete();
            java.nio.file.Files.write(file.toPath(), Integer.toString(id).getBytes());
        } catch (Exception e) {
            System.err.println("AutoIcon learned write failed: " + e);
        }
    }

    /**
     * The app's own status-bar glyph, found the same way vendor push services find it: the MiPush SDK
     * naming convention, then the FCM default icon declared in the manifest.
     */
    private static Icon conventional(Context ctx, String pkg) {
        try {
            android.content.res.Resources res = ctx.getResources();
            int id = res.getIdentifier("mipush_small_notification", "drawable", pkg);
            if (id == 0) {
                android.content.pm.ApplicationInfo ai = ctx.getPackageManager().getApplicationInfo(pkg,
                        android.content.pm.PackageManager.GET_META_DATA);
                if (ai.metaData != null) id = ai.metaData.getInt("com.google.firebase.messaging.default_notification_icon", 0);
            }
            if (id != 0 && res.getDrawable(id, null) != null) return Icon.createWithResource(pkg, id);
        } catch (Exception e) {
            System.err.println("AutoIcon convention lookup failed for " + pkg + ": " + e);
        }
        return null;
    }

    private static Bitmap derive(Context ctx) {
        Drawable d = ctx.getApplicationInfo().loadIcon(ctx.getPackageManager());
        if (d instanceof AdaptiveIconDrawable) {
            AdaptiveIconDrawable a = (AdaptiveIconDrawable) d;
            Bitmap mono = a.getMonochrome() == null ? null : alphaMask(layer(a.getMonochrome()));
            if (usable(mono)) return mono;
            Bitmap fg = a.getForeground() == null ? null : alphaMask(layer(a.getForeground()));
            if (usable(fg)) return fg;
        }
        Bitmap seg = segment(whole(d));
        return usable(seg) ? seg : null;
    }

    /** Adaptive layers are 108dp with the visible 72dp centred: draw at 1.5x and crop the middle. */
    private static Bitmap layer(Drawable d) {
        Bitmap bm = Bitmap.createBitmap(SIZE, SIZE, Bitmap.Config.ARGB_8888);
        int pad = SIZE / 4;
        d.setBounds(-pad, -pad, SIZE + pad, SIZE + pad);
        d.draw(new Canvas(bm));
        return bm;
    }

    private static Bitmap whole(Drawable d) {
        Bitmap bm = Bitmap.createBitmap(SIZE, SIZE, Bitmap.Config.ARGB_8888);
        d.setBounds(0, 0, SIZE, SIZE);
        d.draw(new Canvas(bm));
        return bm;
    }

    private static Bitmap alphaMask(Bitmap src) {
        int[] px = pixels(src);
        for (int i = 0; i < px.length; i++) px[i] = (px[i] & 0xff000000) | 0x00ffffff;
        return Bitmap.createBitmap(px, SIZE, SIZE, Bitmap.Config.ARGB_8888);
    }

    /** Keeps the pixels that differ from the dominant opaque colour (e.g. a white logo on an orange tile). */
    private static Bitmap segment(Bitmap src) {
        int[] px = pixels(src);
        Map<Integer, Integer> hist = new HashMap<>();
        for (int p : px) {
            if ((p >>> 24) < 200) continue;
            int q = (p >> 4) & 0x0f0f0f;
            hist.merge(q, 1, Integer::sum);
        }
        if (hist.isEmpty()) return null;
        int bg = 0, best = -1;
        for (Map.Entry<Integer, Integer> e : hist.entrySet()) if (e.getValue() > best) { best = e.getValue(); bg = e.getKey(); }
        int br = ((bg >> 16) & 15) * 16 + 8, bgG = ((bg >> 8) & 15) * 16 + 8, bb = (bg & 15) * 16 + 8;
        for (int i = 0; i < px.length; i++) {
            int p = px[i];
            int dr = ((p >> 16) & 255) - br, dg = ((p >> 8) & 255) - bgG, db = (p & 255) - bb;
            boolean fg = (p >>> 24) > 128 && dr * dr + dg * dg + db * db > 90 * 90;
            px[i] = fg ? 0xffffffff : 0;
        }
        return Bitmap.createBitmap(px, SIZE, SIZE, Bitmap.Config.ARGB_8888);
    }

    /** A silhouette is usable when it neither vanishes nor fills the tile. */
    private static boolean usable(Bitmap bm) {
        if (bm == null) return false;
        int n = 0;
        for (int p : pixels(bm)) if ((p >>> 24) > 128) n++;
        int pct = 100 * n / (SIZE * SIZE);
        return pct >= 3 && pct <= 60;
    }

    private static int[] pixels(Bitmap bm) {
        int[] px = new int[SIZE * SIZE];
        bm.getPixels(px, 0, SIZE, 0, 0, SIZE, SIZE);
        return px;
    }

    private static void save(String pkg, File file, Bitmap mask) {
        try {
            if (!DIR.isDirectory() && !DIR.mkdirs()) return;
            File[] old = DIR.listFiles((dir, name) -> name.startsWith(pkg + "@"));
            if (old != null) for (File f : old) f.delete();
            File tmp = new File(DIR, file.getName() + ".tmp");
            try (FileOutputStream out = new FileOutputStream(tmp)) {
                mask.compress(Bitmap.CompressFormat.PNG, 100, out);
            }
            if (!tmp.renameTo(file)) tmp.delete();
        } catch (Exception e) {
            System.err.println("AutoIcon cache write failed: " + e);
        }
    }
}
