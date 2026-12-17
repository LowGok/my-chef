package com.gkldevelopment.mychef.preview;

import java.io.IOException;
import java.util.function.BooleanSupplier;

/** Moves a pending update between the ordinary and separately encrypted recovery slots. */
final class ShoppingRecovery {
    record Snapshot(String owner, String instance, String payload, String receipt) {
        boolean matches(String owner, String instance) {
            return this.owner.equals(owner) && this.instance.equals(instance);
        }
    }

    interface Slot {
        Snapshot read() throws Exception;
        void write(Snapshot snapshot) throws Exception;
        void erase() throws Exception;
    }

    private ShoppingRecovery() {}

    static boolean prepare(Slot active, Slot held, String owner, String instance,
                           BooleanSupplier current) throws Exception {
        Snapshot main = active.read();
        Snapshot saved = held.read();
        if (saved != null && saved.receipt() == null) throw new IOException("Invalid held Shopping update");
        if (main != null && main.receipt() != null) {
            if (saved != null && !saved.equals(main)) throw new IOException("Conflicting Shopping update copies");
            if (!main.matches(owner, instance)) {
                move(main, active, held, saved, current);
                return true;
            }
            if (saved != null) eraseVerified(held, current);
            return false;
        }
        if (saved == null || !saved.matches(owner, instance)) return false;
        if (main != null) throw new IOException("Sign out before restoring saved Shopping changes");
        move(saved, held, active, null, current);
        return true;
    }

    private static void move(Snapshot snapshot, Slot source, Slot destination, Snapshot previous,
                             BooleanSupplier current) throws Exception {
        if (previous == null) {
            requireCurrent(current);
            destination.write(snapshot);
        }
        // Read after the atomic write. The source survives an interrupted write or a mismatch.
        if (!snapshot.equals(destination.read())) throw new IOException("Shopping update copy did not verify");
        eraseVerified(source, current);
    }

    private static void eraseVerified(Slot slot, BooleanSupplier current) throws Exception {
        requireCurrent(current);
        slot.erase();
        if (slot.read() != null) throw new IOException("Shopping update source is still visible");
    }

    private static void requireCurrent(BooleanSupplier current) throws IOException {
        if (!current.getAsBoolean()) throw new IOException("Shopping update was cancelled");
    }
}
