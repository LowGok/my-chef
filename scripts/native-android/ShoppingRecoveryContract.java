package com.gkldevelopment.mychef.preview;

import java.io.IOException;

public final class ShoppingRecoveryContract {
    private static final String ORIGINAL = "a".repeat(32);
    private static final String RECREATED = "b".repeat(32);
    private static final ShoppingRecovery.Snapshot PENDING =
            new ShoppingRecovery.Snapshot("1", ORIGINAL, "protected edits", "c".repeat(64));
    private static final ShoppingRecovery.Snapshot OTHER =
            new ShoppingRecovery.Snapshot("2", RECREATED, "other edits", null);

    private static final class Slot implements ShoppingRecovery.Slot {
        ShoppingRecovery.Snapshot stored;
        boolean interruptPark;
        boolean corruptWrite;
        int reads;
        int writes;

        Slot(ShoppingRecovery.Snapshot initial) { stored = initial; }

        @Override public ShoppingRecovery.Snapshot read() { reads++; return stored; }

        @Override public void write(ShoppingRecovery.Snapshot snapshot) throws IOException {
            writes++;
            stored = corruptWrite ? new ShoppingRecovery.Snapshot(snapshot.owner(), snapshot.instance(), "corrupt", snapshot.receipt()) : snapshot;
            if (interruptPark) throw new IOException("stopped after writing");
        }

        @Override public void erase() { stored = null; }
    }

    private interface Checked { void run() throws Exception; }

    private static void refuses(Checked action) throws Exception {
        try {
            action.run();
            throw new AssertionError("Action should have been rejected");
        } catch (IOException expected) {
            // Expected protected transaction refusal.
        }
    }

    private static void require(boolean expected, String description) {
        if (!expected) throw new AssertionError(description);
    }

    public static void main(String[] args) throws Exception {
        Slot active = new Slot(PENDING);
        Slot held = new Slot(null);
        held.interruptPark = true;
        refuses(() -> ShoppingRecovery.prepare(active, held, "1", RECREATED, () -> true));
        require(PENDING.equals(active.stored) && PENDING.equals(held.stored), "crash left two matching protected copies");

        held.interruptPark = false;
        int[] checks = {0};
        refuses(() -> ShoppingRecovery.prepare(active, held, "1", RECREATED, () -> ++checks[0] < 1));
        require(PENDING.equals(active.stored) && PENDING.equals(held.stored), "cancelled park kept both copies");
        require(ShoppingRecovery.prepare(active, held, "1", RECREATED, () -> true), "recreated owner can detach the old pending queue");
        require(active.stored == null && PENDING.equals(held.stored) && held.writes == 1, "retry verified escrow without replacing it");

        active.write(OTHER);
        require(!ShoppingRecovery.prepare(active, held, "2", RECREATED, () -> true), "second account can reopen its own queue");
        require(OTHER.equals(active.stored) && PENDING.equals(held.stored), "active queue and held copy stayed distinct");
        refuses(() -> ShoppingRecovery.prepare(active, held, "1", ORIGINAL, () -> true));
        require(OTHER.equals(active.stored) && PENDING.equals(held.stored), "restore never overwrote active ordinary edits");

        active.erase();
        active.interruptPark = true;
        refuses(() -> ShoppingRecovery.prepare(active, held, "1", ORIGINAL, () -> true));
        require(PENDING.equals(active.stored) && PENDING.equals(held.stored), "crash after reattach kept both copies");
        active.interruptPark = false;
        require(!ShoppingRecovery.prepare(active, held, "1", ORIGINAL, () -> true), "matching restart resumes existing pending queue");
        require(PENDING.equals(active.stored) && held.stored == null, "exact restored copy remains pending and held copy is retired");

        Slot unverifiable = new Slot(null);
        unverifiable.corruptWrite = true;
        refuses(() -> ShoppingRecovery.prepare(active, unverifiable, "2", RECREATED, () -> true));
        require(PENDING.equals(active.stored) && unverifiable.reads >= 2, "readback mismatch prevents detach");
        refuses(() -> ShoppingRecovery.prepare(active, unverifiable, "1", ORIGINAL, () -> true));
        require(PENDING.equals(active.stored), "divergent recovery copies fail closed");
        System.out.println("Shopping transfer preserves separate accounts and resumes verified copies after interruption.");
    }
}
