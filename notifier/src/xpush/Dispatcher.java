package xpush;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.content.Context;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.os.DeadObjectException;
import android.os.IBinder;
import android.os.UserHandle;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.util.Collections;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;

final class Dispatcher {
    static final class Failure extends Exception {
        final String code;
        Failure(String code, String message) {
            super(message);
            this.code = code;
        }
    }

    private static final class Target {
        final Context context;
        final int uid;
        final long version, update;
        final Set<String> channels = new HashSet<>();
        Target(Context context, int uid, PackageInfo info) {
            this.context = context;
            this.uid = uid;
            version = info.getLongVersionCode();
            update = info.lastUpdateTime;
        }
    }

    private static final Class<?> S = String.class, I = int.class;
    private final Context system;
    private final Map<String, Target> targets = new HashMap<>();
    private final Presentation presentation = new Presentation();
    private final AutoIcon autoIcon = new AutoIcon();
    private final Class<?> manager = Class.forName("android.app.INotificationManager");
    private Object service;
    private int deadRequests;

    Dispatcher(Context system) throws Exception {
        this.system = system;
    }

    boolean needsRestart() { return deadRequests >= 3; }

    void handle(Request r) throws Exception {
        String key = r.user + ":" + r.pkg;
        for (int attempt = 0; ; attempt++) {
            try {
                if (service == null) service = connect();
                Target target = target(r, key);
                if (r.op.equals("cancel")) cancel(r);
                else post(r, target);
                deadRequests = 0;
                return;
            } catch (Exception e) {
                targets.remove(key);
                if (!binderDied(e)) {
                    deadRequests = 0;
                    throw e;
                }
                service = null;
                targets.clear();
                if (attempt == 1) {
                    deadRequests++;
                    throw new Failure("temporary", "Notification service disconnected");
                }
            }
        }
    }

    private static boolean binderDied(Throwable e) {
        for (Throwable cause = e; cause != null; cause = cause.getCause()) {
            if (cause instanceof DeadObjectException) return true;
        }
        return false;
    }

    private Object connect() throws Exception {
        Class<?> sm = Class.forName("android.os.ServiceManager");
        IBinder binder = (IBinder) Hidden.call(Hidden.method(sm, "getService", S), null, "notification");
        if (binder == null || !binder.isBinderAlive()) throw new DeadObjectException();
        Class<?> stub = Class.forName("android.app.INotificationManager$Stub");
        return Hidden.call(Hidden.method(stub, "asInterface", IBinder.class), null, binder);
    }

    private Target target(Request r, String key) throws Exception {
        PackageManager pm = system.getPackageManager();
        Method getInfo = Hidden.method(PackageManager.class, "getPackageInfoAsUser", S, I, I);
        PackageInfo info = (PackageInfo) Hidden.call(getInfo, pm, r.pkg, 0, r.user);
        Target cached = targets.get(key);
        if (cached != null && cached.version == info.getLongVersionCode() && cached.update == info.lastUpdateTime
                && info.applicationInfo != null && cached.uid == info.applicationInfo.uid) return cached;
        UserHandle user = (UserHandle) Hidden.call(Hidden.method(UserHandle.class, "of", I), null, r.user);
        Method create = Hidden.method(Context.class, "createPackageContextAsUser", S, I, UserHandle.class);
        Context context = (Context) Hidden.call(create, system, r.pkg, Context.CONTEXT_IGNORE_SECURITY, user);
        int uid = (int) Hidden.call(Hidden.method(PackageManager.class, "getPackageUidAsUser", S, I, I),
                pm, r.pkg, 0, r.user);
        Target result = new Target(context, uid, info);
        targets.put(key, result);
        return result;
    }

    private void cancel(Request r) throws Exception {
        Method method = Hidden.variants(manager, "cancelNotificationWithTag",
                new Class<?>[]{S, S, S, I, I}, new Class<?>[]{S, S, I, I});
        if (method.getParameterCount() == 5) Hidden.call(method, service, r.pkg, "android", r.tag, r.id, r.user);
        else Hidden.call(method, service, r.pkg, r.tag, r.id, r.user);
    }

    private void post(Request r, Target target) throws Exception {
        boolean enabled = (boolean) Hidden.call(Hidden.method(manager, "areNotificationsEnabledForPackage", S, I),
                service, r.pkg, target.uid);
        if (!enabled) throw new Failure("notifications_disabled", "App notifications are disabled");
        String id = channelId(r.channel);
        Method getChannel = Hidden.method(manager, "getNotificationChannelForPackage", S, I, S, S, boolean.class);
        NotificationChannel current = (NotificationChannel) Hidden.call(getChannel, service, r.pkg, target.uid,
                id, null, false);
        if (!target.channels.contains(id)) {
            Class<?> slice = Class.forName("android.content.pm.ParceledListSlice");
            // Re-register existing channels with their stored settings after a cache reset.
            NotificationChannel channel = current != null ? current : new NotificationChannel(id, r.channel, r.importance);
            Object list = slice.getConstructor(List.class).newInstance(Collections.singletonList(channel));
            Hidden.call(Hidden.method(manager, "createNotificationChannelsForPackage", S, I, slice),
                    service, r.pkg, target.uid, list);
            target.channels.add(id);
            current = (NotificationChannel) Hidden.call(getChannel, service, r.pkg, target.uid, id, null, false);
        }
        if (current == null) throw new Failure("temporary", "Channel disappeared");
        if (current.getImportance() == NotificationManager.IMPORTANCE_NONE)
            throw new Failure("channel_disabled", "Channel is disabled");
        Notification n = presentation.build(target.context, r, id,
                r.smallIcon.isEmpty() ? autoIcon.get(target.context, r.pkg, target.version, service) : null);
        Hidden.call(Hidden.method(manager, "enqueueNotificationWithTag", S, S, S, I, Notification.class, I),
                service, r.pkg, "android", r.tag, r.id, n, r.user);
    }

    static String channelId(String name) throws Exception {
        byte[] digest = MessageDigest.getInstance("SHA-1").digest(name.getBytes(StandardCharsets.UTF_8));
        StringBuilder id = new StringBuilder("xpush_");
        for (int i = 0; i < 4; i++) {
            id.append(Character.forDigit((digest[i] & 255) >>> 4, 16));
            id.append(Character.forDigit(digest[i] & 15, 16));
        }
        return id.toString();
    }
}
