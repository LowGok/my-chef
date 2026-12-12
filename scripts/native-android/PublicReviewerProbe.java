package com.gkldevelopment.mychef.preview;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;

public final class PublicReviewerProbe {
    private static final String PREFIX = "/api/native/v1/";
    private static final String PROOF = "p".repeat(43), TOKEN = "a".repeat(64);
    private static final byte[] LOGIN = "{\"fixture\":true}".getBytes(StandardCharsets.UTF_8);
    private static final PublicReviewerSession.ReadField FIELD =
        (json, field) -> new String(json, StandardCharsets.UTF_8);

    private static void require(boolean value) {
        if (!value) throw new AssertionError("Unexpected reviewer session behavior");
    }

    private static PublicReviewerSession.Reply fixture(String text) {
        return new PublicReviewerSession.Reply(200, Map.of(), text.getBytes(StandardCharsets.UTF_8));
    }

    private static void logoutNeedsConfirmation(PublicReviewerSession.Fetch transport) throws Exception {
        var session = new PublicReviewerSession();
        var login = session.begin("login", PREFIX + "reviewer/login", "POST", Map.of(), LOGIN);
        require(session.execute(login, transport, FIELD).status == 204);
        session.finish(login);

        var logout = session.begin("first-logout", PREFIX + "reviewer/logout", "POST", Map.of(), null);
        var profile = session.begin("after-local-logout", PREFIX + "reviewer/profile", "GET", Map.of(), null);
        require(session.execute(profile, transport, FIELD).status == 401);
        session.finish(profile);
        var unavailable = session.execute(logout, (op, path, method, body, token, proof, limit) -> {
            require(path.equals("reviewer/logout") && method.equals("POST") && TOKEN.equals(token) && proof == null);
            throw new IOException("fixture network unavailable");
        }, FIELD);
        if (unavailable.status == 204) throw new AssertionError("A failed remote revocation returned 204");
        session.finish(logout);

        try {
            session.begin("overlap-login", PREFIX + "reviewer/login", "POST", Map.of(), LOGIN);
            throw new AssertionError("A new login could replace unconfirmed revocation");
        } catch (IOException expected) {}
        var retry = session.begin("unconfirmed-status", PREFIX + "reviewer/logout", "POST", Map.of(), null);
        require(session.execute(retry, (op, path, method, body, token, proof, limit) -> {
            require(TOKEN.equals(token));
            return PublicReviewerSession.Reply.empty(200);
        }, FIELD).status != 204);
        session.finish(retry);

        var canceled = session.begin("canceled-revoke", PREFIX + "reviewer/logout", "POST", Map.of(), null);
        session.cancel("canceled-revoke");
        try {
            session.execute(canceled, transport, FIELD);
            throw new AssertionError("A canceled revoke reported completion");
        } catch (IOException expected) {
            session.finish(canceled);
        }
        var finalRetry = session.begin("confirmed", PREFIX + "reviewer/logout", "POST", Map.of(), null);
        require(session.execute(finalRetry, (op, path, method, body, token, proof, limit) -> {
            require(TOKEN.equals(token));
            return PublicReviewerSession.Reply.empty(204);
        }, FIELD).status == 204);
        session.finish(finalRetry);

        var next = session.begin("fresh-login", PREFIX + "reviewer/login", "POST", Map.of(), LOGIN);
        require(session.execute(next, transport, FIELD).status == 204);
        session.finish(next);
        session.close();
    }

    private static void logoutExpiresWithoutClaimingRevocation(PublicReviewerSession.Fetch transport) throws Exception {
        var clock = new java.util.concurrent.atomic.AtomicLong(1);
        var session = new PublicReviewerSession(clock::get);
        var login = session.begin("login", PREFIX + "reviewer/login", "POST", Map.of(), LOGIN);
        require(session.execute(login, transport, FIELD).status == 204);
        session.finish(login);
        var logout = session.begin("offline", PREFIX + "reviewer/logout", "POST", Map.of(), null);
        require(session.execute(logout, (op, path, method, body, token, proof, limit) -> {
            throw new IOException("fixture network unavailable");
        }, FIELD).status == 503);
        session.finish(logout);
        clock.addAndGet(java.util.concurrent.TimeUnit.MINUTES.toNanos(30));
        var expired = session.begin("expired", PREFIX + "reviewer/logout", "POST", Map.of(), null);
        require(session.execute(expired, (op, path, method, body, token, proof, limit) -> {
            throw new AssertionError("An expired grant left the device");
        }, FIELD).status == 410);
        session.finish(expired);
        session.close();
    }

    public static void main(String[] args) throws Exception {
        PublicReviewerSession session = new PublicReviewerSession();
        List<String> operations = new ArrayList<>();
        PublicReviewerSession.Fetch transport = (op, path, method, body, token, proof, limit) -> {
            operations.add(path);
            if (path.equals("reviewer/challenge")) {
                require(method.equals("POST") && body == null && token == null && proof == null && limit == 4096);
                return fixture(PROOF);
            }
            if (path.equals("reviewer/login")) {
                require(method.equals("POST") && body == LOGIN && token == null && proof.equals(PROOF) && limit == 4096);
                return fixture(TOKEN);
            }
            require(token.equals(TOKEN) && proof == null);
            return PublicReviewerSession.Reply.empty(path.equals("reviewer/logout") ? 204 : 200);
        };
        for (String invalid : List.of("reviewer/challenge", "billing/checkout", "menus?userId=1",
                "menus?from=2026-12-09&from=2026-12-10", "shopping/2026-12-09?x=1")) {
            try {
                session.begin(invalid, PREFIX + invalid, "GET", Map.of(), null);
                throw new AssertionError("A forbidden route was admitted");
            } catch (IOException expected) {}
        }
        try {
            session.begin("external", PREFIX + "reviewer/login", "POST", Map.of("authorization", TOKEN), LOGIN);
            throw new AssertionError("A caller-supplied bearer was admitted");
        } catch (IOException expected) {}
        var login = session.begin("login", PREFIX + "reviewer/login", "POST", Map.of(), LOGIN);
        var response = session.execute(login, transport, FIELD);
        require(response.status == 204 && response.body.length == 0 && response.headers.isEmpty());
        session.finish(login);
        var meals = session.begin("meals", PREFIX + "menus?from=2026-12-09", "GET", Map.of(), null);
        require(session.execute(meals, transport, FIELD).status == 200);
        session.finish(meals);
        var logout = session.begin("logout", PREFIX + "reviewer/logout", "POST", Map.of(), null);
        require(session.execute(logout, transport, FIELD).status == 204);
        session.finish(logout);
        var profile = session.begin("profile", PREFIX + "reviewer/profile", "GET", Map.of(), null);
        require(session.execute(profile, transport, FIELD).status == 401);
        session.finish(profile);
        require(operations.equals(List.of("reviewer/challenge", "reviewer/login", "menus?from=2026-12-09", "reviewer/logout")));

        var canceled = session.begin("canceled", PREFIX + "reviewer/login", "POST", Map.of(), LOGIN);
        try {
            session.execute(canceled, (op, path, method, body, token, proof, limit) -> {
                require(path.equals("reviewer/challenge"));
                session.cancel("canceled");
                return fixture(PROOF);
            }, FIELD);
            throw new AssertionError("Canceled login reached credential transfer");
        } catch (IOException expected) {}
        var stable = session.begin("stable", PREFIX + "reviewer/login", "POST", Map.of(), LOGIN);
        require(session.execute(stable, transport, FIELD).status == 204);
        session.finish(stable);
        session.cancel("stable");
        var late = session.begin("late", PREFIX + "reviewer/profile", "GET", Map.of(), null);
        require(session.execute(late, transport, FIELD).status == 401);
        session.close();
        logoutNeedsConfirmation(transport);
        logoutExpiresWithoutClaimingRevocation(transport);
    }
}
