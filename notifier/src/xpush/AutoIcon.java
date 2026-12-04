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
 * Order: MiPush/FCM conventional small icon of the app itself, then adaptive monochrome layer,
 * adaptive foreground silhouette, background-colour segmentation.
 * Results are cached in memory and on disk per package version. Never draws text (no Typeface).
 */
final class AutoIcon {
    private static final int SIZE = 96;
    private static final File DIR = new File("/data/adb/xpush/icons/auto");
    private final Map<String, Icon> cache = new HashMap<>();

    /** Returns null when no usable silhouette can be derived. */
    Icon get(Context target, String pkg, long version) {
        String key = pkg + "@" + version;
        if (cache.containsKey(key)) return cache.get(key);
        Icon icon = conventional(target, pkg);
        if (icon != null) {
            cache.put(key, icon);
            return icon;
        }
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
        cache.put(key, icon);
        return icon;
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
