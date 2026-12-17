package com.gkldevelopment.mychef.preview;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

import android.content.Context;
import android.database.sqlite.SQLiteDatabase;
import android.os.SystemClock;
import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;
import java.io.DataInputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.util.UUID;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;
import org.junit.Test;
import org.junit.runner.RunWith;

@RunWith(AndroidJUnit4.class)
public class PublicPlayPermitJournalTest {
    @Test
    public void aStoreCallSeesItsCommittedMarkerThroughASecondConnection() throws Exception {
        File database = scratch();
        try {
            var journal = new PublicPlayPermitJournal(database);
            var bridge = new PublicPlayLaunchPermit(journal, SystemClock::elapsedRealtimeNanos);
            var other = new PublicPlayPermitJournal(database);
            var purchase = purchase();
            var request = bridge.begin(purchase);
            assertEquals(PublicPlayLaunchPermit.State.AWAITING_AUTHORITY, other.find(purchase.attempt()).state());
            var grant = new PublicPlayLaunchPermit.Grant(purchase, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", 5000);
            assertEquals(PublicPlayLaunchPermit.Result.STORE_CALLED,
                bridge.finish(request, grant, () -> true, () ->
                    assertEquals(PublicPlayLaunchPermit.State.POSSIBLY_INVOKED, readState(other, purchase))));
            var restarted = new PublicPlayLaunchPermit(other, SystemClock::elapsedRealtimeNanos);
            assertThrows(IOException.class, () -> restarted.begin(purchase));
            assertFalse(restarted.locallyRefused(grant));
        } finally {
            SQLiteDatabase.deleteDatabase(database);
        }
    }

    @Test
    public void aLostReplyDoesNotMakeTheSameAttemptAvailableAfterRestart() throws Exception {
        File database = scratch();
        try {
            var clock = new AtomicLong(100);
            var bridge = new PublicPlayLaunchPermit(new PublicPlayPermitJournal(database), clock::get);
            var purchase = purchase();
            var request = bridge.begin(purchase);
            assertEquals(PublicPlayLaunchPermit.Result.PENDING,
                bridge.finish(request, null, () -> true, () -> { throw new AssertionError("Unexpected store call"); }));
            var other = new PublicPlayPermitJournal(database);
            assertEquals(PublicPlayLaunchPermit.State.AWAITING_AUTHORITY, other.find(purchase.attempt()).state());
            var restarted = new PublicPlayLaunchPermit(other, clock::get);
            assertThrows(IOException.class, () -> restarted.begin(purchase));
        } finally {
            SQLiteDatabase.deleteDatabase(database);
        }
    }

    @Test
    public void onlyTheBridgeThatRecordedAnExpiryCanReportTheLocalRefusal() throws Exception {
        File database = scratch();
        try {
            var clock = new AtomicLong(100);
            var bridge = new PublicPlayLaunchPermit(new PublicPlayPermitJournal(database), clock::get);
            var purchase = purchase();
            var request = bridge.begin(purchase);
            var grant = new PublicPlayLaunchPermit.Grant(purchase, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", 5000);
            clock.addAndGet(TimeUnit.SECONDS.toNanos(5));
            assertEquals(PublicPlayLaunchPermit.Result.REFUSED,
                bridge.finish(request, grant, () -> true, () -> { throw new AssertionError("Unexpected store call"); }));
            var other = new PublicPlayPermitJournal(database);
            assertEquals(PublicPlayLaunchPermit.State.REFUSED, other.find(purchase.attempt()).state());
            assertTrue(bridge.locallyRefused(grant));
            assertFalse(new PublicPlayLaunchPermit(other, clock::get).locallyRefused(grant));
            bridge.invalidate();
            assertFalse(bridge.locallyRefused(grant));
        } finally {
            SQLiteDatabase.deleteDatabase(database);
        }
    }

    @Test
    public void aCorruptJournalCannotBeDeletedAndReopenedForAnAttempt() throws Exception {
        File database = scratch();
        byte[] corrupt = new byte[4096];
        corrupt[0] = 37;
        try {
            try (var stream = new FileOutputStream(database)) {
                stream.write(corrupt);
            }
            var bridge = new PublicPlayLaunchPermit(new PublicPlayPermitJournal(database), SystemClock::elapsedRealtimeNanos);
            assertThrows(IOException.class, () -> bridge.begin(purchase()));
            byte[] retained = new byte[corrupt.length];
            try (var stream = new DataInputStream(new FileInputStream(database))) {
                stream.readFully(retained);
                assertEquals(-1, stream.read());
            }
            assertArrayEquals(corrupt, retained);
        } finally {
            SQLiteDatabase.deleteDatabase(database);
        }
    }

    @Test
    public void journalOpenSelectsDeleteModeAndExtraSynchronization() throws Exception {
        File database = scratch();
        try {
            try (var untouched = SQLiteDatabase.openOrCreateDatabase(database, null)) {
                assertTrue(untouched.enableWriteAheadLogging());
                untouched.execSQL("CREATE TABLE fixture (id INTEGER)");
            }
            try (var configured = new PublicPlayPermitJournal(database).open();
                 var mode = configured.compileStatement("PRAGMA journal_mode");
                 var sync = configured.compileStatement("PRAGMA synchronous")) {
                assertEquals("delete", mode.simpleQueryForString());
                assertEquals(3L, sync.simpleQueryForLong());
            }
        } finally {
            SQLiteDatabase.deleteDatabase(database);
        }
    }

    private static PublicPlayLaunchPermit.State readState(PublicPlayPermitJournal journal,
                                                          PublicPlayLaunchPermit.Purchase purchase) {
        try {
            return journal.find(purchase.attempt()).state();
        } catch (IOException failed) {
            throw new AssertionError("Could not read the committed Play checkout marker", failed);
        }
    }

    private static File scratch() throws IOException {
        Context context = InstrumentationRegistry.getInstrumentation().getTargetContext();
        return File.createTempFile("play-permit-fixture-", ".db", context.getNoBackupFilesDir());
    }

    private static PublicPlayLaunchPermit.Purchase purchase() {
        return new PublicPlayLaunchPermit.Purchase(UUID.randomUUID().toString(), UUID.randomUUID().toString(),
            "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
            "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
            "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
            PublicPlayLaunchPermit.Environment.SANDBOX,
            "fixture", "monthly", "monthly");
    }
}
