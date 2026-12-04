package xpush;

import android.content.Context;
import android.content.pm.PackageManager;
import android.os.Handler;
import android.os.Looper;
import java.io.BufferedReader;
import java.io.FileDescriptor;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStreamReader;
import java.io.PrintStream;
import java.nio.charset.StandardCharsets;
import java.util.concurrent.FutureTask;
import org.json.JSONException;
import org.json.JSONObject;
import org.json.JSONTokener;

public final class Notifier {
    private Notifier() {}

    public static void main(String[] args) throws Exception {
        if (args.length != 2) throw new IllegalArgumentException("Expected package and user id");
        String pkg = args[0];
        int user = Integer.parseInt(args[1]);
        PrintStream protocol = new PrintStream(new FileOutputStream(FileDescriptor.out), true, "UTF-8");
        System.setOut(System.err);
        Looper.prepareMainLooper();
        Class<?> at = Class.forName("android.app.ActivityThread");
        Object thread = Hidden.call(Hidden.method(at, "systemMain"), null);
        Context system = (Context) Hidden.call(Hidden.method(at, "getSystemContext"), thread);
        Dispatcher dispatcher = new Dispatcher(system, pkg, user);
        Handler main = new Handler(Looper.getMainLooper());
        new Thread(() -> read(protocol, main, dispatcher), "xpush-stdin").start();
        Looper.loop();
    }

    private static void read(PrintStream protocol, Handler main, Dispatcher dispatcher) {
        int exit = 0;
        try (BufferedReader stdin = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8))) {
            String line;
            while ((line = readFrame(stdin)) != null) {
                String request = line;
                FutureTask<JSONObject> task = new FutureTask<>(() -> reply(request, dispatcher));
                if (!main.post(task)) throw new IllegalStateException("Main looper stopped");
                protocol.println(task.get().toString());
                protocol.flush();
                if (protocol.checkError() || dispatcher.needsRestart()) {
                    exit = 1;
                    break;
                }
            }
        } catch (Exception e) {
            e.printStackTrace(System.err);
            exit = 1;
        }
        System.exit(exit);
    }

    private static String readFrame(BufferedReader input) throws IOException {
        // Even fully escaped protocol fields fit well below this limit. Drain oversized lines.
        final int limit = 256 * 1024;
        StringBuilder line = new StringBuilder();
        int ch;
        while ((ch = input.read()) != -1 && ch != '\n') {
            if (line.length() <= limit) line.append((char) ch);
        }
        if (ch == -1 && line.length() == 0) return null;
        return line.length() > limit ? "" : line.toString();
    }

    private static JSONObject reply(String line, Dispatcher dispatcher) throws JSONException {
        JSONObject result = new JSONObject();
        try {
            JSONTokener parser = new JSONTokener(line);
            Object value = parser.nextValue();
            if (!(value instanceof JSONObject) || parser.nextClean() != 0) throw new JSONException("Expected object");
            JSONObject frame = (JSONObject) value;
            String op = frame.optString("op");
            boolean ping = op.equals("ping");
            long seq = Request.integer(frame, "seq", Long.MAX_VALUE, ping);
            if (frame.has("seq")) result.put("seq", seq);
            if (!ping) dispatcher.handle(new Request(frame, op, seq));
            return result.put("ok", true);
        } catch (JSONException | StackOverflowError e) {
            return error(result, "bad_request", "Invalid JSON or request field");
        } catch (PackageManager.NameNotFoundException e) {
            return error(result, "no_package", "Package is not installed for this user");
        } catch (Dispatcher.Failure e) {
            return error(result, e.code, e.getMessage());
        } catch (Exception | LinkageError e) {
            e.printStackTrace(System.err);
            return error(result, "temporary", e.getClass().getSimpleName());
        }
    }

    private static JSONObject error(JSONObject result, String code, String message) throws JSONException {
        return result.put("ok", false).put("err", code).put("msg", message);
    }
}
