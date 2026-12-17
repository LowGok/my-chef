import Foundation
import CryptoKit

enum PublicAppleLaunchPermit {
    enum Failure: Error { case unavailable }
    enum InvocationOutcome { case invoked, refusedBeforeInvocation }

    struct CatalogIdentity: Equatable {
        struct Item: Equatable {
            let interval: String
            let product: String
            let priceMicros: Int
        }

        let storefrontID: String
        let group: String
        let items: [Item]
    }

    struct Selection {
        let ticket = UUID()
        let owner: String
        let accessDigest: Data
        let generation: UUID
        let catalog: CatalogIdentity

        func matches(ticket candidate: UUID, owner: String, bearer: String, generation: UUID) -> Bool {
            ticket == candidate && self.owner == owner && self.generation == generation &&
                accessDigest == Data(SHA256.hash(data: Data(bearer.utf8)))
        }
    }

    struct Grant: Decodable {
        let permit: String
        let millis: Int
    }

    struct Marker: Codable, Equatable {
        enum Phase: String, Codable { case requested, invocationRecorded }
        let attempt: UUID
        let phase: Phase
    }

    struct Journal {
        let read: (UUID) throws -> Marker?
        let save: (Marker) throws -> Void

        func reserve(_ attempt: UUID) throws {
            guard try read(attempt) == nil else { throw Failure.unavailable }
            try save(Marker(attempt: attempt, phase: .requested))
        }

        func recordInvocation(_ attempt: UUID) throws {
            guard try read(attempt) == Marker(attempt: attempt, phase: .requested) else { throw Failure.unavailable }
            try save(Marker(attempt: attempt, phase: .invocationRecorded))
        }
    }

    static func encode(_ bytes: Data) -> String {
        bytes.base64EncodedString().replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
    }

    static func decodeDigest(_ encoded: String) -> Data? {
        guard encoded.utf8.count == 43,
              let data = Data(base64Encoded: encoded.replacingOccurrences(of: "-", with: "+")
                .replacingOccurrences(of: "_", with: "/") + "="),
              data.count == 32, data.contains(where: { $0 != 0 }), encode(data) == encoded
        else { return nil }
        return data
    }

    static func canonicalUUID(_ value: String) -> UUID? {
        guard let id = UUID(uuidString: value), id.uuidString.lowercased() == value else { return nil }
        return id
    }

    static func assertionHash(attempt: UUID, binding: UUID, interval: String, challenge: Data) throws -> Data {
        try assertionHash(purpose: "mychef.storekit.launch.v1", attempt: attempt, binding: binding,
                          interval: interval, challenge: challenge)
    }

    static func refusalAssertionHash(attempt: UUID, binding: UUID, interval: String,
                                     permit: String, challenge: String) throws -> Data {
        guard let permitBytes = decodeDigest(permit), let challengeBytes = decodeDigest(challenge)
        else { throw Failure.unavailable }
        let nonce = Data(SHA256.hash(data: permitBytes + challengeBytes))
        return try assertionHash(purpose: "mychef.public.storekit.refusal.v1", attempt: attempt,
                                 binding: binding, interval: interval, challenge: nonce)
    }

    private static func assertionHash(purpose: String, attempt: UUID, binding: UUID,
                                      interval: String, challenge: Data) throws -> Data {
        guard interval == "monthly" || interval == "annual", challenge.count == 32,
              challenge.contains(where: { $0 != 0 }) else { throw Failure.unavailable }
        let fields = [purpose, "production", attempt.uuidString.lowercased(),
                      binding.uuidString.lowercased(), interval, ""]
        var transcript = Data(fields.joined(separator: "\u{0}").utf8)
        transcript.append(challenge)
        return Data(SHA256.hash(data: transcript))
    }

    private static func beforeDeadline(_ started: UInt64, _ now: UInt64, _ millis: Int) -> Bool {
        guard (1...5000).contains(millis), now >= started else { return false }
        return now - started < UInt64(millis) * 1_000_000
    }

    static func refusalDelay(received: UInt64, now: UInt64, millis: Int) throws -> UInt64 {
        guard (1...5000).contains(millis), now >= received else { throw Failure.unavailable }
        let duration = UInt64(millis) * 1_000_000
        let elapsed = now - received
        return elapsed >= duration ? 0 : duration - elapsed
    }

    // This request is created only after reserving the durable marker. It
    // consumes at most one response in this process and cannot be restored.
    @MainActor final class Request {
        private let attempt: UUID
        private let journal: Journal
        private let started: UInt64
        private var consumed = false

        init(attempt: UUID, journal: Journal, now: () -> UInt64) throws {
            try journal.reserve(attempt)
            self.attempt = attempt
            self.journal = journal
            self.started = now()
        }

        func invoke(grant: Grant, now: () -> UInt64, isCurrent: @MainActor () -> Bool,
                    store: @MainActor () async throws -> Void) async throws -> InvocationOutcome {
            guard !consumed else { throw Failure.unavailable }
            consumed = true
            guard decodeDigest(grant.permit) != nil, (1...5000).contains(grant.millis),
                  !Task.isCancelled, isCurrent() else { throw Failure.unavailable }
            guard beforeDeadline(started, now(), grant.millis) else { return .refusedBeforeInvocation }
            try journal.recordInvocation(attempt)
            guard !Task.isCancelled, isCurrent() else { throw Failure.unavailable }
            guard beforeDeadline(started, now(), grant.millis) else { return .refusedBeforeInvocation }
            try await store()
            return .invoked
        }
    }
}
