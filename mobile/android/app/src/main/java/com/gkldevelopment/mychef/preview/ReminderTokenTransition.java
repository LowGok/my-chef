package com.gkldevelopment.mychef.preview;

import java.util.function.BooleanSupplier;
import java.util.function.Consumer;

/** Binds FCM acquisition to the app lane before publishing a token to the bridge. */
final class ReminderTokenTransition {
    interface Binding {
        String read();
        boolean write(String value);
    }

    interface Provider {
        void token(Consumer<String> complete);
        void retire(Consumer<Boolean> complete);
    }

    static void acquire(String scope, Binding binding, Provider provider, BooleanSupplier current,
                        Consumer<String> complete) {
        if (!current.getAsBoolean()) return;
        String existing = binding.read();
        if (scope.equals(existing) || (existing == null && scope.startsWith("app:"))) {
            if (existing == null && !binding.write(scope)) {
                complete.accept(null);
                return;
            }
            provider.token(value -> {
                if (current.getAsBoolean() && scope.equals(binding.read())) {
                    complete.accept(valid(value) ? value : null);
                }
            });
            return;
        }

        String pending = "pending:" + scope;
        if (!binding.write(pending)) {
            complete.accept(null);
            return;
        }
        provider.token(previous -> {
            if (!current.getAsBoolean() || !pending.equals(binding.read())) return;
            if (!valid(previous)) {
                complete.accept(null);
                return;
            }
            provider.retire(retired -> {
                if (!current.getAsBoolean() || !pending.equals(binding.read())) return;
                if (!retired) {
                    complete.accept(null);
                    return;
                }
                provider.token(fresh -> {
                    if (!current.getAsBoolean() || !pending.equals(binding.read())) return;
                    boolean renewed = valid(fresh) && !fresh.equals(previous) && binding.write(scope);
                    complete.accept(renewed ? fresh : null);
                });
            });
        });
    }

    private static boolean valid(String token) {
        return token != null && token.matches("[A-Za-z0-9_:-]{32,512}");
    }

    private ReminderTokenTransition() {}
}
