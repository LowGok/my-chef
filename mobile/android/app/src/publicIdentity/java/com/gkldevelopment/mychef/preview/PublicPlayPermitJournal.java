package com.gkldevelopment.mychef.preview;

import android.content.ContentValues;
import android.content.Context;
import android.database.Cursor;
import android.database.sqlite.SQLiteDatabase;
import android.database.sqlite.SQLiteDatabaseCorruptException;
import android.database.sqlite.SQLiteException;
import android.database.sqlite.SQLiteStatement;
import android.os.SystemClock;
import java.io.File;
import java.io.IOException;

/** Stores only an opaque attempt handle, the exact permit digest and its local state. */
final class PublicPlayPermitJournal implements PublicPlayLaunchPermit.Journal {
    private static final String TABLE = "play_permits";
    private static final String SCHEMA = """
        CREATE TABLE IF NOT EXISTS play_permits(
          attempt TEXT PRIMARY KEY NOT NULL,
          digest TEXT NOT NULL CHECK(length(digest)=64),
          state TEXT NOT NULL CHECK(state IN ('AWAITING_AUTHORITY','POSSIBLY_INVOKED','REFUSED'))
        )
        """;

    private final File path;

    PublicPlayPermitJournal(File path) { this.path = path; }

    static PublicPlayLaunchPermit create(Context context, String identityLane) {
        if (!NativeAppIdentity.isPublic(identityLane)) throw new IllegalArgumentException("Play checkout unavailable");
        NativeAppIdentity.require(context.getPackageName(), identityLane);
        File file = new File(context.getNoBackupFilesDir(), "mychef-public-play-permits.v1.db");
        return new PublicPlayLaunchPermit(new PublicPlayPermitJournal(file), SystemClock::elapsedRealtimeNanos);
    }

    SQLiteDatabase open() {
        SQLiteDatabase db = SQLiteDatabase.openDatabase(path.getPath(), null,
            SQLiteDatabase.CREATE_IF_NECESSARY | SQLiteDatabase.NO_LOCALIZED_COLLATORS,
            ignored -> { throw new SQLiteDatabaseCorruptException("Play checkout journal is corrupt"); });
        try {
            // Use one writer connection and sync the directory as well as the
            // database for each rollback-journal commit.
            db.disableWriteAheadLogging();
            try (SQLiteStatement mode = db.compileStatement("PRAGMA journal_mode=DELETE")) {
                if (!"delete".equals(mode.simpleQueryForString()))
                    throw new SQLiteException("Play checkout journal mode is unavailable");
            }
            db.execSQL("PRAGMA synchronous=EXTRA");
            try (SQLiteStatement readback = db.compileStatement("PRAGMA synchronous")) {
                if (readback.simpleQueryForLong() != 3)
                    throw new SQLiteException("Play checkout journal is not durable");
            }
            db.execSQL(SCHEMA);
            return db;
        } catch (RuntimeException failed) {
            db.close();
            throw failed;
        }
    }

    private static ContentValues values(PublicPlayLaunchPermit.Marker marker) {
        ContentValues result = new ContentValues(3);
        result.put("attempt", marker.attempt());
        result.put("digest", marker.digest());
        result.put("state", marker.state().name());
        return result;
    }

    @Override public boolean insert(PublicPlayLaunchPermit.Marker marker) throws IOException {
        try (SQLiteDatabase db = open()) {
            return db.insertWithOnConflict(TABLE, null, values(marker), SQLiteDatabase.CONFLICT_IGNORE) != -1;
        } catch (SQLiteException failed) {
            throw new IOException("Play checkout journal unavailable");
        }
    }

    @Override public boolean replace(PublicPlayLaunchPermit.Marker expected, PublicPlayLaunchPermit.Marker next)
            throws IOException {
        if (!expected.attempt().equals(next.attempt()) ||
                expected.state() != PublicPlayLaunchPermit.State.AWAITING_AUTHORITY ||
                next.state() == PublicPlayLaunchPermit.State.AWAITING_AUTHORITY) return false;
        try (SQLiteDatabase db = open()) {
            return db.update(TABLE, values(next), "attempt=? AND digest=? AND state=?",
                new String[]{expected.attempt(), expected.digest(), expected.state().name()}) == 1;
        } catch (SQLiteException failed) {
            throw new IOException("Play checkout journal unavailable");
        }
    }

    @Override public PublicPlayLaunchPermit.Marker find(String attempt) throws IOException {
        try (SQLiteDatabase db = open();
             Cursor cursor = db.query(TABLE, new String[]{"digest", "state"}, "attempt=?",
                     new String[]{attempt}, null, null, null)) {
            if (!cursor.moveToFirst()) return null;
            return new PublicPlayLaunchPermit.Marker(attempt, cursor.getString(0),
                    PublicPlayLaunchPermit.State.valueOf(cursor.getString(1)));
        } catch (SQLiteException | IllegalArgumentException failed) {
            throw new IOException("Play checkout journal unavailable");
        }
    }
}
