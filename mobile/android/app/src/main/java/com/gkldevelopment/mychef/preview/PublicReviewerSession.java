package com.gkldevelopment.mychef.preview;

import java.io.IOException;
import java.util.HashMap;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.TimeUnit;
import java.util.function.LongSupplier;

/** Holds only the public reviewer exchange, independent of protected Pilot storage. */
final class PublicReviewerSession {
    private static final String LOGICAL = "/api/native/v1/";
    private static final String LOGIN = "reviewer/login";
    private static final String LOGOUT = "reviewer/logout";
    private static final long CANCEL_TTL = TimeUnit.SECONDS.toNanos(20);
    // The server caps reviewer grants at 30 minutes. Starting at receipt is conservative.
    private static final long SESSION_TTL = TimeUnit.MINUTES.toNanos(30);
    private final LongSupplier monotonic;
    private final Map<String, Operation> active = new HashMap<>();
    private final Map<String, Long> canceled = new LinkedHashMap<>();
    private long revision;
    private String bearer;
    private String loginID;
    private long bearerDeadline;
    private String revokeOnly;
    private long revokeDeadline;
    private boolean revokeExpired;
    private boolean closed;

    PublicReviewerSession() { this(System::nanoTime); }

    PublicReviewerSession(LongSupplier monotonic) { this.monotonic = monotonic; }

    interface Fetch {
        Reply request(Operation op, String path, String method, byte[] body, String token, String proof, int limit)
            throws Exception;
    }

    interface ReadField {
        Object read(byte[] json, String name) throws Exception;
    }

    static final class Reply {
        final int status;
        final Map<String, String> headers;
        final byte[] body;

        Reply(int status, Map<String, String> headers, byte[] body) {
            this.status = status;
            this.headers = headers;
            this.body = body;
        }

        static Reply empty(int status) {
            return new Reply(status, java.util.Collections.emptyMap(), new byte[0]);
        }
    }

    final class Operation {
        final String id;
        final String suffix;
        final String method;
        final byte[] body;
        final long revision;
        final String token;
        final boolean expiredRevocation;
        private Runnable cancelNetwork;
        private boolean canceled;

        private Operation(String id, String suffix, String method, byte[] body, long revision, String token, boolean expiredRevocation) {
            this.id = id;
            this.suffix = suffix;
            this.method = method;
            this.body = body;
            this.revision = revision;
            this.token = token;
            this.expiredRevocation = expiredRevocation;
        }

        void bindNetwork(Runnable cancel) throws IOException {
            synchronized (PublicReviewerSession.this) {
                check(this);
                cancelNetwork = cancel;
            }
        }
    }

    synchronized Operation begin(String id, String path, String method, Map<String, String> headers, byte[] body) throws IOException {
        expireCancellations();
        if (closed || active.containsKey(id) || canceled.containsKey(id) ||
            headers.keySet().stream().anyMatch(key -> !"accept".equals(key) && !"content-type".equals(key))) {
            throw new IOException("Public reviewer request rejected");
        }
        String suffix = route(path, method, body);
        if (revokeOnly != null && monotonic.getAsLong() - revokeDeadline >= 0) {
            revokeOnly = null;
            revokeExpired = true;
        }
        String token = bearer;
        if (LOGOUT.equals(suffix)) {
            if (active.values().stream().anyMatch(op -> LOGOUT.equals(op.suffix)))
                throw new IOException("Public reviewer sign-out is in progress");
            if (bearer != null) {
                revokeDeadline = bearerDeadline;
                revokeExpired = monotonic.getAsLong() - revokeDeadline >= 0;
                revokeOnly = revokeExpired ? null : bearer;
            }
            token = revokeOnly;
            bearer = null;
            loginID = null;
            revision++;
        } else {
            if (active.size() >= 16) throw new IOException("Public reviewer request rejected");
            if (LOGIN.equals(suffix)) {
                if (revokeOnly != null || bearer != null)
                    throw new IOException("Public reviewer sign-out is required before login");
                revokeExpired = false;
                loginID = id;
                revision++;
            }
        }
        Operation op = new Operation(id, suffix, method, body, revision, token, revokeExpired);
        active.put(id, op);
        return op;
    }

    Reply execute(Operation op, Fetch fetch, ReadField field) throws Exception {
        check(op);
        if (LOGIN.equals(op.suffix)) {
            Reply challenge = fetch.request(op, "reviewer/challenge", "POST", null, null, null, 4096);
            check(op);
            if (challenge.status != 200) return failure(challenge);
            String proof = exactField(field, challenge.body, "proof", "[A-Za-z0-9_-]{43}");
            Reply login = fetch.request(op, LOGIN, "POST", op.body, null, proof, 4096);
            check(op);
            if (login.status != 200) return failure(login);
            String token = exactField(field, login.body, "token", "[a-f0-9]{64}");
            synchronized (this) {
                check(op);
                bearer = token;
                bearerDeadline = monotonic.getAsLong() + SESSION_TTL;
            }
            return Reply.empty(204);
        }
        if (LOGOUT.equals(op.suffix)) {
            if (op.token == null) return Reply.empty(op.expiredRevocation ? 410 : 204);
            Reply answer;
            try {
                answer = fetch.request(op, LOGOUT, "POST", null, op.token, null, 4096);
            } catch (IOException ignored) {
                return Reply.empty(503);
            }
            if (answer.status != 204) return Reply.empty(503);
            synchronized (this) {
                if (op.token.equals(revokeOnly)) revokeOnly = null;
            }
            return Reply.empty(204);
        }
        if (op.token == null) return Reply.empty(401);
        Reply reply = fetch.request(op, op.suffix, op.method, op.body, op.token, null, 2 * 1024 * 1024);
        synchronized (this) {
            check(op);
            if (reply.status == 401 || reply.status == 403) {
                bearer = null;
                loginID = null;
                revision++;
            }
        }
        return reply;
    }

    synchronized void finish(Operation op) {
        active.remove(op.id, op);
    }

    synchronized void cancel(String id) {
        expireCancellations();
        if (canceled.size() >= 64) canceled.remove(canceled.keySet().iterator().next());
        canceled.put(id, System.nanoTime() + CANCEL_TTL);
        if (id.equals(loginID)) {
            bearer = null;
            loginID = null;
            revision++;
        }
        Operation op = active.get(id);
        if (op != null) {
            op.canceled = true;
            if (op.cancelNetwork != null) op.cancelNetwork.run();
        }
    }

    synchronized void close() {
        closed = true;
        bearer = null;
        revokeOnly = null;
        loginID = null;
        for (Operation op : active.values()) {
            if (op.cancelNetwork != null) op.cancelNetwork.run();
        }
        active.clear();
        canceled.clear();
    }

    private synchronized void check(Operation op) throws IOException {
        if (closed || op.canceled || active.get(op.id) != op ||
                (!LOGOUT.equals(op.suffix) && op.revision != revision))
            throw new IOException("Public reviewer policy changed");
    }

    private void expireCancellations() {
        long now = System.nanoTime();
        canceled.values().removeIf(until -> now - until >= 0);
    }

    private static Reply failure(Reply result) {
        return Reply.empty(result.status >= 400 ? result.status : 502);
    }

    private static String exactField(ReadField reader, byte[] json, String name, String regex) throws Exception {
        Object value = reader.read(json, name);
        if (!(value instanceof String) || !((String)value).matches(regex))
            throw new IOException("Unexpected public reviewer response");
        return (String)value;
    }

    private static String route(String path, String method, byte[] body) throws IOException {
        if (!path.startsWith(LOGICAL)) throw new IOException("Invalid public reviewer route");
        String suffix = path.substring(LOGICAL.length());
        if (LOGIN.equals(suffix) && "POST".equals(method) && body != null && body.length > 0 && body.length <= 4096)
            return suffix;
        if (body == null && (("reviewer/profile".equals(suffix) && "GET".equals(method)) ||
                            (LOGOUT.equals(suffix) && "POST".equals(method)))) return suffix;
        if (suffix.matches("shopping/[0-9]{4}-[0-9]{2}-[0-9]{2}") &&
            (("GET".equals(method) && body == null) ||
             ("PUT".equals(method) && body != null && body.length > 0 && body.length <= 65536))) return suffix;
        if ("GET".equals(method) && body == null && suffix.length() <= 134 && suffix.matches("menus\\?[a-z0-9=&-]+")) {
            Set<String> names = new HashSet<>();
            for (String item : suffix.substring(6).split("&", -1)) {
                int equals = item.indexOf('=');
                String name = equals < 0 ? item : item.substring(0, equals);
                if (!name.matches("from|to|limit|offset") || !names.add(name))
                    throw new IOException("Invalid public reviewer query");
            }
            return suffix;
        }
        throw new IOException("Invalid public reviewer route");
    }
}
