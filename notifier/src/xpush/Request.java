package xpush;

import android.app.NotificationManager;
import java.util.regex.Pattern;
import org.json.JSONException;
import org.json.JSONObject;

final class Request {
    private static final Pattern PACKAGE = Pattern.compile("[a-zA-Z][a-zA-Z0-9_]*(\\.[a-zA-Z0-9_]+)+");
    final String op, pkg, title, body, link, channel, tag, largeIcon, smallIcon;
    final int user, id, requestCode, importance;

    Request(JSONObject frame, String operation, long seq) throws JSONException {
        op = operation;
        if (!op.equals("post") && !op.equals("cancel")) throw new JSONException("Unknown operation");
        JSONObject m = frame.getJSONObject("m");
        pkg = string(m, "to", "", 255);
        if (!PACKAGE.matcher(pkg).matches()) throw new JSONException("Invalid to");
        user = (int) integer(m, "user_id", Integer.MAX_VALUE, true);
        String collapse = string(m, "collapse_id", "", 64);
        boolean post = op.equals("post");
        long targetSeq = seq;
        if (!post && collapse.isEmpty()) {
            if (!m.has("ref")) throw new JSONException("Missing collapse_id or ref");
            targetSeq = integer(m, "ref", Long.MAX_VALUE, false);
            if (targetSeq == 0) throw new JSONException("ref must be positive");
        }
        tag = collapse.isEmpty() ? "xpush" : "xpush:c:" + collapse;
        id = collapse.isEmpty() ? (int) (targetSeq & 0x7fffffffL) : 0;
        requestCode = collapse.isEmpty() ? id : tag.hashCode();
        title = string(m, "title", "", 256);
        if (post && title.isEmpty()) throw new JSONException("Missing title");
        body = string(m, "body", "", 4096);
        link = string(m, "link", "", 2048);
        String name = string(m, "channel", "推送", 40);
        channel = name.isEmpty() ? "推送" : name;
        switch (string(m, "importance", "high", 10)) {
            case "high": importance = NotificationManager.IMPORTANCE_HIGH; break;
            case "default": importance = NotificationManager.IMPORTANCE_DEFAULT; break;
            case "low": importance = NotificationManager.IMPORTANCE_LOW; break;
            default: throw new JSONException("Invalid importance");
        }
        smallIcon = string(frame, "small_icon_path", "", 4096);
        largeIcon = string(frame, "icon_path", "", 4096);
    }

    static long integer(JSONObject obj, String key, long max, boolean optional) throws JSONException {
        if (optional && !obj.has(key)) return 0;
        Object n = obj.opt(key);
        if (!(n instanceof Long || n instanceof Integer)) throw new JSONException("Invalid " + key);
        long value = ((Number) n).longValue();
        if (value < 0 || value > max) throw new JSONException("Out of range: " + key);
        return value;
    }

    private static String string(JSONObject obj, String key, String fallback, int limit) throws JSONException {
        if (obj.isNull(key)) return fallback;
        Object value = obj.get(key);
        if (!(value instanceof String)) throw new JSONException("Invalid " + key);
        String s = (String) value;
        if (s.codePointCount(0, s.length()) > limit) throw new JSONException("Too long: " + key);
        return s;
    }
}
