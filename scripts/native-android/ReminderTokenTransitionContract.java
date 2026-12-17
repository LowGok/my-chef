package com.gkldevelopment.mychef.preview;

import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.List;
import java.util.function.Consumer;

public final class ReminderTokenTransitionContract {
    private static final String PUBLIC = "public-app:synthetic-sdk";
    private static final String PILOT = "app:synthetic-sdk";
    private static final String OLD = "a".repeat(64);
    private static final String NEW = "b".repeat(64);

    private static final class Fixture implements ReminderTokenTransition.Binding, ReminderTokenTransition.Provider {
        private String marker;
        private boolean current = true;
        private boolean writable = true;
        private final ArrayDeque<Consumer<String>> reads = new ArrayDeque<>();
        private final ArrayDeque<Consumer<Boolean>> deletes = new ArrayDeque<>();
        private final List<String> results = new ArrayList<>();
        private final List<String> calls = new ArrayList<>();

        @Override public String read() { return marker; }
        @Override public boolean write(String value) {
            calls.add("write");
            if (!writable) return false;
            marker = value;
            return true;
        }
        @Override public void token(Consumer<String> complete) {
            calls.add("token");
            reads.add(complete);
        }
        @Override public void retire(Consumer<Boolean> complete) {
            calls.add("retire");
            deletes.add(complete);
        }
        void begin(String scope) {
            ReminderTokenTransition.acquire(scope, this, this, () -> current, results::add);
        }
    }

    private static void check(boolean value, String message) {
        if (!value) throw new AssertionError(message);
    }

    private static void rotate(String oldScope, String newScope) {
        Fixture f = new Fixture();
        f.marker = oldScope;
        f.begin(newScope);
        check(("pending:" + newScope).equals(f.marker), "Scope transition was not durable before SDK work");
        check(f.calls.equals(List.of("write", "token")), "Unexpected SDK request sequence");
        f.reads.remove().accept(OLD);
        check(f.results.isEmpty(), "Prior token reached new authority");
        f.deletes.remove().accept(true);
        check(f.results.isEmpty(), "Provider retirement bypassed fresh token read");
        f.reads.remove().accept(NEW);
        check(newScope.equals(f.marker) && f.results.equals(List.of(NEW)), "Fresh token did not acquire the new scope");
    }

    private static void waitForCancelledProviderOperation() {
        Fixture f = new Fixture();
        ReminderProviderWork work = new ReminderProviderWork();
        boolean[] oldCurrent = {true};
        ReminderTokenTransition.Provider oldProvider = queuedProvider(f, work, () -> oldCurrent[0]);
        ReminderTokenTransition.Provider newProvider = queuedProvider(f, work, () -> f.current);
        ReminderTokenTransition.acquire(PUBLIC, f, oldProvider, () -> oldCurrent[0], f.results::add);
        f.reads.remove().accept(OLD);
        check(f.deletes.size() == 1, "Previous provider retirement did not start");
        oldCurrent[0] = false;
        ReminderTokenTransition.acquire(PUBLIC, f, newProvider, () -> f.current, f.results::add);
        check(f.reads.isEmpty() && f.deletes.size() == 1 && f.results.isEmpty(),
                "Restarted enrollment crossed the unresolved old provider operation");
        f.deletes.remove().accept(true);
        check(f.reads.size() == 1 && f.results.isEmpty(), "New attempt did not resume after retirement settled");
        f.reads.remove().accept(OLD);
        f.deletes.remove().accept(true);
        f.reads.remove().accept(NEW);
        check(f.results.equals(List.of(NEW)), "Replacement did not publish exactly once after the old callback drained");
    }

    private static ReminderTokenTransition.Provider queuedProvider(Fixture f, ReminderProviderWork work,
                                                                    java.util.function.BooleanSupplier current) {
        return new ReminderTokenTransition.Provider() {
            @Override public void token(Consumer<String> complete) {
                work.submit(current, () -> f, (provider, settled) -> provider.token(value -> {
                    try { complete.accept(value); }
                    finally { settled.run(); }
                }), () -> complete.accept(null));
            }

            @Override public void retire(Consumer<Boolean> complete) {
                work.submit(current, () -> f, (provider, settled) -> provider.retire(success -> {
                    try { complete.accept(success); }
                    finally { settled.run(); }
                }), () -> complete.accept(false));
            }
        };
    }

    private static void recoverFromRejectedProviderStart() {
        ReminderProviderWork work = new ReminderProviderWork();
        List<String> events = new ArrayList<>();
        Runnable[] oldCompletion = { null };
        work.submit(() -> true, () -> {
            throw new IllegalStateException("synthetic SDK rejection before receiving a Task");
        }, (value, settled) -> check(false, "A rejected SDK action returned a Task"),
            () -> events.add("rejected"));
        work.submit(() -> true, () -> "live", (value, settled) -> {
            events.add(value);
            oldCompletion[0] = settled;
        }, () -> check(false, "Replacement unexpectedly rejected"));
        check(events.equals(List.of("rejected", "live")), "Synchronous failure stranded a later enrollment");
        work.submit(() -> true, () -> "queued", (value, settled) -> events.add(value),
            () -> check(false, "Queued operation unexpectedly rejected"));
        work.submit(() -> true, () -> "next", (value, settled) -> events.add(value),
            () -> check(false, "Following operation unexpectedly rejected"));
        oldCompletion[0].run();
        oldCompletion[0].run();
        check(events.equals(List.of("rejected", "live", "queued")), "A duplicate completion released another task");
    }

    public static void main(String[] args) {
        waitForCancelledProviderOperation();
        recoverFromRejectedProviderStart();
        rotate(null, PUBLIC);
        rotate(PUBLIC, PILOT);
        rotate("pending:" + PUBLIC, PILOT);
        rotate(PILOT, PUBLIC);
        rotate("pending:" + PUBLIC, PUBLIC);
        rotate("public-app:another-sdk", PUBLIC);

        Fixture stable = new Fixture();
        stable.marker = PUBLIC;
        stable.begin(PUBLIC);
        stable.reads.remove().accept(NEW);
        check(stable.calls.equals(List.of("token")) && stable.results.equals(List.of(NEW)), "Existing public opt-in was rotated");

        Fixture legacy = new Fixture();
        legacy.begin(PILOT);
        legacy.reads.remove().accept(OLD);
        check(PILOT.equals(legacy.marker) && legacy.calls.equals(List.of("write", "token")) && legacy.results.equals(List.of(OLD)),
                "First unchanged private enrollment no longer worked");

        Fixture duplicate = new Fixture();
        duplicate.begin(PUBLIC);
        duplicate.reads.remove().accept(OLD);
        duplicate.deletes.remove().accept(true);
        duplicate.reads.remove().accept(OLD);
        check(duplicate.results.size() == 1 && duplicate.results.get(0) == null, "Reissued prior token crossed the release boundary");
        check(("pending:" + PUBLIC).equals(duplicate.marker), "Invalid provider response marked transfer complete");

        Fixture revoked = new Fixture();
        revoked.begin(PUBLIC);
        revoked.current = false;
        revoked.reads.remove().accept(OLD);
        check(revoked.deletes.isEmpty() && revoked.results.isEmpty(), "Withdrawn attempt requested further provider work");

        Fixture revokedAfterDelete = new Fixture();
        revokedAfterDelete.begin(PUBLIC);
        revokedAfterDelete.reads.remove().accept(OLD);
        revokedAfterDelete.deletes.remove().accept(true);
        revokedAfterDelete.current = false;
        revokedAfterDelete.reads.remove().accept(NEW);
        check(revokedAfterDelete.results.isEmpty() && ("pending:" + PUBLIC).equals(revokedAfterDelete.marker),
                "Late fresh token escaped a revoked attempt");

        Fixture failed = new Fixture();
        failed.writable = false;
        failed.begin(PUBLIC);
        check(failed.calls.equals(List.of("write")) && failed.results.size() == 1 && failed.results.get(0) == null,
                "SDK was called before persisting a transition");

        Fixture failure = new Fixture();
        failure.begin(PUBLIC);
        failure.reads.remove().accept(OLD);
        failure.deletes.remove().accept(false);
        check(failure.reads.isEmpty() && failure.results.size() == 1 && failure.results.get(0) == null,
                "SDK fresh read followed failed retirement");

        System.out.println("FCM transition and rollback checks passed");
    }
}
