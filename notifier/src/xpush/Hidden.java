package xpush;

import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;
import java.util.Arrays;

final class Hidden {
    private Hidden() {}

    static Method method(Class<?> owner, String name, Class<?>... types) throws NoSuchMethodException {
        return variants(owner, name, types);
    }

    static Method variants(Class<?> owner, String name, Class<?>[]... signatures) throws NoSuchMethodException {
        for (Class<?>[] signature : signatures) {
            try {
                return owner.getMethod(name, signature);
            } catch (NoSuchMethodException ignored) {
                // Try the next known framework signature.
            }
        }
        System.err.println("Missing " + owner.getName() + "." + name + " " + Arrays.deepToString(signatures));
        for (Method candidate : owner.getMethods()) {
            if (candidate.getName().equals(name)) System.err.println("  candidate: " + candidate);
        }
        throw new NoSuchMethodException(owner.getName() + "." + name);
    }

    static Object call(Method method, Object receiver, Object... args) throws Exception {
        try {
            return method.invoke(receiver, args);
        } catch (InvocationTargetException e) {
            Throwable cause = e.getCause();
            if (cause instanceof Exception) throw (Exception) cause;
            if (cause instanceof Error) throw (Error) cause;
            throw e;
        }
    }
}
