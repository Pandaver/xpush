package xpush;

import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.pm.ActivityInfo;
import android.content.pm.PackageManager;
import android.content.pm.ResolveInfo;
import android.os.Bundle;
import android.os.Looper;
import android.os.UserHandle;
import android.util.Base64;
import java.io.BufferedReader;
import java.io.FileDescriptor;
import java.io.FileOutputStream;
import java.io.InputStreamReader;
import java.io.PrintStream;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.util.Iterator;
import java.util.List;
import org.json.JSONObject;
import org.json.JSONTokener;

// Runs as root (uid 0, no setuid) via app_process. Re-injects relayed FCM
// messages as com.google.android.c2dm.intent.RECEIVE broadcasts so the target
// app's Firebase SDK processes them. root satisfies the receiver's
// c2dm.permission.SEND; a BroadcastOptions temporary allowlist plus
// FLAG_RECEIVER_FOREGROUND lifts the Doze network/FGS restriction on the woken
// app. One process handles every package. Protocol matches Notifier: one JSON
// request per stdin line, one JSON reply per stdout line.
public final class Injector {
    private static final int FLAG_INCLUDE_STOPPED_PACKAGES = 0x00000020;
    private static final int FLAG_RECEIVER_FOREGROUND = 0x10000000;
    // Reserved extras that app data must never overwrite.
    private static final String ACTION = "com.google.android.c2dm.intent.RECEIVE";
    private static final String GMS = "com.google.android.gms";

    private final Context system;

    private Injector(Context system) {
        this.system = system;
    }

    public static void main(String[] args) throws Exception {
        PrintStream out = new PrintStream(new FileOutputStream(FileDescriptor.out), true, "UTF-8");
        System.setOut(System.err);
        Looper.prepareMainLooper();
        Class<?> at = Class.forName("android.app.ActivityThread");
        Object thread = Hidden.call(Hidden.method(at, "systemMain"), null);
        Context system = (Context) Hidden.call(Hidden.method(at, "getSystemContext"), thread);
        Injector injector = new Injector(system);
        BufferedReader stdin = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));
        String line;
        while ((line = stdin.readLine()) != null) {
            out.println(injector.reply(line).toString());
            out.flush();
        }
    }

    private JSONObject reply(String line) throws org.json.JSONException {
        JSONObject result = new JSONObject();
        long seq = -1;
        try {
            Object value = new JSONTokener(line).nextValue();
            if (!(value instanceof JSONObject)) throw new IllegalArgumentException("not object");
            JSONObject frame = (JSONObject) value;
            seq = frame.optLong("seq", -1);
            result.put("seq", seq);
            inject(frame.getJSONObject("m"));
            return result.put("ok", true);
        } catch (Failure f) {
            return result.put("seq", seq).put("ok", false).put("err", f.code);
        } catch (Exception e) {
            e.printStackTrace(System.err);
            return result.put("seq", seq).put("ok", false).put("err", "bad_request");
        }
    }

    private static final class Failure extends Exception {
        final String code;
        Failure(String code) { this.code = code; }
    }

    private void inject(JSONObject m) throws Exception {
        String pkg = m.optString("to", "");
        if (pkg.isEmpty()) throw new Failure("bad_request");
        int serial = m.optInt("user_id", 0);
        UserHandle user = resolveUser(serial);
        ComponentName receiver = GMS.equals(pkg) ? resolveGmsReceiver(user) : resolveReceiver(pkg, user);
        if (receiver == null) throw new Failure("no_receiver");

        Intent intent = new Intent(ACTION).setPackage(pkg).setComponent(receiver);
        intent.addFlags(FLAG_INCLUDE_STOPPED_PACKAGES | FLAG_RECEIVER_FOREGROUND);
        // GMS's own messages (Find My Device, sign-in prompts) go to its internal
        // receiver, which routes them by category like GMS's own dispatch does.
        if (GMS.equals(pkg)) intent.addCategory(pkg);
        JSONObject data = m.optJSONObject("data");
        if (data != null) {
            for (Iterator<String> it = data.keys(); it.hasNext(); ) {
                String k = it.next();
                intent.putExtra(k, data.optString(k));
            }
        }
        // Trusted metadata overrides any app-supplied key of the same name.
        putIfPresent(intent, "from", m.optString("from", ""));
        putIfPresent(intent, "google.message_id", m.optString("message_id", ""));
        long sent = m.optLong("sent_time", 0);
        if (sent > 0) intent.putExtra("google.sent_time", sent);
        putIfPresent(intent, "collapse_key", m.optString("collapse_id", ""));
        String raw = m.optString("raw_data_b64", "");
        if (!raw.isEmpty()) intent.putExtra("rawData", Base64.decode(raw, Base64.DEFAULT));

        Bundle options = buildAllowlist();
        sendAsUser(intent, user, options);
    }

    private static void putIfPresent(Intent intent, String key, String value) {
        if (value != null && !value.isEmpty()) intent.putExtra(key, value);
    }

    private UserHandle resolveUser(int serial) throws Exception {
        if (serial == 0) {
            return (UserHandle) Hidden.call(Hidden.method(UserHandle.class, "of", int.class), null, 0);
        }
        Object um = system.getSystemService("user");
        Method m = Hidden.method(um.getClass(), "getUserForSerialNumber", long.class);
        UserHandle h = (UserHandle) Hidden.call(m, um, (long) serial);
        if (h == null) throw new Failure("bad_request"); // never fall back to user 0
        return h;
    }

    private ComponentName resolveReceiver(String pkg, UserHandle user) throws Exception {
        PackageManager pm = system.getPackageManager();
        Intent query = new Intent(ACTION).setPackage(pkg);
        int flags = 0x00080000 /*MATCH_DIRECT_BOOT_AWARE*/ | 0x00040000 /*MATCH_DIRECT_BOOT_UNAWARE*/
                | 0x00008000 /*MATCH_DISABLED_UNTIL_USED_COMPONENTS*/;
        int userId = ((Number) Hidden.call(Hidden.method(UserHandle.class, "getIdentifier"), user)).intValue();
        Method q = Hidden.variants(pm.getClass(), "queryBroadcastReceiversAsUser",
                new Class<?>[]{Intent.class, int.class, int.class});
        Object res = Hidden.call(q, pm, query, flags, userId);
        if (!(res instanceof List)) throw new Failure("no_package");
        List<?> list = (List<?>) res;
        ComponentName firstEnabled = null, firebase = null;
        // The query already applies each component's current enabled state. ai.enabled is
        // only the manifest default: Instagram declares its Firebase receiver disabled and
        // turns it on at run time, so checking it would drop the receiver that is live.
        for (Object o : list) {
            ActivityInfo ai = ((ResolveInfo) o).activityInfo;
            if (ai == null) continue;
            ComponentName cn = new ComponentName(ai.packageName, ai.name);
            if (firstEnabled == null) firstEnabled = cn;
            if (ai.name != null && ai.name.contains("FirebaseInstanceIdReceiver")) firebase = cn;
        }
        return firebase != null ? firebase : firstEnabled;
    }

    // GMS's own messages are handled by its internal receiver; anything else
    // there is not a safe target, so fail rather than guess.
    private ComponentName resolveGmsReceiver(UserHandle user) throws Exception {
        PackageManager pm = system.getPackageManager();
        // No category in the query: an explicit broadcast ignores it, and the
        // receiver's filter need not list it.
        Intent query = new Intent(ACTION).setPackage(GMS);
        int userId = ((Number) Hidden.call(Hidden.method(UserHandle.class, "getIdentifier"), user)).intValue();
        Method q = Hidden.variants(pm.getClass(), "queryBroadcastReceiversAsUser",
                new Class<?>[]{Intent.class, int.class, int.class});
        Object res = Hidden.call(q, pm, query, 0x00080000 | 0x00040000, userId);
        if (!(res instanceof List)) throw new Failure("no_package");
        for (Object o : (List<?>) res) {
            ActivityInfo ai = ((ResolveInfo) o).activityInfo;
            if (ai != null && GMS.equals(ai.packageName) && ai.name != null
                    && ai.name.endsWith("GmsIntentOperationService$PersistentInternalReceiver")) {
                return new ComponentName(ai.packageName, ai.name);
            }
        }
        return null;
    }

    private Bundle buildAllowlist() throws Exception {
        Class<?> bo = Class.forName("android.app.BroadcastOptions");
        Object opts = Hidden.call(Hidden.method(bo, "makeBasic"), null);
        try {
            // (durationMs, type=TEMPORARY_ALLOW_LIST_TYPE_FOREGROUND_SERVICE_ALLOWED,
            //  reasonCode=REASON_PUSH_MESSAGING, reason)
            Hidden.call(Hidden.method(bo, "setTemporaryAppAllowlist", long.class, int.class, int.class, String.class),
                    opts, 15000L, 0, 101, "xpush-fcm");
        } catch (NoSuchMethodException e) {
            Hidden.call(Hidden.method(bo, "setTemporaryAppWhitelistDuration", long.class), opts, 15000L);
        }
        return (Bundle) Hidden.call(Hidden.method(bo, "toBundle"), opts);
    }

    private void sendAsUser(Intent intent, UserHandle user, Bundle options) throws Exception {
        Class<?> c = system.getClass();
        try {
            Method m = Hidden.method(c, "sendBroadcastAsUser", Intent.class, UserHandle.class, String.class, Bundle.class);
            Hidden.call(m, system, intent, user, null, options);
            return;
        } catch (NoSuchMethodException ignored) {
            // fall through to the 3-arg form without options
        }
        Method m = Hidden.method(c, "sendBroadcastAsUser", Intent.class, UserHandle.class, String.class);
        Hidden.call(m, system, intent, user, null);
    }
}
