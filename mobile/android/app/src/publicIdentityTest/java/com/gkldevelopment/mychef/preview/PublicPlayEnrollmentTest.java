package com.gkldevelopment.mychef.preview;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import org.junit.Test;
import static org.junit.Assert.*;

public final class PublicPlayEnrollmentTest {
    private static String repeat(char symbol, int count) {
        char[] chars = new char[count];
        Arrays.fill(chars, symbol);
        return new String(chars);
    }

    private static String value(char symbol) { return repeat(symbol, 42) + "E"; }
    private static final String ORIGINAL_SLOT = value('B');
    private static final String OTHER_SLOT = value('C');
    private static final String NONCE = value('D');
    private static final String KEY = value('E');

    private static final class Fixture implements PublicPlayEnrollment.Keys, PublicPlayEnrollment.Server {
        final List<String> operations = new ArrayList<>();
        String currentSlot = ORIGINAL_SLOT;
        String challengeSlot = ORIGINAL_SLOT;
        String key;
        String enrolled;
        String confirmation = KEY;
        boolean rejectContext;
        boolean loseReply;
        boolean failBeforeSend;
        boolean rejectChallenge;

        @Override public PublicPlayEnrollment.Slot context() throws IOException {
            operations.add("context");
            if (rejectContext) throw new IOException("checkout stopped");
            return new PublicPlayEnrollment.Slot(currentSlot, enrolled != null);
        }
        @Override public boolean confirm(String keyId) {
            operations.add("confirm");
            return keyId.equals(enrolled);
        }
        @Override public PublicPlayEnrollment.Challenge challenge() throws IOException {
            operations.add("challenge");
            if (rejectChallenge) throw new IOException("checkout stopped");
            return new PublicPlayEnrollment.Challenge(challengeSlot, NONCE);
        }
        @Override public String enroll(String nonce, List<String> chain) throws IOException {
            operations.add("enroll");
            assertEquals(NONCE, nonce);
            assertEquals(Arrays.asList("synthetic leaf", "synthetic authority"), chain);
            if (failBeforeSend) throw new IOException("send lost");
            enrolled = KEY;
            if (loseReply) throw new IOException("reply lost");
            return confirmation;
        }
        @Override public String existingId(String slot) {
            operations.add("read");
            return key;
        }
        @Override public PublicPlayEnrollment.Attestation replaceUnregistered(String slot, String challenge) {
            operations.add("generate");
            assertEquals(ORIGINAL_SLOT, slot);
            assertEquals(NONCE, challenge);
            key = KEY;
            return new PublicPlayEnrollment.Attestation(KEY, Arrays.asList("synthetic leaf", "synthetic authority"));
        }
        void run() throws Exception { PublicPlayEnrollment.ensure(this, this); }
    }

    @Test public void initialEnrollmentGeneratesBeforeSending() throws Exception {
        Fixture f = new Fixture();
        f.run();
        assertEquals(Arrays.asList("context", "read", "challenge", "generate", "enroll"), f.operations);
        assertEquals(KEY, f.key);
    }

    @Test public void lostCommittedReplyConfirmsOriginalKey() throws Exception {
        Fixture f = new Fixture();
        f.loseReply = true;
        assertThrows(IOException.class, f::run);
        f.operations.clear();
        f.run();
        assertEquals(Arrays.asList("context", "read", "confirm"), f.operations);
        assertEquals(KEY, f.key);
    }

    @Test public void lostUncommittedSendRequiresFreshChallengeBeforeReplacing() throws Exception {
        Fixture f = new Fixture();
        f.failBeforeSend = true;
        assertThrows(IOException.class, f::run);
        f.failBeforeSend = false;
        f.operations.clear();
        f.run();
        assertEquals(Arrays.asList("context", "read", "confirm", "challenge", "generate", "enroll"), f.operations);
    }

    @Test public void missingOrDifferentRegisteredKeyCannotBeReplaced() {
        for (String local : new String[]{null, value('F')}) {
            Fixture f = new Fixture();
            f.key = local;
            f.enrolled = KEY;
            assertThrows(IOException.class, f::run);
            assertEquals(local == null ? Arrays.asList("context", "read") : Arrays.asList("context", "read", "confirm"), f.operations);
        }
    }

    @Test public void changedChallengeSlotPreventsAnyWrite() {
        Fixture f = new Fixture();
        f.challengeSlot = OTHER_SLOT;
        assertThrows(IOException.class, f::run);
        assertEquals(Arrays.asList("context", "read", "challenge"), f.operations);
    }

    @Test public void closedGateDoesNotReadOrReplaceLocalKey() {
        Fixture f = new Fixture();
        f.rejectContext = true;
        assertThrows(IOException.class, f::run);
        assertEquals(Arrays.asList("context"), f.operations);
        f.operations.clear();
        f.rejectContext = false;
        f.rejectChallenge = true;
        f.key = KEY;
        assertThrows(IOException.class, f::run);
        assertEquals(Arrays.asList("context", "read", "confirm", "challenge"), f.operations);
        assertEquals(KEY, f.key);
    }

    @Test public void receiptMustNameTheGeneratedKey() {
        Fixture f = new Fixture();
        f.confirmation = value('F');
        assertThrows(IOException.class, f::run);
        assertEquals(KEY, f.key);
    }

    @Test public void malformedSlotDoesNotReadAnyKey() {
        for (String invalid : new String[]{repeat('A', 43), repeat('B', 43), value('G') + "="}) {
            Fixture f = new Fixture();
            f.currentSlot = invalid;
            assertThrows(IOException.class, f::run);
            assertEquals(Arrays.asList("context"), f.operations);
        }
    }
}
