package com.gkldevelopment.mychef.preview;

import android.content.Context;

// Builds without a verified Firebase overlay expose no messaging SDK.
final class ReminderRegistration {
    static boolean available(Context context) { return false; }
    static void start(MainActivity activity, String lane) {}
    static void stop(Context context) { ReminderNotifications.stop(); }
    private ReminderRegistration() {}
}
