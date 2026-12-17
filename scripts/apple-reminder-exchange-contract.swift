import Foundation

private enum FixtureError: Error { case changed, expectedFailure }
private let fixtureEnrollmentReceipt = Data(repeating: 0x61, count: 72).base64EncodedString()
private let fixtureSourceReference = Data(repeating: 0x63, count: 74).base64EncodedString()
private let fixtureReverseReference = Data(repeating: 0x65, count: 74).base64EncodedString()

@MainActor
private func rejects(_ work: () async throws -> Void) async throws {
    do {
        try await work()
    } catch {
        return
    }
    throw FixtureError.expectedFailure
}

@main
struct AppleReminderExchangeContract {
    @MainActor static func main() async throws {
        let serverNow: Int64 = 1_798_000_001
        var uptime: TimeInterval = 1_000
        let keyBytes = Data(repeating: 0x73, count: 32)
        let object = Data([0x42, 0x46, 0x49])
        let bootstrapID = String(repeating: "a", count: 32)
        let bootstrapData = Data((0..<32).map { UInt8($0) })
        let ticket = String(repeating: "b", count: 64)
        let attempt = String(repeating: "c", count: 32)
        var calls: [(String, [String: String])] = []
        var signed: [Data] = []
        var valid = true
        var revokeWhileSigning = false
        var suspendWhileSigning = false
        var invalidChallenge = false
        var invalidCompletion = false
        var retainedCallback = false
        var suspendBeforeFreshCommit = false
        let freshToken = Data(repeating: 0x7d, count: 32)
        let tokenHex = String(repeating: "7d", count: 32)

        let make = AppleReminderExchange.AppAttest(
            generate: { keyBytes.base64EncodedString() },
            attest: { key, hash in
                precondition(key == keyBytes.base64EncodedString() && hash == bootstrapData)
                return object
            },
            assert: { key, hash in
                precondition(key == keyBytes.base64EncodedString())
                signed.append(hash)
                if revokeWhileSigning { valid = false }
                if suspendWhileSigning { uptime += 120 }
                if suspendBeforeFreshCommit && calls.last?.1["operation"] == "register" { uptime += 60 }
                return object
            }
        )
        let client = AppleReminderExchange(lane: "public-app", appAttest: make, uptime: { uptime }, checkCurrent: {
            if !valid { throw FixtureError.changed }
        }, post: { path, data in
            guard let body = try JSONSerialization.jsonObject(with: data) as? [String: String] else {
                throw FixtureError.changed
            }
            precondition(path.hasPrefix("/api/native/app/v1/planning-reminders/apple/"))
            calls.append((path, body))
            let section = path.split(separator: "/").last
            if section == "bootstrap" {
                var payload: [String: Any] = [
                    "bootstrap": bootstrapID,
                    "clientDataHash": invalidChallenge ? Data([0]).base64EncodedString() : bootstrapData.base64EncodedString(),
                    "expiresAt": serverNow + 90, "serverTime": serverNow
                ]
                if body["operation"] == "enroll" { payload["enrollmentReceipt"] = fixtureEnrollmentReceipt }
                return .init(status: 201, body: try JSONSerialization.data(withJSONObject: payload))
            }
            precondition(body["bootstrap"] == bootstrapID)
            precondition(body["attestation"].flatMap { Data(base64Encoded: $0) } == keyBytes + object)
            switch section {
            case "enroll": return .init(status: 204, body: Data())
            case "prepare":
                return .init(status: 201, body: try JSONSerialization.data(withJSONObject: [
                    "ticket": ticket, "sourceReference": fixtureSourceReference
                ]))
            case "issue":
                let payload: [String: Any] = [
                    "attempt": attempt, "destinationFamily": String(repeating: "d", count: 32),
                    "destinationLane": "public-app", "challenge": String(repeating: "e", count: 64),
                    "expiresAt": serverNow + 100, "serverTime": serverNow
                ]
                return .init(status: 200, body: try JSONSerialization.data(withJSONObject: payload))
            case "complete":
                return .init(status: invalidCompletion ? 503 : 204, body: Data())
            case "status":
                return .init(status: 200, body: Data("{\"confirmed\":true}".utf8))
            case "reserve":
                precondition(body["callback"] == nil && body["callbackDigest"]?.count == 64)
                let grant: [String: Any] = ["permit": String(repeating: "f", count: 64),
                                           "expiresAt": serverNow + 60, "serverTime": serverNow]
                return .init(status: retainedCallback ? 403 : 201, body: try JSONSerialization.data(withJSONObject: grant))
            case "register":
                precondition(body["callback"] == tokenHex && body["permit"] == String(repeating: "f", count: 64))
                return .init(status: 204, body: Data())
            default: throw FixtureError.changed
            }
        })
        let key = try await client.newKey()
        try await client.enroll(key)
        let prepared = try await client.prepare(key)
        precondition(prepared.ticket == ticket && prepared.sourceReference == fixtureSourceReference)
        let permit = try await client.issue(key, ticket: ticket)
        let response = try permit.response(token: Data(repeating: 0xf2, count: 32), uptime: uptime)
        try await client.complete(key, response: response)
        let confirmed = try await client.confirmed(key, attempt: attempt)
        precondition(confirmed.confirmed && calls.count == 10 && signed.count == 4)
        let expected = "90c16b7215e31b272823b4fad1358826beb4ef532689761e9c127e21adca9a18"
        precondition(signed.allSatisfy { $0.map { String(format: "%02x", $0) }.joined() == expected })
        precondition(Set(calls[4].1.keys) == ["operation", "ticket"])
        precondition(calls[4].1["ticket"] == calls[5].1["ticket"])
        precondition(Set(calls[6].1.keys) == ["operation", "attempt", "proof"])
        precondition(calls[6].1["proof"] == calls[7].1["proof"])
        precondition(!calls.contains { $0.1.keys.contains("token") || $0.1.keys.contains("osAllowed") })

        invalidCompletion = true
        try await rejects { try await client.complete(key, response: response) }
        let recovered = try await client.confirmed(key, attempt: attempt)
        precondition(recovered.confirmed)
        let baseline = calls.count
        try await rejects { _ = try await client.issue(key, ticket: "wrong") }
        precondition(calls.count == baseline)
        revokeWhileSigning = true
        try await rejects { _ = try await client.prepare(key) }
        precondition(calls.count == baseline + 1)
        revokeWhileSigning = false
        valid = true
        suspendWhileSigning = true
        try await rejects { _ = try await client.prepare(key) }
        precondition(calls.count == baseline + 2)
        suspendWhileSigning = false
        invalidChallenge = true
        try await rejects { _ = try await client.prepare(key) }
        precondition(calls.count == baseline + 3)
        invalidChallenge = false
        var startFresh = calls.count
        retainedCallback = true
        try await rejects { try await client.registerFresh(key, callback: freshToken) }
        precondition(calls.count == startFresh + 2 && !calls.suffix(2).contains { $0.1["callback"] != nil })

        retainedCallback = false
        startFresh = calls.count
        suspendBeforeFreshCommit = true
        try await rejects { try await client.registerFresh(key, callback: freshToken) }
        precondition(calls.count == startFresh + 3 && !calls.suffix(3).contains { $0.1["callback"] != nil })

        suspendBeforeFreshCommit = false
        startFresh = calls.count
        try await client.registerFresh(key, callback: freshToken)
        precondition(calls.count == startFresh + 4)
        precondition(calls.suffix(4).dropLast().allSatisfy { $0.1["callback"] == nil })
        precondition(calls[startFresh].1["callbackDigest"] == calls[startFresh + 3].1["callbackDigest"])
        try await testNativeCoordinator(.readback)
        try await testNativeCoordinator(.directInverse)
        try await testNativeCoordinator(.returnBeforeCommit)
        try await testNativeCoordinator(.returnWithReplacementFamily)
        try await testEnrollmentRecovery(commitBeforeReplyLoss: true)
        try await testEnrollmentRecovery(commitBeforeReplyLoss: false)
        print("Apple reminder exchange contract passed")
    }
}

@MainActor
private func testEnrollmentRecovery(commitBeforeReplyLoss: Bool) async throws {
    let callback = Data(repeating: 0x7d, count: 32)
    let bootstrap = String(repeating: "a", count: 32)
    let ticket = String(repeating: "b", count: 64)
    let firstKey = Data(repeating: 1, count: 32).base64EncodedString()
    let secondKey = Data(repeating: 2, count: 32).base64EncodedString()
    let thirdKey = Data(repeating: 3, count: 32).base64EncodedString()
    var attestations: [(String, Data)] = []
    var generated = 0
    var enrollChallenges = 0
    var enrollRequests = 0
    var recoveryRequests = 0
    var stored: Data?
    let attest = AppleReminderExchange.AppAttest(
        generate: {
            generated += 1
            return [firstKey, secondKey, thirdKey][generated - 1]
        },
        attest: { key, hash in
            attestations.append((key, hash))
            switch attestations.count {
            case 1: throw AppleReminderExchange.EnrollmentFailure.appleUnavailable
            case 2: throw AppleReminderExchange.EnrollmentFailure.replaceUnsubmittedKey
            default: return Data([0x40])
            }
        },
        assert: { _, _ in Data([0x41]) }
    )
    func coordinator(scope: String = "fixture-scope") -> AppleReminderCoordinator {
        let transport = AppleReminderExchange(lane: "app", enrollmentScope: scope, appAttest: attest,
                                               uptime: { 1000 }, checkCurrent: {}, post: { path, data in
            let fields = try JSONSerialization.jsonObject(with: data) as? [String: String]
            func json(_ status: Int, _ values: [String: Any]) throws -> AppleReminderExchange.Reply {
                .init(status: status, body: try JSONSerialization.data(withJSONObject: values))
            }
            switch path.split(separator: "/").last {
            case "bootstrap":
                if fields?["operation"] == "enroll" { enrollChallenges += 1 }
                return try json(201, ["bootstrap": bootstrap, "serverTime": 1000, "expiresAt": 1090,
                                      "clientDataHash": Data(repeating: 8, count: 32).base64EncodedString(),
                                      "enrollmentReceipt": fixtureEnrollmentReceipt])
            case "enroll":
                enrollRequests += 1
                let local = try JSONDecoder().decode(AppleReminderRecord.self, from: stored ?? Data())
                precondition(local.enrollmentSubmitted == true && local.pendingEnrollment != nil)
                if enrollRequests == 1 {
                    precondition(local.key == secondKey)
                    throw FixtureError.changed
                }
                precondition(local.key == thirdKey)
                return .init(status: 204, body: Data())
            case "recover-enroll":
                recoveryRequests += 1
                precondition(fields == ["bootstrap": bootstrap, "receipt": fixtureEnrollmentReceipt, "enrollmentKey": String(repeating: "02", count: 32)])
                if recoveryRequests == 1 { return .init(status: 403, body: Data()) }
                return try json(200, ["enrolled": commitBeforeReplyLoss])
            case "reserve":
                return try json(201, ["permit": ticket, "serverTime": 1000, "expiresAt": 1060])
            case "register":
                return .init(status: 204, body: Data())
            case "prepare":
                return try json(201, ["ticket": ticket, "sourceReference": fixtureSourceReference])
            default: throw FixtureError.changed
            }
        })
        return AppleReminderCoordinator(exchange: transport, read: {
            try stored.map { try JSONDecoder().decode(AppleReminderRecord.self, from: $0) }
        }, save: {
            stored = try JSONEncoder().encode($0)
        }, requireCurrent: {}, uptime: { 1000 })
    }

    try await rejects { try await coordinator().sync(lane: .pilot, callback: callback, explicitConsent: true) }
    try await rejects { try await coordinator().sync(lane: .pilot, callback: callback, explicitConsent: true) }
    precondition(generated == 2 && enrollChallenges == 1 && enrollRequests == 0)
    precondition(attestations[0] == attestations[1] && attestations[0].0 == firstKey)
    // The enrollment response was lost, then recovery returned an ordinary
    // 403. A cold restart must reuse the persisted exact attempt.
    try await rejects { try await coordinator().sync(lane: .pilot, callback: callback, explicitConsent: true) }
    precondition(generated == 2 && enrollRequests == 1 && recoveryRequests == 1)
    let pending = try JSONDecoder().decode(AppleReminderRecord.self, from: stored ?? Data())
    precondition(pending.key == secondKey && pending.enrollmentSubmitted == true && pending.pendingEnrollment != nil)
    if !commitBeforeReplyLoss {
        try await rejects { try await coordinator(scope: "fixture-reauthenticated").sync(lane: .pilot, callback: callback, explicitConsent: true) }
        precondition(generated == 3 && enrollRequests == 1 && recoveryRequests == 2)
    }
    try await coordinator(scope: "fixture-reauthenticated").sync(lane: .pilot, callback: callback, explicitConsent: true)
    let final = try JSONDecoder().decode(AppleReminderRecord.self, from: stored ?? Data())
    precondition(recoveryRequests == 2 && attestations[2].0 == secondKey && final.enrolled && final.pendingEnrollment == nil)
    if commitBeforeReplyLoss {
        precondition(generated == 2 && enrollChallenges == 2 && enrollRequests == 1 && final.key == secondKey)
    } else {
        precondition(generated == 3 && enrollChallenges == 3 && enrollRequests == 2 && final.key == thirdKey)
    }
}

private enum TransferRecoveryCase: Equatable { case readback, directInverse, returnBeforeCommit, returnWithReplacementFamily }

@MainActor
private func testNativeCoordinator(_ testCase: TransferRecoveryCase) async throws {
    let now: Int64 = 1_798_000_001
    let callback = Data(repeating: 0x7d, count: 32)
    let key = Data(repeating: 0x73, count: 32).base64EncodedString()
    let ticket = String(repeating: "a", count: 64)
    let attempt = String(repeating: "b", count: 32)
    let renewedAttempt = String(repeating: "d", count: 32)
    let inverseAttempt = String(repeating: "9", count: 32)
    let transferRecovery = String(repeating: "0d", count: 32)
    let bootstrap = String(repeating: "c", count: 32)
    var generated = 0
    var enrolled = 0
    var nativePayloads: [(String, [String: String])] = []
    var stored: Data?
    var committed = false
    var issued = 0
    var completeRequests = 0
    let attest = AppleReminderExchange.AppAttest(
        generate: { generated += 1; return key },
        attest: { _, _ in Data([0x40]) },
        assert: { _, _ in Data([0x41]) }
    )
    func coordinator(lane: AppleReminderLane) -> AppleReminderCoordinator {
        let transport = AppleReminderExchange(lane: lane.rawValue, appAttest: attest, uptime: { 1000 },
                                               checkCurrent: {}, post: { path, data in
            guard let operation = path.split(separator: "/").last,
                  let fields = try JSONSerialization.jsonObject(with: data) as? [String: String]
            else { throw FixtureError.changed }
            nativePayloads.append((String(operation), fields))
            func json(_ status: Int, _ values: [String: Any]) throws -> AppleReminderExchange.Reply {
                .init(status: status, body: try JSONSerialization.data(withJSONObject: values))
            }
            switch operation {
            case "bootstrap":
                return try json(201, ["bootstrap": bootstrap, "serverTime": now, "expiresAt": now + 90,
                                      "clientDataHash": Data(repeating: 1, count: 32).base64EncodedString(),
                                      "enrollmentReceipt": fixtureEnrollmentReceipt])
            case "enroll":
                enrolled += 1
                return .init(status: 204, body: Data())
            case "reserve":
                return try json(201, ["permit": String(repeating: "d", count: 64), "serverTime": now, "expiresAt": now + 60])
            case "register":
                return .init(status: 204, body: Data())
            case "prepare":
                return try json(201, ["ticket": ticket, "sourceReference": fixtureSourceReference])
            case "issue":
                if lane == .pilot {
                    precondition(fields["sourceReference"] == fixtureReverseReference && fields["attempt"] == nil)
                    if !committed { return .init(status: 403, body: Data()) }
                    return try json(200, [
                        "attempt": inverseAttempt, "destinationLane": lane.rawValue,
                        "destinationFamily": String(repeating: "e", count: 32),
                        "challenge": String(repeating: "f", count: 64), "recoveryProof": transferRecovery,
                        "destinationReference": fixtureSourceReference, "serverTime": now, "expiresAt": now + 120
                    ])
                }
                issued += 1
                precondition(fields["sourceReference"] == fixtureSourceReference)
                precondition(fields["attempt"] == (issued == 1 ? nil : attempt))
                var challenge: [String: Any] = [
                    "attempt": issued == 1 ? attempt : renewedAttempt, "destinationLane": lane.rawValue,
                    "destinationFamily": String(repeating: "e", count: 32),
                    "challenge": String(repeating: "f", count: 64), "recoveryProof": transferRecovery,
                    "destinationReference": fixtureReverseReference, "serverTime": now, "expiresAt": now + 120
                ]
                if issued >= 3 { challenge["supersedes"] = attempt }
                return try json(200, challenge)
            case "complete":
                completeRequests += 1
                let local = try JSONDecoder().decode(AppleReminderRecord.self, from: stored ?? Data())
                precondition(local.installation?.attempt == fields["attempt"], "Attempt must persist before commit")
                precondition(local.installation?.recoveryProof == transferRecovery)
                if lane == .pilot {
                    precondition(local.installation?.lane == .publicApp && local.installation?.destinationReference == fixtureSourceReference)
                    return .init(status: 204, body: Data())
                }
                precondition(local.installation?.destinationReference == fixtureReverseReference)
                // First request fails before commit. The renewed attempt then
                // commits but the device never receives the reply.
                committed = fields["attempt"] == renewedAttempt
                throw FixtureError.changed
            case "cancel-transfer":
                precondition(lane == .pilot && fields["sourceReference"] == fixtureSourceReference &&
                             fields["destinationReference"] == fixtureReverseReference)
                if committed {
                    precondition(fields["attempt"] == renewedAttempt)
                    return .init(status: 403, body: Data())
                }
                precondition(fields["attempt"] == attempt)
                return try json(200, ["sameFamily": testCase != .returnWithReplacementFamily])
            case "status":
                precondition(fields["recoveryProof"] == transferRecovery && fields["callbackDigest"]?.count == 64)
                var result: [String: Any] = ["confirmed": committed]
                if committed { result["sourceReference"] = fixtureReverseReference }
                return try json(200, result)
            default: throw FixtureError.changed
            }
        })
        return AppleReminderCoordinator(exchange: transport, read: {
            try stored.map { try JSONDecoder().decode(AppleReminderRecord.self, from: $0) }
        }, save: {
            stored = try JSONEncoder().encode($0)
        }, requireCurrent: {}, uptime: { 1000 })
    }

    try await coordinator(lane: .pilot).sync(lane: .pilot, callback: callback, explicitConsent: true)
    var start = nativePayloads.count
    try await rejects {
        try await coordinator(lane: .publicApp).sync(lane: .publicApp, callback: callback, explicitConsent: false)
    }
    precondition(nativePayloads.count == start)
    try await rejects {
        try await coordinator(lane: .publicApp).sync(lane: .publicApp, callback: callback, explicitConsent: true)
    }
    precondition(!committed && completeRequests == 1)
    if testCase == .returnBeforeCommit || testCase == .returnWithReplacementFamily {
        if testCase == .returnWithReplacementFamily {
            let implicit = nativePayloads.count
            for _ in 0..<2 {
                try await rejects {
                    try await coordinator(lane: .pilot).sync(lane: .pilot, callback: callback, explicitConsent: false)
                }
            }
            precondition(nativePayloads[implicit...].map { $0.0 } == ["bootstrap", "cancel-transfer", "bootstrap", "cancel-transfer"])
            let protected = try JSONDecoder().decode(AppleReminderRecord.self, from: stored ?? Data())
            precondition(protected.installation?.attempt == attempt && protected.installation?.destinationReference == fixtureReverseReference)
        }
        start = nativePayloads.count
        try await coordinator(lane: .pilot).sync(lane: .pilot, callback: callback,
                                                 explicitConsent: testCase == .returnWithReplacementFamily)
        var expected = ["bootstrap", "cancel-transfer"]
        if testCase == .returnWithReplacementFamily {
            expected += ["bootstrap", "reserve", "bootstrap", "register", "bootstrap", "prepare"]
        }
        precondition(nativePayloads[start...].map { $0.0 } == expected)
        let current = try JSONDecoder().decode(AppleReminderRecord.self, from: stored ?? Data())
        precondition(current.installation?.lane == .pilot && current.installation?.sourceReference == fixtureSourceReference)
        precondition(current.installation?.attempt == nil && current.installation?.destinationReference == nil)
        return
    }
    try await rejects {
        try await coordinator(lane: .publicApp).sync(lane: .publicApp, callback: callback, explicitConsent: true)
    }
    precondition(!committed && completeRequests == 1, "Changed attempt must be explicitly superseded")
    try await rejects {
        try await coordinator(lane: .publicApp).sync(lane: .publicApp, callback: callback, explicitConsent: true)
    }
    precondition(completeRequests == 2)
    precondition(committed && nativePayloads[start...].allSatisfy { $0.1["callback"] == nil })
    start = nativePayloads.count
    if testCase == .directInverse {
        try await coordinator(lane: .pilot).sync(lane: .pilot, callback: callback, explicitConsent: true)
        precondition(nativePayloads[start...].map { $0.0 } == ["bootstrap", "cancel-transfer", "bootstrap", "issue", "bootstrap", "complete"])
        precondition(nativePayloads[start...].allSatisfy { $0.1["callback"] == nil })
        let current = try JSONDecoder().decode(AppleReminderRecord.self, from: stored ?? Data())
        precondition(current.installation?.lane == .pilot && current.installation?.sourceReference == fixtureSourceReference)
        precondition(current.installation?.attempt == nil && current.installation?.destinationReference == nil)
        return
    }
    // A cold launch sees the committed enrollment and does not prompt again.
    // It can recover the local lane but cannot issue a new handoff.
    try await coordinator(lane: .publicApp).sync(lane: .publicApp, callback: callback, explicitConsent: false)
    precondition(nativePayloads[start...].map { $0.0 } == ["bootstrap", "status"])
    precondition(generated == 1 && enrolled == 1)
    let final = try JSONDecoder().decode(AppleReminderRecord.self, from: stored ?? Data())
    precondition(final.installation?.lane == .publicApp && final.installation?.attempt == nil && final.installation?.ticket == nil)
    precondition(final.installation?.sourceReference == fixtureReverseReference)
}
