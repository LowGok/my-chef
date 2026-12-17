package com.gkldevelopment.mychef.preview;

import java.io.IOException;
import java.util.List;

/** Keeps key replacement conditional on a fresh server challenge for the same slot. */
final class PublicPlayEnrollment {
    interface Server {
        Slot context() throws Exception;
        boolean confirm(String keyId) throws Exception;
        Challenge challenge() throws Exception;
        String enroll(String nonce, List<String> chain) throws Exception;
    }

    interface Keys {
        String existingId(String slot) throws Exception;
        Attestation replaceUnregistered(String slot, String challenge) throws Exception;
    }

    static final class Slot {
        final String value;
        final boolean registered;
        Slot(String value, boolean registered) {
            this.value = value;
            this.registered = registered;
        }
    }

    static final class Challenge {
        final String slot, nonce;
        Challenge(String slot, String nonce) {
            this.slot = slot;
            this.nonce = nonce;
        }
    }

    static final class Attestation {
        final String id;
        final List<String> chain;
        Attestation(String id, List<String> chain) {
            this.id = id;
            this.chain = chain;
        }
    }

    private PublicPlayEnrollment() { }

    static synchronized String ensure(Server server, Keys keys) throws Exception {
        Slot selected = server.context();
        if (!digest(selected.value)) throw new IOException("Invalid Play key slot");
        String localId = keys.existingId(selected.value);
        if (localId != null) {
            if (!digest(localId)) throw new IOException("Invalid local Play key");
            if (server.confirm(localId)) return selected.value;
        }
        if (selected.registered) throw new IOException("Registered Play key is unavailable");
        Challenge challenge = server.challenge();
        if (!selected.value.equals(challenge.slot) || !digest(challenge.nonce))
            throw new IOException("Play enrollment context changed");
        Attestation enrollment = keys.replaceUnregistered(selected.value, challenge.nonce);
        if (!digest(enrollment.id) || !enrollment.id.equals(server.enroll(challenge.nonce, enrollment.chain)))
            throw new IOException("Play enrollment was not confirmed");
        return selected.value;
    }

    static boolean digest(String encoded) {
        return encoded != null && encoded.matches("(?!A{43})[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]");
    }
}
