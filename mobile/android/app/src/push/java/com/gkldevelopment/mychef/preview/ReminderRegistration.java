package com.gkldevelopment.mychef.preview;

import android.content.Context;
import android.content.SharedPreferences;
import androidx.core.content.ContextCompat;
import com.google.android.gms.tasks.Task;
import com.google.firebase.FirebaseApp;
import com.google.firebase.messaging.FirebaseMessaging;
import java.util.function.Consumer;
import java.util.function.Supplier;

final class ReminderRegistration {
    private static volatile Enrollment currentEnrollment;
    private static final ReminderProviderWork providerWork = new ReminderProviderWork();

    static boolean available(Context context) {
        return !FirebaseApp.getApps(context).isEmpty();
    }

    static synchronized void start(MainActivity activity, String lane) {
        if (!available(activity)) return;
        long attempt = ReminderNotifications.begin(activity);
        if (attempt < 0) return;
        FirebaseMessaging messaging = FirebaseMessaging.getInstance();

        // The Preview application has its own package and has no same-ID update.
        if ("preview".equals(lane)) {
            messaging.getToken().addOnCompleteListener(activity, result ->
                complete(activity, attempt, result.isSuccessful() ? result.getResult() : null));
            return;
        }

        messaging.setAutoInitEnabled(false);
        Enrollment enrollment = new Enrollment(activity, messaging, lane, attempt);
        currentEnrollment = enrollment;
        ContextCompat.getMainExecutor(enrollment.context).execute(() -> enrollment.acquire(false));
    }

    static void tokenChanged(Context context, String token) {
        MainActivity activity = MainActivity.activeReminderActivity();
        if (NativeAppIdentity.packageFor("preview").equals(context.getPackageName())) {
            ReminderNotifications.registered(token, ReminderNotifications.registrationGeneration());
            if (activity != null) activity.runOnUiThread(activity::signalRuntime);
            return;
        }

        // A callback queued under an old identity carries no current authority.
        // On this package, re-read only from a successfully bound SDK enrollment.
        Enrollment enrollment = currentEnrollment;
        if (enrollment != null) ContextCompat.getMainExecutor(enrollment.context).execute(() -> {
            if (enrollment.current() && enrollment.bound() && ReminderNotifications.token() != null) {
                enrollment.acquire(true);
            }
        });
    }

    private static void complete(MainActivity activity, long attempt, String token) {
        if (token != null) ReminderNotifications.registered(token, attempt);
        else ReminderNotifications.failed(attempt);
        if (activity != null) activity.signalRuntime();
    }

    static synchronized void stop(Context context) {
        long attempt = ReminderNotifications.registrationGeneration();
        ReminderNotifications.stop();
        currentEnrollment = null;
        if (available(context) && attempt >= 0) FirebaseMessaging.getInstance().setAutoInitEnabled(false);
    }

    private static final class Enrollment implements ReminderTokenTransition.Binding, ReminderTokenTransition.Provider {
        private final Context context;
        private final FirebaseMessaging messaging;
        private final SharedPreferences preferences;
        private final String scope;
        private final long attempt;

        Enrollment(MainActivity activity, FirebaseMessaging messaging, String lane, long attempt) {
            context = activity.getApplicationContext();
            this.messaging = messaging;
            this.attempt = attempt;
            scope = lane + ":" + FirebaseApp.getInstance().getOptions().getApplicationId();
            preferences = context.getSharedPreferences("mychef_fcm_lane", Context.MODE_PRIVATE);
        }

        boolean current() {
            return currentEnrollment == this && ReminderNotifications.registrationGeneration() == attempt
                && ReminderNotifications.allowed(context);
        }

        boolean bound() {
            return scope.equals(read());
        }

        void acquire(boolean keepCurrentToken) {
            ReminderTokenTransition.acquire(scope, this, this, this::current, value -> {
                if (value != null || !keepCurrentToken) {
                    complete(MainActivity.activeReminderActivity(), attempt, value);
                }
            });
        }

        @Override public String read() {
            return preferences.getString("scope", null);
        }

        @Override public boolean write(String value) {
            return preferences.edit().putString("scope", value).commit();
        }

        @Override public void token(Consumer<String> complete) {
            request(messaging::getToken, task ->
                complete.accept(task != null && task.isSuccessful() ? task.getResult() : null));
        }

        @Override public void retire(Consumer<Boolean> complete) {
            request(messaging::deleteToken, task -> complete.accept(task != null && task.isSuccessful()));
        }

        private <T> void request(Supplier<Task<T>> start, Consumer<Task<T>> complete) {
            providerWork.submit(this::current, start, (task, settled) -> {
                task.addOnCompleteListener(ContextCompat.getMainExecutor(context), result -> {
                    try {
                        complete.accept(result);
                    } finally {
                        settled.run();
                    }
                });
            }, () -> complete.accept(null));
        }
    }

    private ReminderRegistration() {}
}
