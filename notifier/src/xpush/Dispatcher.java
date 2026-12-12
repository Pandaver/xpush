package xpush;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.content.Context;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.graphics.drawable.Icon;
import android.os.DeadObjectException;
import android.os.IBinder;
import android.os.Process;
import android.os.UserHandle;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.util.Collections;
import java.util.HashSet;
import java.util.List;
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
        final long version, update;
        final Set<String> channels = new HashSet<>();
        final SmallIcons smallIcons = new SmallIcons();
        Target(Context context, PackageInfo info) {
            this.context = context;
            version = info.getLongVersionCode();
            update = info.lastUpdateTime;
        }
    }

    private static final Class<?> S = String.class, I = int.class;
    private final Context system;
    private final String pkg;
    private final int userId;
    private Target cached;
    private final Presentation presentation = new Presentation();
    private final Class<?> manager = Class.forName("android.app.INotificationManager");
    private Object service;
    private int deadRequests;

    Dispatcher(Context system, String pkg, int userId) throws Exception {
        this.system = system;
        this.pkg = pkg;
        this.userId = userId;
    }

    boolean needsRestart() { return deadRequests >= 3; }

    void handle(Request r) throws Exception {
        if (!pkg.equals(r.pkg) || userId != r.user)
            throw new Failure("bad_request", "Wrong notifier target");
        for (int attempt = 0; ; attempt++) {
            try {
                if (service == null) service = connect();
                Target target = target(r);
                if (r.op.equals("cancel")) cancel(r);
                else post(r, target);
                deadRequests = 0;
                return;
            } catch (Exception e) {
                cached = null;
                if (!binderDied(e)) {
                    deadRequests = 0;
                    throw e;
                }
                service = null;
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

    private Target target(Request r) throws Exception {
        PackageManager pm = system.getPackageManager();
        Method getInfo = Hidden.method(PackageManager.class, "getPackageInfoAsUser", S, I, I);
        PackageInfo info = (PackageInfo) Hidden.call(getInfo, pm, r.pkg, 0, r.user);
        if (info.applicationInfo == null || info.applicationInfo.uid != Process.myUid())
            throw new Failure("temporary", "Package uid changed");
        if (cached != null && cached.version == info.getLongVersionCode() && cached.update == info.lastUpdateTime)
            return cached;
        UserHandle user = (UserHandle) Hidden.call(Hidden.method(UserHandle.class, "of", I), null, r.user);
        Method create = Hidden.method(Context.class, "createPackageContextAsUser", S, I, UserHandle.class);
        Context context = (Context) Hidden.call(create, system, r.pkg, Context.CONTEXT_IGNORE_SECURITY, user);
        cached = new Target(context, info);
        return cached;
    }

    private void cancel(Request r) throws Exception {
        Hidden.call(Hidden.method(manager, "cancelNotificationWithTag", S, S, S, I, I),
                service, r.pkg, r.pkg, r.tag, r.id, r.user);
    }

    private NotificationChannel channel(Request r, String id) throws Exception {
        Method method = Hidden.variants(manager, "getNotificationChannel",
                new Class<?>[]{S, I, S, S}, new Class<?>[]{S, S});
        if (method.getParameterCount() == 2)
            return (NotificationChannel) Hidden.call(method, service, r.pkg, id);
        return (NotificationChannel) Hidden.call(method, service, r.pkg, r.user, r.pkg, id);
    }

    private void post(Request r, Target target) throws Exception {
        if (!notificationsEnabled(r)) throw new Failure("notifications_disabled", "App notifications are disabled");
        String id = channelId(r.channel);
        NotificationChannel current = channel(r, id);
        if (current == null || !target.channels.contains(id)) {
            Class<?> slice = Class.forName("android.content.pm.ParceledListSlice");
            // Re-register existing channels with their stored settings after a cache reset.
            NotificationChannel channel = current != null ? current : new NotificationChannel(id, r.channel, r.importance);
            Object list = slice.getConstructor(List.class).newInstance(Collections.singletonList(channel));
            Hidden.call(Hidden.method(manager, "createNotificationChannels", S, slice), service, r.pkg, list);
            target.channels.add(id);
            current = channel(r, id);
        }
        if (current == null) throw new Failure("temporary", "Channel disappeared");
        if (current.getImportance() == NotificationManager.IMPORTANCE_NONE)
            throw new Failure("channel_disabled", "Channel is disabled");
        Icon icon = target.smallIcons.select(target.context, r, manager, service);
        Notification n = presentation.build(target.context, r, id, icon);
        Hidden.call(Hidden.method(manager, "enqueueNotificationWithTag", S, S, S, I, Notification.class, I),
                service, r.pkg, r.pkg, r.tag, r.id, n, r.user);
    }

    private boolean notificationsEnabled(Request r) throws Exception {
        try {
            return (boolean) Hidden.call(manager.getMethod("areNotificationsEnabled", S), service, r.pkg);
        } catch (NoSuchMethodException e) {
            // Android 17 dropped areNotificationsEnabled(String); the uid variant exists since Android 7.
            return (boolean) Hidden.call(Hidden.method(manager, "areNotificationsEnabledForPackage", S, I),
                    service, r.pkg, Process.myUid());
        }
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
