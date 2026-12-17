import Foundation

private enum FixtureFailure: Error {
    case expectedDenial
}
private func rejects(_ work: () throws -> Void) throws {
    do {
        try work()
    } catch {
        return
    }
    throw FixtureFailure.expectedDenial
}

@main
struct AppleReminderProofContract {
    static func main() throws {
        let serverNow: Int64 = 1_798_000_001
        let uptime: TimeInterval = 230
        let family = String(repeating: "0", count: 31) + "2"
        let challenge = "010203" + String(repeating: "00", count: 29)
        let token = Data(repeating: 0xb9, count: 32)
        func payload(lane: String = "public-app", destination: String = family,
                     nonce: String = challenge, expires: Int64 = serverNow + 60) throws -> Data {
            try JSONSerialization.data(withJSONObject: [
                "attempt": String(repeating: "a", count: 32),
                "destinationLane": lane,
                "destinationFamily": destination,
                "challenge": nonce,
                "expiresAt": expires, "serverTime": serverNow
            ])
        }

        let permit = try AppleReminderChallenge(data: payload(), lane: "public-app", started: uptime, uptime: uptime)
        let expected = "b7c8dcd618305531d84427ead7aaa0223cdb97b9d4c73218850f9713472bb0d3"
        let proofBytes = try permit.proof(token: token, uptime: uptime)
        let proof = proofBytes.map { String(format: "%02x", $0) }.joined()
        precondition(proof == expected, "The Apple proof must match the independent server vector")
        var state = AppleReminderProofState()
        precondition(state.activeGeneration == nil)
        state.replaceToken(token)
        guard let generation = state.activeGeneration else { throw FixtureFailure.expectedDenial }
        let encoded = try JSONEncoder().encode(state.response(to: permit, generation: generation, uptime: uptime))
        guard let body = try JSONSerialization.jsonObject(with: encoded) as? [String: String] else {
            throw FixtureFailure.expectedDenial
        }
        precondition(Set(body.keys) == ["attempt", "proof"])
        precondition(body["proof"].flatMap { Data(base64Encoded: $0) } == proofBytes)
        state.replaceToken(Data(repeating: 0x7f, count: 32))
        try rejects { _ = try state.response(to: permit, generation: generation, uptime: uptime) }
        guard let latest = state.activeGeneration else { throw FixtureFailure.expectedDenial }
        state.replaceToken(nil)
        try rejects { _ = try state.response(to: permit, generation: latest, uptime: uptime) }
        let rollback = try AppleReminderChallenge(data: payload(lane: "app"), lane: "app", started: uptime, uptime: uptime)
        _ = try rollback.proof(token: token, uptime: uptime)
        try rejects { _ = try permit.proof(token: token, uptime: uptime + 59) }
        try rejects { _ = try permit.proof(token: Data(repeating: 0xb9, count: 15), uptime: uptime) }
        try rejects { _ = try AppleReminderChallenge(data: payload(), lane: "preview", started: uptime, uptime: uptime) }
        try rejects { _ = try AppleReminderChallenge(data: payload(lane: "app"), lane: "public-app", started: uptime, uptime: uptime) }
        try rejects { _ = try AppleReminderChallenge(data: payload(destination: String(repeating: "é", count: 16)), lane: "public-app", started: uptime, uptime: uptime) }
        try rejects { _ = try AppleReminderChallenge(data: payload(nonce: String(repeating: "0", count: 64)), lane: "public-app", started: uptime, uptime: uptime) }
        try rejects { _ = try AppleReminderChallenge(data: payload(nonce: "AA" + String(challenge.dropFirst(2))), lane: "public-app", started: uptime, uptime: uptime) }
        try rejects { _ = try AppleReminderChallenge(data: payload(expires: serverNow + 901), lane: "public-app", started: uptime, uptime: uptime) }
        try rejects { _ = try AppleReminderChallenge(data: Data(repeating: 0x20, count: 4097), lane: "public-app", started: uptime, uptime: uptime) }
        // A one-second wall-clock offset would have made this 900-second
        // permit look too long. Server time and device uptime are independent.
        let full = try AppleReminderChallenge(data: payload(expires: serverNow + 900), lane: "public-app",
                                             started: uptime, uptime: uptime + 1)
        _ = try full.proof(token: token, uptime: uptime + 898)
        try rejects { _ = try full.proof(token: token, uptime: uptime - 1) }
        try rejects { _ = try full.proof(token: token, uptime: uptime + 899) }
        print("Apple reminder proof contract passed")
    }
}
