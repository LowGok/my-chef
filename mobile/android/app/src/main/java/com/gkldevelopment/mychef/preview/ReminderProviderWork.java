package com.gkldevelopment.mychef.preview;

import java.util.ArrayDeque;
import java.util.function.BiConsumer;
import java.util.function.BooleanSupplier;
import java.util.function.Consumer;
import java.util.function.Supplier;

/** Serializes messaging SDK operations on the Android main executor. */
final class ReminderProviderWork {
    private record Operation(BooleanSupplier current, Consumer<Runnable> start) {}
    private final ArrayDeque<Operation> pending = new ArrayDeque<>();
    private Object running;

    <T> void submit(BooleanSupplier current, Supplier<T> start,
                    BiConsumer<T, Runnable> attach, Runnable startFailed) {
        pending.addLast(new Operation(current, settled -> {
            T task;
            try {
                task = start.get();
            } catch (RuntimeException rejectedBeforeTask) {
                try {
                    startFailed.run();
                } finally {
                    settled.run();
                }
                return;
            }
            // Once the SDK returns a task, only its completion releases the queue.
            attach.accept(task, settled);
        }));
        startNext();
    }

    private void startNext() {
        if (running != null) return;
        Operation next;
        while ((next = pending.pollFirst()) != null) {
            if (!next.current().getAsBoolean()) continue;
            Object work = new Object();
            running = work;
            next.start().accept(() -> settled(work));
            return;
        }
    }

    private void settled(Object work) {
        if (running != work) return;
        running = null;
        startNext();
    }
}
