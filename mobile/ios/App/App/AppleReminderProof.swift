import Foundation
import CryptoKit
#if os(iOS)
import Darwin
#endif

enum AppleReminderProofError: Error { case unavailable }

// Lease lengths come from the same clock that issued the server deadline.
// Moving the phone's wall clock cannot lengthen a live client-side permit.
struct AppleReminderLease: Codable {
    private let started: TimeInterval
    private let deadline: TimeInterval

    init(serverTime: Int64, expiresAt: Int64, maximum: Int64, started: TimeInterval) throws {
        guard serverTime > 0, expiresAt > serverTime, expiresAt - serverTime <= maximum,
              started >= 0, started.isFinite else { throw AppleReminderProofError.unavailable }
        self.started = started
        // Both received timestamps are whole seconds. Allow for the
        // fractional server second that was dropped from serverTime.
        self.deadline = started + TimeInterval(expiresAt - serverTime - 1)
    }

    func current(at uptime: TimeInterval) -> Bool {
        uptime >= started && uptime < deadline
    }

    #if os(iOS)
    static func continuousTime() -> TimeInterval {
        TimeInterval(clock_gettime_nsec_np(CLOCK_MONOTONIC_RAW)) / 1_000_000_000
    }
    #endif
}

struct AppleReminderChallenge {
    private struct Wire: Decodable {
        let attempt: String
        let destinationLane: String
        let destinationFamily: String
        let challenge: String
        let expiresAt: Int64
        let serverTime: Int64
        let recoveryProof: String?
        let supersedes: String?
        let destinationReference: String?
    }

    struct Response: Encodable {
        let attempt: String
        let proof: Data
    }

    private let attempt: String
    private let destinationFamily: String
    private let challenge: Data
    private let lease: AppleReminderLease
    let recoveryProof: String?
    let supersedes: String?
    let destinationReference: String?

    // The native transport must obtain this response from the authenticated
    // issuer. Decoding the envelope does not itself authorize a transfer.
    init(data: Data, lane: String, started: TimeInterval, uptime: TimeInterval) throws {
        guard lane == "app" || lane == "public-app", data.count <= 4096 else {
            throw AppleReminderProofError.unavailable
        }
        let wire = try JSONDecoder().decode(Wire.self, from: data)
        guard wire.destinationLane == lane,
              Self.hexBytes(wire.attempt, count: 16) != nil,
              Self.hexBytes(wire.destinationFamily, count: 16) != nil,
              let challenge = Self.hexBytes(wire.challenge, count: 32),
              challenge.contains(where: { $0 != 0 })
        else { throw AppleReminderProofError.unavailable }
        attempt = wire.attempt
        destinationFamily = wire.destinationFamily
        self.challenge = challenge
        if let recovery = wire.recoveryProof, Self.hexBytes(recovery, count: 32) == nil {
            throw AppleReminderProofError.unavailable
        }
        recoveryProof = wire.recoveryProof
        if let prior = wire.supersedes, Self.hexBytes(prior, count: 16) == nil || prior == attempt {
            throw AppleReminderProofError.unavailable
        }
        supersedes = wire.supersedes
        destinationReference = wire.destinationReference
        lease = try AppleReminderLease(serverTime: wire.serverTime, expiresAt: wire.expiresAt,
                                       maximum: 15 * 60, started: started)
        guard lease.current(at: uptime) else { throw AppleReminderProofError.unavailable }
    }

    func proof(token: Data, uptime: TimeInterval) throws -> Data {
        guard (16...256).contains(token.count), lease.current(at: uptime) else {
            throw AppleReminderProofError.unavailable
        }
        var transcript = Data("mychef-apns-handoff-v1\u{0}\(destinationFamily)\u{0}".utf8)
        transcript.append(challenge)
        return Data(HMAC<SHA256>.authenticationCode(for: transcript, using: SymmetricKey(data: token)))
    }

    func response(token: Data, uptime: TimeInterval) throws -> Response {
        try Response(attempt: attempt, proof: proof(token: token, uptime: uptime))
    }

    private static func hexBytes(_ value: String, count: Int) -> Data? {
        let bytes = Array(value.utf8)
        guard bytes.count == count * 2 else { return nil }
        func digit(_ byte: UInt8) -> UInt8? {
            switch byte {
            case 48...57: return byte - 48
            case 97...102: return byte - 87
            default: return nil
            }
        }
        var decoded = Data(capacity: count)
        for offset in stride(from: 0, to: bytes.count, by: 2) {
            guard let high = digit(bytes[offset]), let low = digit(bytes[offset + 1]) else { return nil }
            decoded.append((high << 4) | low)
        }
        return decoded
    }
}

// The main-thread runtime owns this state. Changing or clearing an Apple
// callback invalidates any challenge request associated with its generation.
struct AppleReminderProofState {
    private var token: Data?
    private var generation = UUID()

    var activeGeneration: UUID? { token == nil ? nil : generation }

    mutating func replaceToken(_ token: Data?) {
        self.token = token
        generation = UUID()
    }

    var tokenForCurrentLane: String? {
        token?.map { String(format: "%02x", $0) }.joined()
    }

    func callback(generation: UUID) throws -> Data {
        guard generation == self.generation, let token else { throw AppleReminderProofError.unavailable }
        return token
    }

    func response(to challenge: AppleReminderChallenge, generation: UUID, uptime: TimeInterval) throws -> AppleReminderChallenge.Response {
        try challenge.response(token: callback(generation: generation), uptime: uptime)
    }
}
